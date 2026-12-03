// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// hostSysConfig serves the host /sys view on a node whose agent installed the
// procfs hook under a temporary overlay root.
func hostSysConfig(t *testing.T) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.HostOverlayPath = t.TempDir()
	cfg.NodeNetworkSurfaces = true
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("hook"), 0o755))
	serving, err := procfshook.DescribeBinary(binary)
	require.NoError(t, err)
	require.NoError(t, procfshook.WriteServing(procfshook.ServingPath(cfg.HostOverlayPath), serving))
	return cfg
}

var hostSys = Mount{Source: "/sys", Destination: "/host/sys", Type: "bind", Options: []string{"rbind", "ro"}}

func TestHostSysSelectionRule(t *testing.T) {
	t.Parallel()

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
			cfg := hostSysConfig(t)
			cfg.HostOverlayPath = "/var/lib/nvml-mock"
			cfg.NodeNetworkSurfaces = tc.gate
			sel, _, skipped := decide(withDefaults(cfg), Container{Namespace: tc.ns, PodLabels: tc.labels, Mounts: tc.mounts})
			require.Equal(t, tc.want, !skipped && sel.hostSys)
		})
	}
}

func TestHostSysGetsTheProcfsHookAndNothingElse(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t)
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
			cfg := hostSysConfig(t)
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
	cfg := hostSysConfig(t)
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
	cfg := hostSysConfig(t)
	cfg.NodeSysfsPath = t.TempDir()
	require.NoError(t, os.MkdirAll(syslayer.Dir(cfg.HostOverlayPath), 0o755))
	require.NoError(t, os.WriteFile(syslayer.ReadyPath(cfg.HostOverlayPath), nil, 0o644))
	for _, port := range []string{"enp3s0f0np0", "enp3s0f1np1"} {
		dir := syslayer.PortDir(cfg.HostOverlayPath, port)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Symlink("../../../pci0003:00/0003:03:00.0", filepath.Join(dir, syslayer.DeviceLinkName)))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.NodeSysfsPath, syslayer.NetRelPath, "enp3s0f0np0"), 0o755))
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
		{Source: "/sys/devices/virtual", Destination: "/host/sys/devices/virtual", Type: "bind",
			Options: []string{"rbind", "rprivate", "ro", "nosuid", "nodev", "noexec"}},
		overlay("devices/virtual/net/enp3s0f0np0", "/sys/devices/virtual/net/enp3s0f0np0", "/host/sys/devices/virtual/net/enp3s0f0np0"),
		overlay("bus/pci/devices", "/sys/bus/pci/devices", "/host/sys/bus/pci/devices"),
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
	require.Len(t, destinations, 8)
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
	require.Len(t, adjustment.Mounts, 4, "only the private mount at /host/sys")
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
	require.Len(t, adjustment.Mounts, 3, "devices, devices/virtual and bus/pci/devices; no port")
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
	require.Len(t, adjustment.Mounts, 3, "devices, devices/virtual and bus/pci/devices; no port")
}
