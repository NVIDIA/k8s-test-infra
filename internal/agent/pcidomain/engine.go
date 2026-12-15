// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"slices"

	nvmlconfig "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/config"
)

// mapEngineAddresses copies the parts of the NVML baseline it rewrites. The
// source retains its original configuration for retries and cursor comparison.
func mapEngineAddresses(cfg *nvmlconfig.YAMLConfig, addr func(string) string) *nvmlconfig.YAMLConfig {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.DeviceDefaults.PCI = mapEnginePCI(cfg.DeviceDefaults.PCI, addr)
	out.Devices = slices.Clone(cfg.Devices)
	for i := range out.Devices {
		out.Devices[i].PCI = mapEnginePCI(out.Devices[i].PCI, addr)
	}
	if cfg.PCIeTopology != nil {
		topology := *cfg.PCIeTopology
		topology.RootComplexes = slices.Clone(topology.RootComplexes)
		for i := range topology.RootComplexes {
			rc := &topology.RootComplexes[i]
			rc.ID = addr(rc.ID)
			rc.Devices = slices.Clone(rc.Devices)
			for j := range rc.Devices {
				rc.Devices[j] = addr(rc.Devices[j])
			}
		}
		out.PCIeTopology = &topology
	}
	if cfg.NVLink != nil {
		out.NVLink = mapEngineLinks(cfg.NVLink, addr)
	}
	return &out
}

func mapEnginePCI(pci *nvmlconfig.PCIConfig, addr func(string) string) *nvmlconfig.PCIConfig {
	if pci == nil {
		return nil
	}
	out := *pci
	out.BusID = addr(out.BusID)
	return &out
}

func mapEngineLinks(cfg *nvmlconfig.NVLinkConfig, addr func(string) string) *nvmlconfig.NVLinkConfig {
	mapLinks := func(links []nvmlconfig.NVLinkLinkConfig) []nvmlconfig.NVLinkLinkConfig {
		out := slices.Clone(links)
		for i := range out {
			out[i].RemotePCIBusID = addr(out[i].RemotePCIBusID)
		}
		return out
	}
	out := *cfg
	out.Switches = slices.Clone(cfg.Switches)
	for i := range out.Switches {
		out.Switches[i].BDF = addr(out.Switches[i].BDF)
	}
	out.Links = mapLinks(cfg.Links)
	out.DeviceLinks = slices.Clone(cfg.DeviceLinks)
	for i := range out.DeviceLinks {
		out.DeviceLinks[i].Links = mapLinks(out.DeviceLinks[i].Links)
	}
	return &out
}
