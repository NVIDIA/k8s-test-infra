// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
)

// A declaration the node rejects never moves a running node's devices back
// onto the host's domain, whether the node keeps its last NICs or runs
// without them; a node that never ran with slots stays off.
func TestEnrichKeepsTheMoveAcrossARejectedDeclaration(t *testing.T) {
	h := host.New(t.TempDir())
	require.NoError(t, os.MkdirAll(h.SysPath("bus/pci/devices", "0000:00:00.0"), 0o755))
	state := func(declared, kept bool, nicError string) *agent.State {
		return &agent.State{
			Devices:      []agent.DeviceSpec{{PCIBusID: "0000:03:00.0"}},
			NICsDeclared: declared, NICsKept: kept, NICError: nicError,
		}
	}

	never := NewEnricher(h, true)
	s := state(false, false, "nics.slots: not a list")
	require.NoError(t, never.Enrich(t.Context(), s))
	require.Equal(t, agent.PCIDomainState{Off: OffNoSlots}, s.PCIDomains)

	e := NewEnricher(h, true)
	s = state(true, false, "")
	require.NoError(t, e.Enrich(t.Context(), s))
	require.Equal(t, "0001:03:00.0", s.Devices[0].PCIBusID)

	for _, kept := range []bool{true, false} {
		s = state(false, kept, "nics.slots: not a list")
		require.NoError(t, e.Enrich(t.Context(), s))
		require.Empty(t, s.PCIDomains.Off, "kept=%v", kept)
		require.Equal(t, "0001:03:00.0", s.Devices[0].PCIBusID, "kept=%v", kept)
	}
}
