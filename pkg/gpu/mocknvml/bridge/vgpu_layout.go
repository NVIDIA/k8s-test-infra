// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Sizes of the vGPU C types, exposed so a pure-Go test can pin them against
// go-nvml's Go structs, and wrappers that call the vGPU exports with their C
// argument types; test files in this package cannot use cgo.

package main

/*
#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

func vgpuLicenseInfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuLicenseInfo_t{})
}

func gridLicensableFeatureSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlGridLicensableFeature_t{})
}

func gridLicensableFeaturesSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlGridLicensableFeatures_t{})
}

func fbcStatsSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlFBCStats_t{})
}

func vgpuInstanceSizeForTest() uintptr {
	var id C.nvmlVgpuInstance_t
	return unsafe.Sizeof(id)
}

// vgpuSchedulerLayoutsForTest returns the size of each vGPU scheduler C type,
// and the offset of the log entries in the two logs, keyed by C type name.
func vgpuSchedulerLayoutsForTest() map[string]uintptr {
	return map[string]uintptr{
		"nvmlVgpuSchedulerCapabilities_t":          unsafe.Sizeof(C.nvmlVgpuSchedulerCapabilities_t{}),
		"nvmlVgpuSchedulerGetState_t":              unsafe.Sizeof(C.nvmlVgpuSchedulerGetState_t{}),
		"nvmlVgpuSchedulerSetState_t":              unsafe.Sizeof(C.nvmlVgpuSchedulerSetState_t{}),
		"nvmlVgpuSchedulerLog_t":                   unsafe.Sizeof(C.nvmlVgpuSchedulerLog_t{}),
		"nvmlVgpuSchedulerLog_t.logEntries":        unsafe.Offsetof(C.nvmlVgpuSchedulerLog_t{}.logEntries),
		"nvmlVgpuSchedulerStateInfo_t":             unsafe.Sizeof(C.nvmlVgpuSchedulerStateInfo_t{}),
		"nvmlVgpuSchedulerLogInfo_t":               unsafe.Sizeof(C.nvmlVgpuSchedulerLogInfo_t{}),
		"nvmlVgpuSchedulerState_t":                 unsafe.Sizeof(C.nvmlVgpuSchedulerState_t{}),
		"nvmlVgpuSchedulerStateInfo_v2_t":          unsafe.Sizeof(C.nvmlVgpuSchedulerStateInfo_v2_t{}),
		"nvmlVgpuSchedulerLogInfo_v2_t":            unsafe.Sizeof(C.nvmlVgpuSchedulerLogInfo_v2_t{}),
		"nvmlVgpuSchedulerLogInfo_v2_t.logEntries": unsafe.Offsetof(C.nvmlVgpuSchedulerLogInfo_v2_t{}.logEntries),
		"nvmlVgpuSchedulerState_v2_t":              unsafe.Sizeof(C.nvmlVgpuSchedulerState_v2_t{}),
	}
}

// vgpuSchedulerCapabilitiesForTest calls nvmlDeviceGetVgpuSchedulerCapabilities
// into a C buffer, nil when withBuffer is unset.
func vgpuSchedulerCapabilitiesForTest(handle unsafe.Pointer, withBuffer bool) (nvml.VgpuSchedulerCapabilities, nvml.Return) {
	var caps C.nvmlVgpuSchedulerCapabilities_t
	p := &caps
	if !withBuffer {
		p = nil
	}
	ret := nvmlDeviceGetVgpuSchedulerCapabilities(deviceForTest(handle), p)
	return *(*nvml.VgpuSchedulerCapabilities)(unsafe.Pointer(&caps)), nvml.Return(ret)
}

func vgpuSchedulerStateForTest(handle unsafe.Pointer) (nvml.VgpuSchedulerGetState, nvml.Return) {
	var state C.nvmlVgpuSchedulerGetState_t
	ret := nvmlDeviceGetVgpuSchedulerState(deviceForTest(handle), &state)
	return *(*nvml.VgpuSchedulerGetState)(unsafe.Pointer(&state)), nvml.Return(ret)
}

func vgpuSchedulerStateV2ForTest(handle unsafe.Pointer, engineID uint32) (nvml.VgpuSchedulerStateInfo_v2, nvml.Return) {
	state := C.nvmlVgpuSchedulerStateInfo_v2_t{engineId: C.uint(engineID)}
	ret := nvmlDeviceGetVgpuSchedulerState_v2(deviceForTest(handle), &state)
	return *(*nvml.VgpuSchedulerStateInfo_v2)(unsafe.Pointer(&state)), nvml.Return(ret)
}

func vgpuSchedulerLogForTest(handle unsafe.Pointer) (nvml.VgpuSchedulerLog, nvml.Return) {
	var log C.nvmlVgpuSchedulerLog_t
	ret := nvmlDeviceGetVgpuSchedulerLog(deviceForTest(handle), &log)
	return *(*nvml.VgpuSchedulerLog)(unsafe.Pointer(&log)), nvml.Return(ret)
}

func vgpuSchedulerLogV2ForTest(handle unsafe.Pointer, engineID uint32) (nvml.VgpuSchedulerLogInfo_v2, nvml.Return) {
	log := C.nvmlVgpuSchedulerLogInfo_v2_t{engineId: C.uint(engineID)}
	ret := nvmlDeviceGetVgpuSchedulerLog_v2(deviceForTest(handle), &log)
	return *(*nvml.VgpuSchedulerLogInfo_v2)(unsafe.Pointer(&log)), nvml.Return(ret)
}

func vgpuSchedulerSetForTest(handle unsafe.Pointer, state nvml.VgpuSchedulerSetState) nvml.Return {
	return nvml.Return(nvmlDeviceSetVgpuSchedulerState(deviceForTest(handle),
		(*C.nvmlVgpuSchedulerSetState_t)(unsafe.Pointer(&state))))
}

func vgpuSchedulerSetV2ForTest(handle unsafe.Pointer, state nvml.VgpuSchedulerState_v2) nvml.Return {
	return nvml.Return(nvmlDeviceSetVgpuSchedulerState_v2(deviceForTest(handle),
		(*C.nvmlVgpuSchedulerState_v2_t)(unsafe.Pointer(&state))))
}

// gpuInstanceVgpuSchedulerForTest calls each GPU-instance scheduler export on
// gpuInstance. stamped tags each v1 struct with the version it needs; the _v2
// structs carry no tag.
func gpuInstanceVgpuSchedulerForTest(gpuInstance unsafe.Pointer, stamped bool) map[string]nvml.Return {
	gi := C.nvmlGpuInstance_t(gpuInstance)
	var state C.nvmlVgpuSchedulerStateInfo_t
	var log C.nvmlVgpuSchedulerLogInfo_t
	var set C.nvmlVgpuSchedulerState_t
	if stamped {
		state.version = C.uint(structVersionV1(unsafe.Sizeof(state)))
		log.version = C.uint(structVersionV1(unsafe.Sizeof(log)))
		set.version = C.uint(structVersionV1(unsafe.Sizeof(set)))
	}
	var stateV2 C.nvmlVgpuSchedulerStateInfo_v2_t
	var logV2 C.nvmlVgpuSchedulerLogInfo_v2_t
	var setV2 C.nvmlVgpuSchedulerState_v2_t
	return map[string]nvml.Return{
		"nvmlGpuInstanceGetVgpuSchedulerState":    nvml.Return(nvmlGpuInstanceGetVgpuSchedulerState(gi, &state)),
		"nvmlGpuInstanceGetVgpuSchedulerLog":      nvml.Return(nvmlGpuInstanceGetVgpuSchedulerLog(gi, &log)),
		"nvmlGpuInstanceSetVgpuSchedulerState":    nvml.Return(nvmlGpuInstanceSetVgpuSchedulerState(gi, &set)),
		"nvmlGpuInstanceGetVgpuSchedulerState_v2": nvml.Return(nvmlGpuInstanceGetVgpuSchedulerState_v2(gi, &stateV2)),
		"nvmlGpuInstanceGetVgpuSchedulerLog_v2":   nvml.Return(nvmlGpuInstanceGetVgpuSchedulerLog_v2(gi, &logV2)),
		"nvmlGpuInstanceSetVgpuSchedulerState_v2": nvml.Return(nvmlGpuInstanceSetVgpuSchedulerState_v2(gi, &setV2)),
	}
}
