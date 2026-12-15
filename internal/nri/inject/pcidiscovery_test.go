// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostSysTakesPrecedenceOverPCIDiscovery(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, `[{"matchLabels":{"app":"scan"}}]`)
	cfg.PCIDiscoveryPodSelectors = cfg.HostSysPodSelectors
	daemon := Container{PodLabels: map[string]string{"app": "scan"}, Mounts: []Mount{hostSys}}
	require.False(t, Gated(cfg, daemon), "a node daemon must still start while PCI discovery restages")
	got, ok := Adjust(cfg, daemon)
	require.True(t, ok)
	require.Len(t, got.Hooks, 1)
}

func TestPCIDiscovery(t *testing.T) {
	t.Parallel()

	cfg := hostSysConfig(t, "")
	cfg.NodeNetworkSurfaces = false
	consumer := Container{Name: "inventory", PodLabels: map[string]string{"app": "scan"}, Mounts: []Mount{{Source: "sysfs", Destination: "/sys", Type: "sysfs"}}}
	_, skipped := Skip(cfg, consumer)
	require.True(t, skipped)
	var err error
	cfg.PCIDiscoveryPodSelectors, err = ParseHostSysPodSelectors(`[{"matchLabels":{"app":"scan"}}]`)
	require.NoError(t, err)
	layer := filepath.Join(cfg.HostOverlayPath, "sys-layer")
	for _, rel := range []string{"devices/pci0000:00", "bus/pci/devices"} {
		require.NoError(t, os.MkdirAll(filepath.Join(layer, rel), 0o755))
	}
	for _, entry := range []string{"platform", "pci0000:00", "pci0000:80"} {
		require.NoError(t, os.MkdirAll(filepath.Join(cfg.OwnSysfsPath, "devices", entry), 0o755))
	}
	require.True(t, Gated(cfg, consumer))
	require.NoError(t, os.WriteFile(filepath.Join(layer, "ready"), []byte(thisBoot+"\n"), 0o644))
	_, ready := Adjust(cfg, consumer)
	require.False(t, ready, "network readiness alone must not enable PCI discovery")
	require.NoError(t, os.Remove(filepath.Join(layer, "ready")))
	for _, boot := range []string{anotherBoot, thisBoot} {
		require.NoError(t, os.WriteFile(filepath.Join(layer, "pci-ready"), []byte(boot+"\n"), 0o644))
		_, ok := Adjust(cfg, consumer)
		require.Equal(t, boot == thisBoot, ok)
	}
	got, ok := Adjust(cfg, consumer)
	require.True(t, ok)
	require.Equal(t, Adjustment{Mounts: []Mount{
		sysOverlay(filepath.Join(layer, "devices"), "/sys/devices", "/sys/devices"),
		sysBind("/sys/devices/pci0000:80", "/sys/devices/pci0000:80"),
		sysBind("/sys/devices/platform", "/sys/devices/platform"),
		sysBind("/sys/devices/system", "/sys/devices/system"),
		sysBind("/sys/devices/virtual", "/sys/devices/virtual"),
		sysOverlay(filepath.Join(layer, "bus/pci/devices"), "/sys/bus/pci/devices", "/sys/bus/pci/devices"),
	}}, got)

	sidecar := Container{Name: "sidecar", PodLabels: consumer.PodLabels}
	also, ok := Adjust(cfg, sidecar)
	require.True(t, ok)
	require.Equal(t, got, also)
	sidecar.PodAnnotations = map[string]string{cfg.DeviceAnnotation: "true"}
	combined, ok := Adjust(cfg, sidecar)
	require.True(t, ok)
	require.Subset(t, combined.Mounts, got.Mounts)
	require.NotEmpty(t, combined.Env)

	for _, other := range []Container{
		{Name: "gpus", PodLabels: map[string]string{"dra-driver-nvidia-gpu-component": "kubelet-plugin"}, Mounts: []Mount{{Source: filepath.Join(cfg.HostOverlayPath, "driver"), Destination: "/driver-root", Type: "bind"}}},
		{PodLabels: map[string]string{"app": "scan", cfg.HostSysLabel: "false"}},
		{PodLabels: consumer.PodLabels, Mounts: []Mount{{Destination: "/sys/devices/system/cpu", Type: "bind"}}},
		{PodLabels: consumer.PodLabels, Mounts: []Mount{{Destination: "/sys/", Source: "/sys", Type: "bind", Options: []string{"rshared"}}}},
		{PodLabels: consumer.PodLabels, Mounts: got.Mounts},
		{PodLabels: consumer.PodLabels, PodAnnotations: map[string]string{cfg.OptOutAnnotation: "false"}},
		{PodLabels: consumer.PodLabels, Namespace: "kube-system"},
	} {
		_, skipped := Skip(cfg, other)
		require.True(t, skipped, "%+v", other)
	}

	require.NoError(t, os.Remove(filepath.Join(layer, "pci-ready")))
	_, ok = Adjust(cfg, consumer)
	require.False(t, ok, "a partial PCI tree must not prevent container creation")
}
