// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	ibconfig "github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
	nvmlconfig "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/config"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// ProjectionOptions carries node-local settings, not profile override inputs.
type ProjectionOptions struct {
	Node             agent.NodeMeta
	FabricStateDir   string
	IMEXChannelMajor int
	IMEXCapsMajor    int
	MIGCapsMajor     int
}

// LocalFabricStateDir returns the node-local directory used for projection
// and delivery host asset management. An empty value disables the marker.
func LocalFabricStateDir() string {
	return strings.TrimSpace(os.Getenv(engine.EnvFabricStateDir))
}

// LocalProjectionOptions reads the node's local simulator settings. Neither
// GPU_COUNT nor DRIVER_VERSION is a local option for a delivered baseline.
func LocalProjectionOptions(node agent.NodeMeta) ProjectionOptions {
	return ProjectionOptions{
		Node:             node,
		FabricStateDir:   LocalFabricStateDir(),
		IMEXChannelMajor: envIntOrDefault("IMEX_CHANNEL_MAJOR", 235),
		IMEXCapsMajor:    envIntOrDefault("IMEX_CAPS_MAJOR", 236),
		MIGCapsMajor:     envIntOrDefault("MIG_CAPS_MAJOR", 236),
	}
}

// envIntOrDefault returns the integer value of the env var key, or def when
// the var is unset or not a valid integer.
func envIntOrDefault(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// ProjectConfiguration projects an already wire-validated, assigned delivery
// without consulting local chart input. The caller must keep the baseline
// immutable; only node-local simulator options layer on top of it.
func ProjectConfiguration(baseline delivery.Configuration, opts ProjectionOptions) (*agent.State, error) {
	state, err := projectConfiguration(baseline, opts)
	if err != nil {
		return nil, err
	}
	state.IgnoreProfileOverlays = true
	return state, nil
}

func projectConfiguration(baseline delivery.Configuration, opts ProjectionOptions) (*agent.State, error) {
	cfg := baseline.NVML
	if cfg == nil || baseline.Infiniband == nil {
		return nil, errors.New("assigned baseline requires NVML and InfiniBand configuration")
	}
	numDevices := cfg.System.NumDevices
	if numDevices <= 0 || numDevices > nvmlconfig.MaxDevices {
		return nil, fmt.Errorf("invalid baseline GPU count %d", numDevices)
	}
	// Wire validation checks the protocol; the engine checks the consumer's
	// additional rules (MIG geometry, UUID stems, firmware etc.).
	if err := engine.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	state := &agent.State{
		Node:       opts.Node,
		NVML:       cfg,
		Infiniband: baseline.Infiniband,
		Software: agent.SoftwareVersions{
			DriverVersion: cfg.System.DriverVersion,
			NVMLVersion:   cfg.System.NVMLVersion,
			CUDAVersion:   cfg.System.CUDAVersion,
		},
		NodeShape: agent.NodeShape{
			NumGPUs:     numDevices,
			ProductName: cfg.System.ProductName,
			Network:     projectNetwork(*baseline.Infiniband),
		},
		Fabric: agent.FabricState{ManagerStateDir: opts.FabricStateDir},
		IMEX: agent.IMEXState{
			Enabled:   true,
			MultiNode: cfg.NVLink != nil && cfg.NVLink.MultiNode,
			IMEXMajor: opts.IMEXChannelMajor,
			CapsMajor: opts.IMEXCapsMajor,
		},
	}

	state.NodeShape.Topology = projectPCIeTopology(cfg.PCIeTopology)
	for i := range numDevices {
		state.Devices = append(state.Devices, buildDeviceSpec(cfg, i))
	}
	if cfg.NVLink != nil {
		state.Fabric.Enabled = true
		state.Fabric.LinksPerGPU = cfg.NVLink.LinksPerGPU
		state.Fabric.BandwidthPerLinkMbps = cfg.NVLink.BandwidthPerLinkMbps
		state.Switches = compileSwitches(cfg.NVLink.Switches)
	}
	if fabric := cfg.GetDeviceConfig(0).Fabric; fabric != nil {
		state.Fabric.ClusterUUID = fabric.ClusterUUID
		state.Fabric.CliqueID = fabric.CliqueID
	}
	state.MIG = compileMIG(cfg, opts.MIGCapsMajor)
	return state, nil
}

func projectPCIeTopology(cfg *nvmlconfig.PCIeTopologyConfig) agent.PCIeTopology {
	if cfg == nil {
		return agent.PCIeTopology{}
	}
	topology := agent.PCIeTopology{CoresPerNUMA: cfg.CoresPerNUMA}
	for _, rc := range cfg.RootComplexes {
		topology.RootComplexes = append(topology.RootComplexes, agent.RootComplex{
			ID: rc.ID, NUMANode: rc.NUMANode, DeviceBDFs: slices.Clone(rc.Devices), CPUAffinity: rc.CPUAffinity,
		})
	}
	return topology
}

func buildDeviceSpec(cfg *nvmlconfig.YAMLConfig, i int) agent.DeviceSpec {
	dev := cfg.GetDeviceConfig(i)
	spec := agent.DeviceSpec{
		Index: i, UUID: cfg.GetDeviceUUID(i), MinorNumber: cfg.GetDeviceMinorNumber(i),
		Serial: dev.Serial, Name: dev.Name, Architecture: dev.Architecture,
		PCIBusID: cfg.GetDevicePCIBusID(i),
	}
	if spec.PCIBusID == "" {
		spec.PCIBusID = engine.BaseDevicePCIBusID(i)
	}
	if dev.PCI != nil {
		spec.PCIDeviceID, spec.PCISubsystemID = dev.PCI.DeviceID, dev.PCI.SubsystemID
	} else {
		spec.PCIDeviceID, spec.PCISubsystemID = engine.BasePCIDeviceID, engine.BasePCISubsystemID
	}
	if dev.ComputeCapability != nil {
		spec.ComputeCapMajor, spec.ComputeCapMinor = dev.ComputeCapability.Major, dev.ComputeCapability.Minor
	}
	if dev.Memory != nil {
		spec.MemoryTotalBytes = dev.Memory.TotalBytes
	}
	if g := dev.Virtualization.Guest(); g != nil {
		spec.VGPUGuest = &agent.VGPUGuestSpec{HostDriverVersion: g.HostDriverVersion, HostDriverBranch: g.HostDriverBranch}
	}
	return spec
}

// compileMIG asks the NVML engine which partitions the profile boots with,
// rather than re-reading the mig block here. The capability names the agent
// stages are keyed by instance ID, so a second derivation that disagreed with
// the library's would point a consumer at another partition's cap device.
func compileMIG(cfg *nvmlconfig.YAMLConfig, capsMajor int) agent.MIGState {
	ec := &engine.Config{NumDevices: cfg.System.NumDevices, DriverVersion: cfg.System.DriverVersion, YAMLConfig: cfg}
	layouts := engine.DeclaredMIGLayout(ec)
	if len(layouts) == 0 {
		return agent.MIGState{}
	}

	state := agent.MIGState{CapsMajor: capsMajor}
	for _, layout := range layouts {
		// A capability name identifies its GPU by device-node minor, which a
		// profile can set independently of the NVML index. Deriving it from
		// the index instead would name cap devices for a GPU other than the
		// one gpudriver mknod'd, whenever the two differ.
		gpu := agent.MIGGPU{Minor: ec.GetDeviceMinorNumber(layout.GPUIndex)}
		for _, gi := range layout.GPUInstances {
			cis := make([]agent.MIGComputeInstance, 0, len(gi.ComputeInstances))
			for _, ci := range gi.ComputeInstances {
				cis = append(cis, agent.MIGComputeInstance{ID: ci.ID, UUID: ci.UUID})
			}
			gpu.GPUInstances = append(gpu.GPUInstances, agent.MIGGPUInstance{
				ID:               gi.ID,
				ComputeInstances: cis,
			})
		}
		state.GPUs = append(state.GPUs, gpu)
	}
	return state
}

// compileSwitches keeps the NVSwitches that sit on this node's PCIe bus, which
// is the subset of nvlink.switches carrying a PCI identity. A switch without
// one is an NVLink remote endpoint the node cannot see over PCIe — how a
// rack-scale platform's switch trays present — and compiling it anyway would
// put a bridge in lspci that no compute tray has.
func compileSwitches(switches []nvmlconfig.NVSwitchConfig) []agent.SwitchSpec {
	out := make([]agent.SwitchSpec, 0, len(switches))

	for _, sw := range switches {
		if sw.DeviceID == 0 {
			continue
		}
		out = append(out, agent.SwitchSpec{
			PCIBusID:       sw.BDF,
			UUID:           sw.UUID,
			PCIDeviceID:    sw.DeviceID,
			PCISubsystemID: sw.SubsystemID,
		})
	}
	if len(out) == 0 {
		return nil
	}

	return out
}

func projectNetwork(ib ibconfig.Infiniband) agent.NetworkShape {
	if !ib.Enabled {
		return agent.NetworkShape{}
	}
	return agent.NetworkShape{
		IBEnabled:        true,
		HCACount:         ib.HCACountOverride,
		HCAType:          ib.HCAType,
		FWVersion:        ib.FWVersion,
		HWRev:            ib.HWRev,
		BoardID:          ib.BoardID,
		NodeDescTemplate: ib.NodeDescTemplate,
		LinkLayer:        ib.LinkLayer,
		RateGbps:         ib.RateGbps,
		PortState:        ib.PortState,
		PhysState:        ib.PhysState,
		GUIDPrefix:       ib.GUIDPrefix,
	}
}
