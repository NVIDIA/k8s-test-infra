// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Per-cgroup GPU memory limits. The container toolkit's memory-limit hook sets
// them while it creates a fractional container; the engine records them and
// answers the read-back. Recording a limit is not evidence of memory isolation:
// nothing enforces it against simulated allocations.
package main

/*
#include <stdlib.h>

#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

//export nvmlDeviceSetMemoryLimits_v1
func nvmlDeviceSetMemoryLimits_v1(device C.nvmlDevice_t, limits *C.nvmlSetMemoryLimits_v1_t) C.nvmlReturn_t {
	if limits == nil || limits.nameSpace == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return toReturn(dev.SetMemoryLimits_v1(
		C.GoString(limits.nameSpace), uint64(limits.softLimit), uint64(limits.hardLimit),
	))
}

//export nvmlDeviceGetMemoryLimits_v1
func nvmlDeviceGetMemoryLimits_v1(device C.nvmlDevice_t, limits *C.nvmlGetMemoryLimits_v1_t) C.nvmlReturn_t {
	if limits == nil || limits.nameSpace == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	got, ret := dev.GetMemoryLimits_v1(C.GoString(limits.nameSpace))
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	limits.softLimit = C.ulonglong(got.SoftLimit)
	limits.hardLimit = C.ulonglong(got.HardLimit)
	limits.currentUsed = C.ulonglong(got.CurrentUsed)
	return C.NVML_SUCCESS
}

// Test hooks: a _test.go file cannot name nvmlDevice_t or the limit structs, so
// these wrap the raw engine handle and the C structs the exports expect.

func memoryLimitsSetForTest(handle unsafe.Pointer, namespace string, soft, hard uint64) uint32 {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	limits := C.nvmlSetMemoryLimits_v1_t{softLimit: C.ulonglong(soft), hardLimit: C.ulonglong(hard)}
	limits.nameSpace = C.CString(namespace)
	defer C.free(unsafe.Pointer(limits.nameSpace))
	return uint32(nvmlDeviceSetMemoryLimits_v1(device, &limits))
}

// memoryLimitsGetForTest seeds the outputs with a sentinel so a test can tell
// a field the export wrote from one it left alone.
func memoryLimitsGetForTest(handle unsafe.Pointer, namespace string, sentinel uint64) (soft, hard, used uint64, status uint32) {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	limits := C.nvmlGetMemoryLimits_v1_t{
		softLimit: C.ulonglong(sentinel), hardLimit: C.ulonglong(sentinel), currentUsed: C.ulonglong(sentinel),
	}
	limits.nameSpace = C.CString(namespace)
	defer C.free(unsafe.Pointer(limits.nameSpace))
	status = uint32(nvmlDeviceGetMemoryLimits_v1(device, &limits))
	return uint64(limits.softLimit), uint64(limits.hardLimit), uint64(limits.currentUsed), status
}

func memoryLimitsNilArgumentsForTest(handle unsafe.Pointer) (set, get, setNoNamespace, getNoNamespace uint32) {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	return uint32(nvmlDeviceSetMemoryLimits_v1(device, nil)),
		uint32(nvmlDeviceGetMemoryLimits_v1(device, nil)),
		uint32(nvmlDeviceSetMemoryLimits_v1(device, &C.nvmlSetMemoryLimits_v1_t{})),
		uint32(nvmlDeviceGetMemoryLimits_v1(device, &C.nvmlGetMemoryLimits_v1_t{}))
}

func getMemoryLimitsLayoutForTest() (size, soft, hard, used uintptr) {
	var limits C.nvmlGetMemoryLimits_v1_t
	return unsafe.Sizeof(limits), unsafe.Offsetof(limits.softLimit),
		unsafe.Offsetof(limits.hardLimit), unsafe.Offsetof(limits.currentUsed)
}
