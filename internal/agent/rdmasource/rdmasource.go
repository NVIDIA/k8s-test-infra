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
	simulated bool
}

// NewEnricher returns an Enricher. simulated is false when the InfiniBand
// mock tier is off, so the node shows no RDMA devices from either source.
func NewEnricher(simulated bool) *Enricher {
	return &Enricher{simulated: simulated}
}

// Name identifies the enricher in errors.
func (e *Enricher) Name() string { return "rdma-source" }

// Enrich sets state.RDMASource to agent.RDMASourceNICSlots on a node that
// shows its network surfaces (State.NetworkSurfaces, which the pcidomain
// enricher sets first), and to agent.RDMASourceLegacy on every other node,
// with the NodeNetworkSurfaces gate off too. A declaration the node rejects
// keeps it on its NIC slots, with the NICs it kept or none.
func (e *Enricher) Enrich(ctx context.Context, state *agent.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state.RDMASource = agent.RDMASourceLegacy
	if state.NetworkSurfaces {
		state.RDMASource = agent.RDMASourceNICSlots
	}
	state.RDMAOff = !e.simulated
	return nil
}

var _ agent.Enricher = (*Enricher)(nil)
