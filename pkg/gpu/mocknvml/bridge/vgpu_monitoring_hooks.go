// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// C-side drivers for the vGPU monitoring exports, so a pure-Go test can call
// them the way a C caller does; test files in this package cannot use cgo.

package main

/*
#include <stdlib.h>

#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// vgpuUtilizationForTest calls nvmlDeviceGetVgpuUtilization with room for
// capacity samples, or a NULL buffer when capacity is 0.
func vgpuUtilizationForTest(handle unsafe.Pointer, lastSeen uint64, capacity uint32) (nvml.ValueType, uint32, []nvml.VgpuInstanceUtilizationSample, uint32) {
	var buf *C.nvmlVgpuInstanceUtilizationSample_t
	if capacity > 0 {
		buf = (*C.nvmlVgpuInstanceUtilizationSample_t)(C.calloc(C.size_t(capacity), C.size_t(unsafe.Sizeof(*buf))))
		defer C.free(unsafe.Pointer(buf))
	}
	valType := C.nvmlValueType_t(0xff)
	count := C.uint(capacity)
	ret := uint32(nvmlDeviceGetVgpuUtilization(deviceForTest(handle), C.ulonglong(lastSeen), &valType, &count, buf))
	var samples []nvml.VgpuInstanceUtilizationSample
	if buf != nil {
		n := min(uint32(count), capacity)
		samples = append(samples, unsafe.Slice((*nvml.VgpuInstanceUtilizationSample)(unsafe.Pointer(buf)), n)...)
	}
	return nvml.ValueType(valType), uint32(count), samples, ret
}

// vgpuInstancesUtilizationInfoForTest calls
// nvmlDeviceGetVgpuInstancesUtilizationInfo with the given struct version and
// room for capacity samples, or a NULL array when capacity is 0.
func vgpuInstancesUtilizationInfoForTest(handle unsafe.Pointer, version uint32, lastSeen uint64, capacity uint32) (nvml.VgpuInstancesUtilizationInfo_v1, []nvml.VgpuInstanceUtilizationInfo_v1, uint32) {
	info := (*C.nvmlVgpuInstancesUtilizationInfo_t)(C.calloc(1, C.size_t(unsafe.Sizeof(C.nvmlVgpuInstancesUtilizationInfo_t{}))))
	defer C.free(unsafe.Pointer(info))
	info.version = C.uint(version)
	info.lastSeenTimeStamp = C.ulonglong(lastSeen)
	info.vgpuInstanceCount = C.uint(capacity)
	if capacity > 0 {
		info.vgpuUtilArray = (*C.nvmlVgpuInstanceUtilizationInfo_v1_t)(C.calloc(C.size_t(capacity), C.size_t(unsafe.Sizeof(C.nvmlVgpuInstanceUtilizationInfo_v1_t{}))))
		defer C.free(unsafe.Pointer(info.vgpuUtilArray))
	}
	ret := uint32(nvmlDeviceGetVgpuInstancesUtilizationInfo(deviceForTest(handle), info))
	out := *(*nvml.VgpuInstancesUtilizationInfo_v1)(unsafe.Pointer(info))
	out.VgpuUtilArray = nil
	var samples []nvml.VgpuInstanceUtilizationInfo_v1
	if capacity > 0 {
		n := min(uint32(info.vgpuInstanceCount), capacity)
		samples = append(samples, unsafe.Slice((*nvml.VgpuInstanceUtilizationInfo_v1)(unsafe.Pointer(info.vgpuUtilArray)), n)...)
	}
	return out, samples, ret
}

func vgpuProcessUtilizationForTest(handle unsafe.Pointer, capacity uint32) (uint32, uint32) {
	var buf *C.nvmlVgpuProcessUtilizationSample_t
	if capacity > 0 {
		buf = (*C.nvmlVgpuProcessUtilizationSample_t)(C.malloc(C.size_t(capacity) * C.size_t(unsafe.Sizeof(*buf))))
		defer C.free(unsafe.Pointer(buf))
	}
	count := C.uint(capacity)
	ret := uint32(nvmlDeviceGetVgpuProcessUtilization(deviceForTest(handle), 0, &count, buf))
	return uint32(count), ret
}

func vgpuProcessesUtilizationInfoForTest(handle unsafe.Pointer, version uint32) (uint32, uint32) {
	info := (*C.nvmlVgpuProcessesUtilizationInfo_t)(C.calloc(1, C.size_t(unsafe.Sizeof(C.nvmlVgpuProcessesUtilizationInfo_t{}))))
	defer C.free(unsafe.Pointer(info))
	info.version = C.uint(version)
	info.vgpuProcessCount = 7
	ret := uint32(nvmlDeviceGetVgpuProcessesUtilizationInfo(deviceForTest(handle), info))
	return uint32(info.vgpuProcessCount), ret
}

// vgpuZeroCountBufferForTest calls each utilization export that takes a
// sample count with a real buffer but a count of zero, keyed by export name.
func vgpuZeroCountBufferForTest(handle unsafe.Pointer) map[string]uint32 {
	var valType C.nvmlValueType_t
	var count C.uint
	var instance C.nvmlVgpuInstanceUtilizationSample_t
	var process C.nvmlVgpuProcessUtilizationSample_t
	dev := deviceForTest(handle)
	return map[string]uint32{
		"nvmlDeviceGetVgpuUtilization":        uint32(nvmlDeviceGetVgpuUtilization(dev, 0, &valType, &count, &instance)),
		"nvmlDeviceGetVgpuProcessUtilization": uint32(nvmlDeviceGetVgpuProcessUtilization(dev, 0, &count, &process)),
	}
}

func vgpuSessionCountsForTest(id uint32) (encoder, fbc, encRet, fbcRet uint32) {
	enc, f := C.uint(9), C.uint(9)
	encRet = uint32(nvmlVgpuInstanceGetEncoderSessions(C.nvmlVgpuInstance_t(id), &enc, nil))
	fbcRet = uint32(nvmlVgpuInstanceGetFBCSessions(C.nvmlVgpuInstance_t(id), &f, nil))
	return uint32(enc), uint32(f), encRet, fbcRet
}

func vgpuEncoderCapacityForTest(id uint32) (uint32, uint32) {
	out := C.uint(0xdead)
	ret := uint32(nvmlVgpuInstanceGetEncoderCapacity(C.nvmlVgpuInstance_t(id), &out))
	return uint32(out), ret
}

func vgpuSetEncoderCapacityForTest(id, percent uint32) uint32 {
	return uint32(nvmlVgpuInstanceSetEncoderCapacity(C.nvmlVgpuInstance_t(id), C.uint(percent)))
}

// vgpuGpuPciIDForTest calls nvmlVgpuInstanceGetGpuPciId with a buffer of
// length bytes and returns the string, the length written back and the result.
func vgpuGpuPciIDForTest(id, length uint32) (string, uint32, uint32) {
	buf := (*C.char)(C.calloc(C.size_t(max(length, 1)), 1))
	defer C.free(unsafe.Pointer(buf))
	l := C.uint(length)
	ret := uint32(nvmlVgpuInstanceGetGpuPciId(C.nvmlVgpuInstance_t(id), buf, &l))
	return C.GoString(buf), uint32(l), ret
}

func vgpuMdevUUIDForTest(id uint32) (string, uint32) {
	buf := (*C.char)(C.calloc(C.NVML_DEVICE_UUID_BUFFER_SIZE, 1))
	defer C.free(unsafe.Pointer(buf))
	ret := uint32(nvmlVgpuInstanceGetMdevUUID(C.nvmlVgpuInstance_t(id), buf, C.NVML_DEVICE_UUID_BUFFER_SIZE))
	return C.GoString(buf), ret
}

func vgpuLicenseStatusForTest(id uint32) (uint32, uint32) {
	out := C.uint(0xdead)
	ret := uint32(nvmlVgpuInstanceGetLicenseStatus(C.nvmlVgpuInstance_t(id), &out))
	return uint32(out), ret
}

func vgpuAccountingModeForTest(id uint32) (nvml.EnableState, uint32) {
	mode := C.nvmlEnableState_t(0xdead)
	ret := uint32(nvmlVgpuInstanceGetAccountingMode(C.nvmlVgpuInstance_t(id), &mode))
	return nvml.EnableState(mode), ret
}

// vgpuAccountingForTest makes each accounting call once and returns their
// results: the PID count, then the Pids, Stats and Clear returns.
func vgpuAccountingForTest(id uint32) (count, pidsRet, statsRet, clearRet uint32) {
	n := C.uint(4)
	pids := (*C.uint)(C.calloc(4, C.size_t(unsafe.Sizeof(C.uint(0)))))
	defer C.free(unsafe.Pointer(pids))
	pidsRet = uint32(nvmlVgpuInstanceGetAccountingPids(C.nvmlVgpuInstance_t(id), &n, pids))
	var stats C.nvmlAccountingStats_t
	statsRet = uint32(nvmlVgpuInstanceGetAccountingStats(C.nvmlVgpuInstance_t(id), 4242, &stats))
	clearRet = uint32(nvmlVgpuInstanceClearAccountingPids(C.nvmlVgpuInstance_t(id)))
	return uint32(n), pidsRet, statsRet, clearRet
}

func vgpuTypeBAR1ForTest(id, version uint32) (uint64, uint32) {
	info := C.nvmlVgpuTypeBar1Info_t{version: C.uint(version)}
	ret := uint32(nvmlVgpuTypeGetBAR1Info(C.nvmlVgpuTypeId_t(id), &info))
	return uint64(info.bar1Size), ret
}

func vgpuTypeFbReservationForTest(id uint32) (uint64, uint32) {
	var out C.ulonglong
	ret := uint32(nvmlVgpuTypeGetFbReservation(C.nvmlVgpuTypeId_t(id), &out))
	return uint64(out), ret
}

func vgpuTypeGspHeapSizeForTest(id uint32) (uint64, uint32) {
	var out C.ulonglong
	ret := uint32(nvmlVgpuTypeGetGspHeapSize(C.nvmlVgpuTypeId_t(id), &out))
	return uint64(out), ret
}

func vgpuTypeCapabilityForTest(id uint32, capability nvml.VgpuCapability) (uint32, uint32) {
	out := C.uint(0xdead)
	ret := uint32(nvmlVgpuTypeGetCapabilities(C.nvmlVgpuTypeId_t(id), C.nvmlVgpuCapability_t(capability), &out))
	return uint32(out), ret
}
