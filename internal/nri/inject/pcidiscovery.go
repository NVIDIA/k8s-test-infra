// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"path/filepath"
	"strings"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// An explicit mount owns its subtree. In particular, never stack an
// overlay on a bidirectional mount that propagates back to the node.
func pciDiscoverySelected(cfg Config, container Container) bool {
	if len(cfg.PCIDiscoveryPodSelectors) == 0 || strings.EqualFold(container.PodLabels[cfg.HostSysLabel], "false") {
		return false
	}
	for _, m := range container.Mounts {
		if conflictsWithPCI(filepath.Clean(m.Destination), m) {
			return false
		}
	}
	for _, selector := range cfg.PCIDiscoveryPodSelectors {
		if selector.Matches(labels.Set(container.PodLabels)) {
			return true
		}
	}
	return false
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
func pciDiscoveryMounts(cfg Config) []Mount {
	if err := layerReady(cfg, syslayer.PCIReadyPath(cfg.HostOverlayPath)); err != nil {
		zap.L().Debug("no staged PCI discovery layer", zap.Error(err))
		return nil
	}
	layer := syslayer.Dir(cfg.HostOverlayPath)
	plan := sysMerge{layer: layer, hostEntries: nodeDevices(cfg, layer)}
	return append(plan.pciMounts(nodeSysfs), functionOverrideMounts(cfg, nodeSysfs, true)...)
}
