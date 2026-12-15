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
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock/dgxa100"
	mockserver "github.com/NVIDIA/go-nvml/pkg/nvml/mock/server"
)

// Engine manages the mock NVML lifecycle and handle mapping.
// It does NOT implement nvml.Interface - it delegates to MockServer
// which wraps dgxa100.Server (the actual nvml.Interface implementation).
type Engine struct {
	server *MockServer
	config *Config
	// handles maps device handles; gpuInstances and computeInstances map the
	// MIG instance handles NVML hands callers separately from device handles.
	handles          *HandleTable
	gpuInstances     *GpuInstanceTable
	computeInstances *ComputeInstanceTable
	initCount        int
	mu               sync.RWMutex

	// systemEvents fans GPU driver bind/unbind transitions out to the
	// nvmlSystemEventSet_t handles clients have registered. It holds its own
	// lock and is never nil, so the system event exports work before Init()
	// the way nvmlSystemGetDriverVersion does.
	systemEvents *systemEventBroker

	// cper accumulates the Common Platform Error Records synthesised from
	// injected RAS state. Like systemEvents it is independent of init state.
	cper *cperLog
}

var (
	engineInstance *Engine
	engineOnce     sync.Once
)

// GetEngine returns the singleton Engine instance.
func GetEngine() *Engine {
	engineOnce.Do(func() {
		engineInstance = NewEngine(nil)
	})
	return engineInstance
}

// NewEngine creates a new Engine with optional configuration.
// If config is nil, it loads from environment.
// The server is created lazily on first Init() call.
func NewEngine(config *Config) *Engine {
	if config == nil {
		config = LoadConfig()
	}

	e := &Engine{
		config:           config,
		handles:          NewHandleTable(),
		gpuInstances:     NewGpuInstanceTable(),
		computeInstances: NewComputeInstanceTable(),
		systemEvents:     newSystemEventBroker(),
		cper:             newCPERLog(),
	}

	return e
}

// Init initializes the NVML library.
// On first call, creates and configures the mock server.
func (e *Engine) Init() nvml.Return {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount > 0 {
		e.initCount++
		return nvml.SUCCESS
	}

	// Create the server on the first init only. After a full shutdown the
	// existing one is reused: injected failures, ECC counters, call counters
	// and undelivered Xid events model hardware state, which survives
	// nvmlShutdown()/nvmlInit() on a real GPU. Clients such as the DRA driver
	// init/shutdown NVML around each discovery step and then again for their
	// health monitor; recreating the devices here would silently drop a
	// failure tripped in between.
	server := e.server
	if server == nil {
		var err error
		server, err = e.createServer()
		if err != nil {
			debugLog("[ENGINE] Failed to create mock server: %v\n", err)
			return nvml.ERROR_UNKNOWN
		}
	} else {
		debugLog("[ENGINE] Re-initializing, reusing existing device state\n")
	}

	e.server = server
	e.refreshEnumeration(false)
	e.initCount = 1

	visibleCount := e.config.NumDevices
	if server.visibleDevices != nil {
		visibleCount = len(server.visibleDevices)
	}
	debugLog("[ENGINE] Initialized with %d devices (%d visible)\n", e.config.NumDevices, visibleCount)
	return nvml.SUCCESS
}

// createServer creates and configures the mock server based on configuration
func (e *Engine) createServer() (*MockServer, error) {
	// Create base dgxa100 mock server
	base := dgxa100.New()

	// Create our mock server wrapper
	server := &MockServer{
		Server: base,
	}

	// Create devices based on configuration type
	if e.config.YAMLConfig != nil {
		// YAML-based configuration
		e.createDevicesFromYAML(server, base)
	} else {
		// Legacy environment variable configuration
		e.createDefaultDevices(server, base)
	}

	// Apply system-level configuration
	e.applySystemConfig(server)

	// Both device-construction paths above land here, so the hook is wired
	// once: a repartition destroys MIG devices and instances whose handles this
	// engine owns.
	for _, dev := range server.configurableDevices {
		if dev != nil {
			dev.onRepartition = e.retireRepartitioned
		}
	}

	return server, nil
}

// createDevicesFromYAML creates ConfigurableDevices from YAML configuration
func (e *Engine) createDevicesFromYAML(server *MockServer, base *mockserver.Server) {
	debugLog("[ENGINE] Creating devices from YAML config\n")

	// Build the node-level topology model once. It is immutable and shared
	// (read-only) by every device, replacing the single shared *NVLinkConfig
	// pointer that previously made every GPU report identical links.
	fabric := BuildNodeFabric(e.config)
	coco := e.cocoProfile()
	for _, w := range fabric.Validate() {
		warnLog("[ENGINE] NVLink topology: %s\n", w)
	}
	// Read once, so an unknown value is warned about once, not per GPU.
	absentNotSupported := absentFeaturesNotSupported(e.config)

	for i := range min(e.config.NumDevices, MaxDevices) {
		// Get merged device config (defaults + overrides)
		deviceCfg := e.config.GetDeviceConfig(i)

		// Get per-device values
		uuid := e.config.GetDeviceUUID(i)
		pciBusID := e.config.GetDevicePCIBusID(i)
		minorNumber := e.config.GetDeviceMinorNumber(i)

		// Get base device from dgxa100
		baseDevice, ok := base.Devices[i].(*mockserver.Device)
		if !ok {
			debugLog("[ENGINE] Device %d is not mockserver.Device type, skipping\n", i)
			continue
		}

		// Create configurable device with the shared node fabric.
		server.configurableDevices[i] = NewConfigurableDevice(
			i,
			baseDevice,
			deviceCfg,
			uuid,
			pciBusID,
			minorNumber,
			fabric,
		)
		server.configurableDevices[i].absentNotSupported = absentNotSupported
		server.configurableDevices[i].driverVersion = configuredDriver(e.config)
		server.configurableDevices[i].setCoCo(coco)

		debugLog("[ENGINE] Created device %d: uuid=%s pci=%s\n", i, uuid, pciBusID)
	}
	markSharedBoards(server.configurableDevices[:])
}

// markSharedBoards flags every GPU whose board ID another GPU also reports,
// which is what GetMultiGpuBoard answers. It runs once all devices exist, since
// whether a board is shared is a property of the node, not of one profile entry.
func markSharedBoards(devices []*ConfigurableDevice) {
	onBoard := make(map[uint32]int, len(devices))
	for _, dev := range devices {
		if dev != nil {
			onBoard[dev.boardID]++
		}
	}
	for _, dev := range devices {
		if dev != nil {
			dev.multiGPUBoard = onBoard[dev.boardID] > 1
		}
	}
}

// baseDevicePCIBusIDs lists the PCI addresses of the mock every device is built
// from, resolved once because building the base allocates a whole mock server.
// createDevicesFromYAML passes an empty pci.bus_id straight through, so a device
// whose profile is silent serves the base address — see BaseDevicePCIBusID.
var baseDevicePCIBusIDs = sync.OnceValue(func() []string {
	base := dgxa100.New()

	busIDs := make([]string, 0, len(base.Devices))
	for i := range base.Devices {
		device, ok := base.Devices[i].(*mockserver.Device)
		if !ok {
			break
		}
		busIDs = append(busIDs, device.PciBusID)
	}

	return busIDs
})

// BaseDevicePCIBusID returns the address a device index serves when its profile
// declares no pci.bus_id: the one it inherits from the base mock. It is ""
// for an index the base does not cover — the engine creates no device there.
//
// Exported for callers outside the engine that must name a device the way the
// running mock names it, such as the node agent announcing an Xid on the kernel
// log for a profile that leaves addresses to the mock.
func BaseDevicePCIBusID(index int) string {
	busIDs := baseDevicePCIBusIDs()
	if index < 0 || index >= len(busIDs) {
		return ""
	}

	return busIDs[index]
}

// DefaultDeviceUUID gives file profiles with no declared UUID the same
// deterministic identity as the legacy engine. The prefix spells "MOCK" and
// keeps even index 0 distinct from the nil UUID used as a not-found probe.
func DefaultDeviceUUID(index int) string {
	return fmt.Sprintf("GPU-4d4f434b-0000-0000-0000-%012d", index)
}

var baseSoftwareVersions = sync.OnceValue(func() SystemConfig {
	base := dgxa100.New()
	nvmlVersion, _ := base.SystemGetNVMLVersion()
	cudaVersion, _ := base.SystemGetCudaDriverVersion()
	return SystemConfig{
		NVMLVersion:      nvmlVersion,
		CUDAVersionMajor: cudaVersion / 1000,
		CUDAVersionMinor: (cudaVersion % 1000) / 10,
	}
})

// BaseSoftwareVersions returns the mock's initialized NVML and CUDA defaults.
func BaseSoftwareVersions() SystemConfig { return baseSoftwareVersions() }

// createDefaultDevices creates devices with default/env configuration (legacy mode).
// Uses deterministic UUIDs and PCI bus IDs so that multiple processes loading the
// library for the same device index see identical identifiers -- critical for shared
// GPU scenarios where two pods must agree on the UUID of a shared device.
func (e *Engine) createDefaultDevices(server *MockServer, base *mockserver.Server) {
	debugLog("[ENGINE] Creating devices with default config\n")

	for i := range min(e.config.NumDevices, MaxDevices) {
		// Get base device from dgxa100
		baseDevice, ok := base.Devices[i].(*mockserver.Device)
		if !ok {
			debugLog("[ENGINE] Device %d is not mockserver.Device type, skipping\n", i)
			continue
		}

		uuid := DefaultDeviceUUID(i)
		pciBusID := fmt.Sprintf("0000:%02X:00.0", i+1)

		server.configurableDevices[i] = NewConfigurableDevice(
			i,
			baseDevice,
			nil, // No YAML config
			uuid,
			pciBusID,
			i,   // Minor number = index
			nil, // No node fabric (legacy/default mode)
		)
	}
}

// applySystemConfig applies system-level configuration
func (e *Engine) applySystemConfig(server *MockServer) {
	// Override device count. If device visibility filtering is active
	// (container has only a subset of /dev/nvidia* nodes), return the
	// filtered count instead of the total configured count.
	numDevices := e.config.NumDevices
	server.DeviceGetCountFunc = func() (int, nvml.Return) {
		if server.visibleDevices != nil {
			return len(server.visibleDevices), nvml.SUCCESS
		}
		if numDevices <= MaxDevices {
			return numDevices, nvml.SUCCESS
		}
		return MaxDevices, nvml.SUCCESS
	}

	// Override driver version
	if e.config.DriverVersion != "" {
		driverVersion := e.config.DriverVersion
		server.SystemGetDriverVersionFunc = func() (string, nvml.Return) {
			return driverVersion, nvml.SUCCESS
		}
	}

	// If YAML config, apply additional system settings
	if e.config.YAMLConfig != nil {
		yamlCfg := e.config.YAMLConfig

		// NVML version
		if yamlCfg.System.NVMLVersion != "" {
			nvmlVersion := yamlCfg.System.NVMLVersion
			server.SystemGetNVMLVersionFunc = func() (string, nvml.Return) {
				return nvmlVersion, nvml.SUCCESS
			}
		}

		// CUDA version (as integer: major*1000 + minor*10)
		if yamlCfg.System.CUDAVersionMajor > 0 {
			cudaVersion := yamlCfg.System.CUDAVersionMajor*1000 + yamlCfg.System.CUDAVersionMinor*10
			server.SystemGetCudaDriverVersionFunc = func() (int, nvml.Return) {
				return cudaVersion, nvml.SUCCESS
			}
		}
	}
}

// Shutdown shuts down the NVML library.
func (e *Engine) Shutdown() nvml.Return {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nvml.ERROR_UNINITIALIZED
	}

	e.initCount--
	if e.initCount > 0 {
		return nvml.SUCCESS
	}

	// Handles become invalid (and their addresses are never reused, see
	// handleStore.Clear), but the device state is kept for a later Init. The
	// MIG partitioning is part of that state: a caller that partitions a GPU,
	// shuts NVML down and initialises again finds its instances still there,
	// as it would on hardware.
	e.handles.Clear()
	e.gpuInstances.Clear()
	e.computeInstances.Clear()

	debugLog("[ENGINE] Shutdown complete\n")
	return nvml.SUCCESS
}

// DeviceGetCount returns the number of compute devices.
func (e *Engine) DeviceGetCount() (int, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 {
		return 0, nvml.ERROR_UNINITIALIZED
	}

	return e.server.DeviceGetCount()
}

// DeviceGetHandleByIndex returns a handle for the device at the given index.
// The handle is a pointer to a C-allocated block owned by the HandleTable; see
// HandleTable's documentation for why this is unsafe.Pointer and not uintptr.
func (e *Engine) DeviceGetHandleByIndex(index int) (unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	device, ret := e.server.DeviceGetHandleByIndex(index)
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	// Register in handle table
	handle := e.handles.Register(device)
	return handle, nvml.SUCCESS
}

// DeviceGetHandleByUUID returns a handle for the device with the given UUID.
func (e *Engine) DeviceGetHandleByUUID(uuid string) (unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	device, ret := e.server.DeviceGetHandleByUUID(uuid)
	if ret != nvml.SUCCESS {
		// MIG devices are not in the server's device list — they exist only in
		// the engine's MIG state — so a miss there is not yet a miss. Resolving
		// them here is what a modern driver does, and the device plugin's health
		// monitor depends on it: it places a partition by looking its UUID up
		// and only falls back to parsing the legacy MIG-GPU-<parent>/<gi>/<ci>
		// spelling if the lookup fails.
		if mig := e.migDeviceByUUID(uuid); mig != nil {
			return registerHandle(e.handles, nvml.Device(mig))
		}
		return nil, ret
	}

	handle := e.handles.Register(device)
	return handle, nvml.SUCCESS
}

// DeviceGetHandleByUUIDBinary returns a handle for the GPU or MIG device whose
// UUID is the 16 bytes of a binary nvmlUUID_t. Those bytes drop the GPU-/MIG-
// prefix, so unlike the ASCII lookup they can name either kind of device.
//
// A MIG UUID is derived from its parent's (migDeviceUUID), so a partition can
// share all 16 bytes with the GPU it is carved from. Such bytes name two
// devices, and answering with either would hand some caller the wrong one, so
// the lookup is refused; the ASCII form still tells them apart by prefix.
func (e *Engine) DeviceGetHandleByUUIDBinary(raw [16]byte) (unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	device, ret := e.server.deviceGetHandleByUUIDBinary(raw)
	if mig := e.migDeviceMatching(func(uuid string) bool { return uuidMatchesBinary(uuid, raw) }); mig != nil {
		if ret == nvml.SUCCESS {
			warnLog("[NVML] nvmlDeviceGetHandleByUUIDV(binary %x) -> INVALID_ARGUMENT: names both a GPU and its MIG device %s\n",
				raw, mig.mig.uuid)
			return nil, nvml.ERROR_INVALID_ARGUMENT
		}
		return registerHandle(e.handles, nvml.Device(mig))
	}
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	handle := e.handles.Register(device)
	return handle, nvml.SUCCESS
}

// DeviceGetHandleBySerial returns a handle for the device with the given board
// serial. MIG devices are not searched: they report their parent's serial, so
// a serial can never name one unambiguously.
func (e *Engine) DeviceGetHandleBySerial(serial string) (unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	device, ret := e.server.DeviceGetHandleBySerial(serial)
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	handle := e.handles.Register(device)
	return handle, nvml.SUCCESS
}

// DeviceGetHandleByPciBusId returns a handle for the device with the given PCI Bus ID.
func (e *Engine) DeviceGetHandleByPciBusId(pciBusId string) (unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	device, ret := e.server.DeviceGetHandleByPciBusId(pciBusId)
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	handle := e.handles.Register(device)
	return handle, nvml.SUCCESS
}

// LookupDevice returns the device object for a given handle.
// Returns InvalidDeviceInstance if the engine is not initialized or the handle is invalid.
func (e *Engine) LookupDevice(handle unsafe.Pointer) nvml.Device {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 {
		return InvalidDeviceInstance
	}
	return e.handles.Lookup(handle)
}

// LookupConfigurableDevice returns the ConfigurableDevice for a given handle.
// This is useful when we need access to ConfigurableDevice-specific methods.
func (e *Engine) LookupConfigurableDevice(handle unsafe.Pointer) *ConfigurableDevice {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 {
		return nil
	}

	device := e.handles.Lookup(handle)
	if device == nil {
		return nil
	}

	// Type assert to ConfigurableDevice
	if cd, ok := device.(*ConfigurableDevice); ok {
		return cd
	}
	return nil
}

// ProcessByPID returns the first configured process with that pid, searching
// every device's process list, and whether one was found. This backs
// nvmlSystemGetProcessName, whose signature carries a bare pid with no device,
// so GPU visibility intentionally does not restrict this system-wide lookup.
// Callers that already know the device should
// use ConfigurableDevice.ProcessByPID instead.
func (e *Engine) ProcessByPID(pid uint32) (ProcessConfig, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 || e.server == nil {
		return ProcessConfig{}, false
	}
	for _, dev := range e.server.configurableDevices {
		if dev == nil {
			continue
		}
		if p, ok := dev.ProcessByPID(pid); ok {
			return p, true
		}
	}
	return ProcessConfig{}, false
}

// TopologyNearestGpus returns handles for the GPUs whose topology path to
// the given device is at or below (i.e. closer than or equal to) the
// requested level. The bridge marshals these into the caller's device
// array. Handles are registered on demand so the C caller gets valid
// references.
//
//nolint:cyclop // existing complexity; refactor deferred
func (e *Engine) TopologyNearestGpus(handle unsafe.Pointer, level nvml.GpuTopologyLevel) ([]unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 || e.server == nil {
		return nil, nvml.ERROR_UNINITIALIZED
	}
	dev := e.handles.Lookup(handle)
	cd, ok := dev.(*ConfigurableDevice)
	if !ok || cd == nil || !e.server.isDeviceVisible(cd.index) {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	if cd.fabric == nil {
		return nil, nvml.SUCCESS
	}

	var out []unsafe.Pointer
	for j := range cd.fabric.NumDevices() {
		if j == cd.index || !e.server.isDeviceVisible(j) {
			continue
		}
		if cd.fabric.TopoLevel(cd.index, j) > level {
			continue
		}
		peer := e.server.configurableDevices[j]
		if peer == nil {
			continue
		}
		h := e.handles.HandleFor(peer)
		if h == nil {
			h = e.handles.Register(peer)
		}
		out = append(out, h)
	}
	return out, nvml.SUCCESS
}

// TopologyGpuSet returns handles for the GPUs that have CPU affinity with
// the given CPU number, derived from the NodeFabric's per-device CPU sets.
// This backs nvmlSystemGetTopologyGpuSet, which nvidia-smi topo -m uses to
// group GPUs by their affined CPU. When no pcie_topology is configured the
// affinity sets are empty and the result is an empty set (SUCCESS), matching
// a node whose CPU affinity is unknown rather than an error.
func (e *Engine) TopologyGpuSet(cpuNumber int) ([]unsafe.Pointer, nvml.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 || e.server == nil {
		return nil, nvml.ERROR_UNINITIALIZED
	}

	var out []unsafe.Pointer
	for j := range len(e.server.configurableDevices) {
		dev := e.server.configurableDevices[j]
		if dev == nil || dev.fabric == nil || !e.server.isDeviceVisible(j) {
			continue
		}
		if !slices.Contains(dev.fabric.CPUs(dev.index), cpuNumber) {
			continue
		}
		h := e.handles.HandleFor(dev)
		if h == nil {
			h = e.handles.Register(dev)
		}
		out = append(out, h)
	}
	return out, nvml.SUCCESS
}

// SystemGetDriverVersion returns the NVIDIA driver version.
// This function can be called before initialization (returns config version).
func (e *Engine) SystemGetDriverVersion() (string, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	// Return config version even before init (nvidia-smi may call this early)
	if e.initCount == 0 {
		return e.config.DriverVersion, nvml.SUCCESS
	}

	return e.server.SystemGetDriverVersion()
}

// SystemGetNVMLVersion returns the NVML version string.
// This function can be called before initialization (returns config version).
func (e *Engine) SystemGetNVMLVersion() (string, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	// Return config version even before init (nvidia-smi may call this early)
	if e.initCount == 0 {
		if e.config.YAMLConfig != nil && e.config.YAMLConfig.System.NVMLVersion != "" {
			return e.config.YAMLConfig.System.NVMLVersion, nvml.SUCCESS
		}
		// Default NVML version based on driver
		return "12." + e.config.DriverVersion, nvml.SUCCESS
	}

	return e.server.SystemGetNVMLVersion()
}

// SystemGetCudaDriverVersion returns the CUDA driver version.
// This function can be called before initialization (returns config version).
func (e *Engine) SystemGetCudaDriverVersion() (int, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	// Return config version even before init (nvidia-smi may call this early)
	if e.initCount == 0 {
		if e.config.YAMLConfig != nil && e.config.YAMLConfig.System.CUDAVersionMajor > 0 {
			cudaVersion := e.config.YAMLConfig.System.CUDAVersionMajor*1000 + e.config.YAMLConfig.System.CUDAVersionMinor*10
			return cudaVersion, nvml.SUCCESS
		}
		// Default CUDA version
		return 12040, nvml.SUCCESS
	}

	return e.server.SystemGetCudaDriverVersion()
}

// GetConfig returns the engine configuration (for testing)
func (e *Engine) GetConfig() *Config {
	return e.config
}

// PendingXidEvent claims the next undelivered Xid critical-error event
// from any visible device that has tripped failure injection with a `xid:` block
// configured. It returns the device handle (auto-registering one if the
// caller hasn't resolved a handle for that device yet), the Xid code,
// and true on success. When no event is pending it returns (nil, 0,
// false) and the bridge layer reports NVML_ERROR_TIMEOUT to the
// nvmlEventSetWait caller.
//
// Each tripped Xid is delivered at most once for the lifetime of the
// engine, matching real NVML semantics where a single Xid critical
// error fires exactly once per occurrence.
func (e *Engine) PendingXidEvent() (unsafe.Pointer, uint64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 || e.server == nil {
		return nil, 0, false
	}

	for index, dev := range e.server.configurableDevices {
		if dev == nil || !e.server.isDeviceVisible(index) {
			continue
		}
		fi := dev.failureInjector()
		if fi == nil {
			continue
		}
		xid, ok := fi.ClaimXid()
		if !ok {
			continue
		}
		// Make sure the caller has a stable handle for this device. Real
		// NVML clients will have resolved one already (events fire after
		// the workload has discovered the GPU); if not, register on the
		// fly so the C-side struct still references valid memory.
		handle := e.handles.HandleFor(dev)
		if handle == nil {
			handle = e.handles.Register(dev)
		}
		return handle, xid, true
	}
	return nil, 0, false
}

// AnyDeviceLost reports whether any visible device is lost / fallen_off_bus.
// nvmlEventSetWait consults it so a wait on a set that (in real NVML) contains
// a lost GPU fails with ERROR_GPU_IS_LOST like every other call against that
// device. Does not advance any failure injector (no Tick).
//
// It uses failureLostByConfig, so a device the config already declares
// immediately lost surfaces through the wait even for a client that only loops
// on nvmlEventSetWait and never calls a guarded getter (the DRA driver's health
// monitor) — matching real NVML, where a GPU that falls off the bus fails the
// wait whether or not the client has since called a getter. A device gated by
// after_calls / probability still stays healthy until it actually trips, so
// those semantics are unchanged.
//
// The mock does not record event-set membership (nvmlDeviceRegisterEvents
// is a success stub), so any visible lost device fails every wait.
func (e *Engine) AnyDeviceLost() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.initCount == 0 || e.server == nil {
		return false
	}

	for index, dev := range e.server.configurableDevices {
		if dev == nil || !e.server.isDeviceVisible(index) {
			continue
		}
		if dev.failureLostByConfig() {
			return true
		}
	}
	return false
}

// refreshEnumeration recomputes which GPUs this process enumerates. The
// caller holds e.mu for writing. Init passes keepVisible false, enumerating
// afresh; a renumbering inside a running process passes true, so the GPUs it
// already sees stay visible even if they have since started draining.
//
// It starts from the GPU device nodes that exist: in containers where CDI
// injects only the allocated GPUs (e.g. /dev/nvidia0 but not /dev/nvidia1-7)
// that set is narrower than the node's, which is how cgroup device
// permissions limit GPU visibility on real NVML. The driver's own view then
// narrows it further — see MockServer.enumerable.
func (e *Engine) refreshEnumeration(keepVisible bool) {
	e.server.setVisibleDevices(e.server.enumerable(detectVisibleDevices(e.config), keepVisible))
}

// SetVisibleDevicesForTesting sets the visible device mapping on an initialized
// engine's server. Pass nil to disable filtering. Only use in tests.
func (e *Engine) SetVisibleDevicesForTesting(visible []int) {
	if e.server != nil {
		e.server.setVisibleDevices(visible)
	}
}

// ResetForTesting resets the engine singleton for testing purposes.
// This clears all cached state including config cache.
// WARNING: Only use in tests! Not thread-safe during concurrent access.
func ResetForTesting() {
	// Clear config cache first (before engine reset)
	ClearConfigCache()

	resetFabricReadinessForTesting()
	resetConfigOverrideStoreForTesting()

	// Reset engine singleton
	engineOnce = sync.Once{}
	engineInstance = nil

	debugLog("[ENGINE] Reset for testing\n")
}

// detectVisibleDevices scans for /dev/nvidia<N> device nodes and returns a
// slice mapping visible indices to actual device indices. This mimics real
// NVML behavior where cgroup device permissions limit which GPUs a container
// can see.
//
// Returns nil if ALL device nodes exist (no filtering needed) or if none
// exist (host context where /dev/nvidia* may not be present but NVML should
// still work). MOCK_NVML_VISIBLE_DEVICES=none hides every device instead, for a
// container that loads the mock without being given GPUs.
func detectVisibleDevices(config *Config) []int {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MOCK_NVML_VISIBLE_DEVICES")), "none") {
		return []int{}
	}
	return detectVisibleDevicesAt("/dev/nvidia%d", config)
}

// detectVisibleDevicesAt uses the configured driver minor numbers to find
// device nodes, but returns NVML indices. A separate path format lets tests
// exercise the same configuration-to-visibility mapping without writing /dev.
func detectVisibleDevicesAt(pathFmt string, config *Config) []int {
	minorNumbers := make([]int, 0, config.NumDevices)
	for i := range min(config.NumDevices, MaxDevices) {
		minorNumbers = append(minorNumbers, config.GetDeviceMinorNumber(i))
	}

	var present []int
	var absent int

	for index, minor := range minorNumbers {
		path := fmt.Sprintf(pathFmt, minor)
		if _, err := os.Stat(path); err == nil {
			present = append(present, index)
		} else {
			absent++
		}
	}

	// No filtering if all devices exist or none exist.
	// "None exist" handles the host/driver-plugin case where /dev/nvidia*
	// nodes are not at /dev/ but the library should still expose all devices.
	if absent == 0 || len(present) == 0 {
		return nil
	}

	debugLog("[ENGINE] Device visibility filtering: %d of %d GPUs visible (by /dev/nvidia* presence)\n",
		len(present), len(minorNumbers))
	return present
}
