// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package hostnic lets a node's own NICs fill its profile's NIC slots
// (nics.hostNICs). On a node with real or emulated ConnectX NICs, Mokka
// leaves each bound NIC as the host shows it, with its driver, netdevs and
// RDMA devices, and simulates only the GPU side of its slot: on a profile
// that declares them, the slot's Data Direct functions, which take the host
// NIC's VPD V3 so a consumer pairs the host NIC with the GPU below the same
// PCIe switch. A host NIC whose V3 is missing or shared with another
// Mellanox NIC of the host, bound or not, pairs by its slot's V3 instead,
// which Mokka's /sys view shows in its vpd. A slot with no such function,
// such as a ConnectX-9 slot with one network function, pairs by no V3, and
// its host NIC needs none.
//
// The enricher runs first, before pcidomain: it drops the bound slots'
// network devices from the State, so their domains no longer count as
// declared and don't move.
package hostnic

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

// Component is the /readyz component that says which host NIC fills which
// slot and which bindings failed. It never fails the probe: a bad binding
// leaves its slot empty and the GPUs serve.
const Component = "host-nics"

// Event reasons.
const (
	// ReasonBound: the host NICs that fill NIC slots changed.
	ReasonBound = "HostNICBound"
	// ReasonInvalid: a binding can't be honored; one Event per slot.
	ReasonInvalid = "HostNICBindingInvalid"
)

// Off reasons, as the component reports them.
const (
	OffNoBindings = "nics.hostNICs is empty"
	OffGate       = "the NodeNetworkSurfaces feature gate is off"
	OffNoSlots    = "the node renders no NIC slots"
)

// Options configure the enricher.
type Options struct {
	// NetworkSurfaces is the NodeNetworkSurfaces feature gate.
	NetworkSurfaces bool
	Board           *health.Board
	Events          agent.Events
}

// Enricher binds host NICs to NIC slots.
type Enricher struct {
	sys  string
	opts Options

	// What it last reported, so an Event fires on a change only.
	bound    string
	problems map[string]bool
}

// NewEnricher returns an Enricher that reads the host's PCI devices through h.
func NewEnricher(h *host.Host, opts Options) *Enricher {
	return &Enricher{sys: h.SysPath(), opts: opts}
}

// Name identifies the enricher in errors.
func (e *Enricher) Name() string { return Component }

// Enrich rewrites state.NICs for the bound host NICs and records them in
// state.HostNICs. It fails open: a binding it can't honor leaves its slot
// empty, which /readyz and a Warning Event report, and the GPUs render.
func (e *Enricher) Enrich(ctx context.Context, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state.HostNICs = nil
	switch {
	case state.HostNICBindingError != "":
		e.report(nil, []string{"nics.hostNICs ignored, every slot renders as declared: " + state.HostNICBindingError})
		return nil
	case len(state.HostNICBindings) == 0:
		e.off(OffNoBindings)
		return nil
	case !e.opts.NetworkSurfaces:
		e.off(OffGate)
		return nil
	case !state.NICsDeclared && !state.NICsKept, state.NICs.Empty():
		// A rejected declaration keeps its last NICs (NICsKept), and its
		// bindings with them.
		e.off(OffNoSlots)
		return nil
	}
	bound, problems := e.assign(state)
	Bind(&state.NICs, bound)
	state.HostNICs = bound
	e.report(bound, problems)
	return nil
}

// assign checks each binding against the host and the node's slots: the
// slot exists, no other slot takes the device, and the device exists and is
// a Mellanox network controller. A device whose VPD V3 is missing or held
// by another host NIC, bound or not, binds with its slot's V3 (assignV3s)
// where the slot pairs by V3. Problems name the slot and say why.
func (e *Enricher) assign(state *agent.State) ([]agent.HostNIC, []string) {
	slots := map[string]bool{}
	for _, in := range state.NICs.Instances {
		slots[in.Slot] = true
	}
	numa, slotV3, v3Slots := SlotNUMANodes(&state.NICs), SlotV3s(&state.NICs), V3Slots(&state.NICs)
	var bound []agent.HostNIC
	var devices []Device
	var problems []string
	used := map[string]string{} // device address to slot
	for _, b := range state.HostNICBindings {
		if !slots[b.Slot] {
			problems = append(problems, fmt.Sprintf("%s: the node has no NIC slot %s", b.Slot, b.Slot))
			continue
		}
		if other, ok := used[b.Address]; ok {
			problems = append(problems, fmt.Sprintf("%s: %s already fills %s; the slot stays empty", b.Slot, b.Address, other))
			continue
		}
		d, problem := e.readNIC(b)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		used[b.Address] = b.Slot
		hn := agent.HostNIC{Slot: b.Slot, Address: b.Address, V3: d.V3(), HostV3: d.V3(), NUMANode: -1}
		if node, ok := numa[b.Slot]; ok {
			hn.NUMANode = node
		}
		for _, f := range d.Functions {
			hn.Functions = append(hn.Functions, agent.HostFunction{Address: f.Address, Link: f.Link, RDMA: f.RDMA})
		}
		bound = append(bound, hn)
		devices = append(devices, d)
	}
	hostV3s, err := HostV3s(e.sys)
	if err != nil {
		// Fail open: the bound NICs still pair among themselves.
		zap.L().Warn("comparing the bound host NICs' V3s with each other only", zap.Error(err))
	}
	return bound, append(problems, assignV3s(bound, devices, slotV3, v3Slots, hostV3s)...)
}

// readNIC reads the device b binds, or says why it can't fill b's slot.
func (e *Enricher) readNIC(b agent.HostNICBinding) (Device, string) {
	d, err := ReadDevice(e.sys, b.Address)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return d, fmt.Sprintf("%s: the host has no PCI device %s; the slot stays empty", b.Slot, b.Address)
	case err != nil:
		return d, fmt.Sprintf("%s: %v; the slot stays empty", b.Slot, err)
	case !d.Network():
		f := d.Functions[0]
		return d, fmt.Sprintf("%s: %s is vendor %s class %s, not a Mellanox network controller; the slot stays empty",
			b.Slot, b.Address, f.Vendor, f.Class)
	}
	return d, ""
}

func (e *Enricher) off(reason string) {
	e.bound, e.problems = "", nil
	if e.opts.Board != nil {
		e.opts.Board.Set(Component, health.Probe{OK: true, Reason: "off: " + reason})
	}
}

// report sets the component and records an Event for each problem not
// reported before, and a Normal one when the bound NICs change.
func (e *Enricher) report(bound []agent.HostNIC, problems []string) {
	parts := make([]string, 0, len(bound))
	for _, hn := range bound {
		var rdma []string
		for _, f := range hn.Functions {
			rdma = append(rdma, f.RDMA...)
		}
		part := fmt.Sprintf("%s=%s (%s)", hn.Slot, hn.Address, strings.Join(rdma, ","))
		if hn.NUMANode >= 0 {
			part += fmt.Sprintf(" numa_node %d", hn.NUMANode)
		}
		parts = append(parts, part)
	}
	summary := "bound " + strings.Join(append(parts, mokkaV3Summary(bound)...), "; ")
	if len(bound) == 0 {
		summary = "bound none"
	}
	if e.opts.Board != nil {
		e.opts.Board.Set(Component, health.Probe{OK: true, Reason: strings.Join(append([]string{summary}, problems...), "; ")})
	}

	e.reportEvents(summary, len(bound) > 0, problems)
}

// reportEvents records a Warning Event for each problem not reported before,
// and a Normal one when the bound NICs, as summary says them, change.
func (e *Enricher) reportEvents(summary string, anyBound bool, problems []string) {
	seen := make(map[string]bool, len(problems))
	for _, p := range problems {
		seen[p] = true
		if e.problems[p] {
			continue
		}
		zap.L().Warn("host NIC binding not honored", zap.String("problem", p))
		if e.opts.Events != nil {
			e.opts.Events.Warning(ReasonInvalid, p)
		}
	}
	e.problems = seen
	if summary == e.bound {
		return
	}
	e.bound = summary
	if !anyBound {
		return
	}
	zap.L().Info("host NICs fill NIC slots", zap.String("binding", summary))
	if e.opts.Events != nil {
		e.opts.Events.Normal(ReasonBound, summary)
	}
}

var _ agent.Enricher = (*Enricher)(nil)
