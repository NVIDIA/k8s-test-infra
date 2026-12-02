// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
)

// RecordFile is where pcibus records, under the agent's root, the domains the
// node moved: the next start keeps them, and a capture of the node can undo
// them. It holds an agent.PCIDomainState.
const RecordFile = "pci-domains.yaml"

// Off reasons, as the pci-domains component reports them.
const (
	OffGate    = "the NodeNetworkSurfaces feature gate is off"
	OffNoSlots = "the profile declares no NIC slots"
)

// Enricher moves the State's declared PCI domains off the host's, on a node
// whose profile declares NIC slots: only such a node shows its simulated
// functions in one /sys with the host's.
type Enricher struct {
	sys     string // the host's /sys
	record  string // RecordFile
	enabled bool
	// running is the domain each declared domain renders as since the node
	// first rendered NICs; nil until then.
	running Map
}

// NewEnricher returns an Enricher that scans the host's PCI functions through
// h. enabled is the NodeNetworkSurfaces feature gate.
func NewEnricher(h *host.Host, enabled bool) *Enricher {
	return &Enricher{sys: h.SysPath(), record: h.RootPath(RecordFile), enabled: enabled}
}

// Name identifies the enricher in errors.
func (e *Enricher) Name() string { return "pci-domains" }

// Enrich rewrites the State's addresses and says why in state.PCIDomains. It
// never fails the State: a host it can't read keeps every domain the node
// renders and says so (fail open).
func (e *Enricher) Enrich(ctx context.Context, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if off := e.off(state); off != "" {
		state.PCIDomains, e.running = agent.PCIDomainState{Off: off}, nil
		return nil
	}

	in := Input{Declared: Declared(state), Running: e.running, Fits: Fits(state)}
	var scanErr error
	if in.Host, scanErr = Scan(e.sys); scanErr != nil {
		in.Host = Host{}
	}
	if e.running == nil {
		in.Recorded = Recorded(e.record)
	}
	m, st := Choose(in)
	if scanErr != nil {
		st.Problems = append(st.Problems, agent.PCIDomainProblem{
			Reason:  agent.ReasonPCIDomainClash,
			Message: fmt.Sprintf("the host's PCI functions can't be read, so no domain moves off them: %v", scanErr),
		})
	}
	if err := Apply(state, m); err != nil {
		state.PCIDomains = agent.PCIDomainState{Problems: []agent.PCIDomainProblem{{
			Reason:  agent.ReasonPCIDomainClash,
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

// off is why the move doesn't apply to state; empty when it does.
func (e *Enricher) off(state *agent.State) string {
	switch {
	case !e.enabled:
		return OffGate
	case state.NICsDeclared, state.NICsKept:
		return ""
	// A declaration the node rejected keeps the move on a running node: the
	// node keeps rendering what it did.
	case state.NICError != "" && e.running != nil:
		return ""
	}
	return OffNoSlots
}

// Recorded is the map recorded at path; empty when there is none.
func Recorded(path string) Map {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st agent.PCIDomainState
	if yaml.Unmarshal(b, &st) != nil {
		return nil
	}
	return MapOf(st)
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
