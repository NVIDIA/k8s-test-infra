// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package profile is the single, pure source of truth for the GPU-profile
// facts the e2e harness asserts against. It decodes the *chart* profile YAML
// (deployments/nvml-mock/helm/nvml-mock/profiles/<name>.yaml) — i.e. exactly
// what the Helm chart deploys — into a typed Profile and derives the expected
// GPU count, InfiniBand HCA count, NVLink NV# token and fabricmanager state.
//
// Derivations mirror the chart helpers in
// deployments/nvml-mock/helm/nvml-mock/templates/_helpers.tpl so the harness
// can never disagree with what was rendered onto the node:
//
//   - ExpectedGPUs  = len(devices)                         (nvml-mock.gpuCount)
//   - ExpectedHCAs  = infiniband.enabled ? GPUs*hcas_per_gpu : 0
//   - ExpectedNV    = len(nvlink.switches) > 0 ? links_per_gpu : 0
//   - FabricMgr     = len(nvlink.switches) > 0 || device_defaults.fabric.state == "auto"
//   - ExpectedPCIBridges = nvlink.switches carrying a device_id
//
// NOTE on ExpectedNV: the signal is the PRESENCE of an NVSwitch list, NOT
// links_per_gpu on its own. b200 ships links_per_gpu: 18 but switch_support:
// false and no switches: list, so it MUST derive NV0 (standalone negative
// control). This package is intentionally free of any Kubernetes or exec
// imports so it compiles and unit-tests in the normal `go test ./...` run
// (it carries no build tag).
package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/gpuarch"
)

// KnownProfiles is the full set of chart profiles shipped in the repo. The
// required CI matrix is a subset chosen by the workflow input; this list is
// only used by All() and the cross-check unit test.
var KnownProfiles = []string{"a100", "h100", "b200", "gb200", "gb300", "l40s", "t4", "vrnvl72"}

// rawProfile decodes only the fields the harness needs from a chart profile
// YAML. sigs.k8s.io/yaml maps via JSON tags, so the tags are the snake_case
// keys used in the profile files.
type rawProfile struct {
	DeviceDefaults struct {
		Name           string `json:"name"`
		Architecture   string `json:"architecture"`
		AddressingMode string `json:"addressing_mode"`
		EGM            bool   `json:"egm"`
		Fabric         *struct {
			State string `json:"state"`
		} `json:"fabric"`
		Memory struct {
			TotalBytes int64 `json:"total_bytes"`
		} `json:"memory"`
		Thermal *struct {
			ShutdownThresholdC int        `json:"shutdown_threshold_c"`
			SlowdownThresholdC int        `json:"slowdown_threshold_c"`
			MaxOperatingC      int        `json:"max_operating_c"`
			TLimit             *rawTLimit `json:"tlimit"`
		} `json:"thermal"`
		Utilization *struct {
			JPEG int `json:"jpeg"`
			OFA  int `json:"ofa"`
		} `json:"utilization"`
		PCIe *struct {
			MaxLinkGen       int `json:"max_link_gen"`
			MaxDeviceLinkGen int `json:"max_device_link_gen"`
			CurrentLinkGen   int `json:"current_link_gen"`
			HostMaxLinkGen   int `json:"host_max_link_gen"`
		} `json:"pcie"`
		Clocks *struct {
			GraphicsMax        int `json:"graphics_max"`
			GraphicsAppDefault int `json:"graphics_app_default"`
			MemoryAppDefault   int `json:"memory_app_default"`
		} `json:"clocks"`
		SupportedClocks *struct {
			MemoryClocks []struct {
				FreqMHz        int   `json:"freq_mhz"`
				GraphicsClocks []int `json:"graphics_clocks"`
			} `json:"memory_clocks"`
		} `json:"supported_clocks"`
		Power *struct {
			WorkloadProfiles *struct {
				Supported []struct {
					ID        int   `json:"id"`
					Priority  int   `json:"priority"`
					Conflicts []int `json:"conflicts"`
				} `json:"supported"`
				Requested []int `json:"requested"`
			} `json:"workload_power_profiles"`
			Smoothing *struct {
				Supported     *bool  `json:"supported"`
				State         string `json:"state"`
				ActiveProfile int    `json:"active_profile"`
			} `json:"smoothing"`
		} `json:"power"`
		Platform     *rawPlatform `json:"platform"`
		RemappedRows *struct {
			AvailabilityHistogram *struct {
				Max int `json:"max"`
			} `json:"availability_histogram"`
		} `json:"remapped_rows"`
		MIG *struct {
			MaxGPUInstances int `json:"max_gpu_instances"`
		} `json:"mig"`
	} `json:"device_defaults"`
	Devices []struct {
		Index    int          `json:"index"`
		Platform *rawPlatform `json:"platform"`
		PCI      struct {
			BusID string `json:"bus_id"`
		} `json:"pci"`
	} `json:"devices"`
	NVLink struct {
		LinksPerGPU int  `json:"links_per_gpu"`
		C2CEnabled  bool `json:"c2c_enabled"`
		MultiNode   bool `json:"multi_node"`
		BwMode      struct {
			Scope string `json:"scope"`
		} `json:"bw_mode"`
		Firmware struct {
			MSE       string `json:"mse"`
			NETIR     string `json:"netir"`
			NETIRUPHY string `json:"netir_uphy"`
			NETIRCLN  string `json:"netir_cln"`
			NETIRDLN  string `json:"netir_dln"`
		} `json:"firmware"`
		Switches []struct {
			BDF      string `json:"bdf"`
			DeviceID uint32 `json:"device_id"`
		} `json:"switches"`
	} `json:"nvlink"`
	Infiniband struct {
		Enabled    bool   `json:"enabled"`
		HCAsPerGPU int    `json:"hcas_per_gpu"`
		LinkLayer  string `json:"link_layer"`
	} `json:"infiniband"`
	// NICs is only counted: a profile that declares NIC slots gets the node
	// surfaces of the NodeNetworkSurfaces gate.
	NICs struct {
		Slots []any `json:"slots"`
	} `json:"nics"`
	PCIeTopology struct {
		RootComplexes []struct {
			ID       string   `json:"id"`
			NUMANode int      `json:"numa_node"`
			Devices  []string `json:"devices"`
		} `json:"root_complexes"`
	} `json:"pcie_topology"`
	System struct {
		DriverVersion string `json:"driver_version"`
		ProductName   string `json:"product_name"`
	} `json:"system"`
}

// rawPlatform decodes a platform block, which appears both under
// device_defaults (the node's location) and per device (its module id).
type rawPlatform struct {
	ChassisSerialNumber string `json:"chassis_serial_number"`
	SlotNumber          int    `json:"slot_number"`
	TrayIndex           int    `json:"tray_index"`
	HostID              int    `json:"host_id"`
	PeerType            string `json:"peer_type"`
	ModuleID            int    `json:"module_id"`
	GPUFabricGUID       string `json:"gpu_fabric_guid"`
}

// PlatformIdentity is the platform identity a profile configures — where its
// node sits in a rack. ModuleIDs is indexed by device; the rest describe the
// node and are shared by all its GPUs. PeerType keeps the profile spelling
// ("switch_connected"), leaving the rendering nvidia-smi uses to the assertion.
type PlatformIdentity struct {
	ChassisSerialNumber string
	SlotNumber          int
	TrayIndex           int
	HostID              int
	PeerType            string
	ModuleIDs           []int
	// FabricGUIDIsPDI is set when device_defaults declares gpu_fabric_guid:
	// "pdi". Fixed per-device GUIDs are not read: no shipped profile uses them.
	FabricGUIDIsPDI bool
}

// Profile is the typed, validated view of a chart GPU profile.
type Profile struct {
	// Name is the profile id (file basename), e.g. "a100".
	Name string
	// DisplayName is device_defaults.name, e.g. "NVIDIA A100-SXM4-40GB".
	DisplayName string
	// ProductName is system.product_name, the DMI product name, empty when
	// the profile names no system.
	ProductName string

	gpuCount   int
	nicSlots   int
	ibEnabled  bool
	hcasPerGPU int
	roce       bool
	// nics, when set, is what the node renders from its NIC slots in place
	// of the infiniband block; see WithNICs.
	nics        *NICs
	linksPerGPU int
	hasSwitches bool

	nvlinkFirmware []NvlinkFirmwareRow
	nvlinkBwScope  string
	pciBridges     int
	c2cEnabled     bool
	multiNode      bool
	fabricAuto     bool
	hasFabric      bool
	pciRoots       int
	pciAddrs       []string
	gpuNUMA        []int
	memoryBytes    int64

	arch                 gpuarch.Arch
	shutdownThresholdC   int
	slowdownThresholdC   int
	maxOperatingC        int
	tlimit               *TLimit
	jpegUtilizationPct   int
	ofaUtilizationPct    int
	maxPCIeLinkGen       int
	maxPCIeDeviceLinkGen int
	currentPCIeLinkGen   int
	graphicsMaxMHz       int
	appDefaultMemMHz     int
	appDefaultGfxMHz     int
	supportedClocks      []SupportedMemoryClock
	rowRemapHistogram    bool
	rowRemapBanks        int
	hostMaxPCIeLinkGen   int

	platform    PlatformIdentity
	hasPlatform bool

	addressingMode string
	egm            bool

	driverVersion             string
	workloadProfiles          []WorkloadPowerProfile
	workloadProfilesRequested []int
	workloadProfilesDeclared  bool

	smoothingSupported     *bool
	smoothingEnabled       bool
	smoothingActiveProfile int

	migMaxInstances int
}

// WorkloadPowerProfile is one profile a board advertises through
// `nvidia-smi power-profiles`. ID is an NVML_POWER_PROFILE_* index, which is
// also what nvidia-smi renders as the profile's name.
type WorkloadPowerProfile struct {
	ID        int
	Priority  int
	Conflicts []int
}

// SupportedMemoryClock is one memory clock a board supports and the graphics
// clocks it can pair with, in the order NVML returns them (highest first).
// Every (MemoryMHz, GraphicsMHz[i]) pair is one `nvidia-smi -ac` accepts.
type SupportedMemoryClock struct {
	MemoryMHz   int
	GraphicsMHz []int
}

// bytesPerMiB is the divisor GPU Feature Discovery uses when it publishes
// nvidia.com/gpu.memory, which is reported in MiB.
const bytesPerMiB = 1024 * 1024

// GFDProductName is DisplayName in the form GPU Feature Discovery publishes as
// nvidia.com/gpu.product: spaces become dashes. For example "NVIDIA GB200"
// becomes "NVIDIA-GB200".
func (p Profile) GFDProductName() string {
	return strings.ReplaceAll(p.DisplayName, " ", "-")
}

// GFDMachine is what GPU Feature Discovery publishes as nvidia.com/gpu.machine:
// the system's product name, or the GPU's where the profile names no system,
// with spaces turned into dashes.
func (p Profile) GFDMachine() string {
	if p.ProductName == "" {
		return p.GFDProductName()
	}
	return strings.ReplaceAll(p.ProductName, " ", "-")
}

// MemoryMiB is per-device memory in MiB, matching what GFD publishes as
// nvidia.com/gpu.memory.
func (p Profile) MemoryMiB() int { return int(p.memoryBytes / bytesPerMiB) }

// Load reads profilesDir/<name>.yaml and returns the typed Profile.
//
// device_defaults.architecture is required and must name a generation
// gpuarch.Parse recognizes: the harness keys its "this generation and newer"
// expectations off it, so an absent or misspelled value would leave them
// answering from a default with the suite green.
func Load(profilesDir, name string) (Profile, error) {
	path := filepath.Join(profilesDir, name+".yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return Profile{}, fmt.Errorf("read profile %q: %w", path, err)
	}
	var raw rawProfile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Profile{}, fmt.Errorf("parse profile %q: %w", path, err)
	}
	if strings.TrimSpace(raw.DeviceDefaults.Name) == "" {
		return Profile{}, fmt.Errorf("profile %q: device_defaults.name is empty", path)
	}
	if len(raw.Devices) == 0 {
		return Profile{}, fmt.Errorf("profile %q: devices list is empty", path)
	}
	if strings.TrimSpace(raw.DeviceDefaults.Architecture) == "" {
		return Profile{}, fmt.Errorf("profile %q: device_defaults.architecture is empty", path)
	}
	parsedArch, ok := gpuarch.Parse(raw.DeviceDefaults.Architecture)
	if !ok {
		return Profile{}, fmt.Errorf("profile %q: unrecognized device_defaults.architecture %q",
			path, raw.DeviceDefaults.Architecture)
	}

	p := Profile{
		Name:        name,
		DisplayName: raw.DeviceDefaults.Name,
		ProductName: raw.System.ProductName,
		gpuCount:    len(raw.Devices),
		nicSlots:    len(raw.NICs.Slots),
		ibEnabled:   raw.Infiniband.Enabled,
		hcasPerGPU:  raw.Infiniband.HCAsPerGPU,
		roce:        strings.EqualFold(raw.Infiniband.LinkLayer, "Ethernet"),
		linksPerGPU: raw.NVLink.LinksPerGPU,
		hasSwitches: len(raw.NVLink.Switches) > 0,
		pciBridges:  pcieVisibleSwitches(raw),
		c2cEnabled:  raw.NVLink.C2CEnabled,
		multiNode:   raw.NVLink.MultiNode,
		memoryBytes: raw.DeviceDefaults.Memory.TotalBytes,
		arch:        parsedArch,

		addressingMode: strings.TrimSpace(raw.DeviceDefaults.AddressingMode),
		egm:            raw.DeviceDefaults.EGM,
		driverVersion:  strings.TrimSpace(raw.System.DriverVersion),
	}
	p.nvlinkFirmware = nvlinkFirmwareRows(raw)
	p.nvlinkBwScope = raw.NVLink.BwMode.Scope
	p.applyOptionalDeviceDefaults(raw)
	// pcibus simulator falls back to a flat single-root layout when a profile
	// declares no pcie_topology block, so an empty list still means 1 root.
	p.pciRoots = len(raw.PCIeTopology.RootComplexes)
	if p.pciRoots == 0 {
		p.pciRoots = 1
	}
	p.pciAddrs, p.gpuNUMA = pciLocality(raw)
	// An IB-enabled profile that forgot hcas_per_gpu would silently expect 0
	// HCAs; every shipped profile sets it explicitly (1, or 3 on vrnvl72).
	// Default to 1 when enabled but unset so a missing key does not weaken
	// the assertion.
	if p.ibEnabled && p.hcasPerGPU == 0 {
		p.hcasPerGPU = 1
	}
	return p, nil
}

// pciLocality returns every PCI address pcie_topology declares, lowercased, and
// the sorted NUMA nodes its GPUs sit on, as the node agent resolves them. A
// profile without the block gets the single NUMA-0 root the pcibus simulator
// synthesizes. A GPU no declared root lists, or a profile whose GPUs have no
// address at all, has unknown locality (-1).
func pciLocality(raw rawProfile) ([]string, []int) {
	var addrs []string
	rootNUMA := map[string]int{}
	for _, rc := range raw.PCIeTopology.RootComplexes {
		for _, addr := range rc.Devices {
			addr = strings.ToLower(addr)
			addrs = append(addrs, addr)
			rootNUMA[addr] = rc.NUMANode
		}
	}

	var numa []int
	for _, d := range raw.Devices {
		addr := strings.ToLower(d.PCI.BusID)
		if addr == "" {
			continue
		}
		n, declared := rootNUMA[addr]
		switch {
		case len(raw.PCIeTopology.RootComplexes) == 0:
			n = 0
		case !declared:
			n = -1
		}
		if !slices.Contains(numa, n) {
			numa = append(numa, n)
		}
	}
	if len(numa) == 0 {
		return addrs, []int{-1}
	}
	slices.Sort(numa)
	return addrs, numa
}

// applyOptionalDeviceDefaults copies the device_defaults sub-blocks a profile
// may omit. Each absent block leaves its fields at the zero value, which is
// what the accessors document.
func (p *Profile) applyOptionalDeviceDefaults(raw rawProfile) {
	if t := raw.DeviceDefaults.Thermal; t != nil {
		p.shutdownThresholdC = t.ShutdownThresholdC
		p.slowdownThresholdC = t.SlowdownThresholdC
		p.maxOperatingC = t.MaxOperatingC
		p.tlimit = completeTLimit(t.TLimit)
	}
	if u := raw.DeviceDefaults.Utilization; u != nil {
		p.jpegUtilizationPct = u.JPEG
		p.ofaUtilizationPct = u.OFA
	}
	if pcie := raw.DeviceDefaults.PCIe; pcie != nil {
		p.maxPCIeLinkGen = pcie.MaxLinkGen
		p.maxPCIeDeviceLinkGen = pcie.MaxDeviceLinkGen
		if p.maxPCIeDeviceLinkGen == 0 {
			p.maxPCIeDeviceLinkGen = pcie.MaxLinkGen
		}
		p.currentPCIeLinkGen = pcie.CurrentLinkGen
		p.hostMaxPCIeLinkGen = pcie.HostMaxLinkGen
	}
	p.applyClocks(raw)
	p.applyWorkloadPowerProfiles(raw)
	p.applyPowerSmoothing(raw)
	if r := raw.DeviceDefaults.RemappedRows; r != nil && r.AvailabilityHistogram != nil {
		p.rowRemapHistogram = true
		p.rowRemapBanks = r.AvailabilityHistogram.Max
	}
	if f := raw.DeviceDefaults.Fabric; f != nil {
		p.hasFabric = true
		p.fabricAuto = strings.EqualFold(strings.TrimSpace(f.State), "auto")
	}
	if mig := raw.DeviceDefaults.MIG; mig != nil {
		p.migMaxInstances = mig.MaxGPUInstances
	}
	if pl := raw.DeviceDefaults.Platform; pl != nil {
		p.hasPlatform = true
		p.platform = PlatformIdentity{
			ChassisSerialNumber: pl.ChassisSerialNumber,
			SlotNumber:          pl.SlotNumber,
			TrayIndex:           pl.TrayIndex,
			HostID:              pl.HostID,
			PeerType:            pl.PeerType,
			ModuleIDs:           deviceModuleIDs(raw, pl.ModuleID),
			FabricGUIDIsPDI:     strings.EqualFold(strings.TrimSpace(pl.GPUFabricGUID), "pdi"),
		}
	}
}

// applyClocks copies the clocks and supported_clocks blocks.
func (p *Profile) applyClocks(raw rawProfile) {
	if c := raw.DeviceDefaults.Clocks; c != nil {
		p.graphicsMaxMHz = c.GraphicsMax
		p.appDefaultMemMHz = c.MemoryAppDefault
		p.appDefaultGfxMHz = c.GraphicsAppDefault
	}
	if sc := raw.DeviceDefaults.SupportedClocks; sc != nil {
		for _, mc := range sc.MemoryClocks {
			p.supportedClocks = append(p.supportedClocks, SupportedMemoryClock{
				MemoryMHz:   mc.FreqMHz,
				GraphicsMHz: mc.GraphicsClocks,
			})
		}
	}
}

// deviceModuleIDs collects each device's module id, keyed by the declared
// device index so the result lines up with NVML's device order however the YAML
// lists them. A device that declares no module id falls back to the default,
// mirroring the mock's per-device merge, which treats zero as unset.
func deviceModuleIDs(raw rawProfile, defaultModuleID int) []int {
	ids := make([]int, len(raw.Devices))
	for i := range ids {
		ids[i] = defaultModuleID
	}
	for i, dev := range raw.Devices {
		at := dev.Index
		if at < 0 || at >= len(ids) {
			at = i
		}
		if dev.Platform != nil && dev.Platform.ModuleID != 0 {
			ids[at] = dev.Platform.ModuleID
		}
	}
	return ids
}

// All loads every KnownProfiles entry from profilesDir.
func All(profilesDir string) ([]Profile, error) {
	out := make([]Profile, 0, len(KnownProfiles))
	for _, name := range KnownProfiles {
		p, err := Load(profilesDir, name)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// ExpectedGPUs is the number of GPUs the profile exposes (len of devices).
func (p Profile) ExpectedGPUs() int { return p.gpuCount }

// pcieVisibleSwitches counts the NVSwitches that sit on the node's own PCIe
// bus, which is the subset of nvlink.switches carrying a PCI identity. Mirrors
// internal/agent/source compileSwitches.
func pcieVisibleSwitches(raw rawProfile) int {
	n := 0
	for _, sw := range raw.NVLink.Switches {
		if sw.DeviceID != 0 {
			n++
		}
	}
	return n
}

// ExpectedPCIBridges is the number of NVSwitches the rendered PCI tree should
// carry as bridge-class devices: the HGX baseboard profiles (a100, h100) put
// their switches on the node's PCIe bus, so `lspci` lists them beside the GPUs.
//
// Zero for every other profile, and two different reasons produce it. b200/l40s/
// t4 declare no NVSwitches at all. gb200/gb300/vrnvl72 declare them for NVLink
// topology but give them no PCI identity, because on these racks the switches
// are in their own trays and the compute tray never enumerates them — which makes those profiles
// the negative control that keeps this from being satisfiable by "any switch".
func (p Profile) ExpectedPCIBridges() int { return p.pciBridges }

// ExpectedPCIFunctions is the total number of entries the rendered
// /sys/bus/pci/devices should hold: the GPUs plus any PCIe-visible NVSwitch.
func (p Profile) ExpectedPCIFunctions() int { return p.gpuCount + p.pciBridges }

// IBEnabled reports whether the profile ships InfiniBand enabled.
func (p Profile) IBEnabled() bool {
	if p.nics != nil {
		return p.nics.IBPorts > 0
	}
	return p.ibEnabled
}

// RDMAFabric reports whether the node shows RDMA devices, so the kernel
// modules that need a fabric load: on its NIC slots, whether they resolve to
// any device, InfiniBand or RoCE; otherwise, whether InfiniBand is enabled.
func (p Profile) RDMAFabric() bool {
	if p.nics != nil {
		return len(p.nics.HCAs) > 0
	}
	return p.ibEnabled
}

// NICs is what a node renders from its profile's NIC slots: its RDMA devices
// and netdevs, as the deployed NIC declaration resolves them.
type NICs struct {
	// HCAs are the RDMA device names, such as mlx5_0.
	HCAs []string
	// Ports and IBPorts count the devices' ports, and those on InfiniBand.
	Ports, IBPorts int
	// Netdevs is how many netdevs the devices have, IPoIB included.
	Netdevs int
}

// WithNICs returns the profile as a node on its NIC slots renders it: its
// RDMA expectations come from nics, and its infiniband block, which such a
// node ignores, no longer counts.
func (p Profile) WithNICs(nics NICs) Profile {
	p.nics = &nics
	return p
}

// HCANames are the RDMA device names a node on its NIC slots renders; nil on
// a node that renders the infiniband block, whose names the e2e doesn't fix.
func (p Profile) HCANames() []string {
	if p.nics == nil {
		return nil
	}
	return p.nics.HCAs
}

// ExpectedActivePorts is how many ACTIVE ports ibstatus shows: one per HCA
// on the infiniband block, every declared port on NIC slots.
func (p Profile) ExpectedActivePorts() int {
	if p.nics != nil {
		return p.nics.Ports
	}
	return p.ExpectedHCAs()
}

// PCIAddresses lists every PCI function pcie_topology declares, GPUs and
// NVSwitches alike, lowercased as sysfs names them.
func (p Profile) PCIAddresses() []string { return p.pciAddrs }

// GPUNUMANodes is the sorted set of NUMA nodes the profile's GPUs sit on.
func (p Profile) GPUNUMANodes() []int { return p.gpuNUMA }

// DeclaresNICSlots reports whether the profile declares NIC slots, which is
// what puts its nodes under the NodeNetworkSurfaces gate's node surfaces.
func (p Profile) DeclaresNICSlots() bool { return p.nicSlots > 0 }

// ExpectedNetdevs is the number of RoCE netdevs the IB tree renders under
// sys/class/net: one per HCA on an Ethernet link layer, none on InfiniBand.
func (p Profile) ExpectedNetdevs() int {
	if p.nics != nil {
		return p.nics.Netdevs
	}
	if !p.roce {
		return 0
	}
	return p.ExpectedHCAs()
}

// MIGCapable reports whether the board can partition at all. That is a
// property of the hardware, so it reads max_gpu_instances: no profile declares
// a layout, since how a board is carved is a deployment choice supplied at
// install through gpu.mig.gpuInstances.
func (p Profile) MIGCapable() bool { return p.migMaxInstances > 0 }

// ExpectedHCAs is the number of InfiniBand HCAs the profile should expose:
// hcas_per_gpu per GPU when IB is enabled, otherwise 0 (l40s/t4 negative
// control). Most profiles pair one HCA with each GPU; vrnvl72 pairs three.
func (p Profile) ExpectedHCAs() int {
	if p.nics != nil {
		return len(p.nics.HCAs)
	}
	if !p.ibEnabled {
		return 0
	}
	return p.gpuCount * p.hcasPerGPU
}

// ExpectedNV is the NV# link count `nvidia-smi topo -m` should show between
// every GPU pair: links_per_gpu when the profile declares NVSwitches,
// otherwise 0 (b200/l40s/t4 negative controls). Keyed off the switch list,
// NOT links_per_gpu — see the package doc.
func (p Profile) ExpectedNV() int {
	if !p.hasSwitches {
		return 0
	}
	return p.linksPerGPU
}

// ExpectedPCIRoots is the number of distinct PCIe root complexes the rendered
// /sys/bus/pci tree should span (len of pcie_topology.root_complexes, or 1 for
// profiles with no explicit block). Mirrors the demo's EXPECTED_ROOTS: e.g.
// a100/h100/b200/l40s/gb200/gb300 -> 2, t4 -> 1. A regression that
// collapsed every device onto one root would break NUMA-aware scheduling.
func (p Profile) ExpectedPCIRoots() int { return p.pciRoots }

// FabricMgr reports whether the fake nvidia-fabricmanager daemon runs for this
// profile (NVSwitch baseboard present, or fabric.state: auto). Mirrors
// _helpers.tpl nvml-mock.fabricmanagerEnabled. The harness still reads the
// deployed DaemonSet's MOCK_FABRICMANAGER env at runtime as the authoritative
// gate; this is the profile-derived expectation.
func (p Profile) FabricMgr() bool { return p.hasSwitches || p.fabricAuto }

// HasFabric reports whether the profile declares a device_defaults.fabric block
// (cluster_uuid / clique_id). Only these profiles (h100, gb200, gb300, vrnvl72) expose
// ComputeDomain fabric identity via nvmlDeviceGetGpuFabricInfo, so the mock's
// check-fabric consumer succeeds. Only MultiNodeNVLink profiles join a
// multi-node clique; h100 reports the zero cluster UUID. This is DISTINCT from
// FabricMgr: an NVSwitch profile like a100 runs the fabricmanager daemon
// (FabricMgr true) yet reports fabric NOT SUPPORTED (HasFabric false).
func (p Profile) HasFabric() bool { return p.hasFabric }

// C2CEnabled reports whether the profile declares an NVLink-C2C link to the
// host CPU (nvlink.c2c_enabled). True only on the superchip profiles, where a
// CPU sits on the other end of the link: Grace on gb200/gb300, Vera on vrnvl72.
// nvidia-smi -q renders it as "GPU C2C Mode : Enabled" there and N/A
// elsewhere. Absent key means false, i.e. N/A.
func (p Profile) C2CEnabled() bool { return p.c2cEnabled }

// MultiNodeNVLink reports whether the board's NVLink domain spans nodes
// (nvlink.multi_node), which is what makes the node agent stage channel0 and the
// IMEX node software, and what makes a cross-node topology overlay meaningful.
// gb200, gb300 and vrnvl72 set it today. HasFabric is also true on h100, whose
// NVLink stays on one baseboard, so it cannot stand in for this.
func (p Profile) MultiNodeNVLink() bool { return p.multiNode }

// PlatformIdentity returns the platform identity the profile configures and
// whether it declares one at all. Only the rack-scale profiles (gb200, gb300,
// vrnvl72) do: NVML answers nvmlDeviceGetPlatformInfo for a board whose platform can
// report a physical location, and nvidia-smi renders N/A for every other one, so
// the absent case is the negative control that keeps the populated case from
// being satisfiable by constants.
func (p Profile) PlatformIdentity() (PlatformIdentity, bool) { return p.platform, p.hasPlatform }

// Architecture is the profile's generation as an ordered value, for
// expectations of the form "this generation and newer". It formats itself as
// the canonical lowercase name, so the l40s profile's "ada_lovelace" spelling
// prints as "ada".
func (p Profile) Architecture() gpuarch.Arch { return p.arch }

// ShutdownThresholdC is thermal.shutdown_threshold_c from the profile.
func (p Profile) ShutdownThresholdC() int { return p.shutdownThresholdC }

// SlowdownThresholdC is thermal.slowdown_threshold_c from the profile.
func (p Profile) SlowdownThresholdC() int { return p.slowdownThresholdC }

// MaxOperatingC is thermal.max_operating_c from the profile.
func (p Profile) MaxOperatingC() int { return p.maxOperatingC }

// rawTLimit is thermal.tlimit as written; a distance may be left out.
type rawTLimit struct {
	ReferenceC    int  `json:"reference_c"`
	ShutdownC     *int `json:"shutdown_c"`
	SlowdownC     *int `json:"slowdown_c"`
	MaxOperatingC *int `json:"max_operating_c"`
}

// completeTLimit returns the block when it states the reference and every
// distance, nil otherwise.
func completeTLimit(l *rawTLimit) *TLimit {
	if l == nil || l.ReferenceC == 0 || l.ShutdownC == nil || l.SlowdownC == nil || l.MaxOperatingC == nil {
		return nil
	}
	return &TLimit{
		ReferenceC:    l.ReferenceC,
		ShutdownC:     *l.ShutdownC,
		SlowdownC:     *l.SlowdownC,
		MaxOperatingC: *l.MaxOperatingC,
	}
}

// TLimit is the T.Limit view a profile states under thermal.tlimit: the
// reference the margin is measured to and the signed distances nvidia-smi
// prints as the T.Limit rows.
type TLimit struct {
	ReferenceC    int
	ShutdownC     int
	SlowdownC     int
	MaxOperatingC int
}

// TLimit returns thermal.tlimit and whether the profile states all of it.
func (p Profile) TLimit() (TLimit, bool) {
	if p.tlimit == nil {
		return TLimit{}, false
	}
	return *p.tlimit, true
}

// TLimitReferenceC is the temperature the mock measures the T.Limit margin to:
// thermal.tlimit.reference_c when the profile states the block, else the
// slowdown threshold, then the shutdown and max operating ones, as the engine
// derives it. False for a board without the T.Limit view.
func (p Profile) TLimitReferenceC() (int, bool) {
	if !p.ReportsTLimitTemp() {
		return 0, false
	}
	if p.tlimit != nil {
		return p.tlimit.ReferenceC, true
	}
	for _, c := range []int{p.slowdownThresholdC, p.shutdownThresholdC, p.maxOperatingC} {
		if c != 0 {
			return c, true
		}
	}
	return 0, false
}

// JPEGUtilizationPct is utilization.jpeg from the profile, the percentage
// nvidia-smi -q -x must report in jpeg_util.
func (p Profile) JPEGUtilizationPct() int { return p.jpegUtilizationPct }

// OFAUtilizationPct is utilization.ofa from the profile, the percentage
// nvidia-smi -q -x must report in ofa_util.
func (p Profile) OFAUtilizationPct() int { return p.ofaUtilizationPct }

// MaxPCIeLinkGen is device_defaults.pcie.max_link_gen, the generation nvidia-smi
// reports for the negotiated "Max" row.
func (p Profile) MaxPCIeLinkGen() int { return p.maxPCIeLinkGen }

// MaxPCIeDeviceLinkGen is device_defaults.pcie.max_device_link_gen. When a
// profile omits the field, it defaults to MaxPCIeLinkGen for compatibility.
func (p Profile) MaxPCIeDeviceLinkGen() int { return p.maxPCIeDeviceLinkGen }

// CurrentPCIeLinkGen is device_defaults.pcie.current_link_gen.
func (p Profile) CurrentPCIeLinkGen() int { return p.currentPCIeLinkGen }

// HostMaxPCIeLinkGen is the configured host-side maximum. Zero means absent,
// which nvidia-smi must render as N/A.
func (p Profile) HostMaxPCIeLinkGen() int { return p.hostMaxPCIeLinkGen }

// GraphicsMaxClockMHz is device_defaults.clocks.graphics_max, the boost maximum
// nvidia-smi renders in Max Clocks. The mock reports the same value as the
// OEM ceiling in Max Customer Boost Clocks, which is what every real board does
// (#712). 0 when the profile declares no clocks block, in which case both rows
// read N/A.
func (p Profile) GraphicsMaxClockMHz() int { return p.graphicsMaxMHz }

// SupportedClocks is device_defaults.supported_clocks, the table nvidia-smi
// renders under Supported Clocks and validates `-ac` against. nil when the
// profile declares none, in which case the section reads N/A. The result is a
// copy, so a caller sorting or trimming it cannot reach the profile.
func (p Profile) SupportedClocks() []SupportedMemoryClock {
	out := make([]SupportedMemoryClock, 0, len(p.supportedClocks))
	for _, mc := range p.supportedClocks {
		out = append(out, SupportedMemoryClock{MemoryMHz: mc.MemoryMHz, GraphicsMHz: slices.Clone(mc.GraphicsMHz)})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DefaultApplicationsClocksMHz is the (memory, graphics) pair `nvidia-smi
// -rac` restores: clocks.memory_app_default and clocks.graphics_app_default.
// Both are 0 when the profile declares no clocks block.
func (p Profile) DefaultApplicationsClocksMHz() (memMHz, graphicsMHz int) {
	return p.appDefaultMemMHz, p.appDefaultGfxMHz
}

// AlternateApplicationsClocksMHz picks a supported (memory, graphics) pair
// that differs from the default in both clocks where the table allows it, so
// a test setting it can tell the write landed from the defaults. It takes the
// lowest memory clock and the graphics clock halfway down its list. ok is
// false when the table has no pair other than the default.
func (p Profile) AlternateApplicationsClocksMHz() (memMHz, graphicsMHz int, ok bool) {
	if len(p.supportedClocks) == 0 {
		return 0, 0, false
	}
	mc := p.supportedClocks[len(p.supportedClocks)-1]
	for i := len(mc.GraphicsMHz) / 2; i < len(mc.GraphicsMHz); i++ {
		if mc.MemoryMHz != p.appDefaultMemMHz || mc.GraphicsMHz[i] != p.appDefaultGfxMHz {
			return mc.MemoryMHz, mc.GraphicsMHz[i], true
		}
	}
	return 0, 0, false
}

// applyWorkloadPowerProfiles decodes power.workload_power_profiles. Declaring
// the block is what separates a board that models the feature from one that
// declines it, so the flag is recorded even when the profile list is empty.
func (p *Profile) applyWorkloadPowerProfiles(raw rawProfile) {
	pw := raw.DeviceDefaults.Power
	if pw == nil || pw.WorkloadProfiles == nil {
		return
	}
	p.workloadProfilesDeclared = true
	for _, sp := range pw.WorkloadProfiles.Supported {
		p.workloadProfiles = append(p.workloadProfiles, WorkloadPowerProfile{
			ID:        sp.ID,
			Priority:  sp.Priority,
			Conflicts: sp.Conflicts,
		})
	}
	p.workloadProfilesRequested = pw.WorkloadProfiles.Requested
}

// workloadPowerProfileMinDriver is the driver that introduced
// nvmlDeviceWorkloadPowerProfileGet*. On anything older the mock's version
// registry reports the symbol as absent, so nvidia-smi fails to find the
// function rather than being told the device declines.
const workloadPowerProfileMinDriver = 570

// WorkloadPowerProfiles returns the profiles the board advertises, ascending by
// id, and whether it declares the feature at all. An empty slice with declared
// true is a board that supports the feature and lists nothing.
func (p Profile) WorkloadPowerProfiles() ([]WorkloadPowerProfile, bool) {
	out := slices.Clone(p.workloadProfiles)
	slices.SortFunc(out, func(a, b WorkloadPowerProfile) int { return a.ID - b.ID })
	return out, p.workloadProfilesDeclared
}

// RequestedWorkloadPowerProfiles is the profile ids the board asks for.
// Normally empty: every captured board reports no requested profile.
func (p Profile) RequestedWorkloadPowerProfiles() []int {
	return slices.Clone(p.workloadProfilesRequested)
}

// SupportsWorkloadPowerProfiles reports whether `nvidia-smi power-profiles`
// should succeed on this profile. Both axes have to hold, and they fail
// differently: a board that declares no profiles is told the device does not
// support the feature, while one on a pre-570 driver cannot find the function
// at all.
func (p Profile) SupportsWorkloadPowerProfiles() bool {
	return p.workloadProfilesDeclared && p.DriverMajor() >= workloadPowerProfileMinDriver
}

// applyPowerSmoothing decodes power.smoothing. Absent, the board keeps the
// architecture default and starts disabled on preset 0.
func (p *Profile) applyPowerSmoothing(raw rawProfile) {
	pw := raw.DeviceDefaults.Power
	if pw == nil || pw.Smoothing == nil {
		return
	}
	p.smoothingSupported = pw.Smoothing.Supported
	p.smoothingEnabled = pw.Smoothing.State == "enabled"
	p.smoothingActiveProfile = pw.Smoothing.ActiveProfile
}

// powerSmoothingMinDriver is the driver that introduced the
// nvmlDevicePowerSmoothing* setters, matching the mock's version registry.
const powerSmoothingMinDriver = 570

// SupportsPowerSmoothing reports whether `nvidia-smi -q` should render a
// populated Power Smoothing block and `nvidia-smi power-smoothing` should
// accept writes. The feature is Blackwell and later unless the profile's
// power.smoothing.supported says otherwise, and needs a 570-or-newer driver.
func (p Profile) SupportsPowerSmoothing() bool {
	supported := p.arch.AtLeast(gpuarch.Blackwell)
	if p.smoothingSupported != nil {
		supported = *p.smoothingSupported
	}
	return supported && p.DriverMajor() >= powerSmoothingMinDriver
}

// PowerSmoothingEnabled is power.smoothing.state == "enabled".
func (p Profile) PowerSmoothingEnabled() bool { return p.smoothingEnabled }

// PowerSmoothingActiveProfile is power.smoothing.active_profile.
func (p Profile) PowerSmoothingActiveProfile() int { return p.smoothingActiveProfile }

// IndependentWorkloadProfilePair returns two advertised profiles that do not
// conflict with each other, so requesting both leaves both enforced. Used to
// tell a cleared profile from its neighbour: clearing one must leave the other.
func (p Profile) IndependentWorkloadProfilePair() (first, second int, ok bool) {
	profiles, _ := p.WorkloadPowerProfiles()
	for i, a := range profiles {
		for _, b := range profiles[i+1:] {
			if !workloadProfilesConflict(a, b) {
				return a.ID, b.ID, true
			}
		}
	}
	return 0, 0, false
}

// ConflictingWorkloadProfilePair returns two advertised profiles that cannot be
// enforced together, the higher-priority one first. Requesting both is how the
// difference between the requested and the enforced set becomes observable.
func (p Profile) ConflictingWorkloadProfilePair() (winner, loser int, ok bool) {
	profiles, _ := p.WorkloadPowerProfiles()
	for i, a := range profiles {
		for _, b := range profiles[i+1:] {
			// Equal priorities would leave the outcome to the tie-break
			// rather than to priority, which is not what this pair is for.
			if !workloadProfilesConflict(a, b) || a.Priority == b.Priority {
				continue
			}
			if a.Priority < b.Priority {
				return a.ID, b.ID, true
			}
			return b.ID, a.ID, true
		}
	}
	return 0, 0, false
}

// workloadProfilesConflict reports whether two profiles exclude each other.
// Either direction counts, so a config that names the conflict on one side only
// is still treated as a conflict.
func workloadProfilesConflict(a, b WorkloadPowerProfile) bool {
	return slices.Contains(a.Conflicts, b.ID) || slices.Contains(b.Conflicts, a.ID)
}

// The drivers that introduced the device identity queries nvidia-smi -q
// renders. As with workloadPowerProfileMinDriver, an older driver has no symbol,
// so nvidia-smi fails to find the function rather than being told the device
// declines; both must match the mock's version registry.
const (
	capabilitiesMinDriver      = 560 // nvmlDeviceGetCapabilities, the EGM row
	addressingModePDIMinDriver = 580 // nvmlDeviceGetAddressingMode and nvmlDeviceGetPdi
)

// AddressingMode is device_defaults.addressing_mode in profile spelling ("hmm",
// "ats", "none"), or "" when the profile declares none.
func (p Profile) AddressingMode() string { return p.addressingMode }

// EGM is device_defaults.egm: whether the profile's host has Extended GPU
// Memory turned on.
func (p Profile) EGM() bool { return p.egm }

// ReportsCapabilities reports whether the profile's driver answers the
// capabilities query, which nvidia-smi renders as the EGM row.
func (p Profile) ReportsCapabilities() bool { return p.DriverMajor() >= capabilitiesMinDriver }

// ReportsAddressingModeAndPDI reports whether the profile's driver exports the
// addressing mode and PDI queries.
func (p Profile) ReportsAddressingModeAndPDI() bool {
	return p.DriverMajor() >= addressingModePDIMinDriver
}

// applicationsClocksDeprecatedDriver is the first driver whose nvidia-smi
// reports applications clocks as deprecated: -ac and -rac only print the
// notice, and nvidia-smi -q shows it in place of the clocks, as the real 615
// tray does.
const applicationsClocksDeprecatedDriver = 615

// ApplicationsClocksDeprecated reports whether the profile's driver has
// deprecated applications clocks.
func (p Profile) ApplicationsClocksDeprecated() bool {
	return p.DriverMajor() >= applicationsClocksDeprecatedDriver
}

// DriverMajor is the major component of system.driver_version, or 0 when the
// profile declares none or it does not parse.
func (p Profile) DriverMajor() int {
	major, _, _ := strings.Cut(p.driverVersion, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return n
}

// ReportsDetailedSramECC is true when nvidia-smi renders the Ampere-and-later
// SRAM breakdown for this architecture: the uncorrectable count split into
// parity and SEC-DED, plus the per-unit source list and the threshold flag.
// Pre-Ampere output carries a single combined SRAM Uncorrectable row and none of
// the rest, so the expectation is an architecture axis rather than a config one
// — nvidia-smi picks the layout from the reported architecture, not from what
// the profile configures (#641).
func (p Profile) ReportsDetailedSramECC() bool { return p.arch.AtLeast(gpuarch.Ampere) }

// ReportsRowRemapHistogram reports whether the profile configures
// remapped_rows.availability_histogram, i.e. whether nvidia-smi must render bank
// counts rather than N/A for the Bank Remap Availability Histogram. Row
// remapping is Ampere and later, so pre-Ampere profiles leave the block out and
// the mock answers unsupported the way that hardware does (#641).
func (p Profile) ReportsRowRemapHistogram() bool { return p.rowRemapHistogram }

// RowRemapHistogramBanks is remapped_rows.availability_histogram.max: how many
// banks a never-remapped GPU reports with their full complement of spare rows.
// Zero when the profile configures no histogram.
func (p Profile) RowRemapHistogramBanks() int { return p.rowRemapBanks }

// ReportsTLimitTemp is true when real hardware of this architecture reports the
// GPU T.Limit temperature field IDs (Ada and later). Pre-Ada profiles keep the
// legacy absolute threshold rows via nvmlDeviceGetTemperatureThreshold.
func (p Profile) ReportsTLimitTemp() bool { return p.arch.AtLeast(gpuarch.Ada) }

// ReportsNvlinkBwMode is true when `nvidia-smi nvlink -gBwMode` and -sBwMode
// answer on this profile. This nvidia-smi routes both to
// nvmlSystemGet/SetNvlinkBwMode and never calls the per-device trio, so they
// answer only on a profile whose nvlink.bw_mode.scope selects that pair.
func (p Profile) ReportsNvlinkBwMode() bool { return p.nvlinkBwScope == "system" }

// nvlinkInfoMinDriver is the driver that introduced nvmlDeviceGetNvLinkInfo.
// Below it the mock's version registry reports the symbol as absent, so
// nvidia-smi cannot find the function rather than being told the device
// declines — which is what every profile below the 580 line hits first.
const nvlinkInfoMinDriver = 580

// NvlinkFirmwareRow is one of the rows `nvidia-smi nvlink --info` prints under
// "Firmware Version:": the label it gives a microcontroller, and the version
// the profile declared for it.
type NvlinkFirmwareRow struct {
	Label   string
	Version string
}

// nvlinkFirmwareRows reads nvlink.firmware into the order nvidia-smi renders
// it. That order follows its own ucodeType index rather than the order the
// profile lists the keys in, so it is fixed here rather than read from the
// YAML; an omitted key prints no row.
func nvlinkFirmwareRows(raw rawProfile) []NvlinkFirmwareRow {
	fw := raw.NVLink.Firmware
	var rows []NvlinkFirmwareRow
	for _, r := range []NvlinkFirmwareRow{
		{"MSE", fw.MSE},
		{"NETIR", fw.NETIR},
		{"NETIR UPHY", fw.NETIRUPHY},
		{"NETIR CLN", fw.NETIRCLN},
		{"NETIR DLN", fw.NETIRDLN},
	} {
		if r.Version != "" {
			rows = append(rows, r)
		}
	}
	return rows
}

// ExpectedNvlinkFirmware returns the firmware rows this profile should render,
// in print order. Empty means the profile declares none, which `nvidia-smi`
// renders as "Firmware Version: N/A".
func (p Profile) ExpectedNvlinkFirmware() []NvlinkFirmwareRow { return p.nvlinkFirmware }

// ReportsNvlinkEncryption is true when `nvidia-smi nvlink --info` prints the
// NVLE row on this profile. Two axes have to hold: the driver must expose
// nvmlDeviceGetNvLinkInfo, and the board must have NVLink, since nvidia-smi
// prints no per-device section for a GPU without it. There is no architecture
// axis — the header states no requirement, and a Hopper H100 on a 580 driver
// prints the row with NVLE off and no firmware table.
func (p Profile) ReportsNvlinkEncryption() bool {
	return p.DriverMajor() >= nvlinkInfoMinDriver &&
		p.ExpectedNV() > 0
}

// ReportsNvlinkLowPowerThreshold is true when `nvidia-smi nvlink
// -sLowPwrThres` accepts a value on this profile. The threshold is a Hopper
// and later feature, and nvidia-smi refuses it on an older board with "Not
// supported" before calling NVML, even where the board has NVLink and prints
// the NVLE row.
func (p Profile) ReportsNvlinkLowPowerThreshold() bool {
	return p.arch.AtLeast(gpuarch.Hopper) && p.ExpectedNV() > 0
}
