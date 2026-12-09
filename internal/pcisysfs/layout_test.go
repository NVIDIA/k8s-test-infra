// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// tree is a root port, a switch with three downstream ports, a two-function
// NIC below one, a GPU below another and nothing below the third: the shape of
// one NIC and its GPU, with an empty port.
func tree() (*PCIeTopology, map[string]PCI) {
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0008:00", Devices: []string{
		"0008:00:00.0", "0008:01:00.0", "0008:02:00.0", "0008:02:03.0",
		"0008:02:04.0", "0008:03:00.0", "0008:03:00.1", "0008:06:00.0",
	}}}}
	bridge := func(bdf, parent string) PCI {
		return PCI{BusID: bdf, DeviceID: 0x197c<<16 | 0x15b3, Class: 0x060400, Bridge: true,
			Driver: "pcieport", Parent: parent, Declared: true}
	}
	ids := map[string]PCI{
		"0008:00:00.0": bridge("0008:00:00.0", ""),
		"0008:01:00.0": bridge("0008:01:00.0", "0008:00:00.0"),
		"0008:02:00.0": bridge("0008:02:00.0", "0008:01:00.0"),
		"0008:02:03.0": bridge("0008:02:03.0", "0008:01:00.0"),
		"0008:02:04.0": bridge("0008:02:04.0", "0008:01:00.0"),
		"0008:03:00.0": {BusID: "0008:03:00.0", DeviceID: 0x2100<<16 | 0x15b3, Class: 0x080100,
			Driver: "mlx5_core", Parent: "0008:02:00.0", Declared: true},
		"0008:03:00.1": {BusID: "0008:03:00.1", DeviceID: 0x2100<<16 | 0x15b3, Class: 0x080100,
			Driver: "mlx5_core", Parent: "0008:02:00.0", Declared: true},
		"0008:06:00.0": {BusID: "0008:06:00.0", DeviceID: 0x2941<<16 | 0x10de, SubsystemID: 0x21a2<<16 | 0x10de,
			Parent: "0008:02:03.0"},
	}
	return topo, ids
}

// Each function sits below its parents, and the lookup and driver links reach
// it there.
func TestRender_PlacesFunctionsBelowTheirParents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo, ids := tree()
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	link := func(rel string) string {
		t.Helper()
		l, err := os.Readlink(filepath.Join(dir, rel))
		require.NoError(t, err, rel)
		return l
	}
	gpuDir := "devices/pci0008:00/0008:00:00.0/0008:01:00.0/0008:02:03.0/0008:06:00.0"
	require.Equal(t, "../../../"+gpuDir, link(PCIDevicesRelPath+"/0008:06:00.0"))
	require.Equal(t, "../../../../"+gpuDir, link(PCIDriverNvidiaRelPath+"/0008:06:00.0"))
	require.Equal(t, "../../../../../../bus/pci/drivers/nvidia", link("sys/"+gpuDir+"/driver"))
	require.FileExists(t, filepath.Join(dir, PCIDevicesRelPath, "0008:06:00.0", "vendor"))
	require.Equal(t, "../../../../bus/pci/drivers/pcieport", link("sys/devices/pci0008:00/0008:00:00.0/0008:01:00.0/driver"))

	entries, err := os.ReadDir(filepath.Join(dir, "sys/devices/pci0008:00"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "the root bus holds the root port alone")

	dirs, err := DeviceDirs(topo, ids)
	require.NoError(t, err)
	require.Equal(t, "sys/"+gpuDir, dirs["0008:06:00.0"])
}

// A bridge's config space is a type 1 header whose bus numbers lspci -t
// builds its tree from, with no subsystem; a device with more than one
// function sets the multi-function bit.
func TestRender_BridgeHeadersAndMultiFunctionDevices(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo, ids := tree()
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	config := func(bdf string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, bdf, "config"))
		require.NoError(t, err)
		return b
	}

	for bdf, buses := range map[string][3]byte{
		"0008:00:00.0": {0x00, 0x01, 0x06}, // primary, secondary, subordinate
		"0008:01:00.0": {0x01, 0x02, 0x06},
		"0008:02:00.0": {0x02, 0x03, 0x03},
		"0008:02:03.0": {0x02, 0x06, 0x06},
		// Nothing below it: a bus its parent's range holds and no one uses.
		"0008:02:04.0": {0x02, 0x04, 0x04},
	} {
		c := config(bdf)
		require.Equal(t, byte(0x01), c[0x0e], "%s: type 1 header", bdf)
		require.Equal(t, buses[:], c[0x18:0x1b], "%s: bus numbers", bdf)
	}
	b, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, "0008:00:00.0", "subsystem_vendor"))
	require.NoError(t, err)
	require.Equal(t, "0x0000\n", string(b), "a bridge reports no subsystem")

	require.Equal(t, byte(0x80), config("0008:03:00.0")[0x0e], "multi-function, type 0")
	require.Equal(t, byte(0x80), config("0008:03:00.1")[0x0e])
	require.Equal(t, byte(0x00), config("0008:06:00.0")[0x0e])
}

// An empty port takes the bus after the highest only where its bridges can
// widen to it without taking a sibling's bus, so no two sibling ranges
// overlap. Otherwise it keeps 00, which is a known gap, not the wanted
// result: 00 below a higher primary is no valid type 1 header, and the render
// logs it. No shipped profile has such a port (TestNICTreeBusRangesNest).
func TestRender_EmptyPortNeverOverlapsASibling(t *testing.T) {
	t.Parallel()

	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0009:00", Devices: []string{
		"0009:00:00.0", "0009:01:00.0", "0009:02:00.0", "0009:02:01.0", "0009:03:00.0", "0009:04:00.0",
	}}}}
	bridge := func(bdf, parent string) PCI {
		return PCI{BusID: bdf, DeviceID: 0x197c<<16 | 0x15b3, Class: 0x060400, Bridge: true,
			Driver: "pcieport", Parent: parent, Declared: true}
	}
	ids := map[string]PCI{
		"0009:00:00.0": bridge("0009:00:00.0", ""),
		"0009:01:00.0": bridge("0009:01:00.0", "0009:00:00.0"),
		"0009:02:00.0": bridge("0009:02:00.0", "0009:01:00.0"),
		"0009:02:01.0": bridge("0009:02:01.0", "0009:01:00.0"),
		// Empty, below 02:00.0, whose sibling 02:01.0 holds bus 04.
		"0009:03:00.0": bridge("0009:03:00.0", "0009:02:00.0"),
		"0009:04:00.0": {BusID: "0009:04:00.0", DeviceID: 0x2100<<16 | 0x15b3, Class: 0x020000,
			Driver: "mlx5_core", Parent: "0009:02:01.0", Declared: true},
	}
	dir := t.TempDir()
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	for bdf, buses := range map[string][3]byte{
		"0009:02:00.0": {0x02, 0x03, 0x03},
		"0009:02:01.0": {0x02, 0x04, 0x04},
	} {
		b, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, bdf, "config"))
		require.NoError(t, err)
		require.Equal(t, buses[:], b[0x18:0x1b], "%s: bus numbers", bdf)
	}
}

// A root port whose children sit on two buses, as the platform bridges
// between them aren't modeled, gets the same header on every layout: the
// lower bus as its secondary, the higher as its subordinate.
func TestLayout_RootPortWithChildrenOnTwoBuses(t *testing.T) {
	t.Parallel()

	topo := &PCIeTopology{RootComplexes: []RootComplex{{
		ID: "pci0008:00", Devices: []string{"0008:00:00.0", "0008:01:00.0", "0008:40:00.0"},
	}}}
	ids := map[string]PCI{
		"0008:00:00.0": {Class: 0x060400},
		"0008:01:00.0": {Parent: "0008:00:00.0"},
		"0008:40:00.0": {Parent: "0008:00:00.0"},
	}
	for range 20 {
		l, err := newLayout(topo, ids)
		require.NoError(t, err)
		require.Equal(t, uint8(0x01), l.secondary["0008:00:00.0"])
		require.Equal(t, uint8(0x40), l.subordinate["0008:00:00.0"])
	}
}

// A function that moves in the hierarchy leaves its old place, and what other
// renderers keep in a function's directory stays.
func TestRender_PrunesFunctionsThatMoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo, ids := tree()
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	nicDir := filepath.Join(dir, "sys/devices/pci0008:00/0008:00:00.0/0008:01:00.0/0008:02:00.0/0008:03:00.0")
	require.NoError(t, os.MkdirAll(filepath.Join(nicDir, "infiniband/mlx5_0"), 0o755))

	gpu := ids["0008:06:00.0"]
	gpu.Parent = ""
	ids["0008:06:00.0"] = gpu
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	require.DirExists(t, filepath.Join(dir, "sys/devices/pci0008:00/0008:06:00.0"))
	require.NoDirExists(t, filepath.Join(dir, "sys/devices/pci0008:00/0008:00:00.0/0008:01:00.0/0008:02:03.0/0008:06:00.0"))
	require.DirExists(t, filepath.Join(nicDir, "infiniband/mlx5_0"))
	require.FileExists(t, filepath.Join(dir, PCIDevicesRelPath, "0008:06:00.0", "vendor"))
}

// A parent outside the function's root complex, or a cycle, is an error.
func TestRender_RejectsParentsThatAreNotATree(t *testing.T) {
	t.Parallel()

	topo, ids := tree()
	nic := ids["0008:03:00.0"]
	nic.Parent = "0009:02:00.0"
	ids["0008:03:00.0"] = nic
	require.ErrorContains(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: t.TempDir(), KernelFiles: true}),
		"parent 0009:02:00.0 is not a function of pci0008:00")

	topo, ids = tree()
	root := ids["0008:00:00.0"]
	root.Parent = "0008:02:00.0"
	ids["0008:00:00.0"] = root
	_, err := DeviceDirs(topo, ids)
	require.ErrorContains(t, err, "cycle")
}

// A function's VPD is served root-only and leaves with it.
func TestRender_VPD(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo, ids := tree()
	vpd, err := EncodeVPD(map[string]string{"name": "NVIDIA ConnectX-8", "PN": "MCX0000-TEST", "V3": "0123456789abcdef"})
	require.NoError(t, err)
	nic := ids["0008:03:00.0"]
	nic.VPD = vpd
	ids["0008:03:00.0"] = nic
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	path := filepath.Join(dir, PCIDevicesRelPath, "0008:03:00.0", "vpd")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, vpd, b)
	require.NoFileExists(t, filepath.Join(dir, PCIDevicesRelPath, "0008:03:00.1", "vpd"))

	// A vpd whose mode changed goes back to root-only on the next render.
	require.NoError(t, os.Chmod(path, 0o644))
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	nic.VPD = nil
	ids["0008:03:00.0"] = nic
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	require.NoFileExists(t, path)
}

// EncodeVPD writes the identifier string, the read-only keywords with the
// ones the specification defines first, and RV with a checksum that makes
// every byte through it sum to zero, then one reserved byte and the end tag.
func TestEncodeVPD(t *testing.T) {
	t.Parallel()

	// EC follows PN in the specification's order but precedes it alphabetically.
	b, err := EncodeVPD(map[string]string{"name": "NIC", "V3": "ab", "SN": "S1", "EC": "E1", "PN": "P1"})
	require.NoError(t, err)
	want := []byte{0x82, 3, 0, 'N', 'I', 'C', 0x90, 25, 0,
		'P', 'N', 2, 'P', '1', 'E', 'C', 2, 'E', '1', 'S', 'N', 2, 'S', '1', 'V', '3', 2, 'a', 'b', 'R', 'V', 2, 0, 0, 0x78}
	var sum byte
	for _, c := range want[:len(want)-3] {
		sum += c
	}
	want[len(want)-3] = -sum
	require.Equal(t, want, b)

	_, err = EncodeVPD(map[string]string{"RV": "x"})
	require.Error(t, err)
	_, err = EncodeVPD(map[string]string{"ABC": "x"})
	require.Error(t, err)
}

// A topology without bridges renders whatever its device names look like, as
// it did before functions could sit below bridges: only a function below a
// bridge needs a bus number.
func TestRender_FlatTopologyNeedsNoBusNumbers(t *testing.T) {
	t.Parallel()

	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"gpu0"}}}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: t.TempDir()}))
}

// A root port declared without IDs has no subsystem ID capability, so it
// reports subsystem 0000:0000 rather than an NVIDIA GPU's default.
func TestRender_UndeclaredBridgeKeepsZeroSubsystem(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo, ids := tree()
	ids["0008:00:00.0"] = PCI{BusID: "0008:00:00.0", Class: 0x060400, Bridge: true, Driver: "pcieport"}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	for _, name := range []string{"subsystem_vendor", "subsystem_device"} {
		got, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, "0008:00:00.0", name))
		require.NoError(t, err)
		require.Equal(t, "0x0000\n", string(got), name)
	}
}
