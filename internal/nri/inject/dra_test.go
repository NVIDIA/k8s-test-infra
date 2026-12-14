// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDRAGPUPlugin(t *testing.T) {
	t.Parallel()

	cfg := hostSysConfig(t, "")
	cfg.NodeNetworkSurfaces = false
	root := Mount{Source: filepath.Join(cfg.HostOverlayPath, "driver"), Destination: "/driver-root", Type: "bind"}
	plugin := Container{Name: "gpus", PodLabels: map[string]string{"dra-driver-nvidia-gpu-component": "kubelet-plugin"}, Mounts: []Mount{root, {Source: "sysfs", Destination: "/sys", Type: "sysfs"}}}
	layer := filepath.Join(cfg.HostOverlayPath, "sys-layer")
	for _, rel := range []string{"devices/pci0000:00", "bus/pci/devices"} {
		require.NoError(t, os.MkdirAll(filepath.Join(layer, rel), 0o755))
	}
	for _, entry := range []string{"platform", "pci0000:00", "pci0000:80"} {
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, "devices", entry), 0o755))
	}
	require.True(t, Gated(cfg, plugin))
	require.NoError(t, os.WriteFile(filepath.Join(layer, "ready"), []byte(thisBoot+"\n"), 0o644))
	_, ready := Adjust(cfg, plugin)
	require.False(t, ready, "network readiness alone must not enable DRA")
	require.NoError(t, os.Remove(filepath.Join(layer, "ready")))
	for _, boot := range []string{anotherBoot, thisBoot} {
		require.NoError(t, os.WriteFile(filepath.Join(layer, "pci-ready"), []byte(boot+"\n"), 0o644))
		_, ok := Adjust(cfg, plugin)
		require.Equal(t, boot == thisBoot, ok)
	}
	got, ok := Adjust(cfg, plugin)
	require.True(t, ok)
	require.Equal(t, Adjustment{Mounts: []Mount{
		sysOverlay(filepath.Join(layer, "devices"), "/sys/devices", "/sys/devices"),
		sysBind("/sys/devices/pci0000:80", "/sys/devices/pci0000:80"),
		sysBind("/sys/devices/platform", "/sys/devices/platform"),
		sysBind("/sys/devices/system", "/sys/devices/system"),
		sysBind("/sys/devices/virtual", "/sys/devices/virtual"),
		sysOverlay(filepath.Join(layer, "bus/pci/devices"), "/sys/bus/pci/devices", "/sys/bus/pci/devices"),
	}}, got)

	for _, other := range []Container{
		{Name: "gpus", Mounts: plugin.Mounts},
		{Name: "compute-domains", PodLabels: plugin.PodLabels, Mounts: plugin.Mounts},
		{Name: "gpus", PodLabels: map[string]string{"dra-driver-nvidia-gpu-component": "kubelet-plugin", cfg.HostSysLabel: "false"}, Mounts: plugin.Mounts},
		{Name: "gpus", PodLabels: plugin.PodLabels, Mounts: []Mount{root, {Destination: "/sys/devices/system/cpu", Type: "bind"}}},
		{Name: "gpus", PodLabels: plugin.PodLabels, Mounts: []Mount{{Source: "/run/nvidia/driver", Destination: "/driver-root", Type: "bind"}}},
		{Name: "gpus", PodLabels: plugin.PodLabels, Mounts: []Mount{root, {Destination: "/sys/", Source: "/sys", Type: "bind", Options: []string{"rshared"}}}},
		{Name: "gpus", PodLabels: plugin.PodLabels, Mounts: append([]Mount{root}, got.Mounts...)},
		{Name: "gpus", PodLabels: plugin.PodLabels, Mounts: plugin.Mounts, PodAnnotations: map[string]string{cfg.OptOutAnnotation: "false"}},
	} {
		_, skipped := Skip(cfg, other)
		require.True(t, skipped, "%+v", other)
	}

	require.NoError(t, os.Remove(filepath.Join(layer, "pci-ready")))
	_, ok = Adjust(cfg, plugin)
	require.False(t, ok, "a partial PCI tree must not prevent container creation")
}
