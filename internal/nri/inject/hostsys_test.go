// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// hostSysConfig serves the host /sys view on a node whose agent installed the
// procfs hook under a temporary overlay root.
func hostSysConfig(t *testing.T, selectors string) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.HostOverlayPath = t.TempDir()
	cfg.NodeNetworkSurfaces = true
	parsed, err := ParseHostSysPodSelectors(selectors)
	require.NoError(t, err)
	cfg.HostSysPodSelectors = parsed
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("hook"), 0o755))
	serving, err := procfshook.DescribeBinary(binary)
	require.NoError(t, err)
	require.NoError(t, procfshook.WriteServing(procfshook.ServingPath(cfg.HostOverlayPath), serving))
	cfg.BootIDPath = filepath.Join(t.TempDir(), "boot_id")
	require.NoError(t, os.WriteFile(cfg.BootIDPath, []byte(thisBoot+"\n"), 0o644))
	cfg.OwnSysfsPath = t.TempDir()
	for _, entry := range []string{"system/node", "virtual/net"} {
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, "devices", entry), 0o755))
	}
	return cfg
}

// Synthetic boot IDs: the node's current boot and an earlier one.
const (
	thisBoot    = "11111111-2222-3333-4444-555555555555"
	anotherBoot = "66666666-7777-8888-9999-000000000000"
)

var hostSys = Mount{Source: "/sys", Destination: "/host/sys", Type: "bind", Options: []string{"rbind", "ro"}}

func TestHostSysSelectionRule(t *testing.T) {
	t.Parallel()

	const selectors = `[
		{"matchLabels": {"app.kubernetes.io/name": "node-inventory"}},
		{"matchLabels": {"app": "nfd", "role": "worker"}},
		{"matchExpressions": [{"key": "tier", "operator": "In", "values": ["node-daemons"]}]}
	]`
	ownSysfs := Mount{Source: "sysfs", Destination: "/sys", Type: "sysfs"}
	mokkaRoot := Mount{Source: "/var/lib/nvml-mock", Destination: "/var/lib/nvml-mock", Type: "bind"}
	labeled := map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}

	for _, tc := range []struct {
		name   string
		ns     string
		labels map[string]string
		mounts []Mount
		gate   bool
		want   bool
	}{
		{"label and hostPath /sys", "default", labeled, []Mount{ownSysfs, hostSys}, true, true},
		{"label without hostPath /sys", "default", labeled, []Mount{ownSysfs}, true, false},
		{"label set to false", "default", map[string]string{"nvml-mock.nvidia.com/host-sys": "false"}, []Mount{hostSys}, true, false},
		{"label set to TRUE", "default", map[string]string{"nvml-mock.nvidia.com/host-sys": "TRUE"}, []Mount{hostSys}, true, true},
		{"selector and hostPath /sys", "inventory", map[string]string{"app.kubernetes.io/name": "node-inventory"}, []Mount{hostSys}, true, true},
		{"selector without hostPath /sys", "inventory", map[string]string{"app.kubernetes.io/name": "node-inventory"}, nil, true, false},
		{"every key of a selector", "nfd", map[string]string{"app": "nfd", "role": "worker"}, []Mount{hostSys}, true, true},
		{"part of a selector", "nfd", map[string]string{"app": "nfd", "role": "master"}, []Mount{hostSys}, true, false},
		{"selector match with the label set to false", "nfd", map[string]string{"app": "nfd", "role": "worker", "nvml-mock.nvidia.com/host-sys": "false"}, []Mount{hostSys}, true, false},
		{"selector match with the label set to FALSE", "nfd", map[string]string{"app": "nfd", "role": "worker", "nvml-mock.nvidia.com/host-sys": "FALSE"}, []Mount{hostSys}, true, false},
		{"selector match with another label value", "nfd", map[string]string{"app": "nfd", "role": "worker", "nvml-mock.nvidia.com/host-sys": "maybe"}, []Mount{hostSys}, true, true},
		{"a selector's key with another value", "inventory", map[string]string{"app.kubernetes.io/name": "node-exporter"}, []Mount{hostSys}, true, false},
		{"selector expression", "monitoring", map[string]string{"tier": "node-daemons"}, []Mount{hostSys}, true, true},
		{"hostPath /sys alone", "monitoring", map[string]string{"app": "node-exporter"}, []Mount{hostSys}, true, false},
		{"hostPath /sys at /sys", "default", labeled, []Mount{{Source: "/sys", Destination: "/sys", Type: "bind"}}, true, true},
		{"a subdirectory of /sys", "default", labeled, []Mount{{Source: "/sys/class/net", Destination: "/host/net", Type: "bind"}}, true, false},
		{"a sysfs mount whose source reads /sys", "default", labeled, []Mount{{Source: "/sys", Destination: "/host/sys", Type: "sysfs"}}, true, false},
		{"Mokka's own pod", "default", labeled, []Mount{hostSys, mokkaRoot}, true, false},
		{"kube-system", "kube-system", labeled, []Mount{hostSys}, true, false},
		{"gate off", "default", labeled, []Mount{hostSys}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := hostSysConfig(t, selectors)
			cfg.HostOverlayPath = "/var/lib/nvml-mock"
			cfg.NodeNetworkSurfaces = tc.gate
			sel, _, skipped := decide(withDefaults(cfg), Container{Namespace: tc.ns, PodLabels: tc.labels, Mounts: tc.mounts})
			require.Equal(t, tc.want, !skipped && sel.hostSys)
		})
	}
}

func TestHostSysGetsTheProcfsHookAndNothingElse(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, "")
	container := Container{Name: "broker", Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts, "no driver overlay, and no merged /sys until the agent marks the layer ready")
	require.Empty(t, adjustment.Env)
	require.Empty(t, adjustment.Devices)
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	require.Equal(t, []Hook{{
		Path: binary,
		Args: []string{
			binary,
			"--source=" + filepath.Join(cfg.HostOverlayPath, "driver/proc/driver"),
			"--reports=" + filepath.Join(cfg.HostOverlayPath, "procfs-hook/runs"),
			"--deadline=2s",
			"--wait=1.5s",
		},
		Timeout: procfshook.Timeout,
	}}, adjustment.Hooks)
	require.Less(t, procfshook.Wait, procfshook.Deadline)
	require.Less(t, procfshook.Deadline, procfshook.Timeout, "the hook gives up before the runtime kills it")
}

// A node that serves no /proc/driver says no by the agent's marker: a node
// without NIC slots has none, and one that just stopped serving withdrew it
// while the binary stays for hooks already handed to the runtime. A hook the
// runtime cannot run would fail the container, so a missing or truncated
// binary, or a marker that does not say what was installed, says no too.
func TestNoHookWhereTheNodeServesNone(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	for name, breakIt := range map[string]func(t *testing.T, root string){
		"no marker": func(t *testing.T, root string) { require.NoError(t, os.Remove(procfshook.ServingPath(root))) },
		"no binary": func(t *testing.T, root string) { require.NoError(t, os.Remove(procfshook.BinaryPath(root))) },
		"truncated binary": func(t *testing.T, root string) {
			require.NoError(t, os.Truncate(procfshook.BinaryPath(root), 2))
		},
		"marker from before it recorded the binary": func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(procfshook.ServingPath(root), nil, 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := hostSysConfig(t, "")
			breakIt(t, cfg.HostOverlayPath)

			adjustment, ok := Adjust(cfg, container)
			require.True(t, ok)
			require.Empty(t, adjustment.Hooks)
		})
	}
}

// A container selected for the host /sys view alone is decided without the
// staging gate, so a node daemon created while the agent restages its GPUs
// is still served. One that also asks for the overlay waits as before.
func TestHostSysAloneIsNotGated(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, "")
	daemon := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	require.False(t, Gated(cfg, daemon))

	daemon.PodAnnotations = map[string]string{"nvml-mock.nvidia.com/devices": "true"}
	require.True(t, Gated(cfg, daemon))
}

// mergedSysConfig is a node whose agent has made the sysfs layer ready, with
// one live port, enp3s0f0np0, and one, enp3s0f1np1, whose interface is gone.
func mergedSysConfig(t *testing.T) Config {
	t.Helper()
	cfg := hostSysConfig(t, "")
	cfg.NodeSysfsPath = t.TempDir()
	require.NoError(t, os.MkdirAll(syslayer.Dir(cfg.HostOverlayPath), 0o755))
	require.NoError(t, os.WriteFile(syslayer.ReadyPath(cfg.HostOverlayPath), syslayer.ReadyMarker(thisBoot), 0o644))
	for _, port := range []string{"enp3s0f0np0", "enp3s0f1np1"} {
		dir := syslayer.PortDir(cfg.HostOverlayPath, port)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Symlink("../../../pci0003:00/0003:03:00.0", filepath.Join(dir, syslayer.DeviceLinkName)))
	}
	nodePort(t, cfg, "enp3s0f0np0")
	return cfg
}

func TestHostSysGetsTheMergedSys(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	layer := syslayer.Dir(cfg.HostOverlayPath)
	container := Container{Namespace: "topograph", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	ro := []string{"ro", "nosuid", "nodev", "noexec"}
	overlay := func(rel, node, dest string) Mount {
		return Mount{Source: "overlay", Destination: dest, Type: "overlay",
			Options: append(append([]string(nil), ro...), "lowerdir="+filepath.Join(layer, rel)+":"+node)}
	}
	require.Equal(t, []Mount{
		overlay("devices", "/sys/devices", "/host/sys/devices"),
		{Source: "/sys/devices/system", Destination: "/host/sys/devices/system", Type: "bind",
			Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}},
		{Source: "/sys/devices/virtual", Destination: "/host/sys/devices/virtual", Type: "bind",
			Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}},
		overlay("devices/virtual/net/enp3s0f0np0", "/sys/devices/virtual/net/enp3s0f0np0", "/host/sys/devices/virtual/net/enp3s0f0np0"),
		overlay("bus/pci/devices", "/sys/bus/pci/devices", "/host/sys/bus/pci/devices"),
		overlay("bus/pci/drivers", "/sys/bus/pci/drivers", "/host/sys/bus/pci/drivers"),
	}, adjustment.Mounts, "a port whose interface is gone has no mount point, so it is not served")
	require.Len(t, adjustment.Hooks, 1, "and /proc/driver, under the same rule")
}

// Each hostPath /sys of the container gets the view.
func TestEveryHostSysMountGetsTheMergedSys(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	second := Mount{Source: "/sys", Destination: "/sys", Type: "bind", Options: []string{"rbind", "ro"}}
	container := Container{Namespace: "default", Mounts: []Mount{hostSys, second},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	destinations := make([]string, 0, len(adjustment.Mounts))
	for _, m := range adjustment.Mounts {
		destinations = append(destinations, m.Destination)
	}
	require.Contains(t, destinations, "/host/sys/bus/pci/devices")
	require.Contains(t, destinations, "/sys/bus/pci/devices")
	require.Contains(t, destinations, "/sys/bus/pci/drivers")
	require.Len(t, destinations, 12)
}

// Every top-level entry of the node's /sys/devices is bound back over the
// devices overlay, so a host device the kernel removes and re-creates reads
// through a bind, not a cached overlay lookup; only the simulated root
// complexes stay behind the overlay. A node entry named like a simulated root
// complex stays merged. virtual is bound back even where the layer has it for
// its ports, and is the only one bound back if either /sys/devices cannot be
// listed.
func TestEveryHostEntryOfDevicesIsBoundBack(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	binds := func(mounts []Mount) []string {
		var dests []string
		for _, m := range mounts {
			if m.Type == "bind" && strings.HasPrefix(m.Source, "/sys/devices/") {
				require.Equal(t, strings.Replace(m.Source, "/sys/", "/host/sys/", 1), m.Destination)
				dests = append(dests, m.Destination)
			}
		}
		return dests
	}

	cfg := mergedSysConfig(t)
	for _, entry := range []string{"platform", "pci0000:00", "pci0003:00", "software"} {
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, "devices", entry), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), "devices", "pci0003:00"), 0o755))
	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Equal(t, []string{
		"/host/sys/devices/pci0000:00",
		"/host/sys/devices/platform",
		"/host/sys/devices/software",
		"/host/sys/devices/system",
		"/host/sys/devices/virtual",
	}, binds(adjustment.Mounts), "every node entry but pci0003:00, which the layer simulates")

	cfg = mergedSysConfig(t)
	require.NoError(t, os.RemoveAll(filepath.Join(cfg.OwnSysfsPath, "devices")))
	adjustment, ok = Adjust(cfg, container)
	require.True(t, ok)
	require.Equal(t, []string{"/host/sys/devices/virtual"}, binds(adjustment.Mounts), "the node's entries cannot be listed")

	cfg = mergedSysConfig(t)
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, "devices", "pci0000:00"), 0o755))
	layerDevices := filepath.Join(syslayer.Dir(cfg.HostOverlayPath), "devices")
	require.NoError(t, os.RemoveAll(layerDevices))
	require.NoError(t, os.WriteFile(layerDevices, nil, 0o644))
	adjustment, ok = Adjust(cfg, container)
	require.True(t, ok)
	require.Equal(t, []string{"/host/sys/devices/system", "/host/sys/devices/virtual"}, binds(adjustment.Mounts),
		"the layer's entries cannot be listed: system keeps its bind")

	cfg = mergedSysConfig(t)
	nodeDevices := filepath.Join(cfg.OwnSysfsPath, "devices")
	require.NoError(t, os.MkdirAll(filepath.Join(nodeDevices, "pci0000:00"), 0o755))
	require.NoError(t, os.Chmod(nodeDevices, 0o311))
	t.Cleanup(func() { _ = os.Chmod(nodeDevices, 0o755) })
	if _, err := os.ReadDir(nodeDevices); err == nil {
		t.Log("skipping the unreadable node listing: this user reads a 0311 directory")
	} else {
		adjustment, ok = Adjust(cfg, container)
		require.True(t, ok)
		require.Equal(t, []string{"/host/sys/devices/system", "/host/sys/devices/virtual"}, binds(adjustment.Mounts),
			"the node's entries cannot be listed: system keeps its bind")
	}

	cfg = mergedSysConfig(t)
	require.NoError(t, os.RemoveAll(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.VirtualRelPath)))
	adjustment, ok = Adjust(cfg, container)
	require.True(t, ok)
	require.Equal(t, []string{"/host/sys/devices/system", "/host/sys/devices/virtual"}, binds(adjustment.Mounts),
		"virtual is bound back once where the layer has no virtual of its own")
}

// The node agent's NUMA simulator mounts its tree at the node's
// devices/system/node; the bind of system is recursive, so it carries that
// mount, and there is no separate bind for it.
func TestTheNUMATreeComesWithTheSystemBind(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	var system []Mount
	for _, m := range adjustment.Mounts {
		require.NotEqual(t, "/host/sys/devices/system/node", m.Destination)
		if m.Destination == "/host/sys/devices/system" {
			system = append(system, m)
		}
	}
	require.Len(t, system, 1, "system is bound back once")
	require.Equal(t, "/sys/devices/system", system[0].Source)
	require.Equal(t, "bind", system[0].Type)
	require.Contains(t, system[0].Options, "rbind")
}

// A mount made under a /sys shared with the node (mountPropagation
// Bidirectional) would cover the node's own /sys, so that one keeps the
// node's; /proc/driver is a hook in the container's namespace, and stays.
func TestNoMergedSysUnderAMountSharedWithTheNode(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	shared := Mount{Source: "/sys", Destination: "/sys", Type: "bind", Options: []string{"rbind", "rshared", "rw"}}
	container := Container{Namespace: "default", Mounts: []Mount{hostSys, shared},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Len(t, adjustment.Mounts, 6, "only the private mount at /host/sys")
	for _, m := range adjustment.Mounts {
		require.Contains(t, m.Destination, "/host/sys/")
	}
	require.Len(t, adjustment.Hooks, 1)
}

// The agent writes the marker only once the kernel has accepted sysfs as an
// overlay lower layer: a mount the runtime rejects fails the container.
// Without the node's /sys the plugin cannot check a port's interface, so it
// serves no port.
func TestMergedSysNeedsTheMarkerAndPortsTheNodesSys(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	cfg := mergedSysConfig(t)
	require.NoError(t, os.Remove(syslayer.ReadyPath(cfg.HostOverlayPath)))
	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts)

	cfg = mergedSysConfig(t)
	cfg.NodeSysfsPath = ""
	adjustment, ok = Adjust(cfg, container)
	require.True(t, ok)
	require.Len(t, adjustment.Mounts, 5, "devices, the system and virtual binds, bus/pci/devices and bus/pci/drivers; no port")
}

// A marker left from another boot, or by an agent that wrote no boot ID,
// says nothing about the running kernel, which may refuse sysfs as an
// overlay lower layer; neither does a boot ID the plugin cannot read.
func TestMergedSysNeedsAMarkerFromThisBoot(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	for _, tc := range []struct {
		name   string
		marker []byte
	}{
		{"a marker from another boot", syslayer.ReadyMarker(anotherBoot)},
		{"an empty marker", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := mergedSysConfig(t)
			require.NoError(t, os.WriteFile(syslayer.ReadyPath(cfg.HostOverlayPath), tc.marker, 0o644))
			adjustment, ok := Adjust(cfg, container)
			require.True(t, ok)
			require.Empty(t, adjustment.Mounts)
			require.Len(t, adjustment.Hooks, 1, "/proc/driver does not depend on the layer")
		})
	}

	cfg := mergedSysConfig(t)
	require.NoError(t, os.Remove(cfg.BootIDPath))
	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts, "no boot ID to compare")
}

// A port directory without its device link, such as one the agent is still
// filling, is not served: the overlay would hide the kernel's entry and show
// no device in its place.
func TestNoPortWithoutItsDeviceLink(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	require.NoError(t, os.Remove(filepath.Join(syslayer.PortDir(cfg.HostOverlayPath, "enp3s0f0np0"), syslayer.DeviceLinkName)))
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Len(t, adjustment.Mounts, 5, "devices, the system and virtual binds, bus/pci/devices and bus/pci/drivers; no port")
}

// A port name goes into an overlay's lowerdir= option, where a comma would
// start the next option, so a port named so is not served even when its
// directory, device link and kernel entry are all there.
func TestNoPortWhoseNameSplitsTheMountOptions(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	require.NoError(t, os.Remove(filepath.Join(syslayer.PortDir(cfg.HostOverlayPath, "enp3s0f0np0"), syslayer.DeviceLinkName)))
	dir := syslayer.PortDir(cfg.HostOverlayPath, "a,b")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink("../../../pci0003:00/0003:03:00.0", filepath.Join(dir, syslayer.DeviceLinkName)))
	nodePort(t, cfg, "a,b")
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Len(t, adjustment.Mounts, 5, "no port")
	for _, m := range adjustment.Mounts {
		require.NotContains(t, m.Destination, "a,b")
	}
}

// nodePort makes the node's interface for a simulated port, with the alias
// netdev gives it.
func nodePort(t *testing.T, cfg Config, name string) {
	t.Helper()
	dir := filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, syslayer.AliasName), []byte(syslayer.PortAlias+"\n"), 0o644))
}

// While the agent is down, another link can take a port's name. Its kernel
// entry is not the port's, so the plugin mounts nothing over it.
func TestNoPortOverAnotherLinkWithItsName(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, "enp3s0f1np1"), 0o755))
	require.Equal(t, []string{"enp3s0f0np0"}, livePorts(cfg))
	nodePort(t, cfg, "enp3s0f1np1")
	require.Equal(t, []string{"enp3s0f0np0", "enp3s0f1np1"}, livePorts(cfg), "the same name with netdev's alias is the port")
}

// An RDMA class is stacked over the node's own class directory where the
// node has one and the layer has simulated entries in it, the simulated
// entries on top so one named like the node's wins.
func TestTheRDMAClassOverTheNodesOwn(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	nodeClass(t, cfg, syslayer.ClassInfinibandRelPath, "net")
	require.NoError(t, os.MkdirAll(filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.ClassInfinibandRelPath), 0o755))
	require.Empty(t, classMounts(t, cfg), "no simulated RDMA devices to add")

	simulatedClass(t, cfg, syslayer.ClassInfinibandRelPath, "mlx5_0", "../../devices/pci0003:00/0003:03:00.0/infiniband/mlx5_0")
	require.Equal(t, []Mount{{Source: "overlay", Destination: "/host/sys/class/infiniband", Type: "overlay",
		Options: []string{"ro", "nosuid", "nodev", "noexec",
			"lowerdir=" + filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.ClassInfinibandRelPath) + ":/sys/class/infiniband"}}},
		classMounts(t, cfg), "the simulated devices on top, so one named like the node's wins")

	nodeClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath)
	verbs := simulatedClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath, "uverbs0", "../../devices/pci0003:00/0003:03:00.0/infiniband_verbs/uverbs0")
	mounts := classMounts(t, cfg)
	require.Len(t, mounts, 2)
	require.Equal(t, "/host/sys/class/infiniband_verbs", mounts[1].Destination)
	require.Contains(t, mounts[1].Options, "lowerdir="+verbs+":/sys/class/infiniband_verbs")
}

// A node whose kernel lacks an RDMA class the layer has entries in, such as
// Docker Desktop's without ib_core, has no mount point for that class, so
// the layer's class directory goes over /sys/class itself. Each of the
// node's own classes is bound back as it is, so none of its entries goes
// stale behind the overlay, and a class with an overlay of its own, such as
// class/net, gets that instead of a bind. The RDMA class the node lacks is
// bound from the layer above the overlay, so entries the agent removes and
// puts back show as they are. Without a listing of the node's classes, the
// container gets no overlay of /sys/class at all.
func TestTheWholeClassWhereTheNodeLacksAnRDMAClass(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	layer := syslayer.Dir(cfg.HostOverlayPath)
	simulatedClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath, "uverbs0", "../../devices/pci0003:00/0003:03:00.0/infiniband_verbs/uverbs0")
	require.Empty(t, classMounts(t, cfg), "the node's classes cannot be listed")
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, syslayer.ClassRelPath), 0o755))
	require.Empty(t, classMounts(t, cfg), "the node's /sys/class lists no class")

	nodeClass(t, cfg, syslayer.ClassInfinibandRelPath, "net", "block")
	simulatedClass(t, cfg, syslayer.ClassInfinibandRelPath, "mlx5_0", "../../devices/pci0003:00/0003:03:00.0/infiniband/mlx5_0")
	bind := func(class string) Mount {
		return Mount{Source: "/sys/class/" + class, Destination: "/host/sys/class/" + class, Type: "bind",
			Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}
	}
	ro := []string{"ro", "nosuid", "nodev", "noexec"}
	require.Equal(t, []Mount{
		{Source: "overlay", Destination: "/host/sys/class", Type: "overlay",
			Options: append(append([]string(nil), ro...), "lowerdir="+filepath.Join(layer, syslayer.ClassRelPath)+":/sys/class")},
		bind("block"), bind("net"),
		{Source: filepath.Join(layer, syslayer.ClassInfinibandVerbsRelPath), Destination: "/host/sys/class/infiniband_verbs", Type: "bind",
			Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}},
		{Source: "overlay", Destination: "/host/sys/class/infiniband", Type: "overlay",
			Options: append(append([]string(nil), ro...), "lowerdir="+filepath.Join(layer, syslayer.ClassInfinibandRelPath)+":/sys/class/infiniband")},
	}, classMounts(t, cfg))

	nodeClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath)
	for _, m := range classMounts(t, cfg) {
		require.NotEqual(t, "/host/sys/class", m.Destination, "once the node has every class, each is stacked on its own")
	}
}

// A missing character device fault can empty a class the node lacks, as when
// it takes the only device's uverbs entry. The class stays bound while another
// class keeps the overlay of /sys/class, so a container created during the
// fault sees the entry once the fault clears.
func TestAnRDMAClassTheNodeLacksStaysBoundWhileEmpty(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	layer := syslayer.Dir(cfg.HostOverlayPath)
	nodeClass(t, cfg, "net")
	simulatedClass(t, cfg, syslayer.ClassInfinibandRelPath, "mlx5_0", "../../devices/pci0003:00/0003:03:00.0/infiniband/mlx5_0")
	require.NoError(t, os.MkdirAll(filepath.Join(layer, syslayer.ClassInfinibandVerbsRelPath), 0o755))

	mounts := classMounts(t, cfg)
	dests := make([]string, 0, len(mounts))
	for _, m := range mounts {
		dests = append(dests, m.Destination)
		if m.Destination == "/host/sys/class/infiniband_verbs" {
			require.Equal(t, filepath.Join(layer, syslayer.ClassInfinibandVerbsRelPath), m.Source)
			require.Equal(t, "bind", m.Type)
		}
	}
	require.Equal(t, []string{"/host/sys/class", "/host/sys/class/net", "/host/sys/class/infiniband", "/host/sys/class/infiniband_verbs"}, dests)

	require.NoError(t, os.Remove(filepath.Join(layer, syslayer.ClassInfinibandRelPath, "mlx5_0")))
	require.Empty(t, classMounts(t, cfg), "with no simulated entry in any class the node lacks, nothing is mounted")
}

// A class the node has keeps the node's own bind when the layer's copy of it
// is empty, as infiniband_mad is on a node with ib_umad but not ib_uverbs and
// a profile with umad off: the layer's empty directory is never bound on top,
// which would hide the node's own entries.
func TestAnRDMAClassTheNodeHasIsNeverBoundFromAnEmptyLayer(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	layer := syslayer.Dir(cfg.HostOverlayPath)
	nodeClass(t, cfg, syslayer.ClassInfinibandRelPath, syslayer.ClassInfinibandMADRelPath)
	simulatedClass(t, cfg, syslayer.ClassInfinibandRelPath, "mlx5_0", "../../devices/pci0003:00/0003:03:00.0/infiniband/mlx5_0")
	simulatedClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath, "uverbs0", "../../devices/pci0003:00/0003:03:00.0/infiniband_verbs/uverbs0")
	require.NoError(t, os.MkdirAll(filepath.Join(layer, syslayer.ClassInfinibandMADRelPath), 0o755))

	var mad []Mount
	for _, m := range classMounts(t, cfg) {
		if m.Destination == "/host/sys/class/infiniband_mad" {
			mad = append(mad, m)
		}
	}
	require.Equal(t, []Mount{{Source: "/sys/class/infiniband_mad", Destination: "/host/sys/class/infiniband_mad", Type: "bind",
		Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}}, mad)
}

// classMounts are the mounts a selected container gets under its /sys/class.
func classMounts(t *testing.T, cfg Config) []Mount {
	t.Helper()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	var mounts []Mount
	for _, m := range adjustment.Mounts {
		if m.Destination == "/host/sys/class" || strings.HasPrefix(m.Destination, "/host/sys/class/") {
			mounts = append(mounts, m)
		}
	}
	return mounts
}

// nodeClass gives the plugin's own /sys, which lists the node's classes,
// each of classes.
func nodeClass(t *testing.T, cfg Config, classes ...string) {
	t.Helper()
	for _, class := range classes {
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, syslayer.ClassRelPath, filepath.Base(class)), 0o755))
	}
}

// simulatedClass puts a class link into the layer's class directory rel and
// returns that directory.
func simulatedClass(t *testing.T, cfg Config, rel, name, target string) string {
	t.Helper()
	dir := filepath.Join(syslayer.Dir(cfg.HostOverlayPath), rel)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	return dir
}

// class/net is stacked over the node's so each simulated port's class link
// leads into its NIC function, with the node's own links below. It needs a
// link in the layer, but no port on the node: a port's link must be there
// before its interface comes back, as after an agent restart. A link of the
// node's own that took a port's name keeps class/net the node's. Like the
// rest of the merged /sys, it needs the gate and the agent's marker, which a
// node without NIC slots never writes.
func TestClassNetWhereTheLayerHasALink(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "dranet", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	classNetMounts := func(cfg Config) []Mount {
		adjustment, ok := Adjust(cfg, container)
		require.Equal(t, cfg.NodeNetworkSurfaces, ok, "with the gate off the container is not selected")
		var mounts []Mount
		for _, m := range adjustment.Mounts {
			if m.Destination == "/host/sys/class/net" {
				mounts = append(mounts, m)
			}
		}
		return mounts
	}
	setup := func(t *testing.T) Config {
		t.Helper()
		cfg := mergedSysConfig(t)
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, syslayer.ClassNetRelPath), 0o755))
		dir := filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.ClassNetRelPath)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		return cfg
	}
	link := func(t *testing.T, cfg Config) {
		t.Helper()
		require.NoError(t, os.Symlink("../../devices/pci0003:00/0003:03:00.0/net/enp3s0f0np0",
			filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.ClassNetRelPath, "enp3s0f0np0")))
	}

	cfg := setup(t)
	require.Empty(t, classNetMounts(cfg), "no class link to add")

	link(t, cfg)
	require.Equal(t, []Mount{{Source: "overlay", Destination: "/host/sys/class/net", Type: "overlay",
		Options: []string{"ro", "nosuid", "nodev", "noexec",
			"lowerdir=" + filepath.Join(syslayer.Dir(cfg.HostOverlayPath), syslayer.ClassNetRelPath) + ":/sys/class/net"}}},
		classNetMounts(cfg), "the ports' links on top, the node's below")
	simulatedClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath, "uverbs0", "../../devices/pci0003:00/0003:03:00.0/infiniband_verbs/uverbs0")
	require.Len(t, classNetMounts(cfg), 1, "under an overlay of the whole class, class/net gets its overlay and no bind")

	cfg = setup(t)
	link(t, cfg)
	require.NoError(t, os.RemoveAll(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, "enp3s0f0np0")))
	require.Len(t, classNetMounts(cfg), 1, "no port is on the node, and its link is there before it is")

	cfg = setup(t)
	link(t, cfg)
	require.NoError(t, os.Remove(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, "enp3s0f0np0", syslayer.AliasName)))
	require.Empty(t, classNetMounts(cfg), "a link that is not the port holds its name, and the port's link would hide it")

	cfg = setup(t)
	link(t, cfg)
	cfg.NodeNetworkSurfaces = false
	require.Empty(t, classNetMounts(cfg), "the gate is off")

	cfg = setup(t)
	link(t, cfg)
	require.NoError(t, os.Remove(syslayer.ReadyPath(cfg.HostOverlayPath)))
	require.Empty(t, classNetMounts(cfg), "no marker, as on a node without NIC slots")
}

// A container given per-port mounts records each port's interface index, so
// the plugin can tell once netdev re-creates the port under it.
func TestStampsTheServedPortsInterfaceIndexes(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	nodePort(t, cfg, "enp3s0f1np1")
	ifindex := func(port, index string) {
		require.NoError(t, os.WriteFile(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, port, "ifindex"), []byte(index+"\n"), 0o644))
	}
	ifindex("enp3s0f0np0", "38")
	ifindex("enp3s0f1np1", "39")
	container := Container{Namespace: "topograph", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	value := adjustment.Annotations[HostSysPortsAnnotation]
	require.Equal(t, "enp3s0f0np0=38,enp3s0f1np1=39", value)
	require.Equal(t, map[string]string{"enp3s0f0np0": "38", "enp3s0f1np1": "39"}, ParsePorts(value))
}

// A container that gets no per-port mount carries no record.
func TestNoPortRecordWithoutPorts(t *testing.T) {
	t.Parallel()
	cfg := mergedSysConfig(t)
	cfg.NodeSysfsPath = t.TempDir()
	container := Container{Namespace: "topograph", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.NotContains(t, adjustment.Annotations, HostSysPortsAnnotation)
}

// A selector that does not parse, that would select nearly every pod, or
// that carries a field the selector type doesn't have is ignored and named;
// the others still apply.
func TestParseHostSysPodSelectorsIgnoresWhatDoesNotParse(t *testing.T) {
	t.Parallel()
	const good = `{"matchLabels": {"app": "nfd"}}`
	for _, bad := range []string{
		`{}`,
		`{"matchLabels": {}}`,
		`{"matchExpressions": [{"key": "a", "operator": "Bogus"}]}`,
		`{"matchExpressions": [{"key": "nobody", "operator": "DoesNotExist"}]}`,
		`{"matchExpressions": [{"key": "app", "operator": "NotIn", "values": ["x"]}]}`,
		`{"matchLabels": {"app": "nfd"}, "matchExpresions": [{"key": "role", "operator": "In", "values": ["worker"]}]}`,
		`{"matchLabels": {"app": "nfd"}, "matchExpressions": "x"}`,
		`{"matchLabels": {"bad key!": "x"}}`,
		`"not a selector"`,
	} {
		selectors, err := ParseHostSysPodSelectors(`[` + bad + `, ` + good + `]`)
		require.ErrorContains(t, err, "host /sys pod selector 0 "+bad, bad)
		require.Len(t, selectors, 1, bad)
		require.Equal(t, "app=nfd", selectors[0].String())
	}
	selectors, err := ParseHostSysPodSelectors(`[{"matchExpressions": [{"key": "tier", "operator": "Exists"}, {"key": "app", "operator": "NotIn", "values": ["x"]}]}]`)
	require.NoError(t, err, "a negative term beside a positive one is bounded")
	require.Len(t, selectors, 1)
	selectors, err = ParseHostSysPodSelectors(`{"matchLabels": {"app": "nfd"}}`)
	require.Error(t, err, "a single object is not a list")
	require.Empty(t, selectors)
	selectors, err = ParseHostSysPodSelectors("  ")
	require.NoError(t, err)
	require.Empty(t, selectors)
}

// An ignored selector takes nothing else with it: a labelled pod is still
// selected, and so is one the remaining selector matches.
func TestIgnoredPodSelectorKeepsTheOtherOptIns(t *testing.T) {
	t.Parallel()
	selectors, err := ParseHostSysPodSelectors(`[{"matchLabels": {}}, {"matchLabels": {"app": "nfd"}}]`)
	require.Error(t, err)
	cfg := DefaultConfig()
	cfg.HostOverlayPath = "/var/lib/nvml-mock"
	cfg.NodeNetworkSurfaces = true
	cfg.HostSysPodSelectors = selectors
	for name, labels := range map[string]map[string]string{
		"labelled": {"nvml-mock.nvidia.com/host-sys": "true"},
		"matched":  {"app": "nfd"},
	} {
		sel, _, skipped := decide(withDefaults(cfg), Container{Namespace: "default", PodLabels: labels, Mounts: []Mount{hostSys}})
		require.True(t, !skipped && sel.hostSys, name)
	}
}

// A selected container that mounts the node's /dev/infiniband, as dranet
// does, sees the node agent's RDMA device files there instead, read-only,
// so a device found through the merged /sys/class never resolves to a file
// of the node's own. Only on a node whose RDMA devices come from its NIC
// slots and that stages the files, only for a hostPath of /dev/infiniband,
// and never into a mount shared with the node.
func TestSelectedContainersGetTheSimulatedRDMADeviceFiles(t *testing.T) {
	t.Parallel()
	devIB := Mount{Source: "/dev/infiniband", Destination: "/dev/infiniband", Type: "bind", Options: []string{"rbind", "rslave", "rw"}}
	devMounts := func(cfg Config, mounts ...Mount) []Mount {
		t.Helper()
		container := Container{Namespace: "dranet", Mounts: append([]Mount{hostSys}, mounts...),
			PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
		adjustment, ok := Adjust(cfg, container)
		require.True(t, ok)
		var out []Mount
		for _, m := range adjustment.Mounts {
			if strings.HasPrefix(m.Destination, "/dev/") {
				out = append(out, m)
			}
		}
		return out
	}
	cfg := mergedSysConfig(t)
	files := filepath.Join(cfg.HostOverlayPath, ibroot.DevRelPath)
	require.NoError(t, os.MkdirAll(files, 0o755))
	require.Empty(t, devMounts(cfg, devIB), "a node on the legacy path keeps its tree elsewhere")

	require.NoError(t, os.WriteFile(filepath.Join(cfg.HostOverlayPath, ibroot.File), []byte(ibroot.NICSlots+"\n"), 0o644))
	require.Equal(t, []Mount{{Source: files, Destination: "/dev/infiniband", Type: "bind",
		Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}}, devMounts(cfg, devIB))
	require.Empty(t, devMounts(cfg), "a container without the node's /dev/infiniband gets none")
	require.Empty(t, devMounts(cfg, Mount{Source: "/dev/infiniband/uverbs0", Destination: "/dev/infiniband/uverbs0", Type: "bind"}))
	require.Empty(t, devMounts(cfg, Mount{Source: "/dev/infiniband", Destination: "/dev/infiniband", Type: "tmpfs"}),
		"a mount of /dev/infiniband that is not a bind of the node's gets none")
	shared := devIB
	shared.Options = []string{"rbind", "rshared"}
	require.Empty(t, devMounts(cfg, shared), "a mount under a shared one would reach the node")
	sharedSys := Container{Namespace: "dranet", Mounts: []Mount{{Source: "/sys", Destination: "/host/sys", Type: "bind", Options: []string{"rbind", "rshared", "ro"}}, devIB},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	adjustment, ok := Adjust(cfg, sharedSys)
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts, "a container that keeps the node's /sys keeps the node's device files too")

	// A privileged container's spec carries each of the node's own device
	// files, which the runtime makes after the mounts: one the bind has is
	// left as it is, one it lacks would fail the container in the read-only
	// bind, so without a placeholder for it that container keeps the node's.
	require.NoError(t, os.WriteFile(filepath.Join(files, "uverbs0"), nil, 0o644))
	privileged := Container{Namespace: "dranet", Mounts: []Mount{hostSys, devIB},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"},
		IncomingDevices: []RuntimeDevice{
			{Path: "/dev/infiniband/uverbs0", Type: "c", Major: 231, Minor: 192},
			{Path: "/dev/infiniband", Type: "c", Major: 1, Minor: 1},
			{Path: "/dev/infiniband1", Type: "c", Major: 1, Minor: 2},
			{Path: "/dev/null", Type: "c", Major: 1, Minor: 3},
		}}
	adjustment, ok = Adjust(cfg, privileged)
	require.True(t, ok)
	require.Contains(t, adjustment.Mounts, Mount{Source: files, Destination: "/dev/infiniband", Type: "bind",
		Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}, "a device file the bind has is no clash")
	privileged.IncomingDevices = append(privileged.IncomingDevices, RuntimeDevice{Path: "/dev/infiniband/umad0", Type: "c", Major: 231, Minor: 0})
	adjustment, ok = Adjust(cfg, privileged)
	require.True(t, ok)
	for _, m := range adjustment.Mounts {
		require.NotEqual(t, "/dev/infiniband", m.Destination, "a device file the bind lacks keeps the node's directory")
	}
	require.NoError(t, os.Remove(filepath.Join(files, "uverbs0")))

	require.NoError(t, os.Remove(files))
	require.Empty(t, devMounts(cfg, devIB), "a node that stages no files leaves the container the node's")

	unselected := Container{Namespace: "dranet", Mounts: []Mount{hostSys, devIB}}
	adjustment, _ = Adjust(cfg, unselected)
	require.Empty(t, adjustment.Mounts, "only for a container that gets the merged /sys")
}

// A privileged container whose spec lists a node device file the
// simulation lacks gets the bind once the node agent has a placeholder for
// it: the plugin asks for exactly the lacking names, below the mount, and
// checks the directory afterwards. An agent that refuses, says yes but
// makes none, or isn't asked leaves the container the node's files.
func TestPrivilegedContainersGetPlaceholdersForTheNodesOwnRDMADeviceFiles(t *testing.T) {
	t.Parallel()
	devIB := Mount{Source: "/dev/infiniband", Destination: "/dev/infiniband", Type: "bind", Options: []string{"rbind", "rslave", "rw"}}
	bind := Mount{Destination: "/dev/infiniband", Type: "bind", Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}}
	cfg := mergedSysConfig(t)
	files := filepath.Join(cfg.HostOverlayPath, ibroot.DevRelPath)
	bind.Source = files
	require.NoError(t, os.MkdirAll(files, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.HostOverlayPath, ibroot.File), []byte(ibroot.NICSlots+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(files, "uverbs0"), nil, 0o644))
	privileged := Container{Namespace: "dranet", Mounts: []Mount{hostSys, devIB},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"},
		IncomingDevices: []RuntimeDevice{
			{Path: "/dev/infiniband/uverbs0", Type: "c", Major: 231, Minor: 192},
			{Path: "/dev/infiniband/umad0", Type: "c", Major: 231, Minor: 0},
			{Path: "/dev/infiniband/issm0", Type: "c", Major: 231, Minor: 64},
			{Path: "/dev/null", Type: "c", Major: 1, Minor: 3},
		}}
	served := func(cfg Config) bool {
		t.Helper()
		adjustment, ok := Adjust(cfg, privileged)
		require.True(t, ok)
		return slices.ContainsFunc(adjustment.Mounts, func(m Mount) bool {
			return m.Source == bind.Source && m.Destination == bind.Destination && slices.Equal(m.Options, bind.Options)
		})
	}

	var asked [][]string
	cfg.RDMAPlaceholders = func(names []string) error {
		asked = append(asked, names)
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(files, name), nil, 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	require.True(t, served(cfg), "with placeholders for the node's files, the container gets the bind")
	require.Equal(t, [][]string{{"umad0", "issm0"}}, asked)
	require.True(t, served(cfg))
	require.Len(t, asked, 1, "placeholders already there need no request")

	for _, name := range []string{"umad0", "issm0"} {
		require.NoError(t, os.Remove(filepath.Join(files, name)))
	}
	cfg.RDMAPlaceholders = func([]string) error { return errors.New("this node stages no RDMA device files") }
	require.False(t, served(cfg), "an agent that refuses leaves the container the node's files")
	cfg.RDMAPlaceholders = func([]string) error { return nil }
	require.False(t, served(cfg), "an agent that makes too few leaves the container the node's files")
	cfg.RDMAPlaceholders = nil
	require.False(t, served(cfg), "without an agent to ask, the container keeps the node's files")
}

// hostDevIB is a hostPath volume of the node's /dev/infiniband, as dranet's
// chart mounts it.
var hostDevIB = Mount{Source: "/dev/infiniband", Destination: "/dev/infiniband", Type: "bind", Options: []string{"rbind", "rslave", "rw"}}

// rdmaClassNode is a node on its NIC slots that stages the RDMA device files
// and simulates an RDMA device in each class. It has infiniband and
// infiniband_verbs but no infiniband_mad, so the layer's MAD class also
// brings the overlay of /sys/class as a whole. It returns the staged files'
// directory.
func rdmaClassNode(t *testing.T) (Config, string) {
	t.Helper()
	cfg := mergedSysConfig(t)
	nodeClass(t, cfg, syslayer.ClassInfinibandRelPath, syslayer.ClassInfinibandVerbsRelPath, "net")
	simulatedClass(t, cfg, syslayer.ClassInfinibandRelPath, "mlx5_0", "../../devices/pci0003:00/0003:03:00.0/infiniband/mlx5_0")
	simulatedClass(t, cfg, syslayer.ClassInfinibandVerbsRelPath, "uverbs0", "../../devices/pci0003:00/0003:03:00.0/infiniband_verbs/uverbs0")
	simulatedClass(t, cfg, syslayer.ClassInfinibandMADRelPath, "umad0", "../../devices/pci0003:00/0003:03:00.0/infiniband_mad/umad0")
	require.NoError(t, os.WriteFile(filepath.Join(cfg.HostOverlayPath, ibroot.File), []byte(ibroot.NICSlots+"\n"), 0o644))
	files := filepath.Join(cfg.HostOverlayPath, ibroot.DevRelPath)
	require.NoError(t, os.MkdirAll(files, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(files, "uverbs0"), nil, 0o644))
	return cfg, files
}

// rdmaDaemon is a selected dranet container with a hostPath /sys and mounts.
func rdmaDaemon(mounts ...Mount) Container {
	return Container{Namespace: "dranet", Mounts: append([]Mount{hostSys}, mounts...),
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
}

// On a node that simulates RDMA devices, a container that would keep any of
// the node's RDMA device files gets no merged /sys at all. dranet finds a
// device's name through the simulated function's infiniband directory or
// the RDMA classes, then hands a pod rdma_cm and the files the node's class
// entries name, so with the node's files a simulated mlx5_0 would resolve to
// a cloud VM's own mlx5_0 and uverbs0. Each way the container keeps the
// node's files counts: a device file the bind can't hold, a node without
// staged files or whose RDMA devices don't come from its NIC slots, a mount
// shared with the node, the node's whole /dev at /dev, and the node's files
// in a privileged container's spec outside any hostPath /dev/infiniband. An unprivileged container
// without a hostPath /dev/infiniband sees none of the node's files and keeps
// the merged /sys.
func TestNoMergedSysWhereTheContainerKeepsTheNodesRDMADeviceFiles(t *testing.T) {
	t.Parallel()
	// served returns the RDMA class mounts the container gets, whether it
	// gets the device-file bind, and whether it gets the merged devices.
	served := func(t *testing.T, cfg Config, container Container) (classes []string, bound, devices bool) {
		t.Helper()
		adjustment, ok := Adjust(cfg, container)
		require.True(t, ok)
		for _, m := range adjustment.Mounts {
			switch {
			case m.Destination == "/host/sys/class" || strings.HasPrefix(m.Destination, "/host/sys/class/infiniband"):
				classes = append(classes, m.Destination)
			case m.Destination == "/dev/infiniband":
				bound = true
			case m.Destination == "/host/sys/devices":
				devices = true
			}
		}
		return classes, bound, devices
	}
	allClasses := []string{"/host/sys/class", "/host/sys/class/infiniband_mad", "/host/sys/class/infiniband", "/host/sys/class/infiniband_verbs"}
	nodeUverbs := RuntimeDevice{Path: "/dev/infiniband/uverbs0", Type: "c", Major: 231, Minor: 192}

	t.Run("bound", func(t *testing.T) {
		t.Parallel()
		cfg, _ := rdmaClassNode(t)
		classes, bound, devices := served(t, cfg, rdmaDaemon(hostDevIB))
		require.True(t, bound)
		require.True(t, devices)
		require.Equal(t, allClasses, classes, "with the simulated files, the merged /sys")
		classes, _, devices = served(t, cfg, rdmaDaemon(
			Mount{Source: "/dev", Destination: "/host/dev", Type: "bind", Options: []string{"rbind", "rslave"}},
			Mount{Source: "/", Destination: "/host/root", Type: "bind", Options: []string{"rbind", "rslave"}}))
		require.True(t, devices, "the node's /dev elsewhere leaves /dev/infiniband the container's")
		require.Equal(t, allClasses, classes)
		_, bound, devices = served(t, cfg, rdmaDaemon(Mount{Source: "/dev", Destination: "/dev", Type: "bind", Options: []string{"rbind", "rslave"}}, hostDevIB))
		require.True(t, bound, "a bind over /dev/infiniband covers the node's /dev below it")
		require.True(t, devices)
		classes, bound, devices = served(t, cfg, rdmaDaemon())
		require.False(t, bound)
		require.True(t, devices)
		require.Equal(t, allClasses, classes, "no hostPath /dev/infiniband and no device in the spec: no node file to pair with")
		privileged := rdmaDaemon(hostDevIB)
		privileged.IncomingDevices = []RuntimeDevice{nodeUverbs}
		_, bound, devices = served(t, cfg, privileged)
		require.True(t, bound, "a node file the simulation has is covered by the bind")
		require.True(t, devices)
		_, bound, devices = served(t, cfg, rdmaDaemon(hostDevIB,
			Mount{Source: "/dev/infiniband/uverbs0", Destination: "/host/uverbs0", Type: "bind", Options: []string{"rbind", "rslave"}}))
		require.True(t, bound, "a node device file outside /dev/infiniband is not where a consumer looks")
		require.True(t, devices)
	})

	skipped := map[string]func(t *testing.T, cfg Config, files string) Container{
		"a device file the bind lacks": func(_ *testing.T, _ Config, _ string) Container {
			c := rdmaDaemon(hostDevIB)
			c.IncomingDevices = []RuntimeDevice{{Path: "/dev/infiniband/umad1", Type: "c", Major: 231, Minor: 1}}
			return c
		},
		"no staged files": func(t *testing.T, _ Config, files string) Container {
			require.NoError(t, os.RemoveAll(files))
			return rdmaDaemon(hostDevIB)
		},
		"staged files not a directory": func(t *testing.T, _ Config, files string) Container {
			require.NoError(t, os.RemoveAll(files))
			require.NoError(t, os.WriteFile(files, nil, 0o644))
			return rdmaDaemon(hostDevIB)
		},
		"a legacy RDMA source": func(t *testing.T, cfg Config, _ string) Container {
			require.NoError(t, os.WriteFile(filepath.Join(cfg.HostOverlayPath, ibroot.File), []byte(ibroot.Legacy+"\n"), 0o644))
			return rdmaDaemon(hostDevIB)
		},
		"a mount shared with the node": func(_ *testing.T, _ Config, _ string) Container {
			shared := hostDevIB
			shared.Options = []string{"rbind", "rshared"}
			return rdmaDaemon(shared)
		},
		"one of two mounts shared with the node": func(_ *testing.T, _ Config, _ string) Container {
			shared := Mount{Source: "/dev/infiniband", Destination: "/host/dev/infiniband", Type: "bind", Options: []string{"rbind", "rshared"}}
			return rdmaDaemon(hostDevIB, shared)
		},
		"the node's /dev at /dev": func(_ *testing.T, _ Config, _ string) Container {
			return rdmaDaemon(Mount{Source: "/dev", Destination: "/dev", Type: "bind", Options: []string{"rbind", "rslave"}})
		},
		"a hostPath of one of the node's device files": func(_ *testing.T, _ Config, _ string) Container {
			return rdmaDaemon(Mount{Source: "/dev/infiniband/uverbs0", Destination: "/dev/infiniband/uverbs0", Type: "bind", Options: []string{"rbind", "rslave"}})
		},
		"a node device file over the bind": func(_ *testing.T, _ Config, _ string) Container {
			return rdmaDaemon(hostDevIB, Mount{Source: "/dev/infiniband/uverbs0/", Destination: "/dev/infiniband/uverbs0", Type: "bind", Options: []string{"rbind", "rslave"}})
		},
		"a node device file under a bind elsewhere": func(_ *testing.T, _ Config, _ string) Container {
			return rdmaDaemon(Mount{Source: "/dev/infiniband", Destination: "/host/dev/infiniband", Type: "bind", Options: []string{"rbind", "rslave"}},
				Mount{Source: "/dev/infiniband/uverbs0", Destination: "/host/dev/infiniband/uverbs0", Type: "bind", Options: []string{"rbind", "rslave"}})
		},
		"a privileged container without the hostPath": func(_ *testing.T, _ Config, _ string) Container {
			c := rdmaDaemon()
			c.IncomingDevices = []RuntimeDevice{nodeUverbs}
			return c
		},
		"a privileged container with the hostPath elsewhere": func(_ *testing.T, _ Config, _ string) Container {
			c := rdmaDaemon(Mount{Source: "/dev/infiniband", Destination: "/host/dev/infiniband", Type: "bind", Options: []string{"rbind", "rslave"}})
			c.IncomingDevices = []RuntimeDevice{nodeUverbs}
			return c
		},
	}
	for name, skip := range skipped {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, files := rdmaClassNode(t)
			classes, bound, devices := served(t, cfg, skip(t, cfg, files))
			require.False(t, bound, "the container keeps the node's device files")
			require.Empty(t, classes, "so it keeps the node's RDMA classes")
			require.False(t, devices, "and the node's whole /sys, where the simulated functions list their RDMA devices too")
		})
	}

	t.Run("a node simulating no RDMA device", func(t *testing.T) {
		t.Parallel()
		cfg := mergedSysConfig(t)
		c := rdmaDaemon(hostDevIB)
		c.IncomingDevices = []RuntimeDevice{nodeUverbs}
		_, bound, devices := served(t, cfg, c)
		require.False(t, bound)
		require.True(t, devices, "no simulated RDMA device to pair with the node's files")
	})
}

// A container that keeps the node's /sys for its RDMA device files is
// reported with a warning naming why. One on a node that simulates no RDMA
// device keeps the merged /sys and gets none. Not parallel: the recorder
// replaces the global logger.
func TestAWarningNamesWhyTheContainerKeepsTheNodesSys(t *testing.T) {
	cfg, files := rdmaClassNode(t)
	require.NoError(t, os.RemoveAll(files))
	recorder := captureWarnings(t)
	_, ok := Adjust(cfg, rdmaDaemon(hostDevIB))
	require.True(t, ok)
	got := recorder.captured()
	require.Len(t, got, 1)
	require.Contains(t, got[0].Message, "it reads the node's /sys")
	require.Contains(t, got[0].Attrs["error"], "this node has no staged RDMA device files")
	require.Equal(t, "dranet", got[0].Attrs["namespace"])

	legacy := mergedSysConfig(t)
	_, ok = Adjust(legacy, rdmaDaemon(hostDevIB))
	require.True(t, ok)
	require.Len(t, recorder.captured(), 1, "no simulated RDMA device, no warning")
}
