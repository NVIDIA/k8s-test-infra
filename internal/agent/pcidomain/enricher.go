// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"

	"go.uber.org/zap"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
)

// RecordFile is where pcibus records, under the agent's root, the domains the
// node moved: the next start keeps them, and a capture of the node can undo
// them. It holds a Record.
const RecordFile = "pci-domains.yaml"

// Record is what RecordFile holds: the moves, and the declared domains they
// were chosen for. A node whose profile declares another set chooses afresh,
// so the choice depends on the host and the profile only, never on what the
// node ran before.
type Record struct {
	// Declared are the declared domains, four lowercase hex digits each,
	// sorted.
	Declared []string `json:"declared"`
	// Remaps are the moves, as agent.PCIDomainState holds them.
	Remaps []agent.PCIDomainRemap `json:"remaps,omitempty"`
}

// RecordOf is the record of the moves state, as Enrich left it, renders.
func RecordOf(state *agent.State) Record {
	back := map[uint16]uint16{}
	for from, to := range MapOf(state.PCIDomains) {
		back[to] = from
	}
	declared := make([]uint16, 0, len(back))
	for _, d := range Declared(state) {
		if from, ok := back[d]; ok {
			d = from
		}
		declared = append(declared, d)
	}
	return Record{Declared: domainStrings(declared), Remaps: state.PCIDomains.Remaps}
}

// domainStrings sorts and deduplicates, so a record compares equal to the
// node's declared domains however either was listed.
func domainStrings(ds []uint16) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, fmt.Sprintf("%04x", d))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Off reasons, as the pci-domains component reports them.
const (
	OffGate    = "the NodeNetworkSurfaces feature gate is off"
	OffNoSlots = "the profile declares no NIC slots"
)

// Options identifies the consumers that can merge simulated PCI functions
// with the host's. PCI discovery works independently of network simulation.
type Options struct {
	NetworkSurfaces bool
	PCIDiscovery    bool
}

// Enricher moves declared PCI domains off the host's before either merged view renders.
type Enricher struct {
	sys    string // the host's /sys
	record string // RecordFile
	opts   Options
	// running is the domain each declared domain renders as since the node
	// first merged PCI devices with the host's. It is nil until then.
	running Map
}

// NewEnricher returns an Enricher that scans the host's PCI functions through h.
func NewEnricher(h *host.Host, opts Options) *Enricher {
	return &Enricher{sys: h.SysPath(), record: h.RootPath(RecordFile), opts: opts}
}

// Name identifies the enricher in errors.
func (e *Enricher) Name() string { return "pci-domains" }

// Enrich sets state.NetworkSurfaces, then rewrites the State's addresses and
// says why in state.PCIDomains.
// It fails open: a host it can't read keeps the moves the node runs or
// recorded and moves nothing else, and an address it can't rewrite on a node
// that doesn't render yet renders as declared. On a running node, that
// rewrite failing fails the enrichment instead, so the node keeps the
// addresses it renders.
//
// Known gap: the node counts as running once Apply succeeds, before the State
// renders. If a later enricher then fails, nothing renders, but the next pass
// still treats the node as running: it keeps the same moves, which is
// harmless, but an Apply failure there fails the enrichment instead of
// falling back to the declared addresses.
func (e *Enricher) Enrich(ctx context.Context, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Set before every enricher and simulator that reads it; hostnic,
	// which runs first, takes the gate from its own options.
	state.NetworkSurfaces = e.opts.NetworkSurfaces && (state.NICsDeclared || state.NICsKept)
	if off := e.off(state); off != "" {
		state.PCIDomains, e.running = agent.PCIDomainState{Off: off}, nil
		return nil
	}

	in, scanErr := e.input(state)
	m, st := Choose(in)
	if scanErr != nil {
		st.Problems = append(st.Problems, agent.PCIDomainProblem{
			Reason:  agent.ReasonPCIDomainClash,
			Subject: "host scan",
			Message: fmt.Sprintf("the host's PCI functions can't be read, so the node keeps the moves it "+
				"made and moves no other domain: %v", scanErr),
		})
	}
	if err := Apply(state, m); err != nil {
		if e.running != nil {
			return fmt.Errorf("rewrite the PCI addresses: %w", err)
		}
		state.PCIDomains = agent.PCIDomainState{Problems: []agent.PCIDomainProblem{{
			Reason:  agent.ReasonPCIDomainClash,
			Subject: "rewrite",
			Message: fmt.Sprintf("every PCI domain renders as declared: %v", err),
		}}}
		return nil
	}
	state.PCIDomains = st
	e.running = Map{}
	for _, d := range in.Declared {
		e.running[d] = d
	}
	for d, to := range m {
		e.running[d] = to
	}
	return nil
}

// input is what Choose decides from for state, and why the host's functions
// can't be read, if they can't.
func (e *Enricher) input(state *agent.State) (Input, error) {
	in := Input{
		Declared: Declared(state), OffBus: OffBus(state), Bound: state.HostNICFunctions(),
		Running: e.running, Fits: Fits(state),
	}
	var scanErr error
	if in.Host, scanErr = Scan(e.sys); scanErr != nil {
		in.Host = Host{}
	}
	if e.running == nil {
		in.Recorded = Recorded(e.record, in.Declared)
		if scanErr != nil {
			// Without the host's functions, Choose can't tell a recorded
			// move still applies; keep each as a running node would.
			in.Running = in.Recorded.complete(in.Declared)
		}
	}
	return in, scanErr
}

// off is why the move doesn't apply to state; empty when it does.
func (e *Enricher) off(state *agent.State) string {
	switch {
	case e.opts.PCIDiscovery && state.HasPCITopology():
		return ""
	case !e.opts.NetworkSurfaces:
		return OffGate
	case state.NetworkSurfaces:
		return ""
	// A declaration the node rejected keeps the move on a running node, even
	// one whose slots no longer read as declared: the node keeps the GPU
	// addresses it renders, as it never renumbers while it runs.
	case state.NICError != "" && e.running != nil:
		return ""
	}
	return OffNoSlots
}

// Recorded is the map recorded at path for a node that declares declared;
// empty when there is none, or when it was chosen for another declared set,
// as after a profile change: the node then chooses afresh, as a fresh node
// would. A record that can't be read or parsed counts as none too (fail
// open), with a warning; a missing one is silent.
func Recorded(path string, declared []uint16) Map {
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			zap.L().Warn("the PCI domain record can't be read; the node chooses its moves afresh",
				zap.String("path", path), zap.Error(err))
		}
		return nil
	}
	var r Record
	if err := yaml.Unmarshal(b, &r); err != nil {
		zap.L().Warn("the PCI domain record can't be parsed; the node chooses its moves afresh",
			zap.String("path", path), zap.Error(err))
		return nil
	}
	if !slices.Equal(r.Declared, domainStrings(declared)) {
		return nil
	}
	return MapOf(agent.PCIDomainState{Remaps: r.Remaps})
}

// complete is m with each of declared that doesn't move mapped to itself, as
// Input.Running holds it; nil when m is empty.
func (m Map) complete(declared []uint16) Map {
	if len(m) == 0 {
		return nil
	}
	out := maps.Clone(m)
	for _, d := range declared {
		if _, ok := out[d]; !ok {
			out[d] = d
		}
	}
	return out
}

// MapOf is the map a PCIDomainState's remaps make.
func MapOf(st agent.PCIDomainState) Map {
	m := Map{}
	for _, r := range st.Remaps {
		from, err1 := strconv.ParseUint(r.From, 16, 16)
		to, err2 := strconv.ParseUint(r.To, 16, 16)
		if err1 == nil && err2 == nil {
			m[uint16(from)] = uint16(to)
		}
	}
	return m
}

var _ agent.Enricher = (*Enricher)(nil)
