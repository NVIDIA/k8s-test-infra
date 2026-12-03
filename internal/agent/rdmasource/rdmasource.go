// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package rdmasource decides where a node's RDMA devices come from: the NIC
// slots its profile declares, or the legacy infiniband block. One source per
// node, so the two never render together: they agree on nothing but device
// names, and a consumer would find one name on two NICs.
package rdmasource

import (
	"context"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
)

// Enricher sets State.RDMASource and State.RDMAOff.
type Enricher struct {
	enabled   bool
	simulated bool
	// last is the source of the previous State, or the one the node recorded
	// before the first.
	last string
}

// NewEnricher returns an Enricher. enabled is the NodeNetworkSurfaces
// feature gate: off puts every node on the legacy path. simulated is false
// when the InfiniBand mock tier is off, so the node shows no RDMA devices from
// either source. recorded is the source the node last recorded
// (ibroot.ReadLast), so an agent that restarts on a rejected declaration keeps
// the node where it was.
func NewEnricher(enabled, simulated bool, recorded string) *Enricher {
	return &Enricher{enabled: enabled, simulated: simulated, last: recorded}
}

// Name identifies the enricher in errors.
func (e *Enricher) Name() string { return "rdma-source" }

// Enrich sets state.RDMASource to agent.RDMASourceNICSlots on a node whose
// profile declares NIC slots, with the gate on, and to
// agent.RDMASourceLegacy otherwise. A declaration that fails open keeps the
// node on its NIC slots, with the NICs it kept or none, rather than flipping
// it back to the legacy shape.
func (e *Enricher) Enrich(ctx context.Context, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	slotted := state.NICsDeclared || state.NICsKept ||
		(state.NICError != "" && e.last == agent.RDMASourceNICSlots)
	state.RDMASource = agent.RDMASourceLegacy
	if e.enabled && slotted {
		state.RDMASource = agent.RDMASourceNICSlots
	}
	state.RDMAOff = !e.simulated
	e.last = state.RDMASource
	return nil
}

var _ agent.Enricher = (*Enricher)(nil)
