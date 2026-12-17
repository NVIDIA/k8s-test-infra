// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

func TestPCIOutlivesNetworkWithdrawal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.discovery = true
	f.lock = filepath.Join(t.TempDir(), staginggate.FileName)
	sim := f.simulator(true)
	state := nicNode()
	state.Devices = []agent.DeviceSpec{{PCIBusID: gpuBDF}}
	pci := syslayer.PCIReadyPath(f.host.Root)
	network := syslayer.ReadyPath(f.host.Root)
	lookup := f.layer("bus/pci/devices/" + gpuBDF)
	vendor := filepath.Join(lookup, "vendor")
	require.NoError(t, sim.Stage(t.Context(), state))
	sim.FinishStage(state)
	require.NoError(t, syslayer.CheckMarker(pci, thisBoot))
	require.NoFileExists(t, network)
	before := inode(t, vendor)
	require.NoError(t, sim.Apply(t.Context(), state))
	require.NoError(t, syslayer.CheckReady(f.host.Root, thisBoot))
	require.Equal(t, before, inode(t, vendor))
	require.FileExists(t, f.layer("class/net/enp3s0f0np0/address"))

	require.NoError(t, sim.Stage(t.Context(), state))
	sim.FinishStage(state)
	require.NoError(t, syslayer.CheckReady(f.host.Root, thisBoot), "node daemons may start before Apply")
	require.NoError(t, sim.Apply(t.Context(), state))

	state.NetworkSurfaces = false
	require.NoError(t, os.RemoveAll(f.host.RootPath("sys/devices", nicRC)))
	require.NoError(t, os.Remove(f.host.RootPath("sys/bus/pci/devices", nicBDF)))
	require.NoError(t, sim.Stage(t.Context(), state))
	sim.FinishStage(state)
	require.NoError(t, sim.Apply(t.Context(), state))
	require.NoFileExists(t, network)
	require.NoError(t, syslayer.CheckMarker(pci, thisBoot))
	require.Equal(t, before, inode(t, vendor))
	require.NoDirExists(t, f.layer("devices/"+nicRC))
	require.NoDirExists(t, f.layer("devices/virtual"))
	require.NoFileExists(t, f.layer("class/net/enp3s0f0np0"))
	require.NoDirExists(t, f.layer("bus/pci/drivers/mlx5_core"))
	require.Equal(t, 1, f.probed)

	require.NoError(t, sim.Discard(t.Context()))
	require.NoError(t, os.RemoveAll(f.host.RootPath("sys")))
	require.Equal(t, "0x10de\n", read(t, vendor))
	require.NoError(t, syslayer.CheckMarker(pci, thisBoot))

	empty := &agent.State{}
	sim = f.simulator(false)
	sim.FinishStage(empty)
	require.NoError(t, sim.Apply(t.Context(), empty))
	require.NoFileExists(t, pci)
	require.NoDirExists(t, f.layer("devices/"+gpuRC))
}

func TestPCIProbeRetriesWithNetworkGateOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.discovery = true
	f.lock = filepath.Join(t.TempDir(), staginggate.FileName)
	lock, err := staginggate.Exclusive(t.Context(), f.lock)
	require.NoError(t, err)
	f.setRefuse(errors.New("overlay unavailable"))
	sim := f.simulator(false)
	state := &agent.State{Devices: []agent.DeviceSpec{{PCIBusID: gpuBDF}}}
	sim.FinishStage(state)
	require.NoError(t, sim.Apply(t.Context(), state))
	pci := syslayer.PCIReadyPath(f.host.Root)
	require.NoFileExists(t, pci)
	require.Contains(t, discoveryProbe(sim).Reason, "overlay unavailable")
	f.setRefuse(nil)
	require.NoError(t, lock.Close())
	require.Eventually(t, func() bool { return syslayer.CheckMarker(pci, thisBoot) == nil && discoveryProbe(sim).OK }, 5*time.Second, time.Millisecond)
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
}

func discoveryProbe(sim *Simulator) health.Probe {
	var probe health.Probe
	sim.opts.Board.Merge(&probe)
	return probe.Components["pci-discovery"]
}

func TestNRIAloneDoesNotPreparePCIDiscovery(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.lock = filepath.Join(t.TempDir(), staginggate.FileName)
	sim := f.simulator(false)
	sim.FinishStage(&agent.State{Devices: []agent.DeviceSpec{{PCIBusID: gpuBDF}}})
	require.Zero(t, f.probed)
	require.NoFileExists(t, syslayer.PCIReadyPath(f.host.Root))
}

// A staging wave writes the function overrides of the host NICs that fill
// NIC slots, before the staging gate opens.
func TestFinishStageWritesTheFunctionOverrides(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const dir = "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"
	f.mkdir(f.host.SysPath(dir))
	require.NoError(t, os.WriteFile(f.host.SysPath(dir, syslayer.NUMANodeName), []byte("-1\n"), 0o644))
	state := nicNode()
	state.HostNICs = []agent.HostNIC{{Slot: "nic0", NUMANode: 1, Functions: []agent.HostFunction{
		{Address: "0000:05:00.0", Link: "../../../" + dir},
	}}}

	f.simulator(true).FinishStage(state)
	b, err := os.ReadFile(filepath.Join(syslayer.FunctionOverridesDir(f.host.Root), "0000:05:00.0", syslayer.NUMANodeName))
	require.NoError(t, err)
	require.Equal(t, "1\n", string(b))
}
