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

// Package engine is the pure-Go mock CUDA runtime driving the libcuda bridge.
package engine

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
)

// DefaultDeviceCount is the number of devices when no config is provided.
const DefaultDeviceCount = 8

// DefaultDriverVersion is the CUDA driver version reported by default.
const DefaultDriverVersion = 12080

var debugEnabled = os.Getenv("MOCK_CUDA_DEBUG") != ""

func debugLog(format string, args ...any) {
	if debugEnabled {
		fmt.Fprintf(os.Stderr, format, args...)
	}
}

// warnLog reports a degraded mock to stderr regardless of MOCK_CUDA_DEBUG.
func warnLog(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format, args...)
}

// Engine manages CUDA mock state: device count, current device, and allocations.
type Engine struct {
	mu            sync.Mutex
	initialized   bool
	deviceCount   int
	driverVersion int
	currentDevice int
	allocations   map[uintptr]AllocationInfo
	nextAllocID   uintptr
	devices       []DeviceInfo
	// contexts maps a context handle to its device. primary holds each
	// device's primary context and its retain count.
	contexts map[uintptr]int
	primary  map[int]primaryCtx
}

type primaryCtx struct {
	handle uintptr
	refs   int
}

var (
	engineInstance *Engine
	engineOnce     sync.Once
)

// GetEngine returns the singleton CUDA Engine instance.
func GetEngine() *Engine {
	engineOnce.Do(func() {
		engineInstance = NewEngine()
	})
	return engineInstance
}

// ResetEngine resets the singleton for testing.
func ResetEngine() {
	engineOnce = sync.Once{}
	engineInstance = nil
}

// NewEngine creates a CUDA engine with the devices of the installed source.
// MOCK_CUDA_NUM_DEVICES overrides the count; indices past the source's devices
// are synthesised so the override can still grow the set.
func NewEngine() *Engine {
	return newEngine(deviceSource)
}

func newEngine(src DeviceSource) *Engine {
	devices, profileVersion, err := loadDevices(src)
	if err != nil {
		warnLog("[CUDA] WARNING: no device data, using defaults: %v\n", err)
	}
	deviceCount := len(devices)
	if devices == nil {
		deviceCount = DefaultDeviceCount
	}
	if n, ok := envInt("MOCK_CUDA_NUM_DEVICES"); ok {
		deviceCount = n
	}
	for len(devices) < deviceCount {
		devices = append(devices, syntheticDevice(len(devices)))
	}
	devices = devices[:deviceCount]
	if v, ok := os.LookupEnv("CUDA_VISIBLE_DEVICES"); ok {
		devices = visibleDevices(devices, v)
	}
	devices = slices.DeleteFunc(devices, func(d DeviceInfo) bool { return d.Lost })
	deviceCount = len(devices)

	driverVersion := DefaultDriverVersion
	if profileVersion > 0 {
		driverVersion = profileVersion
	}
	if ver := os.Getenv("MOCK_CUDA_DRIVER_VERSION"); ver != "" {
		if val, err := strconv.Atoi(ver); err == nil && val > 0 {
			driverVersion = val
		}
	}

	return &Engine{
		deviceCount:   deviceCount,
		driverVersion: driverVersion,
		allocations:   make(map[uintptr]AllocationInfo),
		nextAllocID:   allocBase,
		devices:       devices,
		contexts:      make(map[uintptr]int),
		primary:       make(map[int]primaryCtx),
	}
}

// Init initializes the CUDA driver. With no visible device it fails and
// leaves the driver uninitialized, as the real driver does.
func (e *Engine) Init(flags uint) CudaError {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.devices) == 0 {
		debugLog("[CUDA] cuInit(%d) -> NO_DEVICE\n", flags)
		return CudaErrorNoDevice
	}
	e.initialized = true
	debugLog("[CUDA] cuInit(%d) -> SUCCESS\n", flags)
	return CudaSuccess
}

// DriverGetVersion returns the CUDA driver version.
func (e *Engine) DriverGetVersion() (int, CudaError) {
	debugLog("[CUDA] cudaDriverGetVersion -> %d\n", e.driverVersion)
	return e.driverVersion, CudaSuccess
}

// GetDeviceCount returns the number of CUDA devices.
func (e *Engine) GetDeviceCount() (int, CudaError) {
	debugLog("[CUDA] cudaGetDeviceCount -> %d\n", e.deviceCount)
	return e.deviceCount, CudaSuccess
}

// SetDevice sets the current device.
func (e *Engine) SetDevice(deviceID int) CudaError {
	e.mu.Lock()
	defer e.mu.Unlock()
	if deviceID < 0 || deviceID >= e.deviceCount {
		debugLog("[CUDA] cudaSetDevice(%d) -> INVALID_DEVICE\n", deviceID)
		return CudaErrorInvalidDevice
	}
	e.currentDevice = deviceID
	debugLog("[CUDA] cudaSetDevice(%d) -> SUCCESS\n", deviceID)
	return CudaSuccess
}

// GetDevice returns the current device.
func (e *Engine) GetDevice() (int, CudaError) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.currentDevice, CudaSuccess
}

// allocBase is where device addresses start. Linux places heap and mappings
// far from it, so a unified address is never mistaken for host memory.
// shortcut: addresses are never reused; fine until a process allocates tens of
// TiB in total, then recycle freed ranges.
const allocBase uintptr = 0x2000_0000_0000

// Malloc is cudaMalloc: an opaque device address in the current device's
// budget. Nothing backs it, so device memory costs the node no RAM.
func (e *Engine) Malloc(size uint64) (uintptr, CudaError) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if size == 0 {
		return 0, CudaErrorInvalidValue
	}
	ptr, ok := e.allocLocked(e.currentDevice, 0, size)
	if !ok {
		debugLog("[CUDA] cudaMalloc(%d) -> OUT_OF_MEMORY on device %d\n", size, e.currentDevice)
		return 0, CudaErrorMemoryAllocation
	}
	debugLog("[CUDA] cudaMalloc(%d) -> 0x%x\n", size, ptr)
	return ptr, CudaSuccess
}

// allocLocked reserves size bytes of dev's memory for ctx, 0 for none.
func (e *Engine) allocLocked(dev int, ctx uintptr, size uint64) (uintptr, bool) {
	if dev < len(e.devices) && size > e.devices[dev].TotalMem-e.usedLocked(dev) {
		return 0, false
	}
	ptr := e.nextAllocID
	e.nextAllocID += uintptr((size + 255) &^ 255)
	e.allocations[ptr] = AllocationInfo{Ptr: ptr, Size: size, DeviceID: dev, Ctx: ctx}
	return ptr, true
}

// Free releases a tracked allocation.
func (e *Engine) Free(ptr uintptr) CudaError {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ptr == 0 {
		// cudaFree(NULL) is a no-op per CUDA spec
		return CudaSuccess
	}
	if _, ok := e.allocations[ptr]; !ok {
		debugLog("[CUDA] cudaFree(0x%x) -> INVALID_VALUE (not tracked)\n", ptr)
		return CudaErrorInvalidValue
	}
	delete(e.allocations, ptr)
	debugLog("[CUDA] cudaFree(0x%x) -> SUCCESS\n", ptr)
	return CudaSuccess
}

// Memcpy validates a copy direction. Device memory holds no bytes, so the
// bridge moves data only between host buffers.
func (e *Engine) Memcpy(kind CudaMemcpyKind) CudaError {
	if kind < CudaMemcpyHostToHost || kind > CudaMemcpyDefault {
		return CudaErrorInvalidMemcpyDirection
	}
	debugLog("[CUDA] cudaMemcpy(kind=%d) -> SUCCESS\n", kind)
	return CudaSuccess
}

// LaunchKernel is a no-op stub for kernel launches.
func (e *Engine) LaunchKernel() CudaError {
	debugLog("[CUDA] cudaLaunchKernel -> SUCCESS\n")
	return CudaSuccess
}

// DeviceSynchronize is a no-op.
func (e *Engine) DeviceSynchronize() CudaError {
	debugLog("[CUDA] cudaDeviceSynchronize -> SUCCESS\n")
	return CudaSuccess
}

// GetErrorString returns the error string for a CUDA error code.
func (e *Engine) GetErrorString(err CudaError) string {
	return ErrorString(err)
}

// AllocationCount returns the number of active allocations (for testing).
func (e *Engine) AllocationCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.allocations)
}

// GetAllocation returns the allocation info for a pointer (for testing).
func (e *Engine) GetAllocation(ptr uintptr) (AllocationInfo, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	info, ok := e.allocations[ptr]
	return info, ok
}
