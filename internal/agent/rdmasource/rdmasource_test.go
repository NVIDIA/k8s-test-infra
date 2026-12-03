// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmasource

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
)

func TestEnrich(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		enabled  bool
		recorded string
		states   []agent.State
		want     []string
	}{
		{
			name: "NIC slots with the gate on", enabled: true,
			states: []agent.State{{NICsDeclared: true}},
			want:   []string{agent.RDMASourceNICSlots},
		},
		{
			name: "NIC slots with the gate off", enabled: false,
			states: []agent.State{{NICsDeclared: true}},
			want:   []string{agent.RDMASourceLegacy},
		},
		{
			name: "no NIC slots", enabled: true,
			states: []agent.State{{}},
			want:   []string{agent.RDMASourceLegacy},
		},
		{
			// A declaration that no longer decodes as slots, on a node that
			// ran on them, keeps the node there.
			name: "rejected declaration on a slotted node", enabled: true,
			states: []agent.State{{NICsDeclared: true}, {NICError: "nics.slots: not a list"}, {NICsKept: true, NICError: "x"}},
			want:   []string{agent.RDMASourceNICSlots, agent.RDMASourceNICSlots, agent.RDMASourceNICSlots},
		},
		{
			name: "rejected declaration on a node that never had slots", enabled: true,
			states: []agent.State{{NICError: "nics.slots: not a list"}},
			want:   []string{agent.RDMASourceLegacy},
		},
		{
			// The agent restarted: the source the node recorded stands in for
			// the previous State.
			name: "rejected declaration after a restart on slots", enabled: true, recorded: agent.RDMASourceNICSlots,
			states: []agent.State{{NICError: "nics.slots: not a list"}},
			want:   []string{agent.RDMASourceNICSlots},
		},
		{
			name: "rejected declaration after a restart on legacy", enabled: true, recorded: agent.RDMASourceLegacy,
			states: []agent.State{{NICError: "nics.slots: not a list"}},
			want:   []string{agent.RDMASourceLegacy},
		},
		{
			name: "slots dropped from the profile", enabled: true,
			states: []agent.State{{NICsDeclared: true}, {}},
			want:   []string{agent.RDMASourceNICSlots, agent.RDMASourceLegacy},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEnricher(tc.enabled, true, tc.recorded)
			for i := range tc.states {
				require.NoError(t, e.Enrich(t.Context(), &tc.states[i]))
				require.Equal(t, tc.want[i], tc.states[i].RDMASource, "state %d", i)
				require.False(t, tc.states[i].RDMAOff, "state %d", i)
			}
		})
	}
}

// With the InfiniBand mock tier off, the node keeps its source and shows no
// RDMA devices from it.
func TestEnrichOffTier(t *testing.T) {
	t.Parallel()
	for _, st := range []agent.State{{NICsDeclared: true}, {}} {
		require.NoError(t, NewEnricher(true, false, "").Enrich(t.Context(), &st))
		require.True(t, st.RDMAOff)
	}
}
