// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcibus

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// ─── buildTopology ───────────────────────────────────────────────────────────

func TestBuildTopology_NilWhenNoDevices(t *testing.T) {
	// No root complexes AND no BDFs: nothing to hang off a fallback root.
	require.Nil(t, buildTopology(&agent.State{}, nil))
	require.Nil(t, buildTopology(&agent.State{
		Devices: []agent.DeviceSpec{{Index: 0, PCIBusID: ""}},
	}, nil))
}

func TestBuildTopology_FlatDefaultWhenNoRootComplexes(t *testing.T) {
	// A config with devices but no pcie_topology block must still render; the
	// profile helper in tests/e2e/go/profile counts on exactly one root here.
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:1A:00.0"},
			{Index: 1, PCIBusID: ""},
			{Index: 2, PCIBusID: "0000:1B:00.0"},
		},
	}

	topo := buildTopology(state, nil)
	require.NotNil(t, topo)
	require.Len(t, topo.RootComplexes, 1)

	rc := topo.RootComplexes[0]
	require.Equal(t, agent.DefaultRootComplexID, rc.ID)
	require.Equal(t, 0, rc.NUMANode)
	// BDFs are lowercased to match the keys buildIdentities emits; the device
	// without one is skipped rather than rendered as an empty entry.
	require.Equal(t, []string{"0000:1a:00.0", "0000:1b:00.0"}, rc.Devices)
}

func TestBuildTopology_SingleRC(t *testing.T) {
	state := &agent.State{
		NodeShape: agent.NodeShape{
			Topology: agent.PCIeTopology{
				RootComplexes: []agent.RootComplex{
					{ID: "pci0000:00", NUMANode: 2, DeviceBDFs: []string{"0000:07:00.0", "0000:07:00.1"}},
				},
			},
		},
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:07:00.0"},
			{Index: 1, PCIBusID: "0000:07:00.1"},
		},
	}

	topo := buildTopology(state, nil)
	require.NotNil(t, topo)
	require.Len(t, topo.RootComplexes, 1)

	rc := topo.RootComplexes[0]
	require.Equal(t, "pci0000:00", rc.ID)
	require.Equal(t, 2, rc.NUMANode)
	require.Equal(t, []string{"0000:07:00.0", "0000:07:00.1"}, rc.Devices)
}

func TestBuildTopology_MultipleRCs(t *testing.T) {
	state := &agent.State{
		NodeShape: agent.NodeShape{
			Topology: agent.PCIeTopology{
				RootComplexes: []agent.RootComplex{
					{ID: "pci0000:00", NUMANode: 0, DeviceBDFs: []string{"0000:03:00.0"}},
					{ID: "pci0001:00", NUMANode: 1, DeviceBDFs: []string{"0001:05:00.0", "0001:05:00.1"}},
				},
			},
		},
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:03:00.0"},
			{Index: 1, PCIBusID: "0001:05:00.0"},
			{Index: 2, PCIBusID: "0001:05:00.1"},
		},
	}

	topo := buildTopology(state, nil)
	require.NotNil(t, topo)
	require.Len(t, topo.RootComplexes, 2)
	require.Equal(t, "pci0000:00", topo.RootComplexes[0].ID)
	require.Equal(t, "pci0001:00", topo.RootComplexes[1].ID)
}

// local_cpulist must agree with the affinity NVML reports for the same GPU, so
// the CPU set follows the engine's rule: an explicit cpu_affinity, else the
// root's NUMA node times cores_per_numa, else nothing.
func TestBuildTopology_CPUListMatchesNVMLAffinity(t *testing.T) {
	t.Parallel()

	state := &agent.State{
		NodeShape: agent.NodeShape{Topology: agent.PCIeTopology{
			CoresPerNUMA: 36,
			RootComplexes: []agent.RootComplex{
				{ID: "pci0000:00", NUMANode: 0, CPUAffinity: "0-17,72-89", DeviceBDFs: []string{"0000:03:00.0"}},
				{ID: "pci0000:40", NUMANode: 1, DeviceBDFs: []string{"0000:43:00.0"}},
			},
		}},
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:03:00.0"},
			{Index: 1, PCIBusID: "0000:43:00.0"},
			// No root claims it, so it gets one of its own with no NUMA node.
			{Index: 2, PCIBusID: "0000:83:00.0"},
		},
	}

	topo := buildTopology(state, nil)
	require.NotNil(t, topo)
	require.Len(t, topo.RootComplexes, 3)
	require.Equal(t, "0-17,72-89", topo.RootComplexes[0].CPUList)
	require.Equal(t, "36-71", topo.RootComplexes[1].CPUList)
	require.Empty(t, topo.RootComplexes[2].CPUList)

	state.NodeShape.Topology.CoresPerNUMA = 0
	require.Equal(t, "64-127", buildTopology(state, nil).RootComplexes[1].CPUList,
		"an unset cores_per_numa falls back to the engine default")
}

// A profile models the CPUs of the machine it describes, not of the host the
// mock runs on. A kernel never lists a CPU the machine lacks, and Slurm will
// not allocate a GPU whose local CPUs are all absent, so the list keeps only
// the host's CPUs, and falls back to all of them when none of its own exist.
func TestBuildTopology_CPUListKeepsOnlyTheHostsCPUs(t *testing.T) {
	t.Parallel()

	state := &agent.State{
		NodeShape: agent.NodeShape{Topology: agent.PCIeTopology{
			RootComplexes: []agent.RootComplex{
				{ID: "pci0000:00", NUMANode: 0, DeviceBDFs: []string{"0000:0a:00.0"}},
				{ID: "pci0000:40", NUMANode: 1, DeviceBDFs: []string{"0000:4a:00.0"}},
			},
		}},
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:0a:00.0"},
			{Index: 1, PCIBusID: "0000:4a:00.0"},
		},
	}

	small := buildTopology(state, seq(0, 13))
	require.Equal(t, "0-13", small.RootComplexes[0].CPUList)
	require.Equal(t, "0-13", small.RootComplexes[1].CPUList, "no NUMA 1 CPU exists, so every CPU is local")

	large := buildTopology(state, seq(0, 99))
	require.Equal(t, "0-63", large.RootComplexes[0].CPUList)
	require.Equal(t, "64-99", large.RootComplexes[1].CPUList)

	unknown := buildTopology(state, nil)
	require.Equal(t, "64-127", unknown.RootComplexes[1].CPUList, "unknown host CPUs leave the profile's set alone")
}

func seq(lo, hi int) []int {
	out := make([]int, 0, hi-lo+1)
	for c := lo; c <= hi; c++ {
		out = append(out, c)
	}
	return out
}

// Without a declared topology NVML reports no affinity, so neither does sysfs.
func TestBuildTopology_NoCPUListWithoutDeclaredTopology(t *testing.T) {
	t.Parallel()

	topo := buildTopology(&agent.State{Devices: []agent.DeviceSpec{{Index: 0, PCIBusID: "0000:1a:00.0"}}}, seq(0, 13))
	require.NotNil(t, topo)
	require.Empty(t, topo.RootComplexes[0].CPUList)
}

// A layout no device backs renders nothing, so nothing is served either. The
// reconciliation itself is covered in internal/agent.
func TestBuildTopology_NilWhenNoDeviceBacksTheLayout(t *testing.T) {
	state := &agent.State{NodeShape: agent.NodeShape{Topology: agent.PCIeTopology{
		RootComplexes: []agent.RootComplex{{ID: "pci0000:00", DeviceBDFs: []string{"0000:07:00.0"}}},
	}}}

	require.Nil(t, buildTopology(state, nil))
	require.False(t, state.HasPCITopology())
}

// ─── buildIdentities ─────────────────────────────────────────────────────────

func TestBuildIdentities_EmptyWhenNoDevices(t *testing.T) {
	ids := buildIdentities(&agent.State{})
	require.Empty(t, ids)
}

func TestBuildIdentities_SkipsEmptyBusID(t *testing.T) {
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "", PCIDeviceID: 0x232010de},
		},
	}
	ids := buildIdentities(state)
	require.Empty(t, ids)
}

func TestBuildIdentities_LowercasesKey(t *testing.T) {
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:0B:00.0", PCIDeviceID: 0x232010de},
		},
	}
	ids := buildIdentities(state)
	require.Len(t, ids, 1)

	entry, ok := ids["0000:0b:00.0"]
	require.True(t, ok, "key must be lowercase")
	// BusID in value is kept as-is; DeviceID is copied verbatim.
	require.Equal(t,
		pcisysfs.PCI{BusID: "0000:0B:00.0", DeviceID: 0x232010de, Class: pcisysfs.PCIClass3DController},
		entry)
}

func TestBuildIdentities_MultipleDevices(t *testing.T) {
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:07:00.0", PCIDeviceID: 0x232010de},
			{Index: 1, PCIBusID: "0000:07:00.1", PCIDeviceID: 0x233010de},
		},
	}
	ids := buildIdentities(state)
	require.Len(t, ids, 2)
	require.Contains(t, ids, "0000:07:00.0")
	require.Contains(t, ids, "0000:07:00.1")
}

func TestBuildIdentities_CarriesFullIdentity(t *testing.T) {
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:07:00.0", PCIDeviceID: 0x233010DE, PCISubsystemID: 0x16C110DE},
		},
	}

	// Every identity word the renderer unpacks must survive the mapping; a
	// dropped one renders as a plausible default rather than an error.
	require.Equal(t,
		pcisysfs.PCI{
			BusID: "0000:07:00.0", DeviceID: 0x233010DE, SubsystemID: 0x16C110DE,
			Class: pcisysfs.PCIClass3DController,
		},
		buildIdentities(state)["0000:07:00.0"])
}

// An NVSwitch is the one entry in the tree that is not a GPU, and the class is
// the only attribute that says so. Rendered as a 3D controller it would be an
// eight-GPU node advertising twelve to anything reading the bus.
func TestBuildIdentities_SwitchIsABridge(t *testing.T) {
	state := &agent.State{
		Devices:  []agent.DeviceSpec{{Index: 0, PCIBusID: "0000:1A:00.0", PCIDeviceID: 0x233010de}},
		Switches: []agent.SwitchSpec{{PCIBusID: "0000:05:00.0", PCIDeviceID: 0x22a310de}},
	}

	ids := buildIdentities(state)
	require.Len(t, ids, 2)
	require.Equal(t,
		pcisysfs.PCI{BusID: "0000:05:00.0", DeviceID: 0x22a310de, Class: pcisysfs.PCIClassBridge},
		ids["0000:05:00.0"])
	require.Equal(t, uint32(pcisysfs.PCIClass3DController), ids["0000:1a:00.0"].Class)
}

// ─── stageSysfs ──────────────────────────────────────────────────────────────

func TestStageSysfs_NilTopologyIsNop(t *testing.T) {
	h := testHost(t)
	require.NoError(t, stageSysfs(h, &agent.State{}, false, nil))

	_, err := os.Stat(h.RootPath("sys"))
	require.True(t, os.IsNotExist(err), "sys/ must not be created when state has no root complexes")
}

func TestStageSysfs_WritesSysfsUnderRoot(t *testing.T) {
	h := testHost(t)
	state := stateWithTopology()

	require.NoError(t, stageSysfs(h, state, false, nil))

	symlink := h.RootPath("sys/bus/pci/devices/0000:07:00.0")
	_, err := os.Lstat(symlink)
	require.NoError(t, err, "BDF symlink must appear under h.Root")
}

func TestStageSysfs_RendersSubsystemAttrs(t *testing.T) {
	h := testHost(t)
	require.NoError(t, stageSysfs(h, stateWithTopology(), false, nil))

	devDir := h.RootPath("sys/bus/pci/devices/0000:07:00.0")
	for _, tc := range []struct{ file, want string }{
		{"vendor", "0x10de\n"},
		{"device", "0x2330\n"},
		{"subsystem_vendor", "0x10de\n"},
		{"subsystem_device", "0x16c1\n"},
	} {
		data, err := os.ReadFile(filepath.Join(devDir, tc.file))
		require.NoError(t, err, "reading %s", tc.file)
		require.Equal(t, tc.want, string(data), tc.file)
	}
}

// A device its profile's pcie_topology forgot still reaches the tree, and
// reports -1 — what Linux writes for a device it has no proximity information
// for — rather than the NUMA node of a root it was never put in.
func TestStageSysfs_UnplacedDeviceRendersUnknownNUMA(t *testing.T) {
	h := testHost(t)
	state := stateWithTopology()
	state.Devices = append(state.Devices,
		agent.DeviceSpec{Index: 1, PCIBusID: "0000:8A:00.0", PCIDeviceID: 0x233010DE})

	require.NoError(t, stageSysfs(h, state, false, nil))

	numa, err := os.ReadFile(filepath.Join(h.Root, "sys/bus/pci/devices/0000:8a:00.0/numa_node"))
	require.NoError(t, err, "the forgotten device must still be rendered")
	require.Equal(t, "-1\n", string(numa))
}

func TestStageSysfs_RendersFlatDefault(t *testing.T) {
	h := testHost(t)
	state := &agent.State{
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:1A:00.0", PCIDeviceID: 0x233010DE, PCISubsystemID: 0x16C110DE},
		},
	}

	require.NoError(t, stageSysfs(h, state, false, nil))

	target, err := os.Readlink(h.RootPath("sys/bus/pci/devices/0000:1a:00.0"))
	require.NoError(t, err, "device must be rendered under the synthesized root")
	require.Contains(t, target, agent.DefaultRootComplexID)
}

// ─── stageDMI ────────────────────────────────────────────────────────────────

// writeKernelDMI fakes a kernel that exposes DMI, at the path
// /sys/class/dmi/id resolves into.
func writeKernelDMI(t *testing.T, h *host.Host, attrs map[string]string) string {
	t.Helper()
	dir := filepath.Join(h.Sys, kernelDMIRelPath)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, val := range attrs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(val), 0o444))
	}
	return dir
}

func TestStageDMI_MirrorsProductName(t *testing.T) {
	h := testHost(t)
	writeKernelDMI(t, h, map[string]string{"product_name": "NVIDIA DGX A100\n"})

	require.NoError(t, stageDMI(h))

	data, err := os.ReadFile(filepath.Join(h.Root, mockDMIRelPath, "product_name"))
	require.NoError(t, err, "product_name must be mirrored into the served tree")
	require.Equal(t, "NVIDIA DGX A100\n", string(data))
}

// product_uuid identifies the node and kind mounts its own copy over ours, so
// mirroring the value would republish it into every served container for no gain.
func TestStageDMI_ProductUUIDIsEmptyStandIn(t *testing.T) {
	h := testHost(t)
	writeKernelDMI(t, h, map[string]string{
		"product_name": "NVIDIA DGX A100\n",
		"product_uuid": "4c4c4544-0037-5710-8058-b7c04f503432\n",
	})

	require.NoError(t, stageDMI(h))

	path := filepath.Join(h.Root, mockDMIRelPath, "product_uuid")
	data, err := os.ReadFile(path)
	require.NoError(t, err, "product_uuid must exist as a mount target")
	require.Empty(t, data, "the node's UUID must not travel into served containers")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o400), info.Mode().Perm(), "mirror the kernel's own permissions")
}

// A kernel with no DMI (Docker Desktop's linuxkit VM) is also one where kind's
// hook does not fire, so there is no mount target to keep alive.
func TestStageDMI_NothingWithoutKernelDMI(t *testing.T) {
	h := testHost(t)

	require.NoError(t, stageDMI(h))

	_, err := os.Stat(filepath.Join(h.Root, mockDMIRelPath))
	require.True(t, os.IsNotExist(err), "no DMI directory without a kernel one")
}

// An attribute the renderer cannot read still has to exist, because it is
// kind's bind-mount target and mount(8) cannot create one on a read-only sysfs.
func TestStageDMI_StandsInForUnreadableProductName(t *testing.T) {
	h := testHost(t)
	dir := writeKernelDMI(t, h, map[string]string{"product_name": "NVIDIA DGX A100\n"})
	require.NoError(t, os.Chmod(filepath.Join(dir, "product_name"), 0o000))

	require.NoError(t, stageDMI(h), "an unreadable attribute is not a staging failure")

	data, err := os.ReadFile(filepath.Join(h.Root, mockDMIRelPath, "product_name"))
	require.NoError(t, err, "product_name must exist even when its value is unreadable")
	require.Empty(t, data)
}

// The DMI mirror exists only to keep bind-mount targets alive in containers the
// tree is served to, and nothing is served when no tree is rendered.
func TestStageSysfs_NoDMIWithoutTopology(t *testing.T) {
	h := testHost(t)
	writeKernelDMI(t, h, map[string]string{"product_name": "NVIDIA DGX A100\n"})

	require.NoError(t, stageSysfs(h, &agent.State{}, false, nil))

	_, err := os.Stat(filepath.Join(h.Root, "sys"))
	require.True(t, os.IsNotExist(err), "sys/ must not be created when state has no root complexes")
}

func TestStageSysfs_StagesDMIAlongsideTheTree(t *testing.T) {
	h := testHost(t)
	writeKernelDMI(t, h, map[string]string{"product_name": "NVIDIA DGX A100\n"})

	require.NoError(t, stageSysfs(h, stateWithTopology(), false, nil))

	require.FileExists(t, filepath.Join(h.Root, mockDMIRelPath, "product_name"))
}

// A re-render must not take the DMI directory with it: the runtime applies the
// spec's mounts unconditionally, and a container cannot wait for the next pass.
func TestStageSysfs_DMISurvivesARerender(t *testing.T) {
	h := testHost(t)
	writeKernelDMI(t, h, map[string]string{"product_name": "NVIDIA DGX A100\n"})

	require.NoError(t, stageSysfs(h, stateWithTopology(), false, nil))
	require.NoError(t, stageSysfs(h, stateWithTopology(), false, nil))

	require.FileExists(t, filepath.Join(h.Root, mockDMIRelPath, "product_name"))
}

// ─── stagePCIShim ────────────────────────────────────────────────────────────

// withShimGlob points stagePCIShim at dir for the duration of the test, so both
// branches run regardless of what the host has under /usr/local/lib.
func withShimGlob(t *testing.T, dir string) {
	t.Helper()
	orig := shimGlob
	shimGlob = filepath.Join(dir, "libmockfs.so*")
	t.Cleanup(func() { shimGlob = orig })
}

func TestStagePCIShim_NopWhenNoLib(t *testing.T) {
	withShimGlob(t, t.TempDir())

	h := testHost(t)
	require.NoError(t, stagePCIShim(h))

	libDir := h.RootPath("driver/usr/local/lib")
	_, err := os.Stat(libDir)
	require.True(t, os.IsNotExist(err), "lib dir must not be created when shim is absent")
}

func TestStagePCIShim_StagesEverySoname(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"libmockfs.so", "libmockfs.so.1"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(name), 0o755))
	}
	withShimGlob(t, src)

	h := testHost(t)
	require.NoError(t, stagePCIShim(h))

	// The NRI plugin LD_PRELOADs the versioned soname, so every match must land
	// in the driver lib dir, not only the first.
	for _, name := range []string{"libmockfs.so", "libmockfs.so.1"} {
		data, err := os.ReadFile(h.RootPath("driver/usr/local/lib", name))
		require.NoError(t, err, "%s must be staged", name)
		require.Equal(t, name, string(data))
	}
}

// An unpacked release keeps the image layout under its payload root, so the
// shim is staged from there rather than from the host's /usr/local/lib.
func TestStagePCIShimFromPayloadRoot(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.Payload = t.TempDir()
	shim := filepath.Join(h.Payload, "usr/local/lib/libmockfs.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(shim), 0o755))
	require.NoError(t, os.WriteFile(shim, []byte("payload shim"), 0o755))

	require.NoError(t, stagePCIShim(h))

	data, err := os.ReadFile(h.RootPath("driver/usr/local/lib/libmockfs.so.1"))
	require.NoError(t, err)
	require.Equal(t, "payload shim", string(data))
}

func TestBuildIdentities_ForwardsVGPUGuest(t *testing.T) {
	t.Parallel()
	ids := buildIdentities(&agent.State{Devices: []agent.DeviceSpec{
		{PCIBusID: "0000:07:00.0", VGPUGuest: &agent.VGPUGuestSpec{HostDriverVersion: "550.163.01", HostDriverBranch: "r550_00"}},
		{PCIBusID: "0000:0F:00.0"},
	}})
	require.Equal(t, &pcisysfs.VGPUHostDriver{Version: "550.163.01", Branch: "r550_00"}, ids["0000:07:00.0"].VGPUHostDriver)
	require.Nil(t, ids["0000:0f:00.0"].VGPUHostDriver)
}

// ─── NIC functions ───────────────────────────────────────────────────────────

func nicState() *agent.State {
	state := stateWithTopology()
	state.NICs = nicstate.NICs{Functions: []nicstate.Function{{
		Address: "0002:03:00.0", RootComplex: "pci0002:00", NUMANode: 1,
		PCI: nicstate.PCIID{VendorID: "15b3", DeviceID: "1023"}, Subsystem: nicstate.PCIID{VendorID: "15b3", DeviceID: "0208"},
		Class: "0x020000", Revision: "0x00", Driver: "mlx5_core",
	}}}
	state.NetworkSurfaces = true
	state.RDMASource = agent.RDMASourceNICSlots
	return state
}

// A NIC function in a root complex no GPU uses gets that root complex, on
// the function's NUMA node.
func TestStageSysfs_NICFunctionInItsOwnRootComplex(t *testing.T) {
	h := testHost(t)
	require.NoError(t, stageSysfs(h, nicState(), true, nil))

	link, err := os.Readlink(h.RootPath(pcisysfs.PCIDevicesRelPath, "0002:03:00.0"))
	require.NoError(t, err)
	require.Equal(t, "../../../devices/pci0002:00/0002:03:00.0", link)
	numa, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, "0002:03:00.0", "numa_node"))
	require.NoError(t, err)
	require.Equal(t, "1\n", string(numa))
}

// A NIC tree that doesn't fit the GPUs' renders the GPUs alone, never no tree.
func TestStageSysfs_NICTreeThatDoesNotFitFailsOpen(t *testing.T) {
	h := testHost(t)
	state := nicState()
	state.NICs.Functions[0].Address = state.Devices[0].PCIBusID
	require.NoError(t, stageSysfs(h, state, true, nil))

	entries, err := os.ReadDir(h.RootPath(pcisysfs.PCIDevicesRelPath))
	require.NoError(t, err)
	require.Len(t, entries, len(state.Devices))
	class, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, strings.ToLower(state.Devices[0].PCIBusID), "class"))
	require.NoError(t, err)
	require.Equal(t, "0x030200\n", string(class), "the GPU keeps its address")
}

// A root complex only NICs use takes the CPU affinity the profile declares for
// it: the GPUs' tree drops a declared root complex that holds none of them.
func TestStageSysfs_NICRootComplexTakesDeclaredAffinity(t *testing.T) {
	h := testHost(t)
	state := nicState()
	state.NodeShape.Topology.RootComplexes = append(state.NodeShape.Topology.RootComplexes,
		agent.RootComplex{ID: "pci0002:00", NUMANode: 1, CPUAffinity: "8-9"})
	require.NoError(t, stageSysfs(h, state, true, nil))

	cpus, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, "0002:03:00.0", "local_cpulist"))
	require.NoError(t, err)
	require.Equal(t, "8-9\n", string(cpus))
}

// A NIC function without a declared subsystem keeps 0000:0000, as on real
// hardware, rather than taking a GPU's NVIDIA default.
func TestStageSysfs_NICWithoutSubsystemKeepsZeros(t *testing.T) {
	h := testHost(t)
	state := nicState()
	state.NICs.Functions[0].Subsystem = nicstate.PCIID{}
	require.NoError(t, stageSysfs(h, state, true, nil))

	for _, name := range []string{"subsystem_vendor", "subsystem_device"} {
		got, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, "0002:03:00.0", name))
		require.NoError(t, err)
		require.Equal(t, "0x0000\n", string(got), name)
	}
}

// A NIC tree that doesn't fit shows on the simulator's readiness, which stays
// up, until a tree that fits clears it.
func TestSimulator_ReasonWhileNICsDoNotFit(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})
	state := nicState()
	state.NICs.Functions[0].Address = state.Devices[0].PCIBusID
	require.NoError(t, sim.Stage(t.Context(), state))
	require.Contains(t, sim.Reason(), "NIC PCI functions not rendered; the GPUs render without them: ")

	require.NoError(t, sim.Stage(t.Context(), nicState()))
	require.Empty(t, sim.Reason())
}

// An address the GPUs' tree holds without an identity can't be claimed by a
// NIC function too.
func TestWithNICs_AddressWithoutIdentityIsTaken(t *testing.T) {
	t.Parallel()
	topo := &pcisysfs.PCIeTopology{RootComplexes: []pcisysfs.RootComplex{
		{ID: "pci0000:00", Devices: []string{"0000:07:00.0", "0000:09:00.0"}},
	}}
	ids := map[string]pcisysfs.PCI{"0000:07:00.0": {BusID: "0000:07:00.0"}}
	nics := nicState().NICs
	nics.Functions[0].Address, nics.Functions[0].RootComplex = "0000:09:00.0", "pci0000:00"

	_, _, err := withNICs(topo, ids, &nics, func(agent.RootComplex) string { return "" })
	require.ErrorContains(t, err, "claimed twice")
}

// A GPU the NIC state places in another root complex than the GPUs' tree
// does fails the NIC tree, rather than getting a parent in that other one.
func TestWithNICs_GPUInAnotherRootComplex(t *testing.T) {
	t.Parallel()
	topo := &pcisysfs.PCIeTopology{RootComplexes: []pcisysfs.RootComplex{
		{ID: "pci0000:00", Devices: []string{"0000:07:00.0"}},
	}}
	ids := map[string]pcisysfs.PCI{"0000:07:00.0": {BusID: "0000:07:00.0"}}
	nics := nicState().NICs
	nics.GPUs = []nicstate.GPU{{Index: 0, Address: "0000:07:00.0", RootComplex: "pci0002:00"}}

	_, _, err := withNICs(topo, ids, &nics, func(agent.RootComplex) string { return "" })
	require.ErrorContains(t, err, "is not in pci0002:00")
}

// A NIC function whose parent sits in another domain fails the NIC tree, and
// the GPUs render alone.
func TestStageSysfs_NICParentInAnotherDomainFailsOpen(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})
	state := nicState()
	state.NICs.Functions[0].Parent = state.Devices[0].PCIBusID
	require.NoError(t, sim.Stage(t.Context(), state))
	require.Contains(t, sim.Reason(), "is not a function of")

	entries, err := os.ReadDir(h.RootPath(pcisysfs.PCIDevicesRelPath))
	require.NoError(t, err)
	require.Len(t, entries, len(state.Devices))
	class, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, strings.ToLower(state.Devices[0].PCIBusID), "class"))
	require.NoError(t, err)
	require.Equal(t, "0x030200\n", string(class), "the GPU renders")
	require.NoDirExists(t, h.RootPath(pcisysfs.PCIDevicesRelPath, "0002:03:00.0"))
}

// With no GPU tree, nothing serves a PCI tree, so the NIC functions render
// none.
func TestStageSysfs_NICsWithoutGPUsRenderNoTree(t *testing.T) {
	h := testHost(t)
	state := nicState()
	state.Devices = nil
	state.NodeShape.Topology = agent.PCIeTopology{}
	require.NoError(t, stageSysfs(h, state, true, nil))

	_, err := os.ReadDir(h.RootPath(pcisysfs.PCIDevicesRelPath))
	require.True(t, os.IsNotExist(err), "no PCI tree: %v", err)
}

// A root complex only NICs use takes its NUMA node from the first function in
// it whose node is known, and stays unknown (-1), with no local CPUs, when no
// function's is: one declared on no node (-1) listed first doesn't leave the
// others beside it without local CPUs. Each function keeps its own numa_node.
// The test host has 4 cores per node, so node 0 is CPUs 0-3 and node 1 is 4-7.
func TestStageSysfs_NICOnlyRootComplexTakesFirstKnownNUMANode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		nodes []int32
		// cpus is each function's local_cpulist by its position: "" means no
		// file, and "-" not checked. A real kernel shows a function on no node
		// every online CPU, while renderLocality gives it its root complex's
		// CPUs, or none when the root complex's node is unknown too: a known
		// gap. The all-unknown case pins today's rendering, so the root
		// complex's node stays -1 rather than defaulting to 0.
		cpus []string
	}{
		{"unknown first", []int32{-1, 1}, []string{"-", "4-7"}},
		{"first known wins", []int32{-1, 0, 1}, []string{"-", "0-3", "0-3"}},
		{"all unknown", []int32{-1, -1}, []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := testHost(t)
			state := nicState()
			state.NodeShape.Topology.CoresPerNUMA = 4
			fns := make([]nicstate.Function, 0, len(tc.nodes))
			for i, n := range tc.nodes {
				f := state.NICs.Functions[0]
				f.Address, f.NUMANode = fmt.Sprintf("0002:%02x:00.0", 3+i), n
				fns = append(fns, f)
			}
			state.NICs.Functions = fns
			require.NoError(t, stageSysfs(h, state, true, nil))

			for i, f := range fns {
				got, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, f.Address, "numa_node"))
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("%d\n", f.NUMANode), string(got), "%s keeps its own node", f.Address)
				cpuList := h.RootPath(pcisysfs.PCIDevicesRelPath, f.Address, "local_cpulist")
				switch tc.cpus[i] {
				case "-":
				case "":
					require.NoFileExists(t, cpuList, "%s: a root complex on no node has no local CPUs", f.Address)
				default:
					cpus, err := os.ReadFile(cpuList)
					require.NoError(t, err)
					require.Equal(t, tc.cpus[i]+"\n", string(cpus), "%s: the root complex's CPUs", f.Address)
				}
			}
		})
	}
}

// A NIC function keeps its own NUMA node in a GPU's root complex: one
// declared on no node reads -1, not the GPU's node.
func TestStageSysfs_NICKeepsItsOwnNUMANodeInGPURootComplex(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	state := nicState()
	f := &state.NICs.Functions[0]
	f.Address, f.RootComplex, f.NUMANode = "0000:09:00.0", "pci0000:00", -1
	require.NoError(t, stageSysfs(h, state, true, nil))

	got, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, "0000:09:00.0", "numa_node"))
	require.NoError(t, err)
	require.Equal(t, "-1\n", string(got))
	gpu, err := os.ReadFile(h.RootPath(pcisysfs.PCIDevicesRelPath, "0000:07:00.0", "numa_node"))
	require.NoError(t, err)
	require.Equal(t, "0\n", string(gpu), "the GPU keeps the root complex's node")
}

// A NIC tree that doesn't fit is logged once, not on every reconcile, and
// again only when it changes or fits again.
func TestNICLog_LogsOncePerChange(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	var l nicLog
	l.report(errors.New("a"))
	l.report(errors.New("a"))
	require.Equal(t, 1, logs.FilterMessage("NIC PCI functions not rendered; the GPUs render without them").Len())
	l.report(errors.New("b"))
	require.Equal(t, 2, logs.FilterMessage("NIC PCI functions not rendered; the GPUs render without them").Len())
	l.report(nil)
	l.report(nil)
	require.Equal(t, 1, logs.FilterMessage("NIC PCI functions rendered again").Len())
}

// With the InfiniBand tier off, the RDMA devices and the IPoIB netdevs the
// InfiniBand driver makes go; the Ethernet netdevs stay.
func TestEntriesOf_RDMAOffKeepsEthernetNetdevsOnly(t *testing.T) {
	nics := &nicstate.NICs{
		Devices: []nicstate.RDMADevice{{Name: "mlx5_0", Function: "0000:01:00.0"}},
		Netdevs: []nicstate.Netdev{
			{Name: "ibp1s0", Function: "0000:01:00.0", LinkLayer: nicstate.LinkLayerInfiniBand},
			{Name: "enp2s0np0", Function: "0000:02:00.0", LinkLayer: nicstate.LinkLayerEthernet},
		},
	}
	require.Same(t, nics, entriesOf(nics, false))
	got := entriesOf(nics, true)
	require.Empty(t, got.Devices)
	require.Equal(t, []nicstate.Netdev{nics.Netdevs[1]}, got.Netdevs)
	require.Nil(t, entriesOf(nil, true))
}

// The RDMA devices pcibus renders are those whose function is in the tree;
// the error names the rest, and a node off its NIC slots places none.
func TestPlacedRDMADevices(t *testing.T) {
	h := testHost(t)
	state := nicState()
	state.NICs.Devices = []nicstate.RDMADevice{
		{Name: "mlx5_0", Function: "0002:03:00.0"},
		{Name: "mlx5_1", Function: "0002:09:00.0"}, // no such function
	}
	placed, err := PlacedRDMADevices(h, state)
	require.ErrorContains(t, err, "mlx5_1")
	require.Equal(t, state.NICs.Devices[:1], placed)

	state.NICs.Devices = state.NICs.Devices[:1]
	placed, err = PlacedRDMADevices(h, state)
	require.NoError(t, err)
	require.Len(t, placed, 1)

	state.RDMASource = agent.RDMASourceLegacy
	placed, err = PlacedRDMADevices(h, state)
	require.NoError(t, err)
	require.Empty(t, placed)
}
