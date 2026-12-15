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

// NetworkSurfaces is the gate and a declaration or kept NICs, whatever the
// declaration's error: a rejected one with nothing kept leaves the surfaces
// on but empty.
func TestEnrichSetsNetworkSurfaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		gate, declared, kept bool
		nicError             string
		want                 bool
	}{
		{gate: true, declared: true, want: true},
		{gate: true, declared: true, nicError: "nics.slots[0]: unknown profile", want: true},
		{gate: true, kept: true, nicError: "nics.slots: not a list", want: true},
		{gate: true, nicError: "nics.slots: not a list"},
		{gate: true},
		{declared: true, kept: true},
	} {
		s := &agent.State{NICsDeclared: tc.declared, NICsKept: tc.kept, NICError: tc.nicError}
		require.NoError(t, NewEnricher(host.New(t.TempDir()), Options{NetworkSurfaces: tc.gate}).Enrich(t.Context(), s))
		require.Equal(t, tc.want, s.NetworkSurfaces, "%+v", tc)
	}
}

// A declaration the node rejects never moves a running node's devices back
// onto the host's domain, whether the node keeps its last NICs or runs
// without them; a node that never ran with slots stays off.
func TestEnrichKeepsTheMoveAcrossARejectedDeclaration(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, os.MkdirAll(h.SysPath("bus/pci/devices", "0000:00:00.0"), 0o755))
	state := func(declared, kept bool, nicError string) *agent.State {
		return &agent.State{
			Devices:      []agent.DeviceSpec{{PCIBusID: "0000:03:00.0"}},
			NICsDeclared: declared, NICsKept: kept, NICError: nicError,
		}
	}

	never := NewEnricher(h, Options{NetworkSurfaces: true})
	s := state(false, false, "nics.slots: not a list")
	require.NoError(t, never.Enrich(t.Context(), s))
	require.Equal(t, agent.PCIDomainState{Off: OffNoSlots}, s.PCIDomains)

	e := NewEnricher(h, Options{NetworkSurfaces: true})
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

// A node that starts on a host whose /sys it can't read keeps the moves it
// recorded, rather than rendering on the host's domain, and says why.
func TestEnrichKeepsRecordedMovesWhenTheHostCantBeRead(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	// A file where the directory should be: ReadDir fails with ENOTDIR.
	require.NoError(t, os.MkdirAll(h.SysPath("bus/pci"), 0o755))
	require.NoError(t, os.WriteFile(h.SysPath("bus/pci/devices"), nil, 0o644))
	require.NoError(t, os.MkdirAll(h.RootPath(), 0o755))
	require.NoError(t, os.WriteFile(h.RootPath(RecordFile), []byte("declared: [\"0000\", \"0008\"]\nremaps: [{from: \"0000\", to: \"0002\"}]\n"), 0o644))

	s := &agent.State{Devices: []agent.DeviceSpec{{PCIBusID: "0000:03:00.0"}, {PCIBusID: "0008:06:00.0"}}, NICsDeclared: true}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true}).Enrich(t.Context(), s))
	require.Equal(t, "0002:03:00.0", s.Devices[0].PCIBusID)
	require.Equal(t, "0008:06:00.0", s.Devices[1].PCIBusID)
	require.Len(t, s.PCIDomains.Problems, 1)
	require.Contains(t, s.PCIDomains.Problems[0].Message, "can't be read")
}

// An address rewrite that fails renders a new node as declared (fail open),
// and fails a running node's enrichment, so it keeps the addresses it renders.
func TestEnrichRewriteFailure(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, os.MkdirAll(h.SysPath("bus/pci/devices", "0000:00:00.0"), 0o755))
	state := func(config string) *agent.State {
		return &agent.State{Devices: []agent.DeviceSpec{{PCIBusID: "0000:03:00.0"}}, NICsDeclared: true, ConfigRaw: []byte(config)}
	}

	s := state("devices: [\n")
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true}).Enrich(t.Context(), s))
	require.Equal(t, "0000:03:00.0", s.Devices[0].PCIBusID)
	require.Len(t, s.PCIDomains.Problems, 1)

	e := NewEnricher(h, Options{NetworkSurfaces: true})
	require.NoError(t, e.Enrich(t.Context(), state("devices: []\n")))
	require.Error(t, e.Enrich(t.Context(), state("devices: [\n")))
}
