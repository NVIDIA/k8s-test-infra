// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/mountview"
)

const (
	hostFn     = "0000:05:00.0"
	hostTarget = "../../../devices/pci0000:00/0000:00:1c.0/0000:05:00.0"
)

// fakeHostSys writes a node /sys with one function below pci0000:00 and
// returns its path and the files it holds, relative to it.
func fakeHostSys(t *testing.T) (string, []string) {
	t.Helper()
	sys := filepath.Join(t.TempDir(), "sys")
	fn := filepath.Join(sys, "devices/pci0000:00/0000:00:1c.0", hostFn)
	files := map[string]string{
		filepath.Join(fn, "vendor"):                      "0x15b3\n",
		filepath.Join(fn, "infiniband/mlx5_0/node_guid"): "0000:0000:0000:0001\n",
	}
	rels := make([]string, 0, len(files))
	for path, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		rel, err := filepath.Rel(sys, path)
		require.NoError(t, err)
		rels = append(rels, rel)
	}
	return sys, rels
}

func requireHostIntact(t *testing.T, sys string, files []string) {
	t.Helper()
	for _, f := range files {
		require.FileExists(t, filepath.Join(sys, f))
	}
}

func gpuTopology() *PCIeTopology {
	return &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0008:00", Devices: []string{"0008:06:00.0"}}}}
}

// A host link shows the node's function through the tree, and render,
// re-render, a render without it and Clear never touch the node's /sys.
func TestRender_HostLinkLeavesTheHostIntact(t *testing.T) {
	t.Parallel()
	sys, files := fakeHostSys(t)
	root := t.TempDir()
	o := Options{
		Topology:    gpuTopology(),
		OverlayRoot: root,
		KernelFiles: true,
		HostLinks:   []HostLink{{Address: hostFn, Target: hostTarget}},
		HostSys:     sys,
	}

	for range 2 {
		require.NoError(t, Render(o))
		target, err := os.Readlink(filepath.Join(root, SysDevicesRelPath, "pci0000:00"))
		require.NoError(t, err)
		require.Equal(t, filepath.Join(sys, "devices/pci0000:00"), target)
		target, err = os.Readlink(filepath.Join(root, PCIDevicesRelPath, hostFn))
		require.NoError(t, err)
		require.Equal(t, hostTarget, target)
		vendor, err := os.ReadFile(filepath.Join(root, PCIDevicesRelPath, hostFn, "vendor"))
		require.NoError(t, err)
		require.Equal(t, "0x15b3\n", string(vendor), "read through the tree from the node's /sys")
		require.FileExists(t, filepath.Join(root, PCIDevicesRelPath, "0008:06:00.0", "vendor"))
		require.Equal(t, map[string]bool{"pci0000:00": true}, LinkedRoots(root))
		requireHostIntact(t, sys, files)
	}

	o.HostLinks = nil
	require.NoError(t, Render(o))
	require.NoFileExists(t, filepath.Join(root, PCIDevicesRelPath, hostFn))
	_, err := os.Lstat(filepath.Join(root, SysDevicesRelPath, "pci0000:00"))
	require.ErrorIs(t, err, os.ErrNotExist)
	requireHostIntact(t, sys, files)

	o.HostLinks = []HostLink{{Address: hostFn, Target: hostTarget}}
	require.NoError(t, Render(o))
	require.NoError(t, Clear(root))
	require.Empty(t, LinkedRoots(root))
	requireHostIntact(t, sys, files)
}

// A container served the tree, as the CRI spec mounts it over /sys/devices
// and /sys/bus/pci/devices, reads a host function through the node's own
// /sys/devices at HostSysMountPath, and a simulated one from the tree. Linked
// to /sys instead, the host root points at itself there.
func TestRender_HostLinkResolvesInAServedContainer(t *testing.T) {
	t.Parallel()
	sys, _ := fakeHostSys(t)
	view := func(root string) mountview.View {
		return mountview.View{
			{Container: "/sys/devices", Host: filepath.Join(root, SysDevicesRelPath)},
			{Container: "/sys/bus/pci/devices", Host: filepath.Join(root, PCIDevicesRelPath)},
			{Container: HostSysMountPath + "/devices", Host: filepath.Join(sys, "devices")},
		}
	}
	render := func(hostSys string) mountview.View {
		root := t.TempDir()
		require.NoError(t, Render(Options{
			Topology: gpuTopology(), OverlayRoot: root, KernelFiles: true, HostSys: hostSys,
			HostLinks: []HostLink{{Address: hostFn, Target: hostTarget}},
		}))
		return view(root)
	}

	v := render(HostSysMountPath)
	vendor, err := v.ReadFile("/sys/bus/pci/devices/" + hostFn + "/vendor")
	require.NoError(t, err)
	require.Equal(t, "0x15b3\n", string(vendor))
	guid, err := v.ReadFile("/sys/devices/pci0000:00/0000:00:1c.0/" + hostFn + "/infiniband/mlx5_0/node_guid")
	require.NoError(t, err)
	require.Equal(t, "0000:0000:0000:0001\n", string(guid))
	vendor, err = v.ReadFile("/sys/bus/pci/devices/0008:06:00.0/vendor")
	require.NoError(t, err)
	require.Equal(t, "0x10de\n", string(vendor))

	_, err = render("/sys").ReadFile("/sys/bus/pci/devices/" + hostFn + "/vendor")
	require.ErrorIs(t, err, mountview.ErrLoop)
}

// A host function below a platform device, as on an arm64 VM, links the
// tree's platform entry to the node's; a render without the link removes
// it and leaves the node's alone.
func TestRender_PlatformHostRootGoesWithItsLink(t *testing.T) {
	t.Parallel()
	sys := filepath.Join(t.TempDir(), "sys")
	const target = "../../../devices/platform/40000000.pci/pci0000:00/0000:00:1c.0/" + hostFn
	vendor := filepath.Join(sys, "devices/platform/40000000.pci/pci0000:00/0000:00:1c.0", hostFn, "vendor")
	require.NoError(t, os.MkdirAll(filepath.Dir(vendor), 0o755))
	require.NoError(t, os.WriteFile(vendor, []byte("0x15b3\n"), 0o644))
	root := t.TempDir()
	o := Options{
		Topology: gpuTopology(), OverlayRoot: root, KernelFiles: true, HostSys: sys,
		HostLinks: []HostLink{{Address: hostFn, Target: target}},
	}
	require.NoError(t, Render(o))
	require.Equal(t, map[string]bool{"platform": true}, LinkedRoots(root))

	o.HostLinks = nil
	require.NoError(t, Render(o))
	_, err := os.Lstat(filepath.Join(root, SysDevicesRelPath, "platform"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.FileExists(t, vendor)
}

// A host link whose root complex the topology renders itself is left out:
// its target would land in the simulated tree.
func TestRender_HostLinkIntoARenderedRootIsLeftOut(t *testing.T) {
	t.Parallel()
	sys, _ := fakeHostSys(t)
	root := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:07:00.0"}}}}
	require.NoError(t, Render(Options{
		Topology: topo, OverlayRoot: root, HostSys: sys,
		HostLinks: []HostLink{{Address: hostFn, Target: hostTarget}},
	}))
	info, err := os.Lstat(filepath.Join(root, SysDevicesRelPath, "pci0000:00"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.NoFileExists(t, filepath.Join(root, PCIDevicesRelPath, hostFn))
	require.Empty(t, LinkedRoots(root))
}

// A root complex the node rendered before is replaced by the link once the
// topology no longer renders it and a host link needs it.
func TestRender_HostLinkReplacesAStaleRootComplex(t *testing.T) {
	t.Parallel()
	sys, files := fakeHostSys(t)
	root := t.TempDir()
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:07:00.0"}}}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: root}))

	require.NoError(t, Render(Options{
		Topology: gpuTopology(), OverlayRoot: root, HostSys: sys,
		HostLinks: []HostLink{{Address: hostFn, Target: hostTarget}},
	}))
	require.Equal(t, map[string]bool{"pci0000:00": true}, LinkedRoots(root))
	require.NoFileExists(t, filepath.Join(root, PCIDevicesRelPath, "0000:07:00.0"))
	requireHostIntact(t, sys, files)
}

// Once the topology renders a root complex a host link held, the link goes
// and the simulated root complex takes its place; the node's own is left
// alone.
func TestRender_RenderedRootComplexReplacesAHostLink(t *testing.T) {
	t.Parallel()
	sys, files := fakeHostSys(t)
	root := t.TempDir()
	require.NoError(t, Render(Options{
		Topology: gpuTopology(), OverlayRoot: root, HostSys: sys,
		HostLinks: []HostLink{{Address: hostFn, Target: hostTarget}},
	}))
	topo := &PCIeTopology{RootComplexes: []RootComplex{{ID: "pci0000:00", Devices: []string{"0000:07:00.0"}}}}
	require.NoError(t, Render(Options{Topology: topo, OverlayRoot: root, HostSys: sys}))
	info, err := os.Lstat(filepath.Join(root, SysDevicesRelPath, "pci0000:00"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.FileExists(t, filepath.Join(root, PCIDevicesRelPath, "0000:07:00.0", "vendor"))
	require.NoFileExists(t, filepath.Join(sys, "devices/pci0000:00/0000:07:00.0/vendor"))
	requireHostIntact(t, sys, files)
}

// A link a renderer didn't make, beside the root complexes, is left alone.
func TestRender_PruneLeavesForeignLinksAlone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	foreign := filepath.Join(root, SysDevicesRelPath, "virtual")
	require.NoError(t, os.MkdirAll(filepath.Dir(foreign), 0o755))
	require.NoError(t, os.Symlink("elsewhere", foreign))
	require.NoError(t, Render(Options{Topology: gpuTopology(), OverlayRoot: root}))
	_, err := os.Lstat(foreign)
	require.NoError(t, err)
}

func TestHostLinkRoot(t *testing.T) {
	t.Parallel()
	for target, want := range map[string]string{
		hostTarget: "pci0000:00",
		"../../../devices/platform/40000000.pci/pci0000:00/0000:00:01.0/0000:01:00.0": "platform",
		"../../../elsewhere/0000:01:00.0":                                             "",
	} {
		require.Equal(t, want, HostLink{Target: target}.Root(), target)
	}
}

// LinksIntoHost tells a lookup or class link into a linked root from one
// into the simulated tree.
func TestLinksIntoHost(t *testing.T) {
	t.Parallel()
	sys, _ := fakeHostSys(t)
	root := t.TempDir()
	require.NoError(t, Render(Options{
		Topology: gpuTopology(), OverlayRoot: root, HostSys: sys,
		HostLinks: []HostLink{{Address: hostFn, Target: hostTarget}},
	}))
	require.True(t, LinksIntoHost(root, filepath.Join(PCIDevicesRelPath, hostFn)))
	require.False(t, LinksIntoHost(root, filepath.Join(PCIDevicesRelPath, "0008:06:00.0")))
	require.False(t, LinksIntoHost(root, filepath.Join(PCIDevicesRelPath, "0000:09:00.0")), "no such entry")
	require.True(t, InLinkedRoot(root, "sys/devices/pci0000:00/0000:00:1c.0"))
	require.False(t, InLinkedRoot(root, "sys/devices/pci0008:00"))
	require.False(t, InLinkedRoot(root, "sys/class/infiniband"))
}
