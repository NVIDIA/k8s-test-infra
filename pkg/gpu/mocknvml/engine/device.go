// Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxa100"
	mockserver "github.com/NVIDIA/go-nvml/pkg/nvml/mock/server"

	"github.com/NVIDIA/k8s-test-infra/internal/gpuarch"
)

// nvmlStructVersion computes NVML_STRUCT_VERSION(size, ver) = size | (ver << 24).
// This matches the NVML C macro encoding used for versioned structs.
func nvmlStructVersion(structSize uintptr, version uint32) uint32 {
	return uint32(structSize) | (version << 24)
}

// MaxDevices is the maximum number of devices supported by the mock server.
const MaxDevices = 8

// DefaultBAR1SizeMB is the default simulated BAR1 aperture size in megabytes.
const DefaultBAR1SizeMB = 256

// ConfigurableDevice wraps dgxa100.Device and adds YAML-based configuration support
type ConfigurableDevice struct {
	*dgxa100.Device
	fabric      *NodeFabric
	coco        CoCoSpec
	index       int
	nvmlIndex   atomic.Int64
	minorNumber int

	// baseConfig is the pristine, merged (defaults+per-device) YAML config.
	// It is immutable after construction and is the base every config override merges
	// over. May be nil in legacy/default mode.
	baseConfig *DeviceConfig

	// effective holds the current DeviceConfig (baseConfig + config override). Swapped
	// atomically on refresh so concurrent getters never see a torn value.
	effective atomic.Pointer[DeviceConfig]

	// Cached computed values
	bar1Memory nvml.BAR1Memory
	pciInfo    nvml.PciInfo
	boardID    uint32
	// gpuID is the PCI-derived ID that names this GPU, and only it, in the
	// CPER log and system events. It is the board ID unless the profile puts
	// the GPU on a board it shares, so the two are kept apart.
	gpuID uint32
	// multiGPUBoard is set once every device exists, when another GPU on the
	// node turns out to report the same board ID. See markSharedBoards.
	multiGPUBoard bool

	// absentNotSupported is the profile's absent_features: not_supported; see
	// absent_features.go.
	absentNotSupported bool

	// driverVersion is the driver the mock reports; see nvlink_telemetry.go.
	driverVersion string

	// migState is the device's MIG partitioning. Non-nil on every physical
	// GPU (it also records that a board is not MIG-capable); nil on MIG
	// devices, which cannot themselves be partitioned.
	migState *migState

	// mig is set only when this device IS a MIG device rather than a physical
	// GPU, and carries the identity and attributes that differ from its
	// parent. See migIdentity for why MIG devices reuse this type.
	mig *migIdentity

	// nodeUUIDs holds the UUID of every GPU on the node, by index, so the
	// NVLE key setup can check a peer's private info. See linkNodeUUIDs.
	nodeUUIDs []string

	// hostname holds the value nvmlDeviceSetHostname_v1 recorded, nil until
	// something sets one. Atomic because the bridge's exports run on whichever
	// thread the consumer calls from.
	hostname atomic.Pointer[string]

	// dynamicMetrics holds the current simulator (nil == static mode). It is
	// swapped atomically on refresh so a runtime config override that edits
	// dynamic_metrics (e.g. pinning temperature) takes effect on the next
	// getter without restarting the consumer. Read via Load() in the getters.
	dynamicMetrics atomic.Pointer[dynamicMetricsSimulator]

	// failure holds the current injector (nil == healthy). Swapped atomically
	// on refresh. Read via failureInjector().
	failure atomic.Pointer[failureInjector]

	// throttle accrues per-cause clocks-event time. Created on first read
	// (see throttleAccrual) and deliberately NOT swapped on config refresh:
	// the time a GPU has already spent throttled is not something a runtime
	// override can take back.
	throttle atomic.Pointer[throttleAccrual]

	// appliedMIG is the MIG config reconcileMIG last acted on. Comparing
	// against it is what keeps an unrelated override — a pinned temperature —
	// from tearing a partitioned board down and rebuilding it.
	appliedMIG *MIGConfig

	// migDirty asks for one reconcile the document cannot ask for itself. See
	// MarkMIGDirty: a mutation this process applied but could not record
	// leaves the board ahead of a file that never changed, so neither the
	// generation nor appliedMIG would report anything to do.
	migDirty atomic.Bool

	// onRepartition reports what a repartition destroyed: the MIG devices, and
	// the instances they were derived from. The handle tables live on Engine
	// and a device has no back-reference to it, so the engine supplies this at
	// construction; it is nil for a device a test drives directly.
	onRepartition func(retired migRetired)

	// refresh bookkeeping
	refreshMu  sync.Mutex
	appliedGen atomic.Uint64
}

// NewConfigurableDevice creates a device with YAML configuration. The
// shared, immutable *NodeFabric carries the node-level NVLink / PCIe /
// affinity topology; this device only needs its own index to derive its
// per-device view. fabric may be nil (legacy/default mode) in which case
// the NVLink and topology getters fall back to per-device defaults.
func NewConfigurableDevice(index int, baseDevice *mockserver.Device, config *DeviceConfig, uuid string, pciBusID string, minorNumber int, fabric *NodeFabric) *ConfigurableDevice {
	dev := &ConfigurableDevice{
		Device:      baseDevice,
		fabric:      fabric,
		index:       index,
		minorNumber: minorNumber,
		baseConfig:  config,
	}
	dev.seedFromConfig(config, uuid, pciBusID, minorNumber)

	debugLog("[DEVICE %d] Created: name=%s uuid=%s pci=%s\n", index, dev.Config.Name, dev.UUID, dev.PciBusID)

	return dev
}

// seedFromConfig brings the device up on what its YAML profile declares, which
// is the state every later refresh reconciles away from.
//
// It holds the refresh lock for the whole of construction because some of the
// steps below read the effective config through ordinary getters, and those
// refresh. A refresh that ran here would reconcile against a device that is
// only half assembled — one whose migState does not exist yet reads as a board
// that is not MIG-capable — and would then record the override document as
// applied, so no later refresh would revisit it. refresh takes this lock with
// TryLock, so those nested calls become no-ops and appliedGen stays 0, leaving
// the document to the first refresh that runs against complete state.
func (d *ConfigurableDevice) seedFromConfig(config *DeviceConfig, uuid, pciBusID string, minorNumber int) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	d.nvmlIndex.Store(int64(d.index))

	// Override base device properties from config
	applyDeviceBaseOverrides(d, config)

	// Override UUID if provided
	if uuid != "" {
		d.UUID = uuid
	}

	// Override PCI bus ID if provided
	if pciBusID != "" {
		d.PciBusID = pciBusID
	}

	// Set minor number
	d.Minor = minorNumber

	// Initialize cached values from the base config. These run once at
	// construction and intentionally use the base (pre-config override) config.
	d.initBAR1Memory(config)
	d.initPciInfo(config)

	// Enable dynamic metric simulation if the YAML opts in. Leaving
	// config.DynamicMetrics nil preserves the historical static behavior.
	if config != nil && config.DynamicMetrics != nil {
		d.dynamicMetrics.Store(newDynamicMetricsSimulator(config.DynamicMetrics))
	}

	// Seed effective config + injector from the base. appliedGen stays 0 so
	// the first config override generation observed triggers a refresh.
	initial := config
	if initial == nil {
		initial = &DeviceConfig{}
	}
	d.effective.Store(initial)

	// Enable failure injection (lost/fallen_off_bus/ecc_uncorrectable)
	// when the YAML opts in. newFailureInjector returns nil for the
	// default healthy mode, so the per-call hot path stays a single
	// nil check.
	if config != nil && config.Failure != nil {
		d.failure.Store(newFailureInjector(config.Failure))
	}

	// Last, because resolving the board's MIG tables and materializing any
	// declared partitions both read the effective config set above.
	d.initMIG(config)
}

// applyDeviceBaseOverrides copies whichever base fields the YAML profile
// explicitly set (Name / Architecture / Brand / ComputeCapability / Memory)
// onto the pre-built ConfigurableDevice. Everything else is left at the
// dgxa100 base or the go-nvml mock defaults so an empty profile still yields
// a working device.
func applyDeviceBaseOverrides(dev *ConfigurableDevice, config *DeviceConfig) {
	if config == nil {
		return
	}
	if config.Name != "" {
		dev.Config.Name = config.Name
	}
	if config.Architecture != "" {
		dev.Config.Architecture = parseArchitecture(config.Architecture)
	}
	if config.Brand != "" {
		dev.Config.Brand = parseBrand(config.Brand)
	}
	if config.ComputeCapability != nil {
		dev.Config.CudaMajor = config.ComputeCapability.Major
		dev.Config.CudaMinor = config.ComputeCapability.Minor
	}
	if config.Memory != nil {
		dev.MemoryInfo = nvml.Memory{
			Total: config.Memory.TotalBytes,
			Free:  config.Memory.FreeBytes,
			Used:  config.Memory.UsedBytes,
		}
	}
}

// cfg returns the current effective device config, applying any pending
// config override refresh first. Never returns nil (returns an empty config when the
// device was built without YAML, matching the previous nil-config getters that
// checked for nil).
func (d *ConfigurableDevice) cfg() *DeviceConfig {
	d.refresh()
	return d.effective.Load()
}

// failureInjector returns the current injector (nil == healthy) after applying
// any pending config override refresh.
func (d *ConfigurableDevice) failureInjector() *failureInjector {
	d.refresh()
	return d.failure.Load()
}

// refresh recomputes the effective config and failure injector when the
// config override generation has advanced since this device last applied it. The
// generation check is a cheap atomic compare on the hot path; the merge only
// runs when overrides actually changed.
func (d *ConfigurableDevice) refresh() {
	gen, doc := configOverrides.snapshot()
	// The dirty flag is consulted alongside the generation because a device
	// can be out of step with a document that never changed; reconcileMIG
	// clears it. Costing the hot path one atomic load keeps that case from
	// needing a second refresh entry point of its own.
	if d.hasApplied(gen) {
		return
	}
	// TryLock rather than Lock: reconcileMIG rebuilds the partitioning through
	// failure-guarded NVML methods that call back into refresh on this same
	// goroutine, and refreshMu is not reentrant. It is the only reconciler that
	// re-enters — a blocking Lock was correct until it existed. A caller that
	// cannot take the lock proceeds with whatever the holder has published so
	// far — the previous config, and state a reconciler may still be rebuilding
	// — and converges on a later call, since appliedGen is not advanced until
	// the reconcilers finish.
	//
	// The reverse direction is a deadlock rather than a no-op: reconcileMIG
	// takes migState.mu, so a goroutine already holding that lock must never
	// reach a getter that refreshes. Such callers read the config already
	// published instead — effectiveMemoryInfo rather than memoryInfo, and the
	// Locked-suffixed migState accessors. Nothing detects the violation: it
	// only self-deadlocks when the document generation advances between the
	// outer refresh and the inner call.
	if !d.refreshMu.TryLock() {
		return
	}
	defer d.refreshMu.Unlock()
	d.refreshLocked(gen, doc)
}

// hasApplied reports whether this device has already moved past gen, or is at
// gen with no MIG drift to reconcile. Generations only increase, so a caller
// holding a snapshot from before a newer write was applied must not overwrite
// the newer config or rewind appliedGen.
func (d *ConfigurableDevice) hasApplied(gen uint64) bool {
	applied := d.appliedGen.Load()
	return applied > gen || (applied == gen && !d.migDirty.Load())
}

// applyOwnWrite applies the override document a setter has just written
// before the setter returns, so the setter's own thread reads the write back.
// A plain refresh is not enough: while another thread holds the refresh lock
// applying the document as it was before the write, refresh returns at once
// and the caller would read the previous config.
//
// It blocks on the refresh lock, so it must only run at the top of an NVML
// call, never from a reconciler that refresh itself runs.
func (d *ConfigurableDevice) applyOwnWrite() {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	gen, doc := configOverrides.snapshot()
	d.refreshLocked(gen, doc)
}

// refreshLocked applies the document at gen unless the device already has.
// The caller holds refreshMu.
func (d *ConfigurableDevice) refreshLocked(gen uint64, doc *ConfigOverrideDoc) {
	if d.hasApplied(gen) {
		return
	}

	patch := doc.DeviceConfigOverride(d.index)
	merged, err := MergeDeviceConfig(d.BaseConfig(), patch)
	if err != nil {
		warnLog("[CONFIG-OVERRIDE] device %d: %v (keeping previous config)\n", d.index, err)
		// A dirty device is still owed its reconcile, and the mark has to be
		// consumed on this path or it would defeat the generation store below
		// and re-merge the same unusable patch on every call. The config kept
		// is the last one that merged, so that is what the board is pulled
		// back to — the drift the mark reports is against the document, and
		// this is the most of the document still readable.
		if d.migDirty.Load() {
			d.reconcileMIG(d.effective.Load().MIG)
		}
		d.appliedGen.Store(gen) // avoid hot re-merge on a bad doc
		return
	}
	d.effective.Store(merged)
	d.reconcileFailure(merged.Failure)
	d.reconcileDynamicMetrics(merged.DynamicMetrics)
	d.reconcileMIG(merged.MIG)
	d.appliedGen.Store(gen)
}

// reconcileDynamicMetrics rebuilds the dynamic-metrics simulator when the
// effective DynamicMetrics config changed — e.g. a runtime config override pinned
// dynamic_metrics.temperature. Without this the simulator would stay frozen at
// its construction-time config and runtime edits to temperature/power/
// utilization would never surface. The rebuild resets the simulator's ramp
// phase and RNG, which is acceptable for a mock; we skip it (preserving the
// running ramp) whenever the config is byte-for-byte unchanged so config override edits
// to unrelated fields don't disturb the simulation.
func (d *ConfigurableDevice) reconcileDynamicMetrics(cfg *DynamicMetricsConfig) {
	var curCfg *DynamicMetricsConfig
	if cur := d.dynamicMetrics.Load(); cur != nil {
		curCfg = cur.cfg
	}
	if reflect.DeepEqual(curCfg, cfg) {
		return
	}
	d.dynamicMetrics.Store(newDynamicMetricsSimulator(cfg))
}

// reconcileFailure aligns the injector with the effective failure config.
// The existing injector is kept only when the mode AND its parameters are
// unchanged, so accumulated ECC counters survive a config override edit to an
// unrelated field. A changed mode — or a same-mode edit to after_calls / xid /
// probability / seed — installs a fresh injector so runtime parameter changes
// take effect. healthy clears the injector entirely.
func (d *ConfigurableDevice) reconcileFailure(cfg *FailureInjectionConfig) {
	cur := d.failure.Load()
	newMode := FailureModeHealthy
	if cfg != nil {
		newMode = normalizedMode(cfg.Mode)
	}
	if newMode == FailureModeHealthy {
		if cur.Mode() != FailureModeHealthy {
			d.failure.Store(nil)
		}
		return
	}
	// Same mode and identical parameters: keep the injector so its accumulated
	// state (call count, tripped, ECC counters) is preserved.
	if cur.Mode() == newMode && cur.sameConfig(cfg) {
		return
	}
	d.failure.Store(newFailureInjector(cfg))
}

func (d *ConfigurableDevice) initBAR1Memory(config *DeviceConfig) {
	if config != nil && config.BAR1Memory != nil {
		d.bar1Memory = nvml.BAR1Memory{
			Bar1Total: config.BAR1Memory.TotalBytes,
			Bar1Free:  config.BAR1Memory.FreeBytes,
			Bar1Used:  config.BAR1Memory.UsedBytes,
		}
	} else {
		// Default: 256 MiB (will be 64 GiB for A100 from YAML)
		bar1Bytes := uint64(DefaultBAR1SizeMB * 1024 * 1024)
		d.bar1Memory = nvml.BAR1Memory{
			Bar1Total: bar1Bytes,
			Bar1Free:  bar1Bytes,
			Bar1Used:  0,
		}
	}
}

// ParsePCIBusID parses a PCI bus ID string into its components.
// Accepts formats: "DDDD:BB:DD.F" or "BB:DD.F" where D=domain, B=bus, D=device, F=function.
// Returns error if format is invalid.
func ParsePCIBusID(busID string) (domain, bus, device, function uint32, err error) {
	if busID == "" {
		return 0, 0, 0, 0, errors.New("empty PCI bus ID")
	}

	// Try standard format: DDDD:BB:DD.F (domain:bus:device.function)
	n, _ := fmt.Sscanf(busID, "%x:%x:%x.%x", &domain, &bus, &device, &function)
	if n == 4 {
		return domain, bus, device, function, nil
	}

	// Try short format: BB:DD.F (bus:device.function, domain=0)
	domain = 0
	n, _ = fmt.Sscanf(busID, "%x:%x.%x", &bus, &device, &function)
	if n == 3 {
		return domain, bus, device, function, nil
	}

	return 0, 0, 0, 0, fmt.Errorf("invalid PCI bus ID format: %q (expected DDDD:BB:DD.F or BB:DD.F)", busID)
}

// formatPCIBusID renders a parsed PCI address in NVML's busId format
// (NVML_DEVICE_PCI_BUS_ID_FMT, "%08X:%02X:%02X.0"). The 8-digit domain is not
// cosmetic: consumers recover a Linux sysfs BDF from busId by stripping its
// leading "0000" (go-nvlib's device.GetPCIBusID), so a narrower domain here
// yields a malformed address such as ":07:00.0" and every /sys/bus/pci lookup
// the consumer builds from it misses. Unlike NVML we carry the function digit
// through rather than hard-coding .0, so a multi-function BDF survives.
func formatPCIBusID(domain, bus, device, function uint32) string {
	return fmt.Sprintf("%08X:%02X:%02X.%X", domain, bus, device, function)
}

// formatPCIBusIDLegacy renders the same address in the narrower form NVML puts
// in busIdLegacy (NVML_DEVICE_PCI_BUS_ID_LEGACY_FMT, "%04X:%02X:%02X.0"), which
// is also the canonical Linux sysfs BDF that profiles declare.
func formatPCIBusIDLegacy(domain, bus, device, function uint32) string {
	return fmt.Sprintf("%04X:%02X:%02X.%X", domain, bus, device, function)
}

// canonicalPCIBusID reduces every accepted spelling of one PCI address to a
// single comparable string, so a lookup is insensitive to domain width and case
// the way real NVML is. An unparseable address is upper-cased and handed back
// unchanged: it still matches a device configured with the same unparseable
// value, and can never collide with a well-formed one.
func canonicalPCIBusID(busID string) string {
	domain, bus, device, function, err := ParsePCIBusID(busID)
	if err != nil {
		return strings.ToUpper(busID)
	}
	return formatPCIBusID(domain, bus, device, function)
}

func (d *ConfigurableDevice) initPciInfo(config *DeviceConfig) {
	var domain, bus, device, function uint32
	// An unparseable bus ID is reported back verbatim: rendering the zeroed
	// tuple instead would present a plausible 00000000:00:00.0 and hide the
	// misconfiguration from whoever wrote the profile.
	busID, legacyBusID := d.PciBusID, d.PciBusID

	if d.PciBusID != "" {
		var err error
		domain, bus, device, function, err = ParsePCIBusID(d.PciBusID)
		if err != nil {
			debugLog("[DEVICE %d] Warning: %v, using defaults\n", d.index, err)
			// Use default values (zeros) on parse failure
		} else {
			busID = formatPCIBusID(domain, bus, device, function)
			legacyBusID = formatPCIBusIDLegacy(domain, bus, device, function)
		}
	}

	d.pciInfo = nvml.PciInfo{
		Domain: domain,
		Bus:    bus,
		Device: device,
	}
	d.gpuID = deriveBoardID(domain, bus, device, function)
	d.boardID = d.gpuID
	if config != nil && config.BoardID != nil {
		d.boardID = uint32(*config.BoardID) // validateBoardIDs keeps it in 32 bits
	}

	// Set PCI device ID from config or default
	if config != nil && config.PCI != nil {
		if config.PCI.DeviceID != 0 {
			d.pciInfo.PciDeviceId = config.PCI.DeviceID
		}
		if config.PCI.SubsystemID != 0 {
			d.pciInfo.PciSubSystemId = config.PCI.SubsystemID
		}
	} else {
		// Default A100 IDs, as the captured board reports them (see
		// tests/e2e/go/assertions/nvidiasmi/testdata/hardware/qx-a100.xml and
		// TestDefaultPCIIdentityMatchesA100Capture).
		d.pciInfo.PciDeviceId = 0x20B010DE
		d.pciInfo.PciSubSystemId = 0x134F10DE
	}

	// Populate both the modern busId ([32]) and the legacy busIdLegacy ([16])
	// strings, each in its own NVML format. Real NVML fills both; consumers that
	// read busIdLegacy — e.g. NVSentinel's metadata-collector, which derives each
	// GPU's pci_address from nvmlPciInfo_t.busIdLegacy — get an empty string
	// otherwise.
	writeBusID(d.pciInfo.BusId[:], busID)
	writeBusID(d.pciInfo.BusIdLegacy[:], legacyBusID)
}

// deriveBoardID encodes a PCI address the way NVML derives nvmlDeviceGetBoardId:
// the domain in the upper half, and the Linux devfn encoding (device in the
// upper 5 bits of the low byte, function in the lower 3) below it. A GPU at
// 0000:07:00.0 therefore reports 0x700, which is what nvidia-smi prints as
// "Board ID" on real hardware. Distinct GPUs sit on distinct buses, so the
// derivation also keeps board IDs unique across a node — a fleet of mock GPUs
// all reporting 0x0 is indistinguishable to consumers. See issue #638.
func deriveBoardID(domain, bus, device, function uint32) uint32 {
	return domain<<16 | bus<<8 | (device&0x1f)<<3 | function&0x7
}

// writeBusID copies an ASCII PCI bus-ID string into an NVML C char array. The
// element type is generic because go-nvml regenerations alternate
// nvmlPciInfo_t.busId/busIdLegacy between [N]int8 and [N]uint8; bus-ID bytes
// are ASCII so either conversion is lossless. It NUL-terminates when the string
// is shorter than the destination; callers pass a bus ID that fits the buffer
// (the legacy [16] field takes the 4-digit-domain form).
func writeBusID[E ~int8 | ~uint8](dst []E, s string) {
	i := 0
	for ; i < len(s) && i < len(dst); i++ {
		dst[i] = E(s[i])
	}
	if i < len(dst) {
		dst[i] = 0
	}
}

// GetConfig returns the device configuration
func (d *ConfigurableDevice) GetConfig() *DeviceConfig {
	return d.cfg()
}

// GetIndex returns the zero-based ordinal among visible devices.
// A handle for a hidden device returns ERROR_INVALID_ARGUMENT.
func (d *ConfigurableDevice) GetIndex() (int, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	index := int(d.nvmlIndex.Load())
	if index < 0 {
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	debugLog("[NVML] nvmlDeviceGetIndex -> %d\n", index)
	return index, nvml.SUCCESS
}

// PhysicalIndex identifies the device in the shared override configuration.
// It must not change when a consumer sees only a subset of the devices.
func (d *ConfigurableDevice) PhysicalIndex() int {
	return d.index
}

// BaseConfig is the profile's config for the device, before any override: the
// base the override document merges over. A writer that has to judge a write
// against the device's state merges the document it holds under its lock over
// this, exactly as the engine will once the write lands. Callers must not
// modify it.
func (d *ConfigurableDevice) BaseConfig() *DeviceConfig {
	if d.baseConfig == nil {
		return &DeviceConfig{}
	}
	return d.baseConfig
}

// GetUUID returns the device UUID. Overrides the embedded dgxa100.Device
// implementation so the lost / fallen_off_bus failure modes can surface
// ERROR_GPU_IS_LOST from this getter — real NVML returns the same error
// code from every device method once the kernel driver has marked the
// GPU gone, including identity queries that don't touch hardware.
func (d *ConfigurableDevice) GetUUID() (string, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return "", ret
	}
	// MIG devices carry their own UUID: consumers use it to tell partitions
	// apart, and it must not collide with the parent's.
	if d.mig != nil {
		return d.mig.uuid, nvml.SUCCESS
	}
	debugLog("[NVML] nvmlDeviceGetUUID -> %s\n", d.UUID)
	return d.UUID, nvml.SUCCESS
}

// GetName returns the device name. Overrides the embedded dgxa100.Device
// implementation for the same reason as GetUUID — lost GPUs must
// propagate ERROR_GPU_IS_LOST from every device method.
func (d *ConfigurableDevice) GetName() (string, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return "", ret
	}
	if d.mig != nil {
		return d.mig.name, nvml.SUCCESS
	}
	debugLog("[NVML] nvmlDeviceGetName -> %s\n", d.Config.Name)
	return d.Config.Name, nvml.SUCCESS
}

// GetMinorNumber returns the device minor number
func (d *ConfigurableDevice) GetMinorNumber() (int, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	debugLog("[NVML] nvmlDeviceGetMinorNumber -> %d\n", d.minorNumber)
	return d.minorNumber, nvml.SUCCESS
}

// GetBAR1MemoryInfo returns BAR1 memory information
func (d *ConfigurableDevice) GetBAR1MemoryInfo() (nvml.BAR1Memory, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetBAR1MemoryInfo -> total=%d\n", d.bar1Memory.Bar1Total)
	return d.bar1Memory, nvml.SUCCESS
}

// memoryInfo resolves device memory from the effective config so a runtime
// config override of memory.{total,free,used}_bytes is observed without a
// restart, matching how the process and thermal getters already read d.cfg().
// It returns the v2 view, with reserved memory apart from used, from a single
// config read, so the v1 and v2 getters derive their replies from one
// consistent snapshot. Fields come from the profile as written: overriding
// used_bytes alone does not recompute free_bytes, because free_bytes is an
// explicit profile field and silently deriving it would make that field dead. Falls back to the
// construction-time struct when the device was built without a memory block
// (legacy/default mode), where d.MemoryInfo carries the base mock's values.
//
// It refreshes first, which makes it the entry point for callers that do not
// hold migState.mu; callers that do hold it must use effectiveMemoryInfo.
func (d *ConfigurableDevice) memoryInfo() nvml.Memory_v2 {
	d.refresh()
	return d.effectiveMemoryInfo()
}

// effectiveMemoryInfo is memoryInfo answered from the config already published,
// without refreshing first. It exists for callers holding migState.mu: a
// refresh reconciles MIG, which takes that lock, and neither it nor the refresh
// lock is reentrant, so refreshing from under it would deadlock the goroutine
// against itself. What those callers read is the config already published: on a
// getter path that is the one the enclosing refresh installed, and on the
// declared-layout path it is deliberately the construction-time one, because a
// declared layout answers for the config it was handed rather than for the
// document on disk.
func (d *ConfigurableDevice) effectiveMemoryInfo() nvml.Memory_v2 {
	// A MIG device reports its slice, not the board it was carved from, and
	// reserves nothing of it.
	if d.mig != nil {
		total := d.mig.attrs.MemorySizeMB * oneMiB
		return nvml.Memory_v2{Total: total, Free: total}
	}
	if c := d.effective.Load(); c.Memory != nil {
		return nvml.Memory_v2{
			Total:    c.Memory.TotalBytes,
			Reserved: c.Memory.ReservedBytes,
			Free:     c.Memory.FreeBytes,
			Used:     c.Memory.UsedBytes,
		}
	}
	return nvml.Memory_v2{Total: d.MemoryInfo.Total, Free: d.MemoryInfo.Free, Used: d.MemoryInfo.Used}
}

// GetMemoryInfo returns GPU memory information
func (d *ConfigurableDevice) GetMemoryInfo() (nvml.Memory, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.Memory{}, ret
	}
	m := d.memoryInfo()
	// nvmlMemory_t has no reserved field: NVML counts the memory the driver
	// reserves as used, so free + used is the total. The profile's used_bytes
	// is the allocated memory alone, as GetMemoryInfo_v2 reports it next to
	// reserved_bytes.
	mem := nvml.Memory{Total: m.Total, Free: m.Free, Used: m.Used + m.Reserved}
	debugLog("[NVML] nvmlDeviceGetMemoryInfo -> total=%d used=%d\n", mem.Total, mem.Used)
	return mem, nvml.SUCCESS
}

// GetMemoryInfo_v2 returns GPU memory information (v2 API)
func (d *ConfigurableDevice) GetMemoryInfo_v2() (nvml.Memory_v2, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.Memory_v2{}, ret
	}
	mem := d.memoryInfo()
	mem.Version = nvmlStructVersion(unsafe.Sizeof(nvml.Memory_v2{}), 2)
	debugLog("[NVML] nvmlDeviceGetMemoryInfo_v2 -> total=%d reserved=%d used=%d\n", mem.Total, mem.Reserved, mem.Used)
	return mem, nvml.SUCCESS
}

// GetPciInfo returns PCI information for the device
func (d *ConfigurableDevice) GetPciInfo() (nvml.PciInfo, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nvml.PciInfo{}, ret
	}
	debugLog("[NVML] nvmlDeviceGetPciInfo -> busId=%s\n", d.PciBusID)
	return d.pciInfo, nvml.SUCCESS
}

// Process types a configured process can declare. An omitted type is compute.
const (
	processTypeCompute  = "C"
	processTypeGraphics = "G"
	// processTypeMPS is an MPS client: a compute process whose context the MPS
	// server owns, which NVML lists apart from the compute processes.
	processTypeMPS = "M"
)

// noMIGInstanceID is the GPU and compute instance ID NVML reports for a
// process not attributed to a MIG instance. 0 is a valid instance ID, so
// leaving the fields zero would place every process in instance 0.
const noMIGInstanceID = 0xFFFFFFFF

// GetComputeRunningProcesses returns running compute processes
func (d *ConfigurableDevice) GetComputeRunningProcesses() ([]nvml.ProcessInfo, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetComputeRunningProcesses\n")
	return d.runningProcesses(processTypeCompute, "")
}

// GetMPSComputeRunningProcesses returns the MPS clients. Under MPS the compute
// list shows the MPS server, whose context the clients' work runs in, so the
// clients are reported here and nowhere else among the running-process lists.
func (d *ConfigurableDevice) GetMPSComputeRunningProcesses() ([]nvml.ProcessInfo, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetMPSComputeRunningProcesses\n")
	return d.runningProcesses(processTypeMPS)
}

// RunningProcessesByMode returns the processes nvmlDeviceGetRunningProcessDetailList
// reports for mode: the list the matching per-type getter returns, or all
// three for PROCESS_MODE_ALL.
func (d *ConfigurableDevice) RunningProcessesByMode(mode nvml.ProcessMode) ([]nvml.ProcessInfo, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetRunningProcessDetailList(mode=%d)\n", mode)
	switch mode {
	case nvml.PROCESS_MODE_COMPUTE:
		return d.runningProcesses(processTypeCompute, "")
	case nvml.PROCESS_MODE_GRAPHICS:
		return d.runningProcesses(processTypeGraphics)
	case nvml.PROCESS_MODE_MPS:
		return d.runningProcesses(processTypeMPS)
	case nvml.PROCESS_MODE_ALL:
		return d.runningProcesses(processTypeCompute, "", processTypeGraphics, processTypeMPS)
	default:
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
}

// runningProcesses returns the configured processes declaring one of types. A
// lost GPU answers GPU_IS_LOST rather than the configured list, which would
// otherwise read as a reachable GPU to a client holding an older handle. The
// check observes the failure without advancing it, so listing processes does
// not count toward a failure scheduled after N calls.
func (d *ConfigurableDevice) runningProcesses(types ...string) ([]nvml.ProcessInfo, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	procs := []nvml.ProcessInfo{}
	for _, p := range d.cfg().Processes {
		if slices.Contains(types, p.Type) {
			procs = append(procs, nvml.ProcessInfo{
				Pid:               p.PID,
				UsedGpuMemory:     p.UsedMemoryMiB * oneMiB,
				GpuInstanceId:     noMIGInstanceID,
				ComputeInstanceId: noMIGInstanceID,
			})
		}
	}
	return procs, nvml.SUCCESS
}

// ProcessByPID returns the configured process with that pid on this device, and
// whether one was found. nvml.ProcessInfo carries only pid and memory, so
// callers that need any other configured field alongside a running-process list
// look it up here rather than searching every device (two GPUs may host the same
// pid). The whole entry is returned because the views differ in what they read:
// the name for nvidia-smi's process lists, and the utilization fields for
// per-process monitoring.
func (d *ConfigurableDevice) ProcessByPID(pid uint32) (ProcessConfig, bool) {
	for _, p := range d.cfg().Processes {
		if p.PID == pid {
			return p, true
		}
	}
	return ProcessConfig{}, false
}

// GetGraphicsRunningProcesses returns running graphics processes
func (d *ConfigurableDevice) GetGraphicsRunningProcesses() ([]nvml.ProcessInfo, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetGraphicsRunningProcesses\n")
	return d.runningProcesses(processTypeGraphics)
}

// GetProcessUtilization returns one sample per configured process, compute and
// graphics/video alike (real NVML reports both; GetComputeRunningProcesses is the
// compute-only call), so it does not filter by type. lastSeenTimestamp is not used
// as a filter: each sample is stamped with time.Now() (always newer than the
// caller's lastSeen) so the common lastSeen=0 polling pattern keeps observing the
// configured values.
func (d *ConfigurableDevice) GetProcessUtilization(lastSeenTimestamp uint64) ([]nvml.ProcessUtilizationSample, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetProcessUtilization(lastSeen=%d)\n", lastSeenTimestamp)
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	c := d.cfg()
	if len(c.Processes) == 0 {
		return nil, nvml.SUCCESS
	}
	ts := uint64(time.Now().UnixMicro())
	var out []nvml.ProcessUtilizationSample
	for _, p := range c.Processes {
		out = append(out, nvml.ProcessUtilizationSample{
			Pid:       p.PID,
			TimeStamp: ts,
			SmUtil:    p.SmUtil,
			MemUtil:   p.MemUtil,
			EncUtil:   p.EncUtil,
			DecUtil:   p.DecUtil,
		})
	}
	return out, nvml.SUCCESS
}

// GetCurrentClocksEventReasons returns clock event reasons bitmask (newer API name for throttle reasons)
func (d *ConfigurableDevice) GetCurrentClocksEventReasons() (uint64, nvml.Return) {
	return d.GetCurrentClocksThrottleReasons()
}

// GetGspFirmwareMode returns GSP firmware mode (isEnabled, defaultMode)
func (d *ConfigurableDevice) GetGspFirmwareMode() (bool, bool, nvml.Return) {
	isEnabled := false
	defaultMode := false
	if c := d.cfg(); c.GSPFirmware != nil {
		isEnabled = c.GSPFirmware.Mode == "enabled"
		defaultMode = isEnabled // default mode follows mode unless overridden
	}
	debugLog("[NVML] nvmlDeviceGetGspFirmwareMode -> enabled=%v default=%v\n", isEnabled, defaultMode)
	return isEnabled, defaultMode, nvml.SUCCESS
}

// GetSerial returns the device serial number
func (d *ConfigurableDevice) GetSerial() (string, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return "", ret
	}
	serial := ""
	if c := d.cfg(); c.Serial != "" {
		serial = c.Serial
	}
	debugLog("[NVML] nvmlDeviceGetSerial -> %s\n", serial)
	if serial == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	return serial, nvml.SUCCESS
}

// GetVbiosVersion returns the VBIOS version
func (d *ConfigurableDevice) GetVbiosVersion() (string, nvml.Return) {
	version := ""
	if c := d.cfg(); c.VBIOSVersion != "" {
		version = c.VBIOSVersion
	}
	debugLog("[NVML] nvmlDeviceGetVbiosVersion -> %s\n", version)
	if version == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	return version, nvml.SUCCESS
}

// GetBoardPartNumber returns the board part number
func (d *ConfigurableDevice) GetBoardPartNumber() (string, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return "", ret
	}
	partNumber := ""
	if c := d.cfg(); c.BoardPartNumber != "" {
		partNumber = c.BoardPartNumber
	}
	debugLog("[NVML] nvmlDeviceGetBoardPartNumber -> %s\n", partNumber)
	if partNumber == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	return partNumber, nvml.SUCCESS
}

// GetTemperature returns the GPU temperature. Either a static `thermal:` block
// or a `dynamic_metrics.temperature` block is sufficient; only when neither is
// configured do we report ERROR_NOT_SUPPORTED. When both are present the
// dynamic simulator overrides the static value.
func (d *ConfigurableDevice) GetTemperature(sensor nvml.TemperatureSensors) (uint32, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	c := d.cfg()
	hasStatic := c.Thermal != nil
	hasDynamic := c.DynamicMetrics != nil && c.DynamicMetrics.Temperature != nil
	if !hasStatic && !hasDynamic {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}

	var temp uint32
	var shutdownC int
	if hasStatic {
		switch sensor {
		case nvml.TEMPERATURE_GPU:
			temp = uint32(c.Thermal.TemperatureGPU_C)
		default:
			temp = uint32(c.Thermal.TemperatureGPU_C)
		}
		shutdownC = c.Thermal.ShutdownThreshold_C
	}
	if dm := d.dynamicMetrics.Load(); dm != nil {
		temp = dm.Temperature(temp, shutdownC)
	}
	debugLog("[NVML] nvmlDeviceGetTemperature(sensor=%d) -> %d\n", sensor, temp)
	return temp, nvml.SUCCESS
}

// GetTemperatureThreshold returns temperature thresholds
func (d *ConfigurableDevice) GetTemperatureThreshold(thresholdType nvml.TemperatureThresholds) (uint32, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	c := d.cfg()
	if c.Thermal == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	var temp uint32
	switch thresholdType {
	case nvml.TEMPERATURE_THRESHOLD_SHUTDOWN:
		temp = uint32(c.Thermal.ShutdownThreshold_C)
	case nvml.TEMPERATURE_THRESHOLD_SLOWDOWN:
		temp = uint32(c.Thermal.SlowdownThreshold_C)
	case nvml.TEMPERATURE_THRESHOLD_GPU_MAX:
		temp = uint32(c.Thermal.MaxOperating_C)
	default:
		value, ret := d.optionalTemperatureThreshold(c.Thermal, thresholdType)
		if ret != nvml.SUCCESS {
			return 0, ret
		}
		temp = value
	}
	debugLog("[NVML] nvmlDeviceGetTemperatureThreshold(type=%d) -> %d\n", thresholdType, temp)
	return temp, nvml.SUCCESS
}

// optionalTemperatureThreshold answers the thresholds a profile may leave out.
// The acoustic thresholds come from acousticThreshold; any other reads the
// maximum operating temperature, as it did before the profile could omit it.
func (d *ConfigurableDevice) optionalTemperatureThreshold(thermal *ThermalConfig, thresholdType nvml.TemperatureThresholds) (uint32, nvml.Return) {
	if ret := d.unsupportedWhenAbsent("nvmlDeviceGetTemperatureThreshold", declaresThreshold(thermal, thresholdType)); ret != nvml.SUCCESS {
		return 0, ret
	}
	if celsius, ok := d.acousticThreshold(thermal, thresholdType); ok {
		return uint32(celsius), nvml.SUCCESS
	}
	return uint32(thermal.MaxOperating_C), nvml.SUCCESS
}

// reportsTLimit is the architecture gate shared by every T.Limit surface: the
// margin API and the NVML_FI_DEV_TEMPERATURE_*_TLIMIT field IDs. Only Ada and
// later hardware has a T.Limit reference; earlier GPUs report absolute
// thresholds through nvmlDeviceGetTemperatureThreshold, and nvidia-smi picks
// its whole temperature section layout from whether these answer.
func (d *ConfigurableDevice) reportsTLimit() bool {
	return gpuarch.Arch(d.Config.Architecture).AtLeast(gpuarch.Ada)
}

// GetMarginTemperature returns the GPU's headroom to its thermal limit in
// degrees C — the value nvidia-smi renders as "GPU T.Limit Temp" (via
// nvmlDeviceGetMarginTemperature). It is thermal.tlimit.reference_c when the
// profile states one, else the slowdown threshold (falling back to shutdown,
// then max-operating), minus the current temperature. The margin is
// SIGNED and goes negative once the current temperature passes the limit,
// mirroring real T.Limit hardware; consumers such as NVSentinel's
// GpuThermalMarginWatch key on that sign crossing (it FAILs when the margin
// drops below the per-GPU slowdown offset), so the value is deliberately not
// clamped at 0. Ada and later only, and a thermal config is required; a
// lost/failing device propagates its error through GetTemperature so the margin
// reports [N/A] too. The signature matches the go-nvml Device interface so it
// overrides the embedded default.
func (d *ConfigurableDevice) GetMarginTemperature() (nvml.MarginTemperature, nvml.Return) {
	if !d.reportsTLimit() {
		return nvml.MarginTemperature{}, nvml.ERROR_NOT_SUPPORTED
	}
	c := d.cfg()
	if c.Thermal == nil {
		return nvml.MarginTemperature{}, nvml.ERROR_NOT_SUPPORTED
	}
	limit := tlimitReference(c.Thermal)
	if t := c.Thermal.TLimit; t != nil && t.Reference_C != 0 {
		limit = t.Reference_C
	}
	if limit == 0 {
		return nvml.MarginTemperature{}, nvml.ERROR_NOT_SUPPORTED
	}
	cur, ret := d.GetTemperature(nvml.TEMPERATURE_GPU)
	if ret != nvml.SUCCESS {
		return nvml.MarginTemperature{}, ret
	}
	margin := limit - int(cur)
	debugLog("[NVML] nvmlDeviceGetMarginTemperature -> %d C (limit=%d cur=%d)\n", margin, limit, cur)
	return nvml.MarginTemperature{MarginTemperature: int32(margin)}, nvml.SUCCESS
}

// GetPowerUsage returns current power draw in milliwatts. Either a static
// `power:` block or a `dynamic_metrics.power` block is sufficient; only when
// neither is configured do we report ERROR_NOT_SUPPORTED. When both are
// present the dynamic simulator overrides the static value.
func (d *ConfigurableDevice) GetPowerUsage() (uint32, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	power, ret := d.powerDraw()
	debugLog("[NVML] nvmlDeviceGetPowerUsage -> %d mW, ret=%d\n", power, ret)
	return power, ret
}

// powerDraw is the power reading without the failure tick, shared by the
// getters that report it.
func (d *ConfigurableDevice) powerDraw() (uint32, nvml.Return) {
	c := d.cfg()
	hasStatic := c.Power != nil
	hasDynamic := c.DynamicMetrics != nil && c.DynamicMetrics.Power != nil
	if !hasStatic && !hasDynamic {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}

	var power, minMW, maxMW uint32
	if hasStatic {
		power = c.Power.CurrentDrawMW
		minMW = c.Power.MinLimitMW
		maxMW = c.Power.MaxLimitMW
	}
	if dm := d.dynamicMetrics.Load(); dm != nil {
		power = dm.Power(power, minMW, maxMW)
	}
	return power, nvml.SUCCESS
}

// GetPowerManagementLimit returns the power management limit in milliwatts
func (d *ConfigurableDevice) GetPowerManagementLimit() (uint32, nvml.Return) {
	c := d.cfg()
	if c.Power == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	// A cap set through nvmlDeviceSetPowerManagementLimit is merged into the
	// effective config by the override document, so there is nothing to
	// prefer here: c.Power already carries it.
	limit := c.Power.EnforcedLimitMW
	debugLog("[NVML] nvmlDeviceGetPowerManagementLimit -> %d mW\n", limit)
	return limit, nvml.SUCCESS
}

// GetPowerManagementDefaultLimit returns the default power limit
func (d *ConfigurableDevice) GetPowerManagementDefaultLimit() (uint32, nvml.Return) {
	c := d.cfg()
	if c.Power == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	limit := c.Power.DefaultLimitMW
	debugLog("[NVML] nvmlDeviceGetPowerManagementDefaultLimit -> %d mW\n", limit)
	return limit, nvml.SUCCESS
}

// GetEnforcedPowerLimit returns the enforced power limit
func (d *ConfigurableDevice) GetEnforcedPowerLimit() (uint32, nvml.Return) {
	c := d.cfg()
	if c.Power == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	limit := c.Power.EnforcedLimitMW
	debugLog("[NVML] nvmlDeviceGetEnforcedPowerLimit -> %d mW\n", limit)
	return limit, nvml.SUCCESS
}

// GetPowerManagementLimitConstraints returns min/max power limits
func (d *ConfigurableDevice) GetPowerManagementLimitConstraints() (uint32, uint32, nvml.Return) {
	c := d.cfg()
	if c.Power == nil {
		return 0, 0, nvml.ERROR_NOT_SUPPORTED
	}
	minLimit := c.Power.MinLimitMW
	maxLimit := c.Power.MaxLimitMW
	debugLog("[NVML] nvmlDeviceGetPowerManagementLimitConstraints -> min=%d max=%d mW\n", minLimit, maxLimit)
	return minLimit, maxLimit, nvml.SUCCESS
}

// GetClockInfo returns current clock frequencies
func (d *ConfigurableDevice) GetClockInfo(clockType nvml.ClockType) (uint32, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	clock, ret := d.currentClock(clockType)
	debugLog("[NVML] nvmlDeviceGetClockInfo(type=%d) -> %d MHz, ret=%d\n", clockType, clock, ret)
	return clock, ret
}

// currentClock is the clock reading without the failure tick, shared by the
// getters that report it.
func (d *ConfigurableDevice) currentClock(clockType nvml.ClockType) (uint32, nvml.Return) {
	c := d.cfg()
	if c.Clocks == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	var clock uint32
	switch clockType {
	case nvml.CLOCK_GRAPHICS:
		clock = lockedClock(c.Clocks.GraphicsCurrent, c.Clocks.LockedGraphics, c.Clocks.GraphicsMax)
	case nvml.CLOCK_SM:
		// The SM clock is derived from the GPC clock -lgc locks.
		clock = lockedClock(c.Clocks.SMCurrent, c.Clocks.LockedGraphics, c.Clocks.SMMax)
	case nvml.CLOCK_MEM:
		clock = lockedClock(c.Clocks.MemoryCurrent, c.Clocks.LockedMemory, c.Clocks.MemoryMax)
	case nvml.CLOCK_VIDEO:
		clock = c.Clocks.VideoCurrent
	default:
		// CLOCK_COUNT is an enum sentinel; leave clock at 0.
	}
	return clock, nvml.SUCCESS
}

// GetMaxClockInfo returns maximum clock frequencies
func (d *ConfigurableDevice) GetMaxClockInfo(clockType nvml.ClockType) (uint32, nvml.Return) {
	c := d.cfg()
	if c.Clocks == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	var clock uint32
	switch clockType {
	case nvml.CLOCK_GRAPHICS:
		clock = c.Clocks.GraphicsMax
	case nvml.CLOCK_SM:
		clock = c.Clocks.SMMax
	case nvml.CLOCK_MEM:
		clock = c.Clocks.MemoryMax
	case nvml.CLOCK_VIDEO:
		clock = c.Clocks.VideoMax
	default:
		// CLOCK_COUNT is an enum sentinel; leave clock at 0.
	}
	debugLog("[NVML] nvmlDeviceGetMaxClockInfo(type=%d) -> %d MHz\n", clockType, clock)
	return clock, nvml.SUCCESS
}

// GetMaxCustomerBoostClock returns the OEM-defined boost ceiling, the
// "Max Customer Boost Clocks" row of nvidia-smi -q.
//
// It resolves from graphics_max rather than a key of its own because every
// real-hardware capture in tests/e2e/go/assertions/nvidiasmi/testdata/hardware
// reports max_customer_boost_clocks equal to max_clocks — A100, H100, L40S, T4,
// B200, GB200 and GB300 alike. nvml.h leaves room for an OEM to set the ceiling
// below the boost maximum, but no board we have captured does, so inventing a
// second key would only let a profile drift from the value it already declares.
//
// Only the graphics domain answers: it is the sole child nvidia-smi emits under
// the element, and no capture shows what the other three would report.
func (d *ConfigurableDevice) GetMaxCustomerBoostClock(clockType nvml.ClockType) (uint32, nvml.Return) {
	if clockType != nvml.CLOCK_GRAPHICS {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	c := d.cfg()
	// A profile that declares no boost maximum has no ceiling to report, and
	// N/A is the honest answer rather than 0 MHz.
	if c.Clocks == nil || c.Clocks.GraphicsMax == 0 {
		debugLog("[NVML] nvmlDeviceGetMaxCustomerBoostClock(type=%d) -> NOT_SUPPORTED (no graphics_max)\n",
			clockType)
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceGetMaxCustomerBoostClock(type=%d) -> %d MHz\n",
		clockType, c.Clocks.GraphicsMax)
	return c.Clocks.GraphicsMax, nvml.SUCCESS
}

// GetClock is NVML's two-dimensional clock lookup, clock domain x clock id. It
// routes to the getter that owns each value instead of re-reading the clocks:
// block, so this generic entry point and the dedicated ones cannot disagree —
// including about which combinations are unsupported.
func (d *ConfigurableDevice) GetClock(clockType nvml.ClockType, clockID nvml.ClockId) (uint32, nvml.Return) {
	// The _COUNT members name the size of their enum, not a clock, and nvml.h
	// documents INVALID_ARGUMENT for a clockType outside the range.
	if clockType < nvml.CLOCK_GRAPHICS || clockType >= nvml.CLOCK_COUNT {
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	var clock uint32
	var ret nvml.Return
	switch clockID {
	case nvml.CLOCK_ID_CURRENT:
		clock, ret = d.GetClockInfo(clockType)
	case nvml.CLOCK_ID_APP_CLOCK_TARGET:
		clock, ret = d.GetApplicationsClock(clockType)
	case nvml.CLOCK_ID_APP_CLOCK_DEFAULT:
		clock, ret = d.GetDefaultApplicationsClock(clockType)
	case nvml.CLOCK_ID_CUSTOMER_BOOST_MAX:
		clock, ret = d.GetMaxCustomerBoostClock(clockType)
	default:
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	debugLog("[NVML] nvmlDeviceGetClock(type=%d id=%d) -> %d MHz (ret=%d)\n",
		clockType, clockID, clock, ret)
	return clock, ret
}

// GetApplicationsClock returns application clock settings
func (d *ConfigurableDevice) GetApplicationsClock(clockType nvml.ClockType) (uint32, nvml.Return) {
	clock := uint32(0)
	if c := d.cfg(); c.Clocks != nil {
		switch clockType {
		case nvml.CLOCK_GRAPHICS:
			clock = c.Clocks.GraphicsApp
		case nvml.CLOCK_MEM:
			clock = c.Clocks.MemoryApp
		default:
			// SM/VIDEO/COUNT: no applications-clock field; leave clock at 0.
		}
	}
	debugLog("[NVML] nvmlDeviceGetApplicationsClock(type=%d) -> %d MHz\n", clockType, clock)
	if clock == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return clock, nvml.SUCCESS
}

// GetDefaultApplicationsClock returns default application clock settings
func (d *ConfigurableDevice) GetDefaultApplicationsClock(clockType nvml.ClockType) (uint32, nvml.Return) {
	clock := uint32(0)
	if c := d.cfg(); c.Clocks != nil {
		switch clockType {
		case nvml.CLOCK_GRAPHICS:
			clock = c.Clocks.GraphicsAppDefault
		case nvml.CLOCK_MEM:
			clock = c.Clocks.MemoryAppDefault
		default:
			// SM/VIDEO/COUNT: no default-applications-clock field; leave clock at 0.
		}
	}
	debugLog("[NVML] nvmlDeviceGetDefaultApplicationsClock(type=%d) -> %d MHz\n", clockType, clock)
	if clock == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return clock, nvml.SUCCESS
}

// GetUtilizationRates returns GPU utilization. When dynamic_metrics.utilization
// is configured the returned values vary according to the selected pattern
// (idle / busy / burst / steady); otherwise the static UtilizationConfig
// values are returned unchanged.
func (d *ConfigurableDevice) GetUtilizationRates() (nvml.Utilization, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.Utilization{}, ret
	}
	util := d.utilizationRates()
	debugLog("[NVML] nvmlDeviceGetUtilizationRates -> gpu=%d%% mem=%d%%\n", util.Gpu, util.Memory)
	return util, nvml.SUCCESS
}

// utilizationRates is the utilization reading without the failure tick,
// shared by the getters that report it.
func (d *ConfigurableDevice) utilizationRates() nvml.Utilization {
	util := nvml.Utilization{}
	if c := d.cfg(); c.Utilization != nil {
		util.Gpu = c.Utilization.GPU
		util.Memory = c.Utilization.Memory
	}
	if dm := d.dynamicMetrics.Load(); dm != nil {
		util.Gpu, util.Memory = dm.Utilization(util.Gpu, util.Memory)
	}
	return util
}

// GetPerformanceState returns the current performance state
func (d *ConfigurableDevice) GetPerformanceState() (nvml.Pstates, nvml.Return) {
	pstate := nvml.PSTATE_0 // Default P0
	if c := d.cfg(); c.PerformanceState != "" {
		pstate = parsePstate(c.PerformanceState)
	}
	debugLog("[NVML] nvmlDeviceGetPerformanceState -> %d\n", pstate)
	return pstate, nvml.SUCCESS
}

// GetPersistenceMode returns persistence mode status
func (d *ConfigurableDevice) GetPersistenceMode() (nvml.EnableState, nvml.Return) {
	enabled := nvml.FEATURE_DISABLED
	if d.persistenceEnabled() {
		enabled = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] nvmlDeviceGetPersistenceMode -> %d\n", enabled)
	return enabled, nvml.SUCCESS
}

func (d *ConfigurableDevice) persistenceEnabled() bool {
	return d.cfg().PersistenceMode == "enabled"
}

// SetPersistenceMode records the mode in the override document, so a separate
// process sees it: `nvidia-smi -pm 0` is how an operator clears the way for a
// drain, which runs as its own invocation and refuses a persistent GPU.
func (d *ConfigurableDevice) SetPersistenceMode(mode nvml.EnableState) nvml.Return {
	if mode != nvml.FEATURE_ENABLED && mode != nvml.FEATURE_DISABLED {
		debugLog("[NVML] nvmlDeviceSetPersistenceMode(%d) -> INVALID_ARGUMENT\n", mode)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	w := overrideWriter()
	if w == nil {
		warnLog("[NVML] nvmlDeviceSetPersistenceMode(%d) -> NO_PERMISSION (no override writer)\n", mode)
		return nvml.ERROR_NO_PERMISSION
	}
	if err := w.SetPersistenceMode(d.PhysicalIndex(), mode == nvml.FEATURE_ENABLED); err != nil {
		warnLog("[NVML] nvmlDeviceSetPersistenceMode(%d) -> NO_PERMISSION: %v\n", mode, err)
		return nvml.ERROR_NO_PERMISSION
	}
	configOverrides.invalidateAfterLocalWrite()
	debugLog("[NVML] nvmlDeviceSetPersistenceMode(%d)\n", mode)
	return nvml.SUCCESS
}

// GetComputeMode returns compute mode
func (d *ConfigurableDevice) GetComputeMode() (nvml.ComputeMode, nvml.Return) {
	mode := nvml.COMPUTEMODE_DEFAULT
	if c := d.cfg(); c.ComputeMode != "" {
		mode = parseComputeMode(c.ComputeMode)
	}
	debugLog("[NVML] nvmlDeviceGetComputeMode -> %d\n", mode)
	return mode, nvml.SUCCESS
}

// GetVirtualizationMode reports whether the device is virtualized. Answering
// NOT_SUPPORTED here makes nvidia-smi print "N/A", which claims the driver
// cannot tell — real hardware always knows, and bare metal answers NONE.
func (d *ConfigurableDevice) GetVirtualizationMode() (nvml.GpuVirtualizationMode, nvml.Return) {
	mode := nvml.GPU_VIRTUALIZATION_MODE_NONE
	if c := d.cfg(); c.Virtualization != nil {
		mode = parseVirtualizationMode(c.Virtualization.Mode)
	}
	debugLog("[NVML] nvmlDeviceGetVirtualizationMode -> %d\n", mode)
	return mode, nvml.SUCCESS
}

// GetEccMode returns ECC mode status
func (d *ConfigurableDevice) GetEccMode() (nvml.EnableState, nvml.EnableState, nvml.Return) {
	current := nvml.FEATURE_DISABLED
	pending := nvml.FEATURE_DISABLED
	if c := d.cfg(); c.ECC != nil {
		if c.ECC.ModeCurrent == "enabled" {
			current = nvml.FEATURE_ENABLED
		}
		if c.ECC.ModePending == "enabled" {
			pending = nvml.FEATURE_ENABLED
		}
	}
	debugLog("[NVML] nvmlDeviceGetEccMode -> current=%d pending=%d\n", current, pending)
	return current, pending, nvml.SUCCESS
}

// GetFanSpeed returns fan speed percentage.
//
// NVML's unindexed reading is the board's first fan, so it resolves through the
// same path as GetFanSpeed_v2(0) and reports a manually held duty cycle. That
// makes this the one place a fan write is visible to nvidia-smi, whose whole
// fan surface is this getter and `--query-gpu=fan.speed`.
func (d *ConfigurableDevice) GetFanSpeed() (uint32, nvml.Return) {
	c := d.cfg()
	// Count 0 means no dedicated fans — every liquid- and passively-cooled
	// board, which is every profile Mokka ships. nvidia-smi renders the
	// refusal as [N/A].
	if c.Fan == nil || c.Fan.Count <= 0 {
		debugLog("[NVML] nvmlDeviceGetFanSpeed -> NOT_SUPPORTED (board declares no fans)\n")
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	// An unparseable or "N/A" reading on a board that does have fans stays
	// zero with SUCCESS rather than becoming a refusal, which is what this
	// getter reported before the rest of the family existed.
	speed, _ := fanSpeedPercent(c.Fan, 0)
	debugLog("[NVML] nvmlDeviceGetFanSpeed -> %d%%\n", speed)
	return speed, nvml.SUCCESS
}

// GetNumFans returns the number of fans
func (d *ConfigurableDevice) GetNumFans() (int, nvml.Return) {
	count := 0
	if c := d.cfg(); c.Fan != nil {
		count = c.Fan.Count
	}
	debugLog("[NVML] nvmlDeviceGetNumFans -> %d\n", count)
	return count, nvml.SUCCESS
}

// GetCurrPcieLinkGeneration returns current PCIe link generation
func (d *ConfigurableDevice) GetCurrPcieLinkGeneration() (int, nvml.Return) {
	gen := 0
	if c := d.cfg(); c.PCIe != nil {
		gen = c.PCIe.CurrentLinkGen
	}
	debugLog("[NVML] nvmlDeviceGetCurrPcieLinkGeneration -> %d\n", gen)
	if gen == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return gen, nvml.SUCCESS
}

// GetMaxPcieLinkGeneration returns max PCIe link generation
func (d *ConfigurableDevice) GetMaxPcieLinkGeneration() (int, nvml.Return) {
	gen := 0
	if c := d.cfg(); c.PCIe != nil {
		gen = c.PCIe.MaxLinkGen
	}
	debugLog("[NVML] nvmlDeviceGetMaxPcieLinkGeneration -> %d\n", gen)
	if gen == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return gen, nvml.SUCCESS
}

// pcieLaneRateMbps is each PCIe generation's per-lane signalling rate, indexed
// by generation. Gen 0 is absent so that an unconfigured link has no rate.
var pcieLaneRateMbps = [...]int{1: 2500, 2: 5000, 3: 8000, 4: 16000, 5: 32000, 6: 64000}

// GetPcieSpeed returns the current link's per-lane rate in Mbps: a Gen4 link
// reports 16000. A generation the profile does not configure, a negative one,
// or one past the last NVML can name is NOT_SUPPORTED rather than a speed of 0.
func (d *ConfigurableDevice) GetPcieSpeed() (int, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	gen, ret := d.GetCurrPcieLinkGeneration()
	if ret != nvml.SUCCESS || gen < 1 || gen >= len(pcieLaneRateMbps) {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	speed := pcieLaneRateMbps[gen]
	debugLog("[NVML] nvmlDeviceGetPcieSpeed -> %d\n", speed)
	return speed, nvml.SUCCESS
}

// GetPcieLinkMaxSpeed returns the fastest generation the link supports, as an
// NVML_PCIE_LINK_MAX_SPEED_* code rather than in Mbps despite what nvml.h's
// prose says: the codes number the generations, so Gen5 reports 5.
func (d *ConfigurableDevice) GetPcieLinkMaxSpeed() (uint32, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	gen, ret := d.GetMaxPcieLinkGeneration()
	if ret != nvml.SUCCESS || gen < 1 || gen > nvml.PCIE_LINK_MAX_SPEED_64000MBPS {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceGetPcieLinkMaxSpeed -> %d\n", gen)
	return uint32(gen), nvml.SUCCESS
}

// GetBusType reports how the GPU attaches to the host. Every mocked board is
// a PCIe device — the simulated sysfs tree and /proc/driver/nvidia both say
// so — including Grace boards, whose GPUs enumerate over PCIe alongside C2C.
func (d *ConfigurableDevice) GetBusType() (nvml.BusType, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	debugLog("[NVML] nvmlDeviceGetBusType -> PCIE\n")
	return nvml.BUS_TYPE_PCIE, nvml.SUCCESS
}

// GetGpuMaxPcieLinkGeneration returns the maximum PCIe link generation the GPU
// itself supports, independent of the host. nvidia-smi renders this as the
// "Device Max" row, which degraded to N/A while this was a generated stub. The
// mock has no separate host-side limit, so the device maximum is the configured
// max_link_gen — the same value GetMaxPcieLinkGeneration reports for the
// system-wide "Max" row.
func (d *ConfigurableDevice) GetGpuMaxPcieLinkGeneration() (int, nvml.Return) {
	gen := 0
	if c := d.cfg(); c.PCIe != nil {
		gen = c.PCIe.MaxLinkGen
	}
	debugLog("[NVML] nvmlDeviceGetGpuMaxPcieLinkGeneration -> %d\n", gen)
	if gen == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return gen, nvml.SUCCESS
}

// HostMaxPcieLinkGeneration reports the maximum PCIe link generation the host
// side of the link supports, which nvidia-smi renders as the "Host Max" row.
//
// This is deliberately not a Get* NVML method: no public NVML API exposes a
// host-side maximum, and nvidia-smi instead reads it through a slot of the
// internal export table (see the bridge's internal.go). Only a profile with
// host_max_link_gen configured reports a number; an absent value is unsupported.
//
// Returns 0 when no host maximum is configured, which the bridge reports as N/A.
func (d *ConfigurableDevice) HostMaxPcieLinkGeneration() int {
	gen := 0
	if c := d.cfg(); c.PCIe != nil {
		gen = c.PCIe.HostMaxLinkGen
	}
	debugLog("[NVML] hostMaxPcieLinkGeneration -> %d\n", gen)
	return gen
}

// GetCurrPcieLinkWidth returns current PCIe link width
func (d *ConfigurableDevice) GetCurrPcieLinkWidth() (int, nvml.Return) {
	width := 0
	if c := d.cfg(); c.PCIe != nil {
		width = c.PCIe.CurrentLinkWidth
	}
	debugLog("[NVML] nvmlDeviceGetCurrPcieLinkWidth -> %d\n", width)
	if width == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return width, nvml.SUCCESS
}

// GetMaxPcieLinkWidth returns max PCIe link width
func (d *ConfigurableDevice) GetMaxPcieLinkWidth() (int, nvml.Return) {
	width := 0
	if c := d.cfg(); c.PCIe != nil {
		width = c.PCIe.MaxLinkWidth
	}
	debugLog("[NVML] nvmlDeviceGetMaxPcieLinkWidth -> %d\n", width)
	if width == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	return width, nvml.SUCCESS
}

// GetInforomVersion returns InfoROM version
func (d *ConfigurableDevice) GetInforomVersion(object nvml.InforomObject) (string, nvml.Return) {
	version := ""
	if c := d.cfg(); c.InfoROM != nil {
		switch object {
		case nvml.INFOROM_OEM:
			version = c.InfoROM.OEMObject
		case nvml.INFOROM_ECC:
			version = c.InfoROM.ECCObject
		case nvml.INFOROM_POWER:
			version = c.InfoROM.PWRObject
		default:
			// For INFOROM_IMG and others, use ImageVersion
			version = c.InfoROM.ImageVersion
		}
	}
	debugLog("[NVML] nvmlDeviceGetInforomVersion(object=%d) -> %s\n", object, version)
	if version == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	return version, nvml.SUCCESS
}

// GetInforomImageVersion returns InfoROM image version
func (d *ConfigurableDevice) GetInforomImageVersion() (string, nvml.Return) {
	version := ""
	if c := d.cfg(); c.InfoROM != nil {
		version = c.InfoROM.ImageVersion
	}
	debugLog("[NVML] nvmlDeviceGetInforomImageVersion -> %s\n", version)
	if version == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	return version, nvml.SUCCESS
}

// GetCurrentClocksThrottleReasons returns clock throttle reasons bitmask
func (d *ConfigurableDevice) GetCurrentClocksThrottleReasons() (uint64, nvml.Return) {
	var reasons uint64
	if c := d.cfg(); c.ClocksThrottleReasons != nil {
		reasons = throttleReasonsBitmask(c.ClocksThrottleReasons)
	}
	debugLog("[NVML] nvmlDeviceGetCurrentClocksThrottleReasons -> 0x%x\n", reasons)
	return reasons, nvml.SUCCESS
}

// throttleReasonsBitmask packs the boolean-per-reason config into NVML's
// nvmlClocksThrottleReasons_t bitmask.
func throttleReasonsBitmask(ctr *ClocksThrottleReasonsConfig) uint64 {
	var reasons uint64
	if ctr.GPUIdle {
		reasons |= nvml.ClocksThrottleReasonGpuIdle
	}
	if ctr.ApplicationsClocksSetting {
		reasons |= nvml.ClocksThrottleReasonApplicationsClocksSetting
	}
	if ctr.SWPowerCap {
		reasons |= nvml.ClocksThrottleReasonSwPowerCap
	}
	if ctr.HWSlowdown {
		reasons |= nvml.ClocksThrottleReasonHwSlowdown
	}
	if ctr.SyncBoost {
		reasons |= nvml.ClocksThrottleReasonSyncBoost
	}
	if ctr.SWThermalSlowdown {
		reasons |= nvml.ClocksThrottleReasonSwThermalSlowdown
	}
	if ctr.HWThermalSlowdown {
		reasons |= nvml.ClocksThrottleReasonHwThermalSlowdown
	}
	if ctr.HWPowerBrakeSlowdown {
		reasons |= nvml.ClocksThrottleReasonHwPowerBrakeSlowdown
	}
	if ctr.DisplayClocksSetting {
		// Display clock setting throttle reason (value 256)
		reasons |= 256
	}
	return reasons
}

// GetDisplayActive returns display active status
func (d *ConfigurableDevice) GetDisplayActive() (nvml.EnableState, nvml.Return) {
	active := nvml.FEATURE_DISABLED
	if c := d.cfg(); c.Display != nil && c.Display.Active == "enabled" {
		active = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] nvmlDeviceGetDisplayActive -> %d\n", active)
	return active, nvml.SUCCESS
}

// GetDisplayMode returns display mode
func (d *ConfigurableDevice) GetDisplayMode() (nvml.EnableState, nvml.Return) {
	mode := nvml.FEATURE_DISABLED
	if c := d.cfg(); c.Display != nil && c.Display.Mode == "enabled" {
		mode = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] nvmlDeviceGetDisplayMode -> %d\n", mode)
	return mode, nvml.SUCCESS
}

// GetEncoderStats returns encoder statistics
func (d *ConfigurableDevice) GetEncoderStats() (int, uint32, uint32, nvml.Return) {
	sessionCount, avgFps, avgLatency := 0, uint32(0), uint32(0)
	if c := d.cfg(); c.EncoderStats != nil {
		sessionCount = int(c.EncoderStats.SessionCount)
		avgFps = c.EncoderStats.AverageFPS
		avgLatency = c.EncoderStats.AverageLatencyUS
	}
	debugLog("[NVML] nvmlDeviceGetEncoderStats -> sessions=%d fps=%d latency=%d\n", sessionCount, avgFps, avgLatency)
	return sessionCount, avgFps, avgLatency, nvml.SUCCESS
}

// GetFBCStats returns FBC statistics
func (d *ConfigurableDevice) GetFBCStats() (nvml.FBCStats, nvml.Return) {
	stats := nvml.FBCStats{}
	if c := d.cfg(); c.FBCStats != nil {
		stats.SessionsCount = c.FBCStats.SessionCount
		stats.AverageFPS = c.FBCStats.AverageFPS
		stats.AverageLatency = c.FBCStats.AverageLatencyUS
	}
	debugLog("[NVML] nvmlDeviceGetFBCStats -> sessions=%d\n", stats.SessionsCount)
	return stats, nvml.SUCCESS
}

// GetMultiGpuBoard returns whether the device is on a multi-GPU board
func (d *ConfigurableDevice) GetMultiGpuBoard() (int, nvml.Return) {
	multi := 0
	if d.multiGPUBoard {
		multi = 1
	}
	debugLog("[NVML] nvmlDeviceGetMultiGpuBoard -> %d\n", multi)
	return multi, nvml.SUCCESS
}

// GetBoardId returns the profile's board_id, or else one derived from the
// device's PCI address.
func (d *ConfigurableDevice) GetBoardId() (uint32, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetBoardId -> %#x\n", d.boardID)
	return d.boardID, nvml.SUCCESS
}

// GetMemoryBusWidth returns the memory bus width in bits.
func (d *ConfigurableDevice) GetMemoryBusWidth() (uint32, nvml.Return) {
	width := uint32(0)
	if c := d.cfg(); c.Memory != nil {
		width = c.Memory.MemoryBusWidth
	}
	if width == 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceGetMemoryBusWidth -> %d bits\n", width)
	return width, nvml.SUCCESS
}

// GetDefaultEccMode returns the default ECC mode.
func (d *ConfigurableDevice) GetDefaultEccMode() (nvml.EnableState, nvml.Return) {
	c := d.cfg()
	if c.ECC == nil {
		return nvml.FEATURE_DISABLED, nvml.SUCCESS
	}
	mode := nvml.FEATURE_DISABLED
	if c.ECC.DefaultMode == "enabled" {
		mode = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] nvmlDeviceGetDefaultEccMode -> %d\n", mode)
	return mode, nvml.SUCCESS
}

// GetSupportedClocksThrottleReasons returns bitmask of all supported throttle reasons.
func (d *ConfigurableDevice) GetSupportedClocksThrottleReasons() (uint64, nvml.Return) {
	reasons := uint64(nvml.ClocksThrottleReasonAll)
	debugLog("[NVML] nvmlDeviceGetSupportedClocksThrottleReasons -> 0x%x\n", reasons)
	return reasons, nvml.SUCCESS
}

// GetAutoBoostedClocksEnabled returns auto-boost status.
// Datacenter GPUs (A100, H100, etc.) don't support auto-boost.
func (d *ConfigurableDevice) GetAutoBoostedClocksEnabled() (nvml.EnableState, nvml.EnableState, nvml.Return) {
	return nvml.FEATURE_DISABLED, nvml.FEATURE_DISABLED, nvml.ERROR_NOT_SUPPORTED
}

// GetGspFirmwareVersion returns the GSP firmware version string.
func (d *ConfigurableDevice) GetGspFirmwareVersion() (string, nvml.Return) {
	c := d.cfg()
	if c.GSPFirmware == nil || c.GSPFirmware.Version == "" {
		return "", nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceGetGspFirmwareVersion -> %s\n", c.GSPFirmware.Version)
	return c.GSPFirmware.Version, nvml.SUCCESS
}

// GetTotalEnergyConsumption returns cumulative energy in millijoules.
func (d *ConfigurableDevice) GetTotalEnergyConsumption() (uint64, nvml.Return) {
	c := d.cfg()
	if c.Power == nil {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	energy := c.Power.TotalEnergyConsumptionMJ
	debugLog("[NVML] nvmlDeviceGetTotalEnergyConsumption -> %d mJ\n", energy)
	return energy, nvml.SUCCESS
}

// GetDetailedEccErrors returns per-location ECC error counts.
func (d *ConfigurableDevice) GetDetailedEccErrors(errorType nvml.MemoryErrorType, counterType nvml.EccCounterType) (nvml.EccErrorCounts, nvml.Return) {
	counts := nvml.EccErrorCounts{}
	if c := d.cfg(); c.ECC == nil {
		return counts, nvml.SUCCESS
	}
	debugLog("[NVML] nvmlDeviceGetDetailedEccErrors(errorType=%d, counterType=%d) -> zeros\n", errorType, counterType)
	return counts, nvml.SUCCESS
}

// GetEncoderCapacity returns the percentage of encoder capacity still free: what
// the encoder utilization leaves over, so the two always add up to 100. Real
// NVML answers per codec; the profile carries one utilization figure, so every
// known codec reports the same capacity and an unknown one is rejected as it is
// on hardware.
func (d *ConfigurableDevice) GetEncoderCapacity(encoderType nvml.EncoderType) (int, nvml.Return) {
	switch encoderType {
	case nvml.ENCODER_QUERY_H264, nvml.ENCODER_QUERY_HEVC, nvml.ENCODER_QUERY_AV1:
	default:
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	capacity := 100 - int(d.encoderUtilization())
	debugLog("[NVML] nvmlDeviceGetEncoderCapacity(type=%d) -> %d\n", encoderType, capacity)
	return capacity, nvml.SUCCESS
}

// sessionOwners returns the pid that owns each of count sessions. Sessions are
// dealt round-robin over the configured processes so a pid in the process list
// can be matched to the sessions it holds; with no processes configured the
// sessions are unattributed (pid 0).
func (d *ConfigurableDevice) sessionOwners(count uint32) []uint32 {
	procs := d.cfg().Processes
	owners := make([]uint32, count)
	for i := range owners {
		if len(procs) > 0 {
			owners[i] = procs[i%len(procs)].PID
		}
	}
	return owners
}

// GetEncoderSessions returns one session per encoder_stats.session_count, each
// reporting the configured average fps and latency.
func (d *ConfigurableDevice) GetEncoderSessions() ([]nvml.EncoderSessionInfo, nvml.Return) {
	// The sessions belong to the processes, which a lost GPU no longer
	// reports either.
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	sessions := []nvml.EncoderSessionInfo{}
	if stats := d.cfg().EncoderStats; stats != nil {
		for i, pid := range d.sessionOwners(stats.SessionCount) {
			sessions = append(sessions, nvml.EncoderSessionInfo{
				SessionId:      uint32(i + 1),
				Pid:            pid,
				CodecType:      uint32(nvml.ENCODER_QUERY_H264),
				HResolution:    mockSessionWidth,
				VResolution:    mockSessionHeight,
				AverageFps:     stats.AverageFPS,
				AverageLatency: stats.AverageLatencyUS,
			})
		}
	}
	debugLog("[NVML] nvmlDeviceGetEncoderSessions -> %d sessions\n", len(sessions))
	return sessions, nvml.SUCCESS
}

// GetFBCSessions returns one session per fbc_stats.session_count, each
// reporting the configured average fps and latency.
func (d *ConfigurableDevice) GetFBCSessions() ([]nvml.FBCSessionInfo, nvml.Return) {
	// The sessions belong to the processes, which a lost GPU no longer
	// reports either.
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	sessions := []nvml.FBCSessionInfo{}
	if stats := d.cfg().FBCStats; stats != nil {
		for i, pid := range d.sessionOwners(stats.SessionCount) {
			sessions = append(sessions, nvml.FBCSessionInfo{
				SessionId:      uint32(i + 1),
				Pid:            pid,
				SessionType:    uint32(nvml.FBC_SESSION_TYPE_TOSYS),
				HMaxResolution: mockSessionWidth,
				VMaxResolution: mockSessionHeight,
				HResolution:    mockSessionWidth,
				VResolution:    mockSessionHeight,
				AverageFPS:     stats.AverageFPS,
				AverageLatency: stats.AverageLatencyUS,
			})
		}
	}
	debugLog("[NVML] nvmlDeviceGetFBCSessions -> %d sessions\n", len(sessions))
	return sessions, nvml.SUCCESS
}

// mockSessionWidth and mockSessionHeight are the resolution every simulated
// capture or encode session reports; the profile does not model per-session
// resolution.
const (
	mockSessionWidth  = 1920
	mockSessionHeight = 1080
)

// GetGpuOperationMode returns the configured current and pending GPU operation
// mode. A missing pending value follows current, as on a GPU with no mode
// change queued.
func (d *ConfigurableDevice) GetGpuOperationMode() (nvml.GpuOperationMode, nvml.GpuOperationMode, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, 0, ret
	}
	gom := d.cfg().GPUOperationMode
	if ret := d.unsupportedWhenAbsent("nvmlDeviceGetGpuOperationMode", gom != nil); ret != nvml.SUCCESS {
		return 0, 0, ret
	}
	current, pending := nvml.GOM_ALL_ON, nvml.GOM_ALL_ON
	if gom != nil {
		current = parseGpuOperationMode(gom.Current)
		pending = current
		if gom.Pending != "" {
			pending = parseGpuOperationMode(gom.Pending)
		}
	}
	debugLog("[NVML] nvmlDeviceGetGpuOperationMode -> current=%d pending=%d\n", current, pending)
	return current, pending, nvml.SUCCESS
}

func parseGpuOperationMode(mode string) nvml.GpuOperationMode {
	switch mode {
	case "compute":
		return nvml.GOM_COMPUTE
	case "low_dp":
		return nvml.GOM_LOW_DP
	default:
		return nvml.GOM_ALL_ON
	}
}

// GetSparseOperationMode serves nvidia-smi's internal sparse-mode query.
func (d *ConfigurableDevice) GetSparseOperationMode() (nvml.EnableState, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	mode := d.cfg().SparseOperationMode
	if ret := d.unsupportedWhenAbsent("sparse operation mode", mode != nil); ret != nvml.SUCCESS {
		return 0, ret
	}
	state := nvml.FEATURE_DISABLED
	if mode != nil && *mode {
		state = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] sparse operation mode -> %d\n", state)
	return state, nvml.SUCCESS
}

// nvlinkLinkInRange reports whether a link index is within the valid
// per-device NVLink range of the configured driver. Negative or out-of-range
// indices map to ERROR_INVALID_ARGUMENT, matching real NVML.
func (d *ConfigurableDevice) nvlinkLinkInRange(link int) bool {
	return link >= 0 && link < d.fabric.LinkBound()
}

// GetNvLinkState returns NvLink state for a specific link, derived from
// the node fabric's resolved per-device links.
func (d *ConfigurableDevice) GetNvLinkState(link int) (nvml.EnableState, nvml.Return) {
	if !d.nvlinkLinkInRange(link) {
		return nvml.FEATURE_DISABLED, nvml.ERROR_INVALID_ARGUMENT
	}
	if d.fabric != nil {
		if l, ok := d.fabric.Link(d.index, link); ok && l.Active {
			debugLog("[NVML] nvmlDeviceGetNvLinkState(link=%d) -> ENABLED\n", link)
			return nvml.FEATURE_ENABLED, nvml.SUCCESS
		}
	}
	debugLog("[NVML] nvmlDeviceGetNvLinkState(link=%d) -> DISABLED\n", link)
	return nvml.FEATURE_DISABLED, nvml.SUCCESS
}

// GetNvLinkVersion returns the NvLink version for a link from the fabric.
func (d *ConfigurableDevice) GetNvLinkVersion(link int) (uint32, nvml.Return) {
	if !d.nvlinkLinkInRange(link) {
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	version := uint32(0)
	if d.fabric != nil {
		if l, ok := d.fabric.Link(d.index, link); ok {
			version = l.Version
		} else {
			version = d.fabric.version
		}
	}
	enum := nvlinkVersionEnum(version)
	debugLog("[NVML] nvmlDeviceGetNvLinkVersion(link=%d) -> generation %d, nvmlNvlinkVersion_t %d\n", link, version, enum)
	return enum, nvml.SUCCESS
}

// nvlinkVersionEnum converts the NVLink generation a profile declares into the
// nvmlNvlinkVersion_t value nvmlDeviceGetNvLinkVersion returns. The enum counts
// the 2.2 and 3.1 point releases too, so it is not the generation: a
// generation-4 H100 link is NVML_NVLINK_VERSION_4_0, which is 6. A generation
// the enum has no value for answers NVML_NVLINK_VERSION_INVALID.
func nvlinkVersionEnum(generation uint32) uint32 {
	switch generation {
	case 1:
		return uint32(nvml.NVLINK_VERSION_1_0)
	case 2:
		return uint32(nvml.NVLINK_VERSION_2_0)
	case 3:
		return uint32(nvml.NVLINK_VERSION_3_0)
	case 4:
		return uint32(nvml.NVLINK_VERSION_4_0)
	case 5:
		return uint32(nvml.NVLINK_VERSION_5_0)
	case 6:
		return uint32(nvml.NVLINK_VERSION_6_0)
	}
	return uint32(nvml.NVLINK_VERSION_INVALID)
}

// GetNvLinkCapability returns whether a capability bit is set for a link.
func (d *ConfigurableDevice) GetNvLinkCapability(link int, capability nvml.NvLinkCapability) (uint32, nvml.Return) {
	if !d.nvlinkLinkInRange(link) {
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	val := uint32(0)
	if d.fabric != nil {
		if l, ok := d.fabric.Link(d.index, link); ok {
			val = (l.Caps >> uint(capability)) & 1
		}
	}
	debugLog("[NVML] nvmlDeviceGetNvLinkCapability(link=%d, cap=%d) -> %d\n", link, capability, val)
	return val, nvml.SUCCESS
}

// GetNvLinkRemoteDeviceType returns the kind of device on the far end of a
// link (GPU, SWITCH for NVSwitch endpoints, or IBMNPU/UNKNOWN otherwise).
func (d *ConfigurableDevice) GetNvLinkRemoteDeviceType(link int) (nvml.IntNvLinkDeviceType, nvml.Return) {
	if !d.nvlinkLinkInRange(link) {
		return nvml.NVLINK_DEVICE_TYPE_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
	}
	t := nvml.NVLINK_DEVICE_TYPE_UNKNOWN
	if d.fabric != nil {
		if l, ok := d.fabric.Link(d.index, link); ok && l.Active {
			switch l.RemoteKind {
			case RemoteGPU:
				t = nvml.NVLINK_DEVICE_TYPE_GPU
			case RemoteSwitch:
				t = nvml.NVLINK_DEVICE_TYPE_SWITCH
			default:
				// RemoteNone / RemoteCPU have no NVML device-type; leave t as UNKNOWN.
			}
		}
	}
	debugLog("[NVML] nvmlDeviceGetNvLinkRemoteDeviceType(link=%d) -> %d\n", link, t)
	return t, nvml.SUCCESS
}

// GetTopologyCommonAncestor returns the pairwise PCIe topology level
// between this device and another. When the fabric carries pcie_topology
// facts the level is computed pairwise; otherwise it falls back to the
// per-device topology.default_level (preserving legacy behavior).
func (d *ConfigurableDevice) GetTopologyCommonAncestor(other nvml.Device) (nvml.GpuTopologyLevel, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	if d.fabric != nil && d.fabric.HasPCIeTopology() {
		if o, ok := other.(*ConfigurableDevice); ok {
			level := d.fabric.TopoLevel(d.index, o.index)
			debugLog("[NVML] nvmlDeviceGetTopologyCommonAncestor(%d,%d) -> %d\n", d.index, o.index, level)
			return level, nvml.SUCCESS
		}
	}
	level := nvml.TOPOLOGY_SINGLE
	if c := d.cfg(); c.Topology != nil {
		level = parseTopologyLevel(c.Topology.DefaultLevel)
	}
	debugLog("[NVML] nvmlDeviceGetTopologyCommonAncestor -> %d (default)\n", level)
	return level, nvml.SUCCESS
}

// GetP2PStatus reports the peer-to-peer status between this device and
// another for a given capability index.
//
// When the profile declares a p2p_status override for capIdx, that status is
// returned for both self-pairs and cross-GPU pairs (matching e.g. HGX H100,
// which reports NOT_SUPPORTED for PCI even on self-pairs). Otherwise, a device
// is OK with itself, NVLink-connected pairs are OK, and unconnected pairs are
// NOT_SUPPORTED.
func (d *ConfigurableDevice) GetP2PStatus(other nvml.Device, capIdx nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return nvml.P2P_STATUS_UNKNOWN, ret
	}
	o, ok := other.(*ConfigurableDevice)
	if !ok {
		return nvml.P2P_STATUS_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
	}
	if capIdx < nvml.P2P_CAPS_INDEX_READ || capIdx > nvml.P2P_CAPS_INDEX_UNKNOWN {
		return nvml.P2P_STATUS_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
	}
	if status, ok := d.fabric.P2PStatusOverride(capIdx); ok {
		debugLog("[NVML] nvmlDeviceGetP2PStatus(%d,%d,cap=%d) -> %d (profile)\n", d.index, o.index, capIdx, status)
		return status, nvml.SUCCESS
	}
	status := d.deriveP2PStatus(o.index)
	debugLog("[NVML] nvmlDeviceGetP2PStatus(%d,%d,cap=%d) -> %d\n", d.index, o.index, capIdx, status)
	return status, nvml.SUCCESS
}

func (d *ConfigurableDevice) deriveP2PStatus(peerIndex int) nvml.GpuP2PStatus {
	if peerIndex == d.index {
		return nvml.P2P_STATUS_OK
	}
	if d.fabric == nil || d.fabric.NVLinkCount(d.index, peerIndex) == 0 {
		return nvml.P2P_STATUS_NOT_SUPPORTED
	}
	return nvml.P2P_STATUS_OK
}

// GetNvLinkErrorCounter returns the deterministic error counter for a
// link. Healthy links accrue at rate 0 (always 0); a configured error
// rate accrues monotonically against the shared epoch. A 615 or newer driver
// answers NOT_SUPPORTED for every link, before checking the link.
func (d *ConfigurableDevice) GetNvLinkErrorCounter(link int, counter nvml.NvLinkErrorCounter) (uint64, nvml.Return) {
	if ret := d.legacyNVLinkTelemetry("nvmlDeviceGetNvLinkErrorCounter"); ret != nvml.SUCCESS {
		return 0, ret
	}
	if !d.nvlinkLinkInRange(link) {
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	val := uint64(0)
	if d.fabric != nil {
		val = d.fabric.NvLinkErrorCount(d.index, link, d.fabric.now())
	}
	val += d.nvLinkInjectedErrorCount(link)
	debugLog("[NVML] nvmlDeviceGetNvLinkErrorCounter(link=%d, counter=%d) -> %d\n", link, counter, val)
	return val, nvml.SUCCESS
}

// nvLinkInjectedErrorCount returns the extra DL error count contributed by a
// runtime NVLinkError injection override for this link, or 0 when none applies.
// The count climbs monotonically off the fabric epoch (accrue), so consumers
// that sample it over time — e.g. DCGM's NVLink health watch — see a rising
// error rate. Injection only lands on links that actually exist and are up: a
// degraded switch uplink still enumerates, but a nonexistent link stays absent.
func (d *ConfigurableDevice) nvLinkInjectedErrorCount(link int) uint64 {
	inj := d.cfg().NVLinkError
	if inj == nil || inj.Rate <= 0 || d.fabric == nil {
		return 0
	}
	if l, ok := d.fabric.Link(d.index, link); !ok || !l.Active {
		return 0
	}
	if len(inj.Links) > 0 {
		found := false
		for _, l := range inj.Links {
			if l == link {
				found = true
				break
			}
		}
		if !found {
			return 0
		}
	}
	return accrue(0, inj.Rate, d.fabric.epoch, d.fabric.now())
}

// GetNvLinkUtilizationCounter returns the deterministic (rx, tx)
// utilization counters for a link. The values grow monotonically with
// wall-clock time and across separate processes (shared epoch). A 615 or newer
// driver answers NOT_SUPPORTED for every link, before checking the link.
func (d *ConfigurableDevice) GetNvLinkUtilizationCounter(link, counter int) (uint64, uint64, nvml.Return) {
	if ret := d.legacyNVLinkTelemetry("nvmlDeviceGetNvLinkUtilizationCounter"); ret != nvml.SUCCESS {
		return 0, 0, ret
	}
	if !d.nvlinkLinkInRange(link) {
		return 0, 0, nvml.ERROR_INVALID_ARGUMENT
	}
	if d.fabric == nil {
		return 0, 0, nvml.SUCCESS
	}
	rx, tx := d.fabric.NvLinkCounters(d.index, link, d.fabric.now())
	debugLog("[NVML] nvmlDeviceGetNvLinkUtilizationCounter(link=%d, counter=%d) -> rx=%d tx=%d\n", link, counter, rx, tx)
	return rx, tx, nvml.SUCCESS
}

// FreezeNvLinkUtilizationCounter is a no-op success: the counters are a
// pure function of time, so there is no mutable state to freeze.
func (d *ConfigurableDevice) FreezeNvLinkUtilizationCounter(link, _ int, _ nvml.EnableState) nvml.Return {
	if !d.nvlinkLinkInRange(link) {
		return nvml.ERROR_INVALID_ARGUMENT
	}
	debugLog("[NVML] nvmlDeviceFreezeNvLinkUtilizationCounter(link=%d) -> no-op\n", link)
	return nvml.SUCCESS
}

// ResetNvLinkUtilizationCounter is a no-op success (see Freeze).
func (d *ConfigurableDevice) ResetNvLinkUtilizationCounter(link, _ int) nvml.Return {
	if !d.nvlinkLinkInRange(link) {
		return nvml.ERROR_INVALID_ARGUMENT
	}
	debugLog("[NVML] nvmlDeviceResetNvLinkUtilizationCounter(link=%d) -> no-op\n", link)
	return nvml.SUCCESS
}

// ResetNvLinkErrorCounters is a no-op success.
func (d *ConfigurableDevice) ResetNvLinkErrorCounters(link int) nvml.Return {
	if !d.nvlinkLinkInRange(link) {
		return nvml.ERROR_INVALID_ARGUMENT
	}
	debugLog("[NVML] nvmlDeviceResetNvLinkErrorCounters(link=%d) -> no-op\n", link)
	return nvml.SUCCESS
}

// GetNvLinkRemotePciInfo returns PCI info for the remote device connected
// via NVLink, derived from the fabric's resolved per-device links.
func (d *ConfigurableDevice) GetNvLinkRemotePciInfo(link int) (nvml.PciInfo, nvml.Return) {
	pci := nvml.PciInfo{}
	if !d.nvlinkLinkInRange(link) {
		return pci, nvml.ERROR_INVALID_ARGUMENT
	}
	if d.fabric == nil {
		debugLog("[NVML] nvmlDeviceGetNvLinkRemotePciInfo(link=%d) -> empty\n", link)
		return pci, nvml.SUCCESS
	}
	l, ok := d.fabric.Link(d.index, link)
	if !ok || l.RemoteBDF == "" {
		debugLog("[NVML] nvmlDeviceGetNvLinkRemotePciInfo(link=%d) -> empty\n", link)
		return pci, nvml.SUCCESS
	}
	// NVSwitch-attached links: when the switch is not on the node's PCI bus
	// (no device_id, e.g. GB200/GB300 NVL), NVML fills the "invalid" PCI
	// sentinel (FFFFFFFF:FF:FF.0). On HGX A100/H100 the switches are PCIe
	// endpoints (device_id set), so NVML returns the switch's real BDF.
	if l.RemoteKind == RemoteSwitch && !l.RemoteOnPCI {
		setInvalidRemotePci(&pci)
		debugLog("[NVML] nvmlDeviceGetNvLinkRemotePciInfo(link=%d) -> switch sentinel\n", link)
		return pci, nvml.SUCCESS
	}
	if domain, bus, device, function, err := ParsePCIBusID(l.RemoteBDF); err == nil {
		pci.Domain = domain
		pci.Bus = bus
		pci.Device = device
		writeBusID(pci.BusId[:], formatPCIBusID(domain, bus, device, function))
		writeBusID(pci.BusIdLegacy[:], formatPCIBusIDLegacy(domain, bus, device, function))
	}
	debugLog("[NVML] nvmlDeviceGetNvLinkRemotePciInfo(link=%d) -> %s\n", link, l.RemoteBDF)
	return pci, nvml.SUCCESS
}

// invalidRemotePciBusID is the sentinel BDF NVML returns for an NVLink remote
// endpoint that is not PCI-enumerable (e.g. an NVSwitch on GB200/GB300 NVL).
// HGX A100/H100 switches are on the node's PCI bus and report their real BDF.
const invalidRemotePciBusID = "FFFFFFFF:FF:FF.0"

// invalidRemotePciBusIDLegacy is the 4-digit-domain form of the sentinel for
// the [16]byte busIdLegacy field — the 8-digit busId form is exactly 16 chars
// and would leave no room for a NUL terminator.
const invalidRemotePciBusIDLegacy = "FFFF:FF:FF.0"

// setInvalidRemotePci fills a PciInfo with the all-0xFF sentinel that NVML uses
// for non-enumerable NVLink remote endpoints (NVSwitch).
func setInvalidRemotePci(pci *nvml.PciInfo) {
	pci.Domain = 0xFFFFFFFF
	pci.Bus = 0xFF
	pci.Device = 0xFF
	writeBusID(pci.BusId[:], invalidRemotePciBusID)
	writeBusID(pci.BusIdLegacy[:], invalidRemotePciBusIDLegacy)
}

// GetNumaNodeId returns the device's NUMA node from the fabric. Reports
// ERROR_NOT_SUPPORTED when no pcie_topology facts are available.
func (d *ConfigurableDevice) GetNumaNodeId() (int, nvml.Return) {
	if d.fabric == nil || !d.fabric.HasPCIeTopology() {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	node := d.fabric.NumaNode(d.index)
	if node < 0 {
		return 0, nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceGetNumaNodeId -> %d\n", node)
	return node, nvml.SUCCESS
}

// GetCpuAffinity returns the device's CPU affinity bitmask packed into
// cpuSetSize machine words. Reports ERROR_NOT_SUPPORTED without topology.
// The signature matches nvml.Device so it overrides the embedded stub.
func (d *ConfigurableDevice) GetCpuAffinity(cpuSetSize int) ([]uint, nvml.Return) {
	if cpuSetSize <= 0 {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	if d.fabric == nil || !d.fabric.HasPCIeTopology() {
		return nil, nvml.ERROR_NOT_SUPPORTED
	}
	mask := wordsToUint(d.fabric.CPUAffinityMask(d.index, cpuSetSize))
	debugLog("[NVML] nvmlDeviceGetCpuAffinity -> %v\n", mask)
	return mask, nvml.SUCCESS
}

// GetCpuAffinityWithinScope returns the CPU affinity bitmask for a scope.
// The mock does not distinguish socket vs node scope, so both return the
// device's NUMA CPU set.
func (d *ConfigurableDevice) GetCpuAffinityWithinScope(cpuSetSize int, _ nvml.AffinityScope) ([]uint, nvml.Return) {
	return d.GetCpuAffinity(cpuSetSize)
}

// GetMemoryAffinity returns the device's memory (NUMA) affinity bitmask
// packed into nodeSetSize machine words.
func (d *ConfigurableDevice) GetMemoryAffinity(nodeSetSize int, _ nvml.AffinityScope) ([]uint, nvml.Return) {
	if nodeSetSize <= 0 {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	if d.fabric == nil || !d.fabric.HasPCIeTopology() {
		return nil, nvml.ERROR_NOT_SUPPORTED
	}
	mask := wordsToUint(d.fabric.MemoryAffinityMask(d.index, nodeSetSize))
	debugLog("[NVML] nvmlDeviceGetMemoryAffinity -> %v\n", mask)
	return mask, nvml.SUCCESS
}

// wordsToUint converts a 64-bit-word affinity mask into the []uint shape
// the nvml.Device interface uses.
func wordsToUint(words []uint64) []uint {
	out := make([]uint, len(words))
	for i, w := range words {
		out[i] = uint(w)
	}
	return out
}

// GetThermalSettings returns thermal sensor settings.
func (d *ConfigurableDevice) GetThermalSettings(sensorIndex uint32) (nvml.GpuThermalSettings, nvml.Return) {
	settings := nvml.GpuThermalSettings{}
	if c := d.cfg(); c.Thermal != nil {
		settings.Count = 1
		// Note: Sensor[0] fields are set via the opaque _Ctype_struct___28 type,
		// which we cannot directly populate from Go. The Count field is the
		// primary useful value. Bridge layer handles the C struct population.
	}
	debugLog("[NVML] nvmlDeviceGetThermalSettings(sensor=%d) -> count=%d\n", sensorIndex, settings.Count)
	return settings, nvml.SUCCESS
}

// GetPowerManagementMode returns whether power management is enabled.
func (d *ConfigurableDevice) GetPowerManagementMode() (nvml.EnableState, nvml.Return) {
	mode := nvml.FEATURE_DISABLED
	if c := d.cfg(); c.Power != nil && c.Power.ManagementMode == "enabled" {
		mode = nvml.FEATURE_ENABLED
	}
	debugLog("[NVML] nvmlDeviceGetPowerManagementMode -> %d\n", mode)
	return mode, nvml.SUCCESS
}

// GetPowerState returns power state (same as performance state)
func (d *ConfigurableDevice) GetPowerState() (nvml.Pstates, nvml.Return) {
	return d.GetPerformanceState()
}

// MIG mode, MIG device enumeration and the GPU/compute instance lifecycle live
// in mig.go.

// GetGpmSupport returns whether GPM (GPU Performance Monitoring) is supported.
// Like real NVML, GPM is supported on Hopper and newer; DCGM's profiling
// module keys its NVML-GPM path (the only mockable profiling path — pre-Hopper
// profiling goes through driver-internal perfworks) off this answer. The
// architecture default can be overridden via the gpm.supported config knob.
func (d *ConfigurableDevice) GetGpmSupport() (uint32, nvml.Return) {
	supported := gpuarch.Arch(d.Config.Architecture).AtLeast(gpuarch.Hopper)
	if c := d.cfg(); c.GPM != nil && c.GPM.Supported != nil {
		supported = *c.GPM.Supported
	}
	val := uint32(0)
	if supported {
		val = 1
	}
	debugLog("[NVML] nvmlGpmQueryDeviceSupport -> %d\n", val)
	return val, nvml.SUCCESS
}

// GetArchitecture returns GPU architecture
func (d *ConfigurableDevice) GetArchitecture() (nvml.DeviceArchitecture, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetArchitecture -> %d\n", d.Config.Architecture)
	return d.Config.Architecture, nvml.SUCCESS
}

// GetCudaComputeCapability returns CUDA compute capability
func (d *ConfigurableDevice) GetCudaComputeCapability() (int, int, nvml.Return) {
	major := d.Config.CudaMajor
	minor := d.Config.CudaMinor
	debugLog("[NVML] nvmlDeviceGetCudaComputeCapability -> %d.%d\n", major, minor)
	return major, minor, nvml.SUCCESS
}

// GetBrand returns device brand
func (d *ConfigurableDevice) GetBrand() (nvml.BrandType, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, ret
	}
	debugLog("[NVML] nvmlDeviceGetBrand -> %d\n", d.Config.Brand)
	return d.Config.Brand, nvml.SUCCESS
}

// GetEncoderUtilization returns the encoder utilization: the profile's
// utilization.encoder, or else what the processes' enc_util adds up to.
// GetEncoderCapacity reports what it leaves over, and both answer GPU_IS_LOST
// on a lost GPU, so the two never disagree.
func (d *ConfigurableDevice) GetEncoderUtilization() (uint32, uint32, nvml.Return) {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return 0, 0, ret
	}
	util := d.encoderUtilization()
	debugLog("[NVML] nvmlDeviceGetEncoderUtilization -> %d%%, 0\n", util)
	return util, 0, nvml.SUCCESS // Utilization, sampling period
}

// encoderUtilization is the profile's utilization.encoder, which mokka-capture
// records from the real node's own reading, so a captured profile reports the
// load it was captured at. A profile that leaves it at 0 gets the sum of the
// processes' enc_util instead. Either is capped at 100: one encoder engine
// cannot be more than fully busy, however many processes the profile lists.
func (d *ConfigurableDevice) encoderUtilization() uint32 {
	c := d.cfg()
	if c.Utilization != nil && c.Utilization.Encoder != 0 {
		return min(c.Utilization.Encoder, 100)
	}
	used := uint32(0)
	for _, p := range c.Processes {
		used += p.EncUtil
	}
	return min(used, 100)
}

// GetDecoderUtilization returns decoder utilization
func (d *ConfigurableDevice) GetDecoderUtilization() (uint32, uint32, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetDecoderUtilization -> 0, 0\n")
	return 0, 0, nvml.SUCCESS // Utilization, sampling period
}

// GetJpgUtilization returns NVJPG (JPEG engine) utilization from
// utilization.jpeg. Architectures without an NVJPG engine would answer
// NOT_SUPPORTED on real hardware; every profile the mock ships has one, so a
// configured percentage is always reportable.
func (d *ConfigurableDevice) GetJpgUtilization() (uint32, uint32, nvml.Return) {
	util := uint32(0)
	if c := d.cfg(); c.Utilization != nil {
		util = c.Utilization.JPEG
	}
	debugLog("[NVML] nvmlDeviceGetJpgUtilization -> %d%%, 0\n", util)
	return util, 0, nvml.SUCCESS // Utilization, sampling period
}

// GetOfaUtilization returns optical-flow-accelerator utilization from
// utilization.ofa. See GetJpgUtilization for the NOT_SUPPORTED caveat.
func (d *ConfigurableDevice) GetOfaUtilization() (uint32, uint32, nvml.Return) {
	util := uint32(0)
	if c := d.cfg(); c.Utilization != nil {
		util = c.Utilization.OFA
	}
	debugLog("[NVML] nvmlDeviceGetOfaUtilization -> %d%%, 0\n", util)
	return util, 0, nvml.SUCCESS // Utilization, sampling period
}

// GetPcieReplayCounter returns PCIe replay counter
func (d *ConfigurableDevice) GetPcieReplayCounter() (int, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetPcieReplayCounter -> 0\n")
	return 0, nvml.SUCCESS
}

// GetPcieThroughput returns PCIe throughput
func (d *ConfigurableDevice) GetPcieThroughput(counter nvml.PcieUtilCounter) (uint32, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetPcieThroughput(counter=%d) -> 0\n", counter)
	return 0, nvml.SUCCESS
}

// GetTotalEccErrors returns the aggregate or volatile ECC error total from
// ecc.errors, so a profile can present a GPU that has already accumulated
// errors. When failure injection has tripped into ecc_uncorrectable mode the
// running call counter is added to the uncorrectable count so each subsequent
// NVML poll sees a strictly increasing value (matching real hardware
// accumulating ECC events).
func (d *ConfigurableDevice) GetTotalEccErrors(errorType nvml.MemoryErrorType, counterType nvml.EccCounterType) (uint64, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	count := uint64(0)
	if errs := eccMemoryErrors(d.eccErrorCounts(counterType), errorType); errs != nil {
		count = errs.Total
	}
	if fi := d.failureInjector(); fi != nil && fi.IsECCUncorrectable() && errorType == nvml.MEMORY_ERROR_TYPE_UNCORRECTED {
		count += uint64(fi.CallCount())
	}
	debugLog("[NVML] nvmlDeviceGetTotalEccErrors(errType=%d counterType=%d) -> %d\n", errorType, counterType, count)
	return count, nvml.SUCCESS
}

// GetMemoryErrorCounter returns the ECC error counter for one
// (error type, counter type, memory location) triple. Every argument is
// honoured: DRAM and SRAM are backed by separate configuration, so a consumer
// reading them apart — as fault-handling software does when deciding whether a
// fault is repairable — sees distinct counts rather than one shared number.
// ecc_uncorrectable injection accrues on device memory, mirroring the total
// error count so callers correlating the two queries see a consistent view.
func (d *ConfigurableDevice) GetMemoryErrorCounter(errorType nvml.MemoryErrorType, counterType nvml.EccCounterType, locationType nvml.MemoryLocation) (uint64, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	count := d.eccLocationErrors(errorType, counterType, locationType)
	if fi := d.failureInjector(); fi != nil && fi.IsECCUncorrectable() &&
		errorType == nvml.MEMORY_ERROR_TYPE_UNCORRECTED &&
		locationType == nvml.MEMORY_LOCATION_DEVICE_MEMORY {
		count += uint64(fi.CallCount())
	}
	debugLog("[NVML] nvmlDeviceGetMemoryErrorCounter(errType=%d counterType=%d loc=%d) -> %d\n",
		errorType, counterType, locationType, count)
	return count, nvml.SUCCESS
}

// GetSramEccErrorStatus returns the on-die SRAM ECC error state from ecc.sram.
// SRAM errors are the fault class that row remapping cannot repair, so
// fault-handling software treats them differently from DRAM errors and reads
// them through this dedicated API.
//
// The returned struct carries no Version: the caller's ABI is the bridge's
// concern, not the engine's.
func (d *ConfigurableDevice) GetSramEccErrorStatus() (nvml.EccSramErrorStatus, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.EccSramErrorStatus{}, ret
	}
	// SRAM counters only exist while ECC is on. Reporting zeros for a GPU with
	// ECC disabled would claim healthy SRAM the driver is not actually
	// watching, so answer as real hardware does: unsupported (N/A).
	if current, _, _ := d.GetEccMode(); current != nvml.FEATURE_ENABLED {
		debugLog("[NVML] nvmlDeviceGetSramEccErrorStatus -> NOT_SUPPORTED (ECC disabled)\n")
		return nvml.EccSramErrorStatus{}, nvml.ERROR_NOT_SUPPORTED
	}

	var status nvml.EccSramErrorStatus
	cfg := d.cfg()
	if cfg.ECC != nil && cfg.ECC.SRAM != nil {
		sram := cfg.ECC.SRAM
		if v := sram.Volatile; v != nil {
			status.VolatileCor = v.Correctable
			status.VolatileUncParity = v.UncorrectableParity
			status.VolatileUncSecDed = v.UncorrectableSECDED
		}
		if a := sram.Aggregate; a != nil {
			status.AggregateCor = a.Correctable
			status.AggregateUncParity = a.UncorrectableParity
			status.AggregateUncSecDed = a.UncorrectableSECDED
		}
		if s := sram.UncorrectableSources; s != nil {
			status.AggregateUncBucketL2 = s.L2
			status.AggregateUncBucketSm = s.SM
			status.AggregateUncBucketMcu = s.Microcontroller
			status.AggregateUncBucketPcie = s.PCIe
			status.AggregateUncBucketOther = s.Other
		}
		if sram.ThresholdExceeded {
			status.BThresholdExceeded = 1
		}
	}
	debugLog("[NVML] nvmlDeviceGetSramEccErrorStatus -> aggCor=%d aggUncParity=%d aggUncSecDed=%d threshold=%d\n",
		status.AggregateCor, status.AggregateUncParity, status.AggregateUncSecDed, status.BThresholdExceeded)
	return status, nvml.SUCCESS
}

// GetRowRemapperHistogram returns how many memory banks fall into each
// row-remap availability bucket, i.e. how much spare capacity is left before
// the GPU can no longer repair a failing row. Row remapping is Ampere and
// later and the bank count is hardware-specific, so an unconfigured device
// reports the feature as unsupported rather than inventing a bank population.
func (d *ConfigurableDevice) GetRowRemapperHistogram() (nvml.RowRemapperHistogramValues, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.RowRemapperHistogramValues{}, ret
	}
	cfg := d.cfg()
	if cfg.RemappedRows == nil || cfg.RemappedRows.AvailabilityHistogram == nil {
		debugLog("[NVML] nvmlDeviceGetRowRemapperHistogram -> NOT_SUPPORTED (no availability_histogram configured)\n")
		return nvml.RowRemapperHistogramValues{}, nvml.ERROR_NOT_SUPPORTED
	}
	h := cfg.RemappedRows.AvailabilityHistogram
	values := nvml.RowRemapperHistogramValues{
		Max:     h.Max,
		High:    h.High,
		Partial: h.Partial,
		Low:     h.Low,
		None:    h.None,
	}
	debugLog("[NVML] nvmlDeviceGetRowRemapperHistogram -> max=%d high=%d partial=%d low=%d none=%d\n",
		values.Max, values.High, values.Partial, values.Low, values.None)
	return values, nvml.SUCCESS
}

// eccErrorCounts returns the configured DRAM-side error counts for one counter
// type (volatile resets on driver reload, aggregate persists in the InfoROM).
func (d *ConfigurableDevice) eccErrorCounts(counterType nvml.EccCounterType) *ECCErrorCountsConfig {
	c := d.cfg()
	if c.ECC == nil || c.ECC.Errors == nil {
		return nil
	}
	if counterType == nvml.AGGREGATE_ECC {
		return c.ECC.Errors.Aggregate
	}
	return c.ECC.Errors.Volatile
}

// eccMemoryErrors selects the single- or double-bit bucket matching an NVML
// error type.
func eccMemoryErrors(counts *ECCErrorCountsConfig, errorType nvml.MemoryErrorType) *ECCMemoryErrorsConfig {
	if counts == nil {
		return nil
	}
	if errorType == nvml.MEMORY_ERROR_TYPE_UNCORRECTED {
		return counts.DoubleBit
	}
	return counts.SingleBit
}

// eccLocationErrors resolves the configured error count for one memory
// location. Locations the mock does not model (texture shared memory, CBU)
// report zero rather than borrowing another location's count.
func (d *ConfigurableDevice) eccLocationErrors(errorType nvml.MemoryErrorType,
	counterType nvml.EccCounterType, locationType nvml.MemoryLocation,
) uint64 {
	if locationType == nvml.MEMORY_LOCATION_SRAM {
		return d.sramLocationErrors(errorType, counterType)
	}
	errs := eccMemoryErrors(d.eccErrorCounts(counterType), errorType)
	if errs == nil {
		return 0
	}
	switch locationType {
	case nvml.MEMORY_LOCATION_L1_CACHE:
		return errs.L1Cache
	case nvml.MEMORY_LOCATION_L2_CACHE:
		return errs.L2Cache
	case nvml.MEMORY_LOCATION_DEVICE_MEMORY: // == MEMORY_LOCATION_DRAM
		return errs.DeviceMemory
	case nvml.MEMORY_LOCATION_REGISTER_FILE:
		return errs.RegisterFile
	case nvml.MEMORY_LOCATION_TEXTURE_MEMORY:
		return errs.TextureMemory
	default:
		return 0
	}
}

// sramLocationErrors answers the SRAM memory location from ecc.sram. NVML
// reports a single uncorrected counter per location, so the parity and SEC-DED
// counts the SRAM status splits out are summed here.
func (d *ConfigurableDevice) sramLocationErrors(errorType nvml.MemoryErrorType, counterType nvml.EccCounterType) uint64 {
	c := d.cfg()
	if c.ECC == nil || c.ECC.SRAM == nil {
		return 0
	}
	counts := c.ECC.SRAM.Volatile
	if counterType == nvml.AGGREGATE_ECC {
		counts = c.ECC.SRAM.Aggregate
	}
	if counts == nil {
		return 0
	}
	if errorType == nvml.MEMORY_ERROR_TYPE_UNCORRECTED {
		return counts.UncorrectableParity + counts.UncorrectableSECDED
	}
	return counts.Correctable
}

// GetRetiredPages returns retired pages
func (d *ConfigurableDevice) GetRetiredPages(_ nvml.PageRetirementCause) ([]uint64, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nil, ret
	}
	if ret := d.unsupportedWhenAbsent("nvmlDeviceGetRetiredPages", d.cfg().RetiredPages != nil); ret != nvml.SUCCESS {
		return nil, ret
	}
	debugLog("[NVML] nvmlDeviceGetRetiredPages -> []\n")
	return []uint64{}, nvml.SUCCESS
}

// GetRetiredPages_v2 returns retired pages with timestamps
func (d *ConfigurableDevice) GetRetiredPages_v2(_ nvml.PageRetirementCause) ([]uint64, []uint64, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nil, nil, ret
	}
	if ret := d.unsupportedWhenAbsent("nvmlDeviceGetRetiredPages_v2", d.cfg().RetiredPages != nil); ret != nvml.SUCCESS {
		return nil, nil, ret
	}
	debugLog("[NVML] nvmlDeviceGetRetiredPages_v2 -> [], []\n")
	return []uint64{}, []uint64{}, nvml.SUCCESS
}

// GetRetiredPagesPendingStatus returns whether there are pending retired pages
func (d *ConfigurableDevice) GetRetiredPagesPendingStatus() (nvml.EnableState, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	if ret := d.unsupportedWhenAbsent("nvmlDeviceGetRetiredPagesPendingStatus", d.cfg().RetiredPages != nil); ret != nvml.SUCCESS {
		return nvml.FEATURE_DISABLED, ret
	}
	debugLog("[NVML] nvmlDeviceGetRetiredPagesPendingStatus -> NOT_PENDING\n")
	return nvml.FEATURE_DISABLED, nvml.SUCCESS // No pending pages
}

// GetRemappedRows returns remapped row information
func (d *ConfigurableDevice) GetRemappedRows() (int, int, bool, bool, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, 0, false, false, ret
	}
	corrRows, uncRows := 0, 0
	isPending, failureOccurred := false, false
	if cfg := d.cfg(); cfg.RemappedRows != nil {
		corrRows = cfg.RemappedRows.Correctable
		uncRows = cfg.RemappedRows.Uncorrectable
		isPending = cfg.RemappedRows.Pending
		failureOccurred = cfg.RemappedRows.FailureOccurred
	}
	if fi := d.failureInjector(); fi != nil && fi.IsECCUncorrectable() {
		uncRows++
		failureOccurred = true
	}
	debugLog("[NVML] nvmlDeviceGetRemappedRows -> corr=%d unc=%d pending=%v failure=%v\n", corrRows, uncRows, isPending, failureOccurred)
	return corrRows, uncRows, isPending, failureOccurred, nvml.SUCCESS
}

// Helper functions

func parseArchitecture(name string) nvml.DeviceArchitecture {
	a, ok := gpuarch.Parse(name)
	if !ok {
		// NVML's own answer for a part it cannot identify, so a bad config
		// degrades the way unrecognized hardware does rather than failing.
		// Warned because an unidentified generation clears no architecture
		// gate, and nothing else in the config path reports the typo.
		warnLog("[CONFIG] unrecognized architecture %q; reporting UNKNOWN, which fails every architecture-gated feature\n", name)
		return nvml.DEVICE_ARCH_UNKNOWN
	}
	return nvml.DeviceArchitecture(a)
}

func parseBrand(brand string) nvml.BrandType {
	switch brand {
	case "nvidia":
		return nvml.BRAND_NVIDIA
	case "tesla":
		return nvml.BRAND_TESLA
	case "quadro":
		return nvml.BRAND_QUADRO
	case "geforce":
		return nvml.BRAND_GEFORCE
	case "titan":
		return nvml.BRAND_TITAN
	case "nvidia_rtx":
		return nvml.BRAND_NVIDIA_RTX
	default:
		return nvml.BRAND_UNKNOWN
	}
}

//nolint:cyclop // existing complexity; refactor deferred
func parsePstate(state string) nvml.Pstates {
	switch state {
	case "P0":
		return nvml.PSTATE_0
	case "P1":
		return nvml.PSTATE_1
	case "P2":
		return nvml.PSTATE_2
	case "P3":
		return nvml.PSTATE_3
	case "P4":
		return nvml.PSTATE_4
	case "P5":
		return nvml.PSTATE_5
	case "P6":
		return nvml.PSTATE_6
	case "P7":
		return nvml.PSTATE_7
	case "P8":
		return nvml.PSTATE_8
	case "P9":
		return nvml.PSTATE_9
	case "P10":
		return nvml.PSTATE_10
	case "P11":
		return nvml.PSTATE_11
	case "P12":
		return nvml.PSTATE_12
	case "P13":
		return nvml.PSTATE_13
	case "P14":
		return nvml.PSTATE_14
	case "P15":
		return nvml.PSTATE_15
	default:
		return nvml.PSTATE_0
	}
}

func parseTopologyLevel(level string) nvml.GpuTopologyLevel {
	switch level {
	case "internal":
		return nvml.TOPOLOGY_INTERNAL
	case "single":
		return nvml.TOPOLOGY_SINGLE
	case "multiple":
		return nvml.TOPOLOGY_MULTIPLE
	case "hostbridge":
		return nvml.TOPOLOGY_HOSTBRIDGE
	case "node":
		return nvml.TOPOLOGY_NODE
	case "system":
		return nvml.TOPOLOGY_SYSTEM
	default:
		return nvml.TOPOLOGY_SINGLE
	}
}

func parseVirtualizationMode(mode string) nvml.GpuVirtualizationMode {
	switch mode {
	case "none":
		return nvml.GPU_VIRTUALIZATION_MODE_NONE
	case "passthrough":
		return nvml.GPU_VIRTUALIZATION_MODE_PASSTHROUGH
	case "vgpu":
		return nvml.GPU_VIRTUALIZATION_MODE_VGPU
	case "host_vgpu":
		return nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU
	default:
		return nvml.GPU_VIRTUALIZATION_MODE_NONE
	}
}

func parseComputeMode(mode string) nvml.ComputeMode {
	switch mode {
	case "default":
		return nvml.COMPUTEMODE_DEFAULT
	case "exclusive_thread":
		return nvml.COMPUTEMODE_EXCLUSIVE_THREAD
	case "prohibited":
		return nvml.COMPUTEMODE_PROHIBITED
	case "exclusive_process":
		return nvml.COMPUTEMODE_EXCLUSIVE_PROCESS
	default:
		return nvml.COMPUTEMODE_DEFAULT
	}
}

// tickFailure advances the device's failure injector by one guarded call
// and returns the NVML return code clients should propagate. SUCCESS means
// "carry on with the normal code path"; any other value should be
// propagated immediately. A nil failure injector (the default) is a fast
// no-op so callers can sprinkle this at the top of every guarded getter
// without measurable overhead.
func (d *ConfigurableDevice) tickFailure() nvml.Return {
	if d == nil {
		return nvml.SUCCESS
	}
	fi := d.failureInjector()
	if fi == nil {
		return nvml.SUCCESS
	}
	fi.Tick()
	if fi.IsLost() {
		return fi.ErrorReturn()
	}
	return nvml.SUCCESS
}

// failureLost returns true once the device has tripped into a lost or
// fallen-off-bus state. Use this at handle-lookup boundaries (where we do
// not want to advance the call counter — Tick has already done so for the
// guarded call that prompted the lookup).
func (d *ConfigurableDevice) failureLost() bool {
	if d == nil {
		return false
	}
	fi := d.failureInjector()
	return fi != nil && fi.IsLost()
}

// failureLostByConfig is failureLost for the nvmlEventSetWait path: it reports
// a device the config already declares lost / fallen_off_bus, even before a
// guarded getter has tripped the injector, so a wait-only client still sees
// ERROR_GPU_IS_LOST. Like failureLost it refreshes config overrides but does
// not advance the call counter. See failureInjector.LostByConfig.
func (d *ConfigurableDevice) failureLostByConfig() bool {
	if d == nil {
		return false
	}
	fi := d.failureInjector()
	return fi != nil && fi.LostByConfig()
}

// MockServer wraps dgxa100.Server and uses configurable devices
type MockServer struct {
	*dgxa100.Server
	configurableDevices [MaxDevices]*ConfigurableDevice

	// visibleDevices maps "visible index" (0, 1, ...) to the actual device
	// index in configurableDevices. When a container has only a subset of
	// /dev/nvidia* nodes (via CDI injection), this slice contains only the
	// devices whose device nodes exist, mimicking real NVML's cgroup-based
	// device filtering. If nil, all devices are visible (no filtering).
	// Assign only through setVisibleDevices to keep cached NVML indices in sync.
	visibleDevices []int
}

// DeviceGetHandleByIndex returns a configurable device by visible index.
// When device visibility filtering is active (container has only a subset
// of /dev/nvidia* nodes), the index maps through the visibility table.
//
// If the resolved device has tripped failure injection into a "lost" or
// "fallen_off_bus" mode, the lookup returns ERROR_GPU_IS_LOST instead of
// a usable handle, matching real NVML behaviour for hardware that has
// dropped off the PCI bus.
func (s *MockServer) DeviceGetHandleByIndex(index int) (nvml.Device, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetHandleByIndex(%d)\n", index)

	// Map through visibility filter if active
	if s.visibleDevices != nil {
		if index < 0 || index >= len(s.visibleDevices) {
			return nil, nvml.ERROR_INVALID_ARGUMENT
		}
		actual := s.visibleDevices[index]
		dev := s.configurableDevices[actual]
		if dev == nil {
			return nil, nvml.ERROR_NOT_FOUND
		}
		if ret := dev.handleLookupReturn(); ret != nvml.SUCCESS {
			return nil, ret
		}
		return dev, nvml.SUCCESS
	}

	if index < 0 || index >= len(s.configurableDevices) {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	dev := s.configurableDevices[index]
	if dev == nil {
		return nil, nvml.ERROR_NOT_FOUND
	}
	if ret := dev.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	return dev, nvml.SUCCESS
}

// DeviceGetHandleByUUID returns a configurable device by UUID.
// When device visibility filtering is active, only visible devices are returned.
// Lost devices behave the same as in DeviceGetHandleByIndex.
func (s *MockServer) DeviceGetHandleByUUID(uuid string) (nvml.Device, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetHandleByUUID(%s)\n", uuid)
	for i, dev := range s.configurableDevices {
		if dev != nil && dev.UUID == uuid {
			if !s.isDeviceVisible(i) {
				return nil, nvml.ERROR_NOT_FOUND
			}
			if ret := dev.handleLookupReturn(); ret != nvml.SUCCESS {
				return nil, ret
			}
			return dev, nvml.SUCCESS
		}
	}
	return nil, nvml.ERROR_NOT_FOUND
}

// DeviceGetHandleByPciBusId returns a configurable device by PCI bus ID.
// When device visibility filtering is active, only visible devices are returned.
// Lost devices behave the same as in DeviceGetHandleByIndex.
//
// Both sides of the comparison are normalized so any spelling of an address
// resolves, as it does on real NVML: callers arrive with the 8-digit busId they
// read back from nvmlDeviceGetPciInfo (DCGM), with the 4-digit sysfs BDF, or
// with either in lower case.
func (s *MockServer) DeviceGetHandleByPciBusId(pciBusId string) (nvml.Device, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetHandleByPciBusId(%s)\n", pciBusId)
	want := canonicalPCIBusID(pciBusId)
	for i, dev := range s.configurableDevices {
		if dev != nil && canonicalPCIBusID(dev.PciBusID) == want {
			if !s.isDeviceVisible(i) {
				return nil, nvml.ERROR_NOT_FOUND
			}
			if ret := dev.handleLookupReturn(); ret != nvml.SUCCESS {
				return nil, ret
			}
			return dev, nvml.SUCCESS
		}
	}
	return nil, nvml.ERROR_NOT_FOUND
}

// DeviceGetHandleBySerial returns the visible device carrying a board serial.
// A serial names a board rather than a GPU, which is why nvml.h deprecates the
// call: when more than one visible GPU carries it — the two GPUs of a GB200
// superchip — the lookup is ambiguous and fails with INVALID_ARGUMENT.
func (s *MockServer) DeviceGetHandleBySerial(serial string) (nvml.Device, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetHandleBySerial(%s)\n", serial)
	if serial == "" {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	var match *ConfigurableDevice
	for i, dev := range s.configurableDevices {
		if dev == nil || !s.isDeviceVisible(i) || dev.cfg().Serial != serial {
			continue
		}
		if match != nil {
			debugLog("[NVML] nvmlDeviceGetHandleBySerial(%s) -> INVALID_ARGUMENT (shared by several GPUs)\n", serial)
			return nil, nvml.ERROR_INVALID_ARGUMENT
		}
		match = dev
	}
	if match == nil {
		return nil, nvml.ERROR_NOT_FOUND
	}
	if ret := match.handleLookupReturn(); ret != nvml.SUCCESS {
		return nil, ret
	}
	return match, nvml.SUCCESS
}

// deviceGetHandleByUUIDBinary is DeviceGetHandleByUUID for the 16-byte form of
// a UUID, which carries neither the GPU- prefix nor letter case.
func (s *MockServer) deviceGetHandleByUUIDBinary(raw [16]byte) (nvml.Device, nvml.Return) {
	debugLog("[NVML] nvmlDeviceGetHandleByUUIDV(binary %x)\n", raw)
	for i, dev := range s.configurableDevices {
		if dev == nil || !uuidMatchesBinary(dev.UUID, raw) {
			continue
		}
		if !s.isDeviceVisible(i) {
			return nil, nvml.ERROR_NOT_FOUND
		}
		if ret := dev.handleLookupReturn(); ret != nvml.SUCCESS {
			return nil, ret
		}
		return dev, nvml.SUCCESS
	}
	return nil, nvml.ERROR_NOT_FOUND
}

// uuidMatchesBinary reports whether a device UUID spells the 16 bytes of a
// binary nvmlUUID_t. An operator-supplied UUID need not be hex at all, and
// such a device simply has no binary form to match.
func uuidMatchesBinary(uuid string, raw [16]byte) bool {
	decoded, err := hex.DecodeString(strings.ReplaceAll(trimUUIDPrefix(uuid), "-", ""))
	return err == nil && bytes.Equal(decoded, raw[:])
}

// handleLookupReturn returns the NVML return code that a handle-lookup
// path should propagate when the device has tripped failure injection.
// SUCCESS means the device is still reachable. We deliberately do not
// Tick() the failure injector here because handle lookups are not
// guarded NVML operations on real hardware — they simply observe state
// already produced by the actual API calls below. Otherwise a workload
// that resolves a handle once and reuses it would never see the
// scheduled "after_calls" failure.
func (d *ConfigurableDevice) handleLookupReturn() nvml.Return {
	if d == nil {
		return nvml.SUCCESS
	}
	fi := d.failureInjector()
	if fi == nil {
		return nvml.SUCCESS
	}
	if d.failureLost() {
		return fi.ErrorReturn()
	}
	return nvml.SUCCESS
}

// isDeviceVisible returns true if the given device index is in the visible set.
// When visibleDevices is nil (no filtering), all devices are visible.
func (s *MockServer) isDeviceVisible(deviceIndex int) bool {
	if s.visibleDevices == nil {
		return true
	}
	return slices.Contains(s.visibleDevices, deviceIndex)
}

// setVisibleDevices keeps enumeration indices consistent without changing physical
// device identity (minor number, PCI address, or topology index).
func (s *MockServer) setVisibleDevices(visible []int) {
	s.visibleDevices = slices.Clone(visible)
	for physical, d := range s.configurableDevices {
		if d == nil {
			continue
		}
		index := physical
		if s.visibleDevices != nil {
			index = slices.Index(s.visibleDevices, physical)
		}
		d.nvmlIndex.Store(int64(index))
	}
}
