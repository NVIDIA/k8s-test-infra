// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"fmt"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

const p2pCapsCount = int(nvml.P2P_CAPS_INDEX_UNKNOWN) + 1

// parseP2PStatus maps a YAML p2p_status value to its nvml.GpuP2PStatus enum.
func parseP2PStatus(raw string) (nvml.GpuP2PStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ok":
		return nvml.P2P_STATUS_OK, nil
	case "chipset_not_supported":
		return nvml.P2P_STATUS_CHIPSET_NOT_SUPPORTED, nil
	case "gpu_not_supported":
		return nvml.P2P_STATUS_GPU_NOT_SUPPORTED, nil
	case "ioh_topology_not_supported":
		return nvml.P2P_STATUS_IOH_TOPOLOGY_NOT_SUPPORTED, nil
	case "disabled_by_regkey":
		return nvml.P2P_STATUS_DISABLED_BY_REGKEY, nil
	case "not_supported":
		return nvml.P2P_STATUS_NOT_SUPPORTED, nil
	case "unknown":
		return nvml.P2P_STATUS_UNKNOWN, nil
	default:
		return nvml.P2P_STATUS_UNKNOWN, fmt.Errorf("unknown p2p status %q", raw)
	}
}

func resolveP2PStatusConfig(cfg *P2PStatusConfig) ([p2pCapsCount]bool, [p2pCapsCount]nvml.GpuP2PStatus, error) {
	var set [p2pCapsCount]bool
	var vals [p2pCapsCount]nvml.GpuP2PStatus
	if cfg == nil {
		return set, vals, nil
	}

	entries := []struct {
		name string
		idx  nvml.GpuP2PCapsIndex
		raw  string
	}{
		{"read", nvml.P2P_CAPS_INDEX_READ, cfg.Read},
		{"write", nvml.P2P_CAPS_INDEX_WRITE, cfg.Write},
		{"nvlink", nvml.P2P_CAPS_INDEX_NVLINK, cfg.NVLink},
		{"atomics", nvml.P2P_CAPS_INDEX_ATOMICS, cfg.Atomics},
		{"pci", nvml.P2P_CAPS_INDEX_PCI, cfg.PCI},
		{"unknown", nvml.P2P_CAPS_INDEX_UNKNOWN, cfg.Unknown},
	}

	for _, e := range entries {
		if strings.TrimSpace(e.raw) == "" {
			continue
		}
		st, err := parseP2PStatus(e.raw)
		if err != nil {
			return set, vals, fmt.Errorf("p2p_status.%s: %w", e.name, err)
		}
		set[e.idx] = true
		vals[e.idx] = st
	}
	return set, vals, nil
}

func validateP2PStatus(config *YAMLConfig) error {
	if config == nil || config.P2PStatus == nil {
		return nil
	}
	_, _, err := resolveP2PStatusConfig(config.P2PStatus)
	return err
}

func applyP2PStatusConfig(f *NodeFabric, yc *YAMLConfig) {
	if yc == nil || yc.P2PStatus == nil {
		return
	}
	set, vals, err := resolveP2PStatusConfig(yc.P2PStatus)
	if err != nil {
		f.warnings = append(f.warnings, err.Error())
		return
	}
	f.p2pStatusSet = set
	f.p2pStatusVal = vals
}
