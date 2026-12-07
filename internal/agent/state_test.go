// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"testing"

	"github.com/stretchr/testify/require"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// twoRootState is a gb300-shaped node: two host bridges, two GPUs each.
func twoRootState() *State {
	return &State{
		NodeShape: NodeShape{Topology: PCIeTopology{RootComplexes: []RootComplex{
			{ID: "pci0000:00", NUMANode: 0, DeviceBDFs: []string{"0000:0a:00.0", "0000:0b:00.0"}},
			{ID: "pci0000:40", NUMANode: 1, DeviceBDFs: []string{"0000:4a:00.0", "0000:4b:00.0"}},
		}}},
		Devices: []DeviceSpec{
			{Index: 0, PCIBusID: "0000:0A:00.0"},
			{Index: 1, PCIBusID: "0000:0B:00.0"},
			{Index: 2, PCIBusID: "0000:4A:00.0"},
			{Index: 3, PCIBusID: "0000:4B:00.0"},
		},
	}
}

func bdfsOf(rcs []RootComplex) map[string][]string {
	out := make(map[string][]string, len(rcs))
	for _, rc := range rcs {
		out[rc.ID] = rc.DeviceBDFs
	}
	return out
}

func TestPCITopology_KeepsADeclaredLayout(t *testing.T) {
	rcs := twoRootState().PCITopology()

	require.Equal(t, map[string][]string{
		"pci0000:00": {"0000:0a:00.0", "0000:0b:00.0"},
		"pci0000:40": {"0000:4a:00.0", "0000:4b:00.0"},
	}, bdfsOf(rcs))
}

// GPU_COUNT truncates State.Devices while pcie_topology is copied from the
// profile whole, so the profile's BDFs outlive the GPUs NVML reports. Rendering
// them would put phantom NVIDIA 3D controllers in the tree now served at the
// kernel paths — every attribute plausible, no NVML device behind them.
func TestPCITopology_DropsBDFsNoDeviceClaims(t *testing.T) {
	state := twoRootState()
	state.Devices = state.Devices[:2]

	rcs := state.PCITopology()

	require.Equal(t, map[string][]string{
		"pci0000:00": {"0000:0a:00.0", "0000:0b:00.0"},
	}, bdfsOf(rcs), "the emptied root goes with its devices")
}

// The mirror case: a hand-written pcie_topology that forgets a device. It is
// still rendered, since a GPU absent from the tree is one no consumer can
// resolve from the BDF NVML reports.
func TestPCITopology_RendersADeviceNoRootClaims(t *testing.T) {
	state := twoRootState()
	state.Devices = append(state.Devices, DeviceSpec{Index: 4, PCIBusID: "0000:8a:00.0"})

	rcs := state.PCITopology()

	require.Equal(t, []string{"0000:8a:00.0"}, bdfsOf(rcs)["pci0000:8a"],
		"under the root its own address implies")
	require.Equal(t, []string{"0000:0a:00.0", "0000:0b:00.0"}, bdfsOf(rcs)["pci0000:00"],
		"the declared roots keep exactly what the profile put in them")
}

// Locality is what this tree gets read for, so an unplaced device reports no
// NUMA node rather than one borrowed from a root the profile never put it in:
// -1 is what Linux itself writes when it has no proximity information.
func TestPCITopology_UnplacedDeviceHasUnknownNUMA(t *testing.T) {
	state := twoRootState()
	state.Devices = append(state.Devices, DeviceSpec{Index: 4, PCIBusID: "0000:8a:00.0"})

	for _, rc := range state.PCITopology() {
		if rc.ID == "pci0000:8a" {
			require.Equal(t, -1, rc.NUMANode)
			return
		}
	}

	t.Fatal("the unplaced device was not rendered")
}

// When the address names a root the profile did declare, membership is the
// profile's own arithmetic rather than a guess, so the device joins it and
// inherits a NUMA node that is genuinely its own.
func TestPCITopology_UnplacedDeviceJoinsTheRootItsAddressNames(t *testing.T) {
	state := twoRootState()
	state.NodeShape.Topology.RootComplexes[1].ID = "pci0000:8a"
	state.Devices = append(state.Devices, DeviceSpec{Index: 4, PCIBusID: "0000:8a:00.0"})

	rcs := state.PCITopology()

	require.Equal(t, []string{"0000:4a:00.0", "0000:4b:00.0", "0000:8a:00.0"},
		bdfsOf(rcs)["pci0000:8a"])
	require.Len(t, rcs, 2, "no root invented next to the one that fits")
}

func TestPCITopology_SynthesizesARootWhenNoneDeclared(t *testing.T) {
	state := &State{Devices: []DeviceSpec{
		{Index: 0, PCIBusID: "0000:1A:00.0"},
		{Index: 1},
		{Index: 2, PCIBusID: "0000:1B:00.0"},
	}}

	rcs := state.PCITopology()

	require.Len(t, rcs, 1)
	require.Equal(t, DefaultRootComplexID, rcs[0].ID)
	require.Equal(t, 0, rcs[0].NUMANode)
	require.Equal(t, []string{"0000:1a:00.0", "0000:1b:00.0"}, rcs[0].DeviceBDFs,
		"lowercased, and the device without a BDF is skipped")
}

// gpu.customConfig can put anything in bus_id. A value that is not an address
// cannot be placed, and every shipped profile declares pci0000:00, so treating
// it as the default root would hand it that root's real NUMA node.
func TestPCITopology_DropsAMalformedBDF(t *testing.T) {
	state := twoRootState()
	state.Devices = append(state.Devices, DeviceSpec{Index: 4, PCIBusID: "not-a-bdf"})

	rcs := state.PCITopology()

	require.Equal(t, map[string][]string{
		"pci0000:00": {"0000:0a:00.0", "0000:0b:00.0"},
		"pci0000:40": {"0000:4a:00.0", "0000:4b:00.0"},
	}, bdfsOf(rcs), "the declared roots keep exactly what the profile put in them")
}

// A bus_id is joined into a filesystem path, so one carrying separators or
// parent references would render outside the tree it belongs to.
func TestPCITopology_DropsABDFThatWouldEscapeTheTree(t *testing.T) {
	for _, busID := range []string{
		"../../../../escaped",
		"0000:0a:00.0/../../etc",
		"..",
		".",
		"0000:0a:00.g",
		"00000000:07:00.0", // the 8-digit NVML form, not the kernel's
	} {
		t.Run(busID, func(t *testing.T) {
			state := &State{Devices: []DeviceSpec{{Index: 0, PCIBusID: busID}}}

			require.Nil(t, state.PCITopology(), "%q is not a BDF", busID)
		})
	}
}

// An HGX baseboard's NVSwitches are on the node's PCIe bus, so the profile can
// place them in a declared root and they inherit its NUMA node like any device.
func TestPCITopology_PlacesSwitchesInTheDeclaredRoot(t *testing.T) {
	state := twoRootState()
	state.NodeShape.Topology.RootComplexes[0].DeviceBDFs = append(
		state.NodeShape.Topology.RootComplexes[0].DeviceBDFs, "0000:05:00.0")
	state.Switches = []SwitchSpec{{PCIBusID: "0000:05:00.0", PCIDeviceID: 0x22a310de}}

	rcs := state.PCITopology()

	require.Equal(t, []string{"0000:0a:00.0", "0000:0b:00.0", "0000:05:00.0"},
		bdfsOf(rcs)["pci0000:00"])
	require.Len(t, rcs, 2, "no root invented for a switch the profile placed")
}

// A switch the layout omits is still rendered, under the root its own address
// implies — the same treatment an unplaced GPU gets.
func TestPCITopology_RendersASwitchNoRootClaims(t *testing.T) {
	state := twoRootState()
	state.Switches = []SwitchSpec{{PCIBusID: "0000:CF:00.0", PCIDeviceID: 0x22a310de}}

	require.Equal(t, []string{"0000:cf:00.0"}, bdfsOf(state.PCITopology())["pci0000:cf"])
}

// Switches without GPUs is not a node any consumer reads this tree for, and
// GPU_COUNT truncating to nothing must clear the tree rather than leave four
// bridges behind.
func TestPCITopology_NilWhenOnlySwitchesRemain(t *testing.T) {
	state := twoRootState()
	state.Devices = nil
	state.Switches = []SwitchSpec{{PCIBusID: "0000:05:00.0", PCIDeviceID: 0x22a310de}}

	require.Nil(t, state.PCITopology())
	require.False(t, state.HasPCITopology())
}

func TestPCITopology_NilWithoutADeviceBDF(t *testing.T) {
	require.Nil(t, (&State{}).PCITopology())
	require.Nil(t, (&State{Devices: []DeviceSpec{{Index: 0}}}).PCITopology())
	require.Nil(t, (&State{NodeShape: NodeShape{Topology: PCIeTopology{
		RootComplexes: []RootComplex{{ID: "pci0000:00", DeviceBDFs: []string{"0000:0a:00.0"}}},
	}}}).PCITopology(), "a topology no device backs renders nothing")
}

// The CDI simulator gates the sysfs mounts it publishes on the predicate while
// pcibus renders from PCITopology, so the two must not be able to disagree: a
// false positive publishes a bind mount over /sys/devices for an empty tree.
func TestHasPCITopology_TracksPCITopology(t *testing.T) {
	noBackingDevice := &State{NodeShape: NodeShape{Topology: PCIeTopology{
		RootComplexes: []RootComplex{{ID: "pci0000:00", DeviceBDFs: []string{"0000:0a:00.0"}}},
	}}}
	truncated := twoRootState()
	truncated.Devices = truncated.Devices[:1]

	for name, state := range map[string]*State{
		"empty":              {},
		"device without bdf": {Devices: []DeviceSpec{{Index: 0}}},
		"device with bdf":    {Devices: []DeviceSpec{{Index: 0, PCIBusID: "0000:07:00.0"}}},
		"declared layout":    twoRootState(),
		"truncated by count": truncated,
		"no backing device":  noBackingDevice,
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, len(state.PCITopology()) > 0, state.HasPCITopology())
		})
	}
}

// The fabric modules follow the devices a node on its NIC slots renders,
// RoCE ones included, and the infiniband block on every other node.
func TestRDMAFabric(t *testing.T) {
	t.Parallel()
	devs := nicstate.NICs{Devices: []nicstate.RDMADevice{{Name: "mlx5_0"}}}
	for _, tc := range []struct {
		name  string
		state State
		want  bool
	}{
		{"slots with devices", State{RDMASource: RDMASourceNICSlots, NICs: devs}, true},
		{"slots without devices, block on", State{RDMASource: RDMASourceNICSlots, NodeShape: NodeShape{Network: NetworkShape{IBEnabled: true}}}, false},
		{"slots with the tier off", State{RDMASource: RDMASourceNICSlots, NICs: devs, RDMAOff: true}, false},
		{"legacy, block on", State{RDMASource: RDMASourceLegacy, NodeShape: NodeShape{Network: NetworkShape{IBEnabled: true}}}, true},
		{"legacy, block off", State{RDMASource: RDMASourceLegacy, NICs: devs}, false},
	} {
		require.Equal(t, tc.want, tc.state.RDMAFabric(), tc.name)
	}
}
