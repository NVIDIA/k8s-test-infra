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

func vgpuPlacementLayoutsForTest() map[string]uintptr {
	return map[string]uintptr{
		"nvmlVgpuHeterogeneousMode_t":          unsafe.Sizeof(C.nvmlVgpuHeterogeneousMode_t{}),
		"nvmlVgpuPlacementId_t":                unsafe.Sizeof(C.nvmlVgpuPlacementId_t{}),
		"nvmlVgpuPlacementList_t":              unsafe.Sizeof(C.nvmlVgpuPlacementList_t{}),
		"nvmlVgpuPlacementList_t.placementIds": unsafe.Offsetof(C.nvmlVgpuPlacementList_t{}.placementIds),
		"nvmlVgpuPlacementList_t.mode":         unsafe.Offsetof(C.nvmlVgpuPlacementList_t{}.mode),
	}
}

// vgpuPlacementsForTest calls a placement query into a list stamped with
// version, its buffer holding capacity IDs. It returns the list's
// placementSize and count and the IDs written.
func vgpuPlacementsForTest(handle unsafe.Pointer, typeID uint32, creatable bool, mode, version, capacity uint32) (uint32, uint32, []uint32, nvml.Return) {
	ids := make([]C.uint, max(capacity, 1))
	list := C.nvmlVgpuPlacementList_t{
		version:      C.uint(version),
		count:        C.uint(capacity),
		placementIds: &ids[0],
		mode:         C.uint(mode),
	}
	query := nvmlDeviceGetVgpuTypeSupportedPlacements
	if creatable {
		query = nvmlDeviceGetVgpuTypeCreatablePlacements
	}
	ret := query(deviceForTest(handle), C.nvmlVgpuTypeId_t(typeID), &list)
	n := min(uint32(list.count), capacity)
	out := make([]uint32, 0, n)
	for i := range n {
		out = append(out, uint32(ids[i]))
	}
	return uint32(list.placementSize), uint32(list.count), out, nvml.Return(ret)
}

// vgpuHeterogeneousModeForTest gets the device's heterogeneous mode through a
// struct stamped with version.
func vgpuHeterogeneousModeForTest(handle unsafe.Pointer, version uint32) (uint32, nvml.Return) {
	mode := C.nvmlVgpuHeterogeneousMode_t{version: C.uint(version)}
	ret := nvmlDeviceGetVgpuHeterogeneousMode(deviceForTest(handle), &mode)
	return uint32(mode.mode), nvml.Return(ret)
}

func vgpuSetHeterogeneousModeForTest(handle unsafe.Pointer, version, mode uint32) nvml.Return {
	m := C.nvmlVgpuHeterogeneousMode_t{version: C.uint(version), mode: C.uint(mode)}
	return nvml.Return(nvmlDeviceSetVgpuHeterogeneousMode(deviceForTest(handle), &m))
}

// gpuInstanceVgpuHeterogeneousModeForTest calls both GPU-instance
// heterogeneous mode exports with a struct stamped with version.
func gpuInstanceVgpuHeterogeneousModeForTest(gpuInstance unsafe.Pointer, version uint32) map[string]nvml.Return {
	gi := C.nvmlGpuInstance_t(gpuInstance)
	get := C.nvmlVgpuHeterogeneousMode_t{version: C.uint(version)}
	set := C.nvmlVgpuHeterogeneousMode_t{version: C.uint(version), mode: C.uint(nvml.FEATURE_ENABLED)}
	return map[string]nvml.Return{
		"nvmlGpuInstanceGetVgpuHeterogeneousMode": nvml.Return(nvmlGpuInstanceGetVgpuHeterogeneousMode(gi, &get)),
		"nvmlGpuInstanceSetVgpuHeterogeneousMode": nvml.Return(nvmlGpuInstanceSetVgpuHeterogeneousMode(gi, &set)),
	}
}

func vgpuPlacementIDForTest(instance, version uint32) (uint32, nvml.Return) {
	p := C.nvmlVgpuPlacementId_t{version: C.uint(version)}
	ret := nvmlVgpuInstanceGetPlacementId(C.nvmlVgpuInstance_t(instance), &p)
	return uint32(p.placementId), nvml.Return(ret)
}

func vgpuCapabilityForTest(handle unsafe.Pointer, capability uint32) (uint32, nvml.Return) {
	var value C.uint
	ret := nvmlDeviceGetVgpuCapabilities(deviceForTest(handle), C.nvmlDeviceVgpuCapability_t(capability), &value)
	return uint32(value), nvml.Return(ret)
}

func vgpuSetCapabilityForTest(handle unsafe.Pointer, capability uint32, state nvml.EnableState) nvml.Return {
	return nvml.Return(nvmlDeviceSetVgpuCapabilities(deviceForTest(handle),
		C.nvmlDeviceVgpuCapability_t(capability), C.nvmlEnableState_t(state)))
}

// Struct version tags the placement exports expect, for tests.
func placementListVersionForTest() uint32     { return placementListVersion() }
func heterogeneousModeVersionForTest() uint32 { return heterogeneousModeVersion() }
func placementIDVersionForTest() uint32       { return placementIDVersion() }

func vgpuInstanceUtilizationSampleSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuInstanceUtilizationSample_t{})
}

func vgpuInstanceUtilizationInfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuInstanceUtilizationInfo_v1_t{})
}

func vgpuInstancesUtilizationInfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuInstancesUtilizationInfo_t{})
}

func vgpuProcessUtilizationSampleSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuProcessUtilizationSample_t{})
}

func vgpuProcessUtilizationInfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuProcessUtilizationInfo_v1_t{})
}

func vgpuProcessesUtilizationInfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuProcessesUtilizationInfo_t{})
}

func vgpuTypeBar1InfoSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlVgpuTypeBar1Info_t{})
}
