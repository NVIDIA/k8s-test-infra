// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmasource

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
)

// The source follows State.NetworkSurfaces alone: a rejected declaration,
// kept NICs or not, changes it only through that field.
func TestEnrich(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		state agent.State
		want  string
	}{
		{"network surfaces", agent.State{NetworkSurfaces: true}, agent.RDMASourceNICSlots},
		{"rejected declaration, surfaces on but empty", agent.State{NetworkSurfaces: true, NICError: "x"}, agent.RDMASourceNICSlots},
		{"no network surfaces", agent.State{}, agent.RDMASourceLegacy},
		{"declared slots without surfaces, as with the gate off", agent.State{NICsDeclared: true}, agent.RDMASourceLegacy},
		{"rejected declaration without surfaces", agent.State{NICError: "nics.slots: not a list"}, agent.RDMASourceLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.state
			require.NoError(t, NewEnricher(true).Enrich(t.Context(), &st))
			require.Equal(t, tc.want, st.RDMASource)
			require.False(t, st.RDMAOff)
		})
	}
}

// With the InfiniBand mock tier off, the node keeps its source and shows no
// RDMA devices from it.
func TestEnrichOffTier(t *testing.T) {
	t.Parallel()
	for _, st := range []agent.State{{NetworkSurfaces: true}, {}} {
		require.NoError(t, NewEnricher(false).Enrich(t.Context(), &st))
		require.True(t, st.RDMAOff)
	}
}
