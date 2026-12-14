// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// The GPU and ComputeDomain plugins share the driver root. Only the GPU
// plugin reads PCI sysfs. Leave explicit mounts (including passthrough's
// bidirectional /sys) and already adjusted containers alone.
func draGPUPlugin(cfg Config, container Container) bool {
	if container.Name != "gpus" || container.PodLabels["dra-driver-nvidia-gpu-component"] != "kubelet-plugin" {
		return false
	}
	if strings.EqualFold(container.PodLabels[cfg.HostSysLabel], "false") {
		return false
	}
	mockDriver := false
	for _, m := range container.Mounts {
		dest := filepath.Clean(m.Destination)
		if dest == "/driver-root" {
			mockDriver = m.Type == "bind" && filepath.Clean(m.Source) == filepath.Join(cfg.HostOverlayPath, "driver")
		}
		if conflictsWithPCI(dest, m) {
			return false
		}
	}
	return mockDriver
}

func conflictsWithPCI(dest string, m Mount) bool {
	switch dest {
	case nodeSysfs:
		return m.Type != "sysfs" || sharedWithNode(m)
	case "/sys/bus", "/sys/bus/pci", "/sys/bus/pci/devices", "/sys/devices":
		return true
	}
	return strings.HasPrefix(dest, "/sys/bus/pci/devices/") || strings.HasPrefix(dest, "/sys/devices/")
}

// Only PCI discovery is needed. Leave driver bindings, RDMA and ports alone.
func adjustDRAGPUPlugin(cfg Config, _ Container) (Adjustment, bool) {
	if err := layerReady(cfg, syslayer.PCIReadyPath(cfg.HostOverlayPath)); err != nil {
		zap.L().Debug("no staged PCI layer for the DRA GPU plugin", zap.Error(err))
		return Adjustment{}, false
	}
	layer := syslayer.Dir(cfg.HostOverlayPath)
	plan := sysMerge{layer: layer, hostEntries: nodeDevices(cfg, layer)}
	return Adjustment{Mounts: plan.pciMounts(nodeSysfs)}, true
}
