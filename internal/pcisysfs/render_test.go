// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRender_NoTopologyNoOp(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, Render(Options{OverlayRoot: dir}), "Render(no topology)")
	entries, _ := os.ReadDir(dir)
	require.Empty(t, entries, "expected empty output for nil topology")
}

func TestRender_RequiresOutput(t *testing.T) {
	err := Render(Options{Topology: &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:07:00.0"},
		}},
	}})
	require.Error(t, err, "expected error with empty OverlayRoot")
}

// TestRender_FullTree exercises the documented sysfs layout end-to-end:
// two GPUs on one root complex must produce a populated devices dir,
// a populated symlink dir, and numa_node files with the configured
// value. This is the regression net for the issue's acceptance test:
// "k8s deviceattribute resolves PCIe root via readlink + path parse".
func TestRender_FullTree(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{
		RootComplexes: []RootComplex{
			{
				ID:       "pci0000:00",
				NUMANode: 0,
				Devices:  []string{"0000:07:00.0", "0000:0F:00.0"},
			},
			{
				ID:       "pci0000:80",
				NUMANode: 1,
				Devices:  []string{"0000:87:00.0"},
			},
		},
	}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}), "Render")

	// numa_node files must contain the per-root NUMA value (and *only*
	// that — a trailing-newline regression would silently bake "0\n0\n"
	// into a re-render).
	mustRead := func(rel, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, rel))
		require.NoError(t, err, "read %s", rel)
		require.Equal(t, want, string(got), "%s", rel)
	}
	mustRead("sys/devices/pci0000:00/0000:07:00.0/numa_node", "0\n")
	mustRead("sys/devices/pci0000:00/0000:0f:00.0/numa_node", "0\n")
	mustRead("sys/devices/pci0000:80/0000:87:00.0/numa_node", "1\n")

	// The symlink target must be *relative* — the deviceattribute
	// library walks readlink() output to extract the pciDDDD:BB
	// component, which only works when the target is the kernel-style
	// "../../../devices/pciDDDD:BB/<bdf>" string.
	mustLink := func(rel, wantTarget string) {
		t.Helper()
		target, err := os.Readlink(filepath.Join(dir, rel))
		require.NoError(t, err, "readlink %s", rel)
		require.Equal(t, wantTarget, target, "%s", rel)
	}
	mustLink("sys/bus/pci/devices/0000:07:00.0", "../../../devices/pci0000:00/0000:07:00.0")
	mustLink("sys/bus/pci/devices/0000:0f:00.0", "../../../devices/pci0000:00/0000:0f:00.0")
	mustLink("sys/bus/pci/devices/0000:87:00.0", "../../../devices/pci0000:80/0000:87:00.0")

	// Resolving the symlink (the path-parse step the deviceattribute
	// library actually performs) must land on the real numa_node file.
	resolved, err := filepath.EvalSymlinks(
		filepath.Join(dir, "sys/bus/pci/devices/0000:07:00.0"))
	require.NoError(t, err, "EvalSymlinks")
	require.True(t, strings.HasSuffix(resolved, "sys/devices/pci0000:00/0000:07:00.0"),
		"resolved=%q does not land under expected root complex", resolved)
}

// TestRender_PCIAttributeFiles is the regression net for the lspci fix:
// each rendered device must carry the sysfs identity attribute files that
// libpci reads with die-on-error, plus a binary config space. Without them
// `lspci` fails with "Cannot open .../vendor" inside the mock pod.
func TestRender_PCIAttributeFiles(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:1A:00.0"},
		}},
	}
	ids := map[string]PCI{
		// H100 SXM, as qx-h100.xml reports it: device_id 0x233010DE,
		// subsystem_id 0x16C110DE.
		"0000:1a:00.0": {BusID: "0000:1A:00.0", DeviceID: 0x233010DE, SubsystemID: 0x16C110DE},
	}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir}), "Render")

	devDir := filepath.Join(dir, "sys/devices/pci0000:00/0000:1a:00.0")
	mustRead := func(name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(devDir, name))
		require.NoError(t, err, "read %s", name)
		require.Equal(t, want, string(got), "%s", name)
	}
	mustRead("vendor", "0x10de\n")
	mustRead("device", "0x2330\n")
	mustRead("subsystem_vendor", "0x10de\n")
	mustRead("subsystem_device", "0x16c1\n")
	mustRead("class", "0x030200\n")
	mustRead("revision", "0x00\n")
	mustRead("irq", "0\n")

	// `resource` must match the kernel's 7-row "start end flags" layout so
	// `lspci -v` parses it without erroring.
	resource, err := os.ReadFile(filepath.Join(devDir, "resource"))
	require.NoError(t, err, "read resource")
	lines := strings.Split(strings.TrimRight(string(resource), "\n"), "\n")
	require.Len(t, lines, 7, "resource BAR rows")
	require.Equal(t, "0x0000000000000000 0x0000000000000000 0x0000000000000000", lines[0],
		"resource row format")

	// The binary config space must decode to the same identity so
	// `lspci -x` and the pcilib config-open path agree with the text files.
	cfg, err := os.ReadFile(filepath.Join(devDir, "config"))
	require.NoError(t, err, "read config")
	require.Len(t, cfg, 256, "config space size")
	require.Equal(t, uint16(0x10de), binary.LittleEndian.Uint16(cfg[0x00:]), "config vendor")
	require.Equal(t, uint16(0x2330), binary.LittleEndian.Uint16(cfg[0x02:]), "config device")
	require.Equal(t, byte(0x03), cfg[0x0b], "config class base")
	require.Equal(t, byte(0x02), cfg[0x0a], "config subclass")
	require.Equal(t, uint16(0x10de), binary.LittleEndian.Uint16(cfg[0x2c:]), "config subsystem vendor")
	require.Equal(t, uint16(0x16c1), binary.LittleEndian.Uint16(cfg[0x2e:]), "config subsystem device")
}

// TestRender_PCIAttributeFilesDefaultVendor ensures a device present in the
// topology but missing an identity still gets well-formed attribute files
// (NVIDIA vendor default) so lspci never fatals on a missing `vendor`.
func TestRender_PCIAttributeFilesDefaultVendor(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:07:00.0"},
		}},
	}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}), "Render")

	devDir := filepath.Join(dir, "sys/devices/pci0000:00/0000:07:00.0")
	got, err := os.ReadFile(filepath.Join(devDir, "vendor"))
	require.NoError(t, err, "read vendor")
	require.Equal(t, "0x10de\n", string(got), "vendor should default to NVIDIA")
	got, err = os.ReadFile(filepath.Join(devDir, "device"))
	require.NoError(t, err, "read device")
	require.Equal(t, "0x0000\n", string(got), "device without identity")
	got, err = os.ReadFile(filepath.Join(devDir, "class"))
	require.NoError(t, err, "read class")
	require.Equal(t, "0x030200\n", string(got), "class should default to a GPU's")
}

// TestRender_BridgeClass covers the NVSwitches an HGX baseboard puts on the
// node's PCIe bus: the text and binary class must both say bridge, which is
// what makes `lspci` print "Bridge: NVIDIA Corporation GH100 [H100 NVSwitch]"
// rather than filing the switch under the node's GPUs.
func TestRender_BridgeClass(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:05:00.0"},
		}},
	}
	ids := map[string]PCI{
		// H100 NVSwitch: 10de:22a3, no subsystem of its own.
		"0000:05:00.0": {BusID: "0000:05:00.0", DeviceID: 0x22a310de, Class: PCIClassBridge},
	}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir}), "Render")

	devDir := filepath.Join(dir, "sys/devices/pci0000:00/0000:05:00.0")
	class, err := os.ReadFile(filepath.Join(devDir, "class"))
	require.NoError(t, err, "read class")
	require.Equal(t, "0x068000\n", string(class))

	device, err := os.ReadFile(filepath.Join(devDir, "device"))
	require.NoError(t, err, "read device")
	require.Equal(t, "0x22a3\n", string(device))

	cfg, err := os.ReadFile(filepath.Join(devDir, "config"))
	require.NoError(t, err, "read config")
	require.Equal(t, byte(0x06), cfg[0x0b], "config class base")
	require.Equal(t, byte(0x80), cfg[0x0a], "config subclass")
	require.Equal(t, byte(0x00), cfg[0x0e],
		"an NVSwitch is a PCI endpoint despite the bridge class, so header type stays 0")
}

// Slurm's gres AutoDetect=nvidia finds each GPU's CPU affinity through the
// driver's binding, /sys/bus/pci/drivers/nvidia/<bdf>/local_cpulist. The
// kernel writes local_cpulist for every PCI function, but only GPUs are bound
// to nvidia: an NVSwitch binds to nvidia-nvswitch.
func TestRender_BindsGPUsToTheNvidiaDriver(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{
		ID: "pci0000:00", NUMANode: 0, CPUList: "0-63",
		Devices: []string{"0000:07:00.0", "0000:05:00.0"},
	}}}
	ids := map[string]PCI{
		"0000:07:00.0": {BusID: "0000:07:00.0", Class: PCIClass3DController},
		"0000:05:00.0": {BusID: "0000:05:00.0", Class: PCIClassBridge},
	}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir}))

	for _, bdf := range []string{"0000:07:00.0", "0000:05:00.0"} {
		got, err := os.ReadFile(filepath.Join(dir, "sys/devices/pci0000:00", bdf, "local_cpulist"))
		require.NoError(t, err)
		require.Equal(t, "0-63\n", string(got), "local_cpulist of %s", bdf)
	}

	got, err := os.ReadFile(filepath.Join(dir, PCIDriverNvidiaRelPath, "0000:07:00.0", "local_cpulist"))
	require.NoError(t, err, "the GPU must resolve through the nvidia driver binding")
	require.Equal(t, "0-63\n", string(got))

	_, err = os.Lstat(filepath.Join(dir, PCIDriverNvidiaRelPath, "0000:05:00.0"))
	require.True(t, os.IsNotExist(err), "an NVSwitch is not bound to the nvidia driver")
}

// A root complex with no known CPU set leaves local_cpulist out rather than
// asserting an affinity nothing declared.
func TestRender_NoLocalCPUListWithoutACPUSet(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{
		ID: "pci0000:00", NUMANode: -1, Devices: []string{"0000:07:00.0"},
	}}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	require.NoFileExists(t, filepath.Join(dir, "sys/devices/pci0000:00/0000:07:00.0/local_cpulist"))
	info, err := os.Stat(filepath.Join(dir, PCIDriverNvidiaRelPath, "0000:07:00.0"))
	require.NoError(t, err, "the binding itself does not depend on a CPU set")
	require.True(t, info.IsDir())
}

func TestRender_DropsLocalCPUListWhenTheCPUSetIsRemoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rc := func(cpus string) *PCIeTopology {
		return &PCIeTopology{RootComplexes: []RootComplex{{
			ID: "pci0000:00", CPUList: cpus, Devices: []string{"0000:07:00.0"},
		}}}
	}
	require.NoError(t, Render(Options{Topology: rc("0-63"), OverlayRoot: dir}))
	require.NoError(t, Render(Options{Topology: rc(""), OverlayRoot: dir}))

	require.NoFileExists(t, filepath.Join(dir, "sys/devices/pci0000:00/0000:07:00.0/local_cpulist"),
		"a stale CPU set would keep binding the GPU to CPUs the profile no longer declares")
}

func TestRender_PrunesDriverBindingsOfRemovedGPUs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rc := func(devs ...string) *PCIeTopology {
		return &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: devs}}}
	}
	require.NoError(t, Render(Options{Topology: rc("0000:07:00.0", "0000:0f:00.0"), OverlayRoot: dir}))
	require.NoError(t, Render(Options{Topology: rc("0000:07:00.0"), OverlayRoot: dir}))

	entries, err := os.ReadDir(filepath.Join(dir, PCIDriverNvidiaRelPath))
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the surviving GPU stays bound")
	require.Equal(t, "0000:07:00.0", entries[0].Name())

	require.NoError(t, Clear(dir))
	entries, err = os.ReadDir(filepath.Join(dir, PCIDriverNvidiaRelPath))
	require.NoError(t, err)
	require.Empty(t, entries, "Clear unbinds every GPU")
}

func TestRender_IdempotentRerender(t *testing.T) {
	dir := t.TempDir()
	topoA := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:07:00.0"},
		}},
	}
	// First pass.
	require.NoError(t, Render(Options{Topology: topoA, OverlayRoot: dir}), "Render pass 1")

	// Second pass with a *different* root complex for the same BDF.
	// Re-render must point the symlink at the new root and overwrite
	// numa_node — a stale symlink would silently misattribute pcieRoot.
	topoB := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:c0", NUMANode: 3,
			Devices: []string{"0000:07:00.0"},
		}},
	}
	require.NoError(t, Render(Options{Topology: topoB, OverlayRoot: dir}), "Render pass 2")

	target, err := os.Readlink(filepath.Join(dir, "sys/bus/pci/devices/0000:07:00.0"))
	require.NoError(t, err, "readlink")
	require.Equal(t, "../../../devices/pci0000:c0/0000:07:00.0", target,
		"symlink target stale across rerender")
	got, err := os.ReadFile(filepath.Join(dir, "sys/devices/pci0000:c0/0000:07:00.0/numa_node"))
	require.NoError(t, err, "read numa_node")
	require.Equal(t, "3\n", string(got), "numa_node not updated")
}

func TestRender_NormalizesUppercaseBDF(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{
		RootComplexes: []RootComplex{{
			ID: "pci0000:00", NUMANode: 0,
			Devices: []string{"0000:BD:00.0"}, // uppercase BDF
		}},
	}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}), "Render")
	// Real sysfs is lowercase. Render must lowercase before writing so
	// downstream tools (lspci, libpciaccess) that string-compare BDFs
	// see what they expect.
	_, err := os.Stat(filepath.Join(dir, "sys/bus/pci/devices/0000:bd:00.0"))
	require.NoError(t, err, "expected lowercase symlink")
}

// TestRender_PrunesRemovedDevices covers the converging half of Render's
// contract: a re-render with a shrunk device set must leave no orphan behind.
// Without it lspci keeps enumerating GPUs that NVML no longer reports.
func TestRender_PrunesRemovedDevices(t *testing.T) {
	dir := t.TempDir()
	rc := func(devs ...string) *PCIeTopology {
		return &PCIeTopology{RootComplexes: []RootComplex{
			{ID: "pci0000:00", NUMANode: 0, Devices: devs},
		}}
	}

	require.NoError(t, Render(Options{
		Topology:    rc("0000:07:00.0", "0000:0f:00.0", "0000:17:00.0"),
		OverlayRoot: dir,
	}))
	require.NoError(t, Render(Options{Topology: rc("0000:07:00.0"), OverlayRoot: dir}))

	require.FileExists(t, filepath.Join(dir, "sys/devices/pci0000:00/0000:07:00.0/vendor"))
	require.DirExists(t, filepath.Join(dir, "sys/devices/pci0000:00/0000:07:00.0"))

	for _, gone := range []string{"0000:0f:00.0", "0000:17:00.0"} {
		require.NoDirExists(t, filepath.Join(dir, "sys/devices/pci0000:00", gone))
		_, err := os.Lstat(filepath.Join(dir, "sys/bus/pci/devices", gone))
		require.True(t, os.IsNotExist(err), "stale symlink %s must be pruned", gone)
	}

	entries, err := os.ReadDir(filepath.Join(dir, "sys/bus/pci/devices"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "exactly the surviving device")
}

func TestRender_PrunesRemovedRootComplex(t *testing.T) {
	dir := t.TempDir()
	two := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
		{ID: "pci0001:00", NUMANode: 1, Devices: []string{"0001:05:00.0"}},
	}}
	one := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}

	require.NoError(t, Render(Options{Topology: two, OverlayRoot: dir}))
	require.NoError(t, Render(Options{Topology: one, OverlayRoot: dir}))

	require.DirExists(t, filepath.Join(dir, "sys/devices/pci0000:00"))
	require.NoDirExists(t, filepath.Join(dir, "sys/devices/pci0001:00"))
	_, err := os.Lstat(filepath.Join(dir, "sys/bus/pci/devices/0001:05:00.0"))
	require.True(t, os.IsNotExist(err), "symlink into the dropped root must be pruned")
}

// Re-profiling onto a config whose devices declare no bus_id, which
// gpu.customConfig makes reachable. Now that the tree is served at the kernel
// paths, leftovers would have a consumer enumerate GPUs the node no longer
// simulates.
func TestRender_ClearsTreeWhenTopologyEmpty(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	require.NoError(t, Render(Options{OverlayRoot: dir}), "Render(empty topology)")

	require.NoDirExists(t, filepath.Join(dir, "sys/devices/pci0000:00"))
	entries, err := os.ReadDir(filepath.Join(dir, PCIDevicesRelPath))
	require.NoError(t, err)
	require.Empty(t, entries, "no device may survive a profile that declares none")
}

// The ownership boundary holds on the clearing path too: virtual/dmi/id is
// staged by the same simulator for another reason, and a served container needs
// it to start.
func TestRender_EmptyTopologyKeepsForeignEntries(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	foreign := filepath.Join(dir, SysDevicesRelPath, "virtual/dmi/id")
	require.NoError(t, os.MkdirAll(foreign, 0o755))

	require.NoError(t, Render(Options{OverlayRoot: dir}), "Render(empty topology)")

	require.DirExists(t, foreign)
}

// TestRender_PruneLeavesForeignEntriesAlone guards the ownership boundary:
// libmockfs rewrites only /sys/devices/pci*, so the renderer must not delete
// anything else a sibling component staged in the same fake root.
func TestRender_PruneLeavesForeignEntriesAlone(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	foreign := filepath.Join(dir, "sys/devices/platform")
	require.NoError(t, os.MkdirAll(foreign, 0o755))
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	require.DirExists(t, foreign, "non-pci entries are not this renderer's to remove")
}

// A consumer container holds its bind-mounts on the inodes these two
// directories had when it started, so replacing them leaves it reading an empty
// tree until it is recreated.
func TestClear_EmptiesTheServedDirectoriesInPlace(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))

	served := []string{filepath.Join(dir, SysDevicesRelPath), filepath.Join(dir, PCIDevicesRelPath)}
	before := make([]os.FileInfo, len(served))
	for i, p := range served {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		before[i] = fi
	}

	require.NoError(t, Clear(dir))

	for i, p := range served {
		after, err := os.Stat(p)
		require.NoError(t, err, "the mount source must outlive the teardown")
		require.True(t, os.SameFile(before[i], after), "%s was replaced rather than emptied", p)

		entries, err := os.ReadDir(p)
		require.NoError(t, err)
		require.Empty(t, entries, "%s still carries a discarded profile", p)
	}
}

// Clear tears the simulator down, so unlike an empty Render it takes the DMI
// attributes with it rather than leaving them for the next profile.
func TestClear_RemovesTheStagedDMI(t *testing.T) {
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{
		{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:07:00.0"}},
	}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: dir}))
	dmi := filepath.Join(dir, SysDevicesRelPath, "virtual/dmi/id")
	require.NoError(t, os.MkdirAll(dmi, 0o755))

	require.NoError(t, Clear(dir))

	require.NoDirExists(t, filepath.Join(dir, SysDevicesRelPath, "virtual"))
}

// Nothing rendered is not a failure to tear down.
func TestClear_ToleratesAnUnrenderedRoot(t *testing.T) {
	require.NoError(t, Clear(t.TempDir()))
}

// Every BDF and root-complex ID becomes a path component under OverlayRoot, so one
// carrying separators or parent references writes outside the tree. The agent
// filters these already; failing here keeps that from being the only thing
// standing between a profile's bus_id and the host filesystem.
func TestRender_RejectsANameThatEscapesOutput(t *testing.T) {
	for name, topo := range map[string]*PCIeTopology{
		"device": {RootComplexes: []RootComplex{
			{ID: "pci0000:00", Devices: []string{"../../../../escaped"}},
		}},
		"root complex": {RootComplexes: []RootComplex{
			{ID: "../../../../escaped", Devices: []string{"0000:07:00.0"}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			out := filepath.Join(base, "overlay")
			require.NoError(t, os.MkdirAll(out, 0o755))

			require.Error(t, Render(Options{Topology: topo, OverlayRoot: out}))
			require.NoDirExists(t, filepath.Join(base, "escaped"),
				"the render escaped OverlayRoot")
		})
	}
}

// gfdVGPUHostDriver is a test copy of how GPU Feature Discovery reads a vGPU
// guest's host driver from PCI config space
// (NVIDIA/k8s-device-plugin internal/vgpu: GetVendorSpecificCapability,
// IsVGPUDevice, GetInfo). Parsing with the consumer's own walk is what makes
// the render's bytes mean something.
func gfdVGPUHostDriver(cfg []byte) (version, branch string, err error) {
	if len(cfg) < 256 {
		return "", "", errors.New("incomplete config space")
	}
	if cfg[0x06]&0x10 == 0 {
		return "", "", errors.New("no capability list")
	}
	capability := gfdVendorSpecificCapability(cfg)
	if len(capability) < 5 || capability[3] != 'V' || capability[4] != 'F' {
		return "", "", errors.New("no vGPU capability")
	}
	return gfdDriverRecord(capability)
}

// gfdVendorSpecificCapability returns the first vendor-specific capability in
// the list, or nil when the list has none or is malformed.
func gfdVendorSpecificCapability(cfg []byte) []byte {
	var visited [256]byte
	for pos := cfg[0x34]; pos != 0; {
		if int(pos)+3 > len(cfg) || visited[pos] != 0 || cfg[pos] == 0xff {
			return nil
		}
		id, next, length := cfg[pos], cfg[pos+1], cfg[pos+2]
		if id == 0x09 {
			if int(pos)+int(length) > len(cfg) {
				return nil
			}
			return cfg[pos : int(pos)+int(length)]
		}
		visited[pos]++
		pos = next
	}
	return nil
}

// gfdDriverRecord walks the vGPU capability's records to the host driver one.
func gfdDriverRecord(capability []byte) (version, branch string, err error) {
	pos := 5
	for {
		if pos >= len(capability) {
			return "", "", errors.New("no driver version record")
		}
		if capability[pos] == 0 {
			break
		}
		if len(capability)-pos < 2 || int(capability[pos+1]) < 2 || int(capability[pos+1]) > len(capability)-pos {
			return "", "", errors.New("bad record")
		}
		pos += int(capability[pos+1])
	}
	if len(capability)-pos < 2 || int(capability[pos+1]) < 22 || int(capability[pos+1]) > len(capability)-pos {
		return "", "", errors.New("bad driver record")
	}
	payload := capability[pos+2:]
	return strings.Trim(string(payload[0:10]), "\x00"), strings.Trim(string(payload[10:20]), "\x00"), nil
}

func renderOneGPU(t *testing.T, id PCI) []byte {
	t.Helper()
	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{id.BusID}}}}
	require.NoError(t, Render(Options{Topology: topo, Identities: map[string]PCI{strings.ToLower(id.BusID): id}, OverlayRoot: dir}))
	cfg, err := os.ReadFile(filepath.Join(dir, "sys/devices/pci0000:00", strings.ToLower(id.BusID), "config"))
	require.NoError(t, err)
	return cfg
}

func TestRender_VGPUGuestCapabilityParsesAsGFDReadsIt(t *testing.T) {
	t.Parallel()
	cfg := renderOneGPU(t, PCI{
		BusID: "0000:07:00.0", DeviceID: 0x20B010DE, SubsystemID: 0x134F10DE,
		VGPUHostDriver: &VGPUHostDriver{Version: "550.163.01", Branch: "r550_00"},
	})
	version, branch, err := gfdVGPUHostDriver(cfg)
	require.NoError(t, err)
	require.Equal(t, "550.163.01", version)
	require.Equal(t, "r550_00", branch)
	require.Equal(t, uint16(0x20b0), binary.LittleEndian.Uint16(cfg[0x02:]), "identity unchanged")
}

// A GPU that is not a vGPU guest must not grow a capability list: GFD would
// label the node nvidia.com/vgpu.present.
func TestRender_NoVGPUCapabilityByDefault(t *testing.T) {
	t.Parallel()
	cfg := renderOneGPU(t, PCI{BusID: "0000:07:00.0", DeviceID: 0x20B010DE})
	require.Zero(t, cfg[0x06], "status")
	require.Zero(t, cfg[0x34], "capability pointer")
	require.Equal(t, make([]byte, 0x100-0x40), cfg[0x40:], "device-specific region")
	_, _, err := gfdVGPUHostDriver(cfg)
	require.Error(t, err)
}

// A NIC function carries its own revision, driver and NUMA node, and every
// function, GPUs included, gets the modalias, uevent and subsystem link the
// kernel creates: rdma_topo and Topograph skip a function without them.
func TestRender_FunctionIdentityAndDriverBinding(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	numa := 1
	topo := &PCIeTopology{RootComplexes: []RootComplex{{
		ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:03:00.0", "0000:07:00.0", "0000:05:00.0"},
	}}}
	ids := map[string]PCI{
		"0000:03:00.0": {
			BusID: "0000:03:00.0", DeviceID: 0x1023<<16 | 0x15b3, SubsystemID: 0x0208<<16 | 0x15b3,
			Class: 0x020700, Revision: 0x01, Driver: "mlx5_core", NUMANode: &numa,
		},
		"0000:07:00.0": {BusID: "0000:07:00.0", DeviceID: 0x2335<<16 | 0x10de, SubsystemID: 0x18be<<16 | 0x10de},
		"0000:05:00.0": {BusID: "0000:05:00.0", Class: PCIClassBridge},
	}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	read := func(bdf, name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, bdf, name))
		require.NoError(t, err, "%s/%s", bdf, name)
		return string(b)
	}
	link := func(rel string) string {
		t.Helper()
		l, err := os.Readlink(filepath.Join(dir, rel))
		require.NoError(t, err, rel)
		return l
	}

	nic := "0000:03:00.0"
	require.Equal(t, "0x01\n", read(nic, "revision"))
	require.Equal(t, "1\n", read(nic, "numa_node"), "the function's NUMA node wins over its root complex's")
	require.Equal(t, "pci:v000015B3d00001023sv000015B3sd00000208bc02sc07i00\n", read(nic, "modalias"))
	require.Equal(t, "DRIVER=mlx5_core\nPCI_CLASS=20700\nPCI_ID=15B3:1023\nPCI_SUBSYS_ID=15B3:0208\n"+
		"PCI_SLOT_NAME=0000:03:00.0\nMODALIAS=pci:v000015B3d00001023sv000015B3sd00000208bc02sc07i00\n",
		read(nic, "uevent"))
	require.Equal(t, byte(0x01), []byte(read(nic, "config"))[0x08], "config space carries the revision")
	require.Equal(t, "../../../bus/pci/drivers/mlx5_core", link("sys/devices/pci0000:00/0000:03:00.0/driver"))
	require.Equal(t, "../../../../devices/pci0000:00/0000:03:00.0", link(PCIDriversRelPath+"/mlx5_core/0000:03:00.0"))
	require.Equal(t, "../../../bus/pci", link("sys/devices/pci0000:00/0000:03:00.0/subsystem"))

	gpu := "0000:07:00.0"
	require.Equal(t, "pci:v000010DEd00002335sv000010DEsd000018BEbc03sc02i00\n", read(gpu, "modalias"))
	require.Contains(t, read(gpu, "uevent"), "DRIVER=nvidia\n")
	require.Equal(t, "../../../bus/pci/drivers/nvidia", link("sys/devices/pci0000:00/0000:07:00.0/driver"))

	sw := "0000:05:00.0"
	require.NotContains(t, read(sw, "uevent"), "DRIVER=", "an NVSwitch renders unbound")
	require.NoFileExists(t, filepath.Join(dir, "sys/devices/pci0000:00", sw, "driver"))
	require.FileExists(t, filepath.Join(dir, PCIDevicesRelPath, sw, "modalias"))
}

// A declared identity renders as given: a NIC function with no subsystem
// shows 0000:0000, as real hardware does, not a GPU's defaults.
func TestRender_DeclaredIdentityKeepsItsZeros(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:03:00.0"}}}}
	ids := map[string]PCI{"0000:03:00.0": {
		BusID: "0000:03:00.0", DeviceID: 0x1023<<16 | 0x15b3, Class: 0x020000, Driver: "mlx5_core", Declared: true,
	}}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, PCIDevicesRelPath, "0000:03:00.0", name))
		require.NoError(t, err, name)
		return string(b)
	}
	require.Equal(t, "0x0000\n", read("subsystem_vendor"))
	require.Equal(t, "0x0000\n", read("subsystem_device"))
	require.Contains(t, read("uevent"), "PCI_SUBSYS_ID=0000:0000\n")
	require.Equal(t, "pci:v000015B3d00001023sv00000000sd00000000bc02sc00i00\n", read("modalias"))
}

// Render creates the drivers directory even when nothing is bound, since the
// CDI spec serves it beside the devices and a missing mount source fails the
// pod.
func TestRender_CreatesTheDriversDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:05:00.0"}}}}
	ids := map[string]PCI{"0000:05:00.0": {BusID: "0000:05:00.0", Class: PCIClassBridge}}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	require.DirExists(t, filepath.Join(dir, PCIDriversRelPath))

	require.NoError(t, Clear(dir))
	require.DirExists(t, filepath.Join(dir, PCIDriversRelPath), "emptied, not removed, like the directories it is served beside")
}

// A function whose driver changes, or that leaves the tree, is unbound from
// the driver it had, and the driver link follows.
func TestRender_RebindsAFunctionThatChangesDriver(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:03:00.0"}}}}
	render := func(driver string) {
		t.Helper()
		ids := map[string]PCI{"0000:03:00.0": {BusID: "0000:03:00.0", Class: 0x020000, Driver: driver}}
		require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))
	}

	render("mlx5_core")
	render("mlx5_ib")
	require.NoFileExists(t, filepath.Join(dir, PCIDriversRelPath, "mlx5_core", "0000:03:00.0"))
	require.FileExists(t, filepath.Join(dir, PCIDriversRelPath, "mlx5_ib", "0000:03:00.0", "vendor"))

	render("")
	require.NoFileExists(t, filepath.Join(dir, PCIDriversRelPath, "mlx5_ib", "0000:03:00.0"))
	_, err := os.Lstat(filepath.Join(dir, "sys/devices/pci0000:00/0000:03:00.0/driver"))
	require.True(t, os.IsNotExist(err), "an unbound function has no driver link")

	require.NoDirExists(t, filepath.Join(dir, PCIDriversRelPath, "mlx5_ib"), "a driver that binds nothing goes")

	render("mlx5_core")
	require.NoError(t, Clear(dir))
	require.NoDirExists(t, filepath.Join(dir, PCIDriversRelPath, "mlx5_core"), "Clear unbinds every function")
}

// Without KernelFiles a render leaves the tree it left before they existed,
// even over a tree rendered with them and a NIC: turning NodeNetworkSurfaces
// off puts the node back as it was.
func TestRender_WithoutKernelFilesUndoesThem(t *testing.T) {
	t.Parallel()

	gpu := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:07:00.0"}}}}
	gpuIDs := map[string]PCI{"0000:07:00.0": {BusID: "0000:07:00.0"}}
	withNIC := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:07:00.0", "0000:03:00.0"}}}}
	nicIDs := map[string]PCI{
		"0000:07:00.0": {BusID: "0000:07:00.0"},
		"0000:03:00.0": {BusID: "0000:03:00.0", Class: 0x020000, Driver: "mlx5_core", Declared: true},
	}

	before := t.TempDir()
	require.NoError(t, Render(Options{Topology: gpu, Identities: gpuIDs, OverlayRoot: before}))

	after := t.TempDir()
	require.NoError(t, Render(Options{Topology: withNIC, Identities: nicIDs, OverlayRoot: after, KernelFiles: true}))
	require.FileExists(t, filepath.Join(after, "sys/devices/pci0000:00/0000:07:00.0/modalias"))
	require.NoError(t, Render(Options{Topology: gpu, Identities: gpuIDs, OverlayRoot: after}))

	require.Equal(t, treeOf(t, before), treeOf(t, after))
}

// treeOf lists every path under root with its symlink target, if any.
func treeOf(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			rel += " -> " + target
		}
		paths = append(paths, rel)
		return nil
	}))
	return paths
}

// A driver name becomes a directory, so one that escapes the tree is refused.
func TestRender_RejectsADriverThatEscapesTheTree(t *testing.T) {
	t.Parallel()

	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:03:00.0"}}}}
	ids := map[string]PCI{"0000:03:00.0": {BusID: "0000:03:00.0", Class: 0x020000, Driver: "../x"}}
	require.Error(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: t.TempDir(), KernelFiles: true}))
}

// A declared function binds to the driver it names alone: class 0 makes a
// GPU only of a function that declares nothing.
func TestRender_DeclaredClassZeroIsNoGPU(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:03:00.0"}}}}
	ids := map[string]PCI{"0000:03:00.0": {BusID: "0000:03:00.0", Declared: true}}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	require.NoFileExists(t, filepath.Join(dir, PCIDriverNvidiaRelPath, "0000:03:00.0"))
	_, err := os.Lstat(filepath.Join(dir, "sys/devices/pci0000:00/0000:03:00.0/driver"))
	require.True(t, os.IsNotExist(err), "a declared function without a driver is unbound")
}

// A declared function without a subsystem ID keeps 0000; the GPU fallback to
// the function's own vendor applies to undeclared functions only.
func TestRender_DeclaredZeroSubsystemStaysZero(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:03:00.0"}}}}
	ids := map[string]PCI{"0000:03:00.0": {
		BusID: "0000:03:00.0", DeviceID: 0x1023<<16 | 0x15b3, Class: 0x020000, Declared: true,
	}}
	require.NoError(t, Render(Options{Topology: topo, Identities: ids, OverlayRoot: dir, KernelFiles: true}))

	devDir := filepath.Join(dir, "sys/devices/pci0000:00/0000:03:00.0")
	got, err := os.ReadFile(filepath.Join(devDir, "subsystem_vendor"))
	require.NoError(t, err)
	require.Equal(t, "0x0000\n", string(got))
	got, err = os.ReadFile(filepath.Join(devDir, "modalias"))
	require.NoError(t, err)
	require.Contains(t, string(got), "sv00000000sd00000000")
}
