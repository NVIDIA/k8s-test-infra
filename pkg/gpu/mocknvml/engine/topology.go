// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// NodeFabric is the single, immutable node-level topology model. It is
// built once at config load and shared (read-only) by every
// ConfigurableDevice, which holds only its own device index. Every NVLink,
// topology, and affinity surface is *derived* from this model so the
// matrix nvidia-smi prints cannot drift between getters.
//
// NodeFabric is safe for concurrent reads: after BuildNodeFabric returns,
// nothing mutates it, and the NVLink counters are computed as a pure
// function of the immutable per-link rate and an injectable clock.
type NodeFabric struct {
	numDevices int

	links     [][]ResolvedLink          // [deviceIndex] -> resolved links
	nvCount   [][]int                   // [i][j] NVLink count between GPU i and j
	pcieLevel [][]nvml.GpuTopologyLevel // [i][j] pairwise PCIe topology level
	numaOf    []int                     // [deviceIndex] -> NUMA node
	rootOf    []string                  // [deviceIndex] -> root complex id
	cpusOf    [][]int                   // [deviceIndex] -> CPU id list

	switches []NVSwitch

	// hasPCIe is true when a pcie_topology block supplied root-complex /
	// NUMA facts. When false, pairwise topology and affinity fall back to
	// per-device defaults (preserving legacy behavior).
	hasPCIe bool
	version uint32

	// c2cEnabled mirrors nvlink.c2c_enabled: an NVLink-C2C link to the host
	// CPU. Node-level rather than per-device because the link is a property
	// of the board — every profile that has it has it on every GPU.
	c2cEnabled bool

	// nvlinkBw mirrors nvlink.bw_mode, and nvleEnabled mirrors
	// nvlink.nvle_enabled. Node-level for the same reason c2cEnabled is:
	// they describe the board.
	nvlinkBw       nvlinkBwModeSpec
	nvleEnabled    bool
	nvlinkFirmware []NvlinkFirmwareVersion

	// linkBound is the exclusive upper bound of a valid link index, the
	// configured driver's NVML_NVLINK_MAX_LINKS.
	linkBound int

	// nvlinkDeclaredLinks mirrors nvlink.links_per_gpu. Kept separately from
	// the resolved links because a node with one GPU resolves none — it has
	// no peer to reach — yet the board still has the NVLink hardware that
	// nvmlDeviceGetNvLinkInfo answers for.
	nvlinkDeclaredLinks int

	// epoch anchors the deterministic NVLink counter accrual. It is
	// process-independent so counters grow across separate nvidia-smi
	// invocations. now is injectable for tests.
	epoch time.Time
	now   func() time.Time

	p2pStatusSet [p2pCapsCount]bool
	p2pStatusVal [p2pCapsCount]nvml.GpuP2PStatus

	warnings []string
}

// RemoteKind classifies the far end of an NVLink.
type RemoteKind uint8

// RemoteKind values classify the remote endpoint of an NVLink.
const (
	RemoteNone RemoteKind = iota
	RemoteGPU
	RemoteSwitch
	RemoteCPU
)

// ResolvedLink is the derived per-(device,link) view used by all NVLink
// getters. It is computed once from the adjacency configuration.
type ResolvedLink struct {
	Link        int
	Active      bool
	RemoteKind  RemoteKind
	RemoteBDF   string
	RemotePeer  int    // device index when RemoteKind==RemoteGPU, else -1
	RemotePort  uint32 // remote link/port id (NVML_FI_DEV_NVLINK_REMOTE_NVLINK_ID)
	RemoteOnPCI bool   // true when a RemoteSwitch has a PCI device_id
	Version     uint32
	Caps        uint32 // bitmap indexed by nvml.NvLinkCapability

	bwBytesSec uint64
	seed       uint64
	rate       float64 // utilization counter accrual (units/sec)
	errSeed    uint64
	errRate    float64 // error counter accrual (errors/sec)
}

// NVSwitch is an NVLink remote endpoint. NVSwitches exist in the model
// (they are what fake-fabricmanager manages) but are intentionally not
// surfaced through the nvmlUnit* API, matching real GPU nodes.
type NVSwitch struct {
	Index    int
	BDF      string
	UUID     string
	DeviceID uint32
}

const (
	// DefaultCoresPerNUMA synthesizes a CPU affinity set when a profile
	// declares NUMA nodes but no explicit cpu_affinity range.
	DefaultCoresPerNUMA = 64

	// DefaultNVLinkDutyCycle is the fraction of line rate accrued into the
	// utilization counters when the profile does not set one. A small
	// positive value makes counters visibly grow between samples.
	DefaultNVLinkDutyCycle = 0.05

	// nvLinkLegacyMaxLinks bounds the per-device link index on drivers before
	// nvLinkWideMinDriver: NVML_NVLINK_MAX_LINKS was 18 there, so indices
	// outside [0, 18) are invalid arguments.
	//
	// FIDELITY (#255): the bound is the driver's, not the profile's link count.
	// On a profile with fewer links than the bound (e.g. a100 = 12), indices in
	// [links_per_gpu, bound) resolve as valid-but-DISABLED, whereas real NVML
	// returns ERROR_INVALID_ARGUMENT for link >= links_per_gpu. Harmless for
	// current consumers (nvidia-smi enumerates via LINK_COUNT and stops at the
	// active links); revisit if a consumer probes beyond the profile's link
	// count.
	nvLinkLegacyMaxLinks = 18

	// nvLinkMaxLinks is NVML_NVLINK_MAX_LINKS from nvLinkWideMinDriver on, and
	// the size of per-link arrays.
	nvLinkMaxLinks = nvml.NVLINK_MAX_LINKS

	// nvLinkWideMinDriver is the first driver known to address
	// nvLinkMaxLinks links on every board. A 615 nvidia-smi walks all of them
	// and gives up on the topology matrix if an index past the board's links
	// is an invalid argument; the 580.65 one walks 18. 615 is the earliest
	// branch confirmed on real hardware, so drivers before it keep 18.
	nvLinkWideMinDriver = "615"
)

// defaultNVLinkCaps is the capability bitmap reported for active GPU/switch
// links: P2P + sysmem access + atomics + SLI + valid. This mirrors what a
// real HGX/NVL GPU reports for `nvidia-smi nvlink -c` (every cap "true").
var defaultNVLinkCaps = capBit(nvml.NVLINK_CAP_P2P_SUPPORTED) |
	capBit(nvml.NVLINK_CAP_SYSMEM_ACCESS) |
	capBit(nvml.NVLINK_CAP_P2P_ATOMICS) |
	capBit(nvml.NVLINK_CAP_SYSMEM_ATOMICS) |
	capBit(nvml.NVLINK_CAP_SLI_BRIDGE) |
	capBit(nvml.NVLINK_CAP_VALID)

func capBit(c nvml.NvLinkCapability) uint32 {
	return uint32(1) << uint(c)
}

// resolveC2CEnabled reads the node-level nvlink.c2c_enabled flag. A missing
// config, a missing nvlink block, and an explicit false are all "no C2C link";
// GetMockC2cMode turns that into ERROR_NOT_SUPPORTED rather than a false
// reading, so the distinction never reaches a consumer.
func resolveC2CEnabled(cfg *Config) bool {
	if cfg == nil || cfg.YAMLConfig == nil || cfg.YAMLConfig.NVLink == nil {
		return false
	}
	return cfg.YAMLConfig.NVLink.C2CEnabled
}

// resolveNvleEnabled reads the node-level nvlink.nvle_enabled flag.
func resolveNvleEnabled(cfg *Config) bool {
	if cfg == nil || cfg.YAMLConfig == nil || cfg.YAMLConfig.NVLink == nil {
		return false
	}
	return cfg.YAMLConfig.NVLink.NvleEnabled
}

// resolveNvlinkLinksPerGPU reads nvlink.links_per_gpu, which doubles as the
// profile's statement that the board has NVLink at all: the profiles for
// boards without it (t4, l40s) declare no link count.
func resolveNvlinkLinksPerGPU(cfg *Config) int {
	if cfg == nil || cfg.YAMLConfig == nil || cfg.YAMLConfig.NVLink == nil {
		return 0
	}
	return max(0, cfg.YAMLConfig.NVLink.LinksPerGPU)
}

// resolveNVLinkLinkBound returns the configured driver's
// NVML_NVLINK_MAX_LINKS: nvLinkMaxLinks from nvLinkWideMinDriver on,
// nvLinkLegacyMaxLinks before it or when no driver is configured.
func resolveNVLinkLinkBound(cfg *Config) int {
	if driver := configuredDriver(cfg); driver != "" && CompareDriverVersions(driver, nvLinkWideMinDriver) >= 0 {
		return nvLinkMaxLinks
	}
	return nvLinkLegacyMaxLinks
}

// nvlinkBwModeSpec is a resolved nvlink.bw_mode block. An empty scope means
// no bandwidth-mode call answers. supported and mode are "unset" markers
// rather than zero values: the getters need to tell an explicitly configured
// mode 0 (FULL) from no configuration.
type nvlinkBwModeSpec struct {
	scope     NVLinkBwModeScope
	supported []uint8
	mode      *uint8
}

// resolveNvlinkBwMode reads the node-level nvlink.bw_mode block.
//
// A scope naming neither function family turns the surface off with a warning
// instead of guessing one, since a guess would have a typo answer on the wrong
// set of NVML calls.
func resolveNvlinkBwMode(cfg *Config) (nvlinkBwModeSpec, []string) {
	if cfg == nil || cfg.YAMLConfig == nil || cfg.YAMLConfig.NVLink == nil {
		return nvlinkBwModeSpec{}, nil
	}
	bw := cfg.YAMLConfig.NVLink.BwMode
	if bw == nil {
		return nvlinkBwModeSpec{}, nil
	}
	if bw.Scope != NVLinkBwModeScopeSystem && bw.Scope != NVLinkBwModeScopeDevice {
		return nvlinkBwModeSpec{}, []string{fmt.Sprintf(
			"nvlink.bw_mode.scope %q is neither %q nor %q; no bandwidth-mode call will answer",
			bw.Scope, NVLinkBwModeScopeSystem, NVLinkBwModeScopeDevice)}
	}
	return checkNvlinkBwModes(nvlinkBwModeSpec{scope: bw.Scope, supported: bw.Supported, mode: bw.Mode})
}

// checkNvlinkBwModes warns about the modes of a bw_mode block that nvidia-smi
// cannot render. Only the node-wide family reaches nvidia-smi, so a per-device
// list may hold any index the driver advertises (a Vera Rubin tray lists 0, 4,
// ... 36) without a warning.
//
// A mode the effective supported list does not contain is dropped rather than
// reported. The setters answer INVALID_ARGUMENT for exactly that value, so
// honouring it would have the getter report a mode the setter refuses to
// accept — and, being an index into nvidia-smi's name table, it would render
// as an unnamed mode. Dropping it falls back to the best supported mode, which
// is the answer a block without a mode already gives.
func checkNvlinkBwModes(spec nvlinkBwModeSpec) (nvlinkBwModeSpec, []string) {
	var warnings []string
	for _, m := range spec.supported {
		if spec.scope == NVLinkBwModeScopeSystem && m > maxNameableNvlinkBwMode {
			warnings = append(warnings, fmt.Sprintf(
				"nvlink.bw_mode.supported contains %d, past the last mode nvidia-smi can name (%d); it will render as an unnamed mode",
				m, maxNameableNvlinkBwMode))
		}
	}
	effective := effectiveNvlinkBwModes(spec.supported)
	if spec.mode != nil && !slices.Contains(effective, *spec.mode) {
		warnings = append(warnings, fmt.Sprintf(
			"nvlink.bw_mode.mode %d is not in the supported list %v; ignoring it and reporting the best supported mode",
			*spec.mode, effective))
		spec.mode = nil
	}
	return spec, warnings
}

// NvlinkFirmwareVersion is one row of the NVLink firmware table, carrying the
// ucodeType that selects nvidia-smi's label and the three version components
// it renders as major:minor:subMinor.
type NvlinkFirmwareVersion struct {
	UcodeType uint8
	Major     uint32
	Minor     uint32
	SubMinor  uint32
}

// ucodeType indices, mirroring NVML_NVLINK_FIRMWARE_UCODE_TYPE_* in nvml.h.
// The engine does not link against the header, so they are restated here; the
// bridge asserts nothing about them, but an index outside this set makes
// nvidia-smi abandon the whole `nvlink --info` render rather than skip a row.
const (
	nvlinkUcodeMSE       uint8 = 1
	nvlinkUcodeNETIR     uint8 = 2
	nvlinkUcodeNETIRUPHY uint8 = 3
	nvlinkUcodeNETIRCLN  uint8 = 4
	nvlinkUcodeNETIRDLN  uint8 = 5
)

// resolveNvlinkFirmware reads the node-level nvlink.firmware block into the
// table nvmlDeviceGetNvLinkInfo reports. Entries come out in ucodeType order,
// which is the order nvidia-smi renders them, so the config's key order never
// shows up in the output. A malformed version is dropped with a warning
// rather than failing the load, matching how the rest of the nvlink block
// treats misconfiguration.
func resolveNvlinkFirmware(cfg *Config) (versions []NvlinkFirmwareVersion, warnings []string) {
	if cfg == nil || cfg.YAMLConfig == nil || cfg.YAMLConfig.NVLink == nil {
		return nil, nil
	}
	fw := cfg.YAMLConfig.NVLink.Firmware
	if fw == nil {
		return nil, nil
	}

	for _, entry := range []struct {
		key       string
		ucodeType uint8
		raw       string
	}{
		{"mse", nvlinkUcodeMSE, fw.MSE},
		{"netir", nvlinkUcodeNETIR, fw.NETIR},
		{"netir_uphy", nvlinkUcodeNETIRUPHY, fw.NETIRUPHY},
		{"netir_cln", nvlinkUcodeNETIRCLN, fw.NETIRCLN},
		{"netir_dln", nvlinkUcodeNETIRDLN, fw.NETIRDLN},
	} {
		if entry.raw == "" {
			continue
		}
		major, minor, subMinor, err := parseNvlinkFirmwareVersion(entry.raw)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf(
				"nvlink.firmware.%s %q is not major:minor:subMinor (%v); dropping it",
				entry.key, entry.raw, err))
			continue
		}
		versions = append(versions, NvlinkFirmwareVersion{
			UcodeType: entry.ucodeType,
			Major:     major,
			Minor:     minor,
			SubMinor:  subMinor,
		})
	}
	return versions, warnings
}

// parseNvlinkFirmwareVersion splits "major:minor:subMinor" into its three
// unsigned components.
func parseNvlinkFirmwareVersion(s string) (major, minor, subMinor uint32, err error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("want 3 colon-separated parts, got %d", len(parts))
	}
	out := make([]uint32, 3)
	for i, p := range parts {
		v, parseErr := strconv.ParseUint(p, 10, 32)
		if parseErr != nil {
			return 0, 0, 0, fmt.Errorf("part %d: %w", i+1, parseErr)
		}
		out[i] = uint32(v)
	}
	return out[0], out[1], out[2], nil
}

// BuildNodeFabric constructs the immutable node fabric from the loaded
// configuration. It never fails: misconfiguration is recorded as warnings
// (see Validate) rather than blocking startup, matching the project's
// tolerant style.
func BuildNodeFabric(cfg *Config) *NodeFabric {
	n := 0
	if cfg != nil {
		n = cfg.NumDevices
	}
	if n > MaxDevices {
		n = MaxDevices
	}
	if n < 0 {
		n = 0
	}

	f := &NodeFabric{
		numDevices:  n,
		links:       make([][]ResolvedLink, n),
		nvCount:     make([][]int, n),
		pcieLevel:   make([][]nvml.GpuTopologyLevel, n),
		numaOf:      make([]int, n),
		rootOf:      make([]string, n),
		cpusOf:      make([][]int, n),
		now:         time.Now,
		epoch:       resolveCounterEpoch(),
		c2cEnabled:  resolveC2CEnabled(cfg),
		nvleEnabled: resolveNvleEnabled(cfg),

		nvlinkDeclaredLinks: resolveNvlinkLinksPerGPU(cfg),
		linkBound:           resolveNVLinkLinkBound(cfg),
	}
	var bwWarnings []string
	f.nvlinkBw, bwWarnings = resolveNvlinkBwMode(cfg)
	f.warnings = append(f.warnings, bwWarnings...)
	var fwWarnings []string
	f.nvlinkFirmware, fwWarnings = resolveNvlinkFirmware(cfg)
	f.warnings = append(f.warnings, fwWarnings...)
	for i := range n {
		f.nvCount[i] = make([]int, n)
		f.pcieLevel[i] = make([]nvml.GpuTopologyLevel, n)
		f.numaOf[i] = -1
	}

	var yc *YAMLConfig
	if cfg != nil {
		yc = cfg.YAMLConfig
	}
	applyP2PStatusConfig(f, yc)

	// Resolve per-device BDFs (the join key into the topology blocks).
	bdfOfDev := make([]string, n)
	bdfToIndex := make(map[string]int, n)
	for i := range n {
		bdf := ""
		if cfg != nil {
			bdf = strings.ToLower(cfg.GetDevicePCIBusID(i))
		}
		bdfOfDev[i] = bdf
		if bdf != "" {
			bdfToIndex[bdf] = i
		}
	}

	f.resolveAffinity(yc, bdfOfDev, bdfToIndex)
	switchBDFs := f.resolveSwitches(yc)
	f.resolveLinks(yc, n, bdfOfDev, bdfToIndex, switchBDFs)

	f.computeNVCounts()
	f.computePCIeLevels()
	return f
}

//nolint:cyclop // existing complexity; refactor deferred
func (f *NodeFabric) resolveAffinity(yc *YAMLConfig, bdfOfDev []string, bdfToIndex map[string]int) {
	coresPerNUMA := 0
	cpuByBDF := map[string][]int{}

	if yc != nil && yc.PCIeTopology != nil && len(yc.PCIeTopology.RootComplexes) > 0 {
		f.hasPCIe = true
		coresPerNUMA = yc.PCIeTopology.CoresPerNUMA
		if coresPerNUMA <= 0 {
			coresPerNUMA = DefaultCoresPerNUMA
		}
		for _, rc := range yc.PCIeTopology.RootComplexes {
			var cpus []int
			if rc.CPUAffinity != "" {
				cpus = parseCPURange(rc.CPUAffinity)
			} else {
				start := rc.NUMANode * coresPerNUMA
				for c := range coresPerNUMA {
					cpus = append(cpus, start+c)
				}
			}
			for _, bdf := range rc.Devices {
				lb := strings.ToLower(bdf)
				cpuByBDF[lb] = cpus
				if idx, ok := bdfToIndex[lb]; ok {
					f.numaOf[idx] = rc.NUMANode
					f.rootOf[idx] = rc.ID
				}
			}
		}
	}

	for i := range f.numDevices {
		if cpus, ok := cpuByBDF[bdfOfDev[i]]; ok {
			f.cpusOf[i] = cpus
		}
	}
}

func (f *NodeFabric) resolveSwitches(yc *YAMLConfig) map[string]bool {
	switchBDFs := map[string]bool{}
	if yc == nil || yc.NVLink == nil {
		return switchBDFs
	}
	f.version = uint32(yc.NVLink.Version)
	for si, sw := range yc.NVLink.Switches {
		f.switches = append(f.switches, NVSwitch{Index: si, BDF: sw.BDF, UUID: sw.UUID, DeviceID: sw.DeviceID})
		if bdf := strings.ToLower(strings.TrimSpace(sw.BDF)); bdf != "" {
			switchBDFs[bdf] = true
		}
	}
	return switchBDFs
}

// orderedSwitchBDFs returns the lowercased, non-empty switch BDFs in
// declaration order, used to fan auto-expanded links across switches
// deterministically.
func orderedSwitchBDFs(switches []NVSwitchConfig) []string {
	var out []string
	for _, sw := range switches {
		if bdf := strings.ToLower(strings.TrimSpace(sw.BDF)); bdf != "" {
			out = append(out, bdf)
		}
	}
	return out
}

type switchPortKey struct {
	bdf  string
	port int
}

// collectReservedSwitchPorts records every valid switch port explicitly
// claimed by an active link targeting a PCI-visible switch so auto-expansion
// skips those ports instead of colliding with them.
func collectReservedSwitchPorts(deviceLinkCfgs [][]NVLinkLinkConfig, defaults NVLinkDefaults, bdfToIndex map[string]int, switchOnPCI map[string]bool) map[switchPortKey]bool {
	reserved := map[switchPortKey]bool{}
	for _, links := range deviceLinkCfgs {
		for _, lc := range links {
			if key, ok := reservedSwitchPort(lc, defaults, bdfToIndex, switchOnPCI); ok {
				reserved[key] = true
			}
		}
	}
	return reserved
}

func linkIsActive(linkState, defaultState string) bool {
	state := linkState
	if state == "" {
		state = defaultState
	}
	return state == "" || nvlinkStateActive(state)
}

func reservedSwitchPort(lc NVLinkLinkConfig, defaults NVLinkDefaults, bdfToIndex map[string]int, switchOnPCI map[string]bool) (switchPortKey, bool) {
	if lc.RemotePort == nil || *lc.RemotePort < 0 || int64(*lc.RemotePort) > math.MaxUint32 {
		return switchPortKey{}, false
	}
	if !linkIsActive(lc.State, defaults.State) {
		return switchPortKey{}, false
	}
	swBDF := strings.ToLower(strings.TrimSpace(lc.RemotePCIBusID))
	if !switchOnPCI[swBDF] {
		return switchPortKey{}, false
	}
	kind := parseRemoteKind(lc.RemoteDeviceType)
	_, isGPU := bdfToIndex[swBDF]
	if kind == RemoteSwitch || (kind == RemoteNone && lc.RemoteIndex == nil && !isGPU) {
		return switchPortKey{bdf: swBDF, port: *lc.RemotePort}, true
	}
	return switchPortKey{}, false
}

//nolint:cyclop // existing complexity; refactor deferred
func (f *NodeFabric) resolveLinks(yc *YAMLConfig, n int, bdfOfDev []string, bdfToIndex map[string]int, switchBDFs map[string]bool) {
	if yc == nil || yc.NVLink == nil {
		return
	}
	nv := yc.NVLink

	var defaults NVLinkDefaults
	if nv.Defaults != nil {
		defaults = *nv.Defaults
	}

	// bwBytesSec drives NvLinkSpeedMbps (= bw/1e6). The per-link speed is
	// configured in Mbps so non-integer GB/s rates (NVLink5 = 53.125 GB/s =
	// 53125 Mbps) render exactly.
	var bw uint64
	if nv.BandwidthPerLinkMbps > 0 {
		bw = uint64(nv.BandwidthPerLinkMbps) * 1_000_000
	}
	dutyCycle := defaults.DutyCycle
	if dutyCycle <= 0 {
		dutyCycle = DefaultNVLinkDutyCycle
	}
	rate := float64(bw) * dutyCycle

	// Build the per-device source link lists.
	deviceLinkCfgs := make([][]NVLinkLinkConfig, n)
	for i := range nv.DeviceLinks {
		dl := nv.DeviceLinks[i]
		if dl.Index >= 0 && dl.Index < n {
			deviceLinkCfgs[dl.Index] = dl.Links
		}
	}
	// Legacy flat list maps to device index 0 (back-compat) unless device 0
	// already has an explicit device_links entry.
	if len(nv.Links) > 0 && n > 0 && deviceLinkCfgs[0] == nil {
		deviceLinkCfgs[0] = nv.Links
	}

	switchOnPCI := make(map[string]bool, len(f.switches))
	for _, sw := range f.switches {
		if sw.DeviceID != 0 {
			if bdf := strings.ToLower(strings.TrimSpace(sw.BDF)); bdf != "" {
				switchOnPCI[bdf] = true
			}
		}
	}

	// Auto-expand switch-attached links so the NV# matrix is fully populated
	// for HGX/NVSwitch profiles without hand-authoring N*links_per_gpu YAML
	// entries. A device with no explicit link list, on a profile that
	// declares NVSwitches and links_per_gpu, gets links_per_gpu active links
	// fanned round-robin across the declared switches. Each switch-attached
	// link reaches every other GPU through the shared fabric (computeNVCounts),
	// so this yields NV{links_per_gpu} between every pair (GB200 -> NV18).
	switchOrder := orderedSwitchBDFs(nv.Switches)
	if len(switchOrder) > 0 && nv.LinksPerGPU > 0 {
		reservedPorts := collectReservedSwitchPorts(deviceLinkCfgs, defaults, bdfToIndex, switchOnPCI)
		nextSwitchPort := make(map[string]int, len(switchOrder))
		want := min(nv.LinksPerGPU, f.LinkBound())
		for i := range n {
			if deviceLinkCfgs[i] != nil {
				continue
			}
			synth := make([]NVLinkLinkConfig, want)
			for k := range want {
				swBDF := switchOrder[k%len(switchOrder)]
				cfg := NVLinkLinkConfig{
					Link:             k,
					State:            defaults.State,
					RemoteDeviceType: "switch",
					RemotePCIBusID:   swBDF,
				}
				if switchOnPCI[swBDF] {
					port := nextSwitchPort[swBDF]
					for reservedPorts[switchPortKey{bdf: swBDF, port: port}] {
						port++
					}
					nextSwitchPort[swBDF] = port + 1
					cfg.RemotePort = &port
				}
				synth[k] = cfg
			}
			deviceLinkCfgs[i] = synth
		}
	}

	for i := range n {
		for _, lc := range deviceLinkCfgs[i] {
			rl := resolveLink(lc, defaults, uint32(nv.Version), bw, rate, defaults.CounterSeed, defaults.ErrorRate, bdfOfDev, bdfToIndex, switchBDFs, switchOnPCI)
			f.links[i] = append(f.links[i], rl)
			if lc.RemotePort != nil && (*lc.RemotePort < 0 || int64(*lc.RemotePort) > math.MaxUint32) {
				f.warnings = append(f.warnings, fmt.Sprintf(
					"device %d link %d: remote_port %d out of uint32 range, ignoring",
					i, lc.Link, *lc.RemotePort))
			}
			if rl.Active && rl.RemoteBDF != "" && rl.RemoteKind != RemoteCPU &&
				rl.RemoteKind != RemoteSwitch && rl.RemotePeer < 0 {
				f.warnings = append(f.warnings, fmt.Sprintf(
					"device %d link %d: remote_pci_bus_id %q resolves to no known device or switch",
					i, rl.Link, rl.RemoteBDF))
			}
		}
	}
}

//nolint:cyclop // existing complexity; refactor deferred
func resolveLink(lc NVLinkLinkConfig, defaults NVLinkDefaults, version uint32, bw uint64, rate float64, seed uint64, errRate float64, bdfOfDev []string, bdfToIndex map[string]int, switchBDFs, switchOnPCI map[string]bool) ResolvedLink {
	state := lc.State
	if state == "" {
		state = defaults.State
	}
	// A declared link with no explicit state defaults to active.
	active := state == "" || nvlinkStateActive(state)

	kind := parseRemoteKind(lc.RemoteDeviceType)
	remoteBDF := strings.TrimSpace(lc.RemotePCIBusID)
	if strings.EqualFold(remoteBDF, "n/a") {
		remoteBDF = ""
	}
	peer := -1

	switch {
	case lc.RemoteIndex != nil:
		peer = *lc.RemoteIndex
		if kind == RemoteNone {
			kind = RemoteGPU
		}
		if remoteBDF == "" && peer >= 0 && peer < len(bdfOfDev) {
			remoteBDF = bdfOfDev[peer]
		}
	case remoteBDF != "":
		lb := strings.ToLower(remoteBDF)
		if idx, ok := bdfToIndex[lb]; ok {
			peer = idx
			if kind == RemoteNone {
				kind = RemoteGPU
			}
		} else if switchBDFs[lb] {
			kind = RemoteSwitch
		}
	}

	caps := uint32(0)
	if active {
		switch kind {
		case RemoteCPU:
			caps = capBit(nvml.NVLINK_CAP_SYSMEM_ACCESS) | capBit(nvml.NVLINK_CAP_VALID)
		default:
			caps = defaultNVLinkCaps
		}
	}

	remoteOnPCI := kind == RemoteSwitch && switchOnPCI[strings.ToLower(remoteBDF)]
	var remotePort uint32
	if lc.RemotePort != nil && *lc.RemotePort >= 0 && int64(*lc.RemotePort) <= math.MaxUint32 {
		remotePort = uint32(*lc.RemotePort)
	}

	return ResolvedLink{
		Link:        lc.Link,
		Active:      active,
		RemoteKind:  kind,
		RemoteBDF:   remoteBDF,
		RemotePeer:  peer,
		RemotePort:  remotePort,
		RemoteOnPCI: remoteOnPCI,
		Version:     version,
		Caps:        caps,
		bwBytesSec:  bw,
		seed:        seed,
		rate:        rate,
		errSeed:     0,
		errRate:     errRate,
	}
}

//nolint:cyclop // existing complexity; refactor deferred
func (f *NodeFabric) computeNVCounts() {
	switchLinks := make([]int, f.numDevices)
	for i := range f.numDevices {
		for _, l := range f.links[i] {
			if !l.Active {
				continue
			}
			switch l.RemoteKind {
			case RemoteGPU:
				if l.RemotePeer >= 0 && l.RemotePeer < f.numDevices && l.RemotePeer != i {
					f.nvCount[i][l.RemotePeer]++
				}
			case RemoteSwitch:
				switchLinks[i]++
			default:
				// RemoteNone / RemoteCPU: not peer-attached; not counted.
			}
		}
	}
	// Switch-attached links reach every other GPU through the shared
	// NVSwitch fabric, so each peer sees the full switch link count
	// (this is what yields GB200's NV18 across every GPU pair).
	for i := range f.numDevices {
		if switchLinks[i] == 0 {
			continue
		}
		for j := range f.numDevices {
			if j != i && switchLinks[j] > 0 {
				f.nvCount[i][j] += switchLinks[i]
			}
		}
	}
}

func (f *NodeFabric) computePCIeLevels() {
	for i := range f.numDevices {
		for j := range f.numDevices {
			switch {
			case i == j:
				f.pcieLevel[i][j] = nvml.TOPOLOGY_INTERNAL
			case !f.hasPCIe:
				f.pcieLevel[i][j] = nvml.TOPOLOGY_SINGLE
			case f.numaOf[i] != f.numaOf[j]:
				f.pcieLevel[i][j] = nvml.TOPOLOGY_SYSTEM
			case f.rootOf[i] != "" && f.rootOf[i] == f.rootOf[j]:
				f.pcieLevel[i][j] = nvml.TOPOLOGY_SINGLE
			default:
				f.pcieLevel[i][j] = nvml.TOPOLOGY_HOSTBRIDGE
			}
		}
	}
}

// Validate returns human-readable warnings about the nvlink block: unresolved
// endpoints, and a bandwidth-mode setting that contradicts itself. Runtime
// callers warn-and-continue; the built-in profile test asserts this is empty
// for shipped profiles (decision D-b).
func (f *NodeFabric) Validate() []string {
	return f.warnings
}

// NumDevices returns the number of devices modeled by the fabric.
func (f *NodeFabric) NumDevices() int { return f.numDevices }

// C2CEnabled reports whether the node's nvlink block declares an NVLink-C2C
// link to the host CPU. Nil-safe: legacy/default mode builds no fabric, and
// a GPU with no declared NVLink topology has no C2C link either.
func (f *NodeFabric) C2CEnabled() bool {
	if f == nil {
		return false
	}
	return f.c2cEnabled
}

// NvleEnabled reports whether the node's nvlink block declares NVLink
// encryption. Nil-safe: legacy/default mode builds no fabric.
func (f *NodeFabric) NvleEnabled() bool {
	if f == nil {
		return false
	}
	return f.nvleEnabled
}

// NvlinkFirmware returns the configured NVLink firmware table in ucodeType
// order, or nil when the profile declared none. Nil-safe: legacy/default mode
// builds no fabric.
func (f *NodeFabric) NvlinkFirmware() []NvlinkFirmwareVersion {
	if f == nil {
		return nil
	}
	return f.nvlinkFirmware
}

// NvlinkBwModeScope returns which NVML function family answers for the
// bandwidth mode, or "" when none does. Nil-safe: legacy/default mode builds
// no fabric.
func (f *NodeFabric) NvlinkBwModeScope() NVLinkBwModeScope {
	if f == nil {
		return ""
	}
	return f.nvlinkBw.scope
}

// NvlinkSupportedBwModes returns the configured supported bandwidth-mode
// list, or nil when the profile did not declare one.
func (f *NodeFabric) NvlinkSupportedBwModes() []uint8 {
	if f == nil {
		return nil
	}
	return f.nvlinkBw.supported
}

// NvlinkConfiguredBwMode returns the configured initial bandwidth mode and
// whether the profile declared one at all.
func (f *NodeFabric) NvlinkConfiguredBwMode() (uint8, bool) {
	if f == nil || f.nvlinkBw.mode == nil {
		return 0, false
	}
	return *f.nvlinkBw.mode, true
}

// HasPCIeTopology reports whether root-complex / NUMA facts were supplied.
func (f *NodeFabric) HasPCIeTopology() bool { return f.hasPCIe }

// P2PStatusOverride returns the profile's explicit P2P status override for
// capIdx, if any. Nil-safe.
func (f *NodeFabric) P2PStatusOverride(capIdx nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, bool) {
	if f == nil || capIdx < nvml.P2P_CAPS_INDEX_READ || capIdx > nvml.P2P_CAPS_INDEX_UNKNOWN {
		return nvml.P2P_STATUS_UNKNOWN, false
	}
	if !f.p2pStatusSet[capIdx] {
		return nvml.P2P_STATUS_UNKNOWN, false
	}
	return f.p2pStatusVal[capIdx], true
}

// Switches returns the NVSwitch endpoint list.
func (f *NodeFabric) Switches() []NVSwitch { return f.switches }

// LinkBound is the exclusive upper bound of a valid link index: the
// configured driver's NVML_NVLINK_MAX_LINKS.
func (f *NodeFabric) LinkBound() int {
	if f == nil || f.linkBound == 0 {
		return nvLinkLegacyMaxLinks
	}
	return f.linkBound
}

// Link returns the resolved link for (dev, link) and whether it exists.
func (f *NodeFabric) Link(dev, link int) (ResolvedLink, bool) {
	if dev < 0 || dev >= f.numDevices {
		return ResolvedLink{}, false
	}
	for _, l := range f.links[dev] {
		if l.Link == link {
			return l, true
		}
	}
	return ResolvedLink{}, false
}

// HasNvlink reports whether a device has NVLink at all, either because the
// profile declares a per-GPU link count or because the fabric resolved links
// for it. Either is enough: a profile may hand-author links without a count.
func (f *NodeFabric) HasNvlink(dev int) bool {
	if f == nil {
		return false
	}
	return f.nvlinkDeclaredLinks > 0 || f.NumLinks(dev) > 0
}

// NumLinks returns the number of resolved links for a device.
func (f *NodeFabric) NumLinks(dev int) int {
	if dev < 0 || dev >= f.numDevices {
		return 0
	}
	return len(f.links[dev])
}

// NVLinkCount returns the number of NVLinks between GPU a and GPU b.
func (f *NodeFabric) NVLinkCount(a, b int) int {
	if a < 0 || a >= f.numDevices || b < 0 || b >= f.numDevices {
		return 0
	}
	return f.nvCount[a][b]
}

// TopoLevel returns the pairwise PCIe topology level between a and b.
func (f *NodeFabric) TopoLevel(a, b int) nvml.GpuTopologyLevel {
	if a < 0 || a >= f.numDevices || b < 0 || b >= f.numDevices {
		return nvml.TOPOLOGY_SINGLE
	}
	return f.pcieLevel[a][b]
}

// NumaNode returns the NUMA node for a device (-1 when unknown).
func (f *NodeFabric) NumaNode(dev int) int {
	if dev < 0 || dev >= f.numDevices || !f.hasPCIe {
		return -1
	}
	return f.numaOf[dev]
}

// CPUs returns the CPU id list affined to a device.
func (f *NodeFabric) CPUs(dev int) []int {
	if dev < 0 || dev >= f.numDevices {
		return nil
	}
	return f.cpusOf[dev]
}

// BoardLinkCount returns the total number of NVLink ports on a device,
// including inactive links, bounded by the driver's LinkBound. Indices
// 0..count-1 are the board's ports, derived from nvlink.links_per_gpu and the
// highest declared link index (+1). This backs NVML_FI_DEV_NVLINK_LINK_COUNT
// (field 91), which reports the board's port count even when one or more links
// are down so consumers iterate 0..count-1 to probe per-link state.
func (f *NodeFabric) BoardLinkCount(dev int) int {
	if f == nil || dev < 0 || dev >= f.numDevices {
		return 0
	}
	n := max(0, f.nvlinkDeclaredLinks)
	for _, l := range f.links[dev] {
		n = max(n, l.Link+1)
	}
	return min(n, f.LinkBound())
}

// ActiveLinkCount returns the number of active NVLinks on a device. This
// gates low-power threshold support (supportsNvlinkLowPower and
// fiNvlinkPowerThreshold*).
func (f *NodeFabric) ActiveLinkCount(dev int) int {
	if dev < 0 || dev >= f.numDevices {
		return 0
	}
	n := 0
	for _, l := range f.links[dev] {
		if l.Active {
			n++
		}
	}
	return n
}

// NVSwitchConnectedLinkCount returns the number of a device's active NVLinks
// whose remote endpoint is an NVSwitch. This backs
// NVML_FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT (field 147), which the 580
// nvidia-smi reads per GPU in `topo -m` to detect an NVSwitch fabric and draw
// NV<count> between every switch-connected GPU pair. Returns 0 for direct or
// non-NVLink topologies (no switch endpoints), so those render no NV#.
func (f *NodeFabric) NVSwitchConnectedLinkCount(dev int) int {
	if dev < 0 || dev >= f.numDevices {
		return 0
	}
	n := 0
	for _, l := range f.links[dev] {
		if l.Active && l.RemoteKind == RemoteSwitch {
			n++
		}
	}
	return n
}

// NvLinkSpeedMbps returns the per-link speed in MB/s (NVML reports NVLink
// speed in MBps) and whether the link is active. Derived from the
// configured per-link bandwidth.
func (f *NodeFabric) NvLinkSpeedMbps(dev, link int) (uint64, bool) {
	l, ok := f.Link(dev, link)
	if !ok || !l.Active {
		return 0, false
	}
	return l.bwBytesSec / 1_000_000, true
}

// FirstActiveLink returns the index of the lowest-numbered active link on a
// device and whether one exists. Used for the "common" speed field.
func (f *NodeFabric) FirstActiveLink(dev int) (int, bool) {
	if dev < 0 || dev >= f.numDevices {
		return 0, false
	}
	best := -1
	for _, l := range f.links[dev] {
		if l.Active && (best < 0 || l.Link < best) {
			best = l.Link
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

// LinkVersion returns the NVLink version for a link, falling back to the
// fabric-wide version when the link carries none.
func (f *NodeFabric) LinkVersion(dev, link int) uint32 {
	if l, ok := f.Link(dev, link); ok && l.Version != 0 {
		return l.Version
	}
	return f.version
}

// NvLinkCounters returns the deterministic (rx, tx) utilization counters
// for a link at the given time. Pure function of immutable config + clock.
func (f *NodeFabric) NvLinkCounters(dev, link int, now time.Time) (uint64, uint64) {
	l, ok := f.Link(dev, link)
	if !ok || !l.Active {
		return 0, 0
	}
	v := accrue(l.seed, l.rate, f.epoch, now)
	return v, v
}

// NvLinkErrorCount returns the deterministic error counter for a link.
func (f *NodeFabric) NvLinkErrorCount(dev, link int, now time.Time) uint64 {
	l, ok := f.Link(dev, link)
	if !ok || !l.Active {
		return 0
	}
	return accrue(l.errSeed, l.errRate, f.epoch, now)
}

// accrue is the monotonic wall-clock accrual: seed + floor((now-epoch)*rate).
func accrue(seed uint64, rate float64, epoch, now time.Time) uint64 {
	if rate <= 0 {
		return seed
	}
	dt := now.Sub(epoch).Seconds()
	if dt <= 0 {
		return seed
	}
	return seed + uint64(math.Floor(dt*rate))
}

// CPUAffinityMask packs the device's CPU set into a little-endian bitmask
// of `words` 64-bit words (the layout nvmlDeviceGetCpuAffinity expects).
func (f *NodeFabric) CPUAffinityMask(dev, words int) []uint64 {
	mask := make([]uint64, words)
	if words <= 0 {
		return mask
	}
	for _, cpu := range f.CPUs(dev) {
		if cpu < 0 {
			continue
		}
		w := cpu / 64
		if w >= words {
			continue
		}
		mask[w] |= uint64(1) << uint(cpu%64)
	}
	return mask
}

// MemoryAffinityMask packs the device's NUMA node into a little-endian
// bitmask of `words` 64-bit words.
func (f *NodeFabric) MemoryAffinityMask(dev, words int) []uint64 {
	mask := make([]uint64, words)
	if words <= 0 {
		return mask
	}
	node := f.NumaNode(dev)
	if node < 0 {
		return mask
	}
	w := node / 64
	if w < words {
		mask[w] |= uint64(1) << uint(node%64)
	}
	return mask
}

func parseRemoteKind(s string) RemoteKind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "gpu":
		return RemoteGPU
	case "switch", "nvswitch":
		return RemoteSwitch
	case "cpu", "c2c":
		return RemoteCPU
	default:
		return RemoteNone
	}
}

// nvlinkStateActive normalizes the link state strings real configs use.
func nvlinkStateActive(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "active", "up", "enabled":
		return true
	default:
		return false
	}
}

// parseCPURange parses "0-71", "0,2,4", or "0-3,8-11" into a CPU id list.
func parseCPURange(s string) []int {
	var out []int
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if lo, hi, ok := strings.Cut(part, "-"); ok {
			start, err1 := strconv.Atoi(strings.TrimSpace(lo))
			end, err2 := strconv.Atoi(strings.TrimSpace(hi))
			if err1 != nil || err2 != nil || end < start {
				continue
			}
			for c := start; c <= end; c++ {
				out = append(out, c)
			}
			continue
		}
		if c, err := strconv.Atoi(part); err == nil {
			out = append(out, c)
		}
	}
	return out
}

// configuredDriver is the driver the mock reports: the chart's driverVersion,
// else the profile's system.driver_version.
func configuredDriver(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.DriverVersion != "" {
		return cfg.DriverVersion
	}
	if cfg.YAMLConfig != nil {
		return cfg.YAMLConfig.System.DriverVersion
	}
	return ""
}
