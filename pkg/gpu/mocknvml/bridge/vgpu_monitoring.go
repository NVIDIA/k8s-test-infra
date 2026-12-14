// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

/*
#include "nvml_types.h"
*/
import "C"

import (
	"encoding/binary"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// vGPU monitoring and instance detail. Every instance is idle with no guest
// driver loaded: no guest process, encoder session or FBC session runs, so
// the lists are empty and the guest PCI address is NVML's all-zero sentinel.

// copyStructs is copyIDs for arrays of fixed-layout structs: the caller's
// capacity is in *count, the required length always comes back, and the
// items are written only when they all fit.
func copyStructs[T any](count *C.uint, out unsafe.Pointer, items []T) C.nvmlReturn_t {
	capacity := *count
	*count = C.uint(len(items)) //nolint:gosec // bounded by maxVgpuInstancesPerGPU (999)
	if len(items) == 0 {
		return C.NVML_SUCCESS
	}
	if out == nil || capacity < C.uint(len(items)) { //nolint:gosec // bounded as above
		return C.NVML_ERROR_INSUFFICIENT_SIZE
	}
	copy(unsafe.Slice((*T)(out), len(items)), items)
	return C.NVML_SUCCESS
}

func uintValue(v uint32) [8]byte {
	var out [8]byte
	binary.NativeEndian.PutUint32(out[:4], v)
	return out
}

//export nvmlDeviceGetVgpuUtilization
func nvmlDeviceGetVgpuUtilization(device C.nvmlDevice_t, lastSeenTimeStamp C.ulonglong, sampleValType *C.nvmlValueType_t, vgpuInstanceSamplesCount *C.uint, utilizationSamples *C.nvmlVgpuInstanceUtilizationSample_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetVgpuUtilization"); !ok {
		return ret
	}
	if sampleValType == nil || vgpuInstanceSamplesCount == nil ||
		(utilizationSamples != nil && *vgpuInstanceSamplesCount == 0) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	instances, ts, r := dev.VgpuUtilization(uint64(lastSeenTimeStamp))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*sampleValType = C.nvmlValueType_t(nvml.VALUE_TYPE_UNSIGNED_INT)
	samples := make([]nvml.VgpuInstanceUtilizationSample, len(instances))
	for i, inst := range instances {
		samples[i] = nvml.VgpuInstanceUtilizationSample{
			VgpuInstance: inst.ID,
			TimeStamp:    ts,
			SmUtil:       uintValue(inst.Utilization.SM),
			MemUtil:      uintValue(inst.Utilization.Memory),
			EncUtil:      uintValue(inst.Utilization.Encoder),
			DecUtil:      uintValue(inst.Utilization.Decoder),
		}
	}
	// Same layout, pinned by TestVgpuStructLayouts_MatchGoNvml.
	return copyStructs(vgpuInstanceSamplesCount, unsafe.Pointer(utilizationSamples), samples)
}

//export nvmlDeviceGetVgpuInstancesUtilizationInfo
func nvmlDeviceGetVgpuInstancesUtilizationInfo(device C.nvmlDevice_t, vgpuUtilInfo *C.nvmlVgpuInstancesUtilizationInfo_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetVgpuInstancesUtilizationInfo"); !ok {
		return ret
	}
	if vgpuUtilInfo == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if vgpuUtilInfo.version != structV1Tag(unsafe.Sizeof(*vgpuUtilInfo)) {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	instances, ts, r := dev.VgpuUtilization(uint64(vgpuUtilInfo.lastSeenTimeStamp))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	vgpuUtilInfo.sampleValType = C.nvmlValueType_t(nvml.VALUE_TYPE_UNSIGNED_INT)
	samples := make([]nvml.VgpuInstanceUtilizationInfo_v1, len(instances))
	for i, inst := range instances {
		samples[i] = nvml.VgpuInstanceUtilizationInfo_v1{
			TimeStamp:    ts,
			VgpuInstance: inst.ID,
			SmUtil:       uintValue(inst.Utilization.SM),
			MemUtil:      uintValue(inst.Utilization.Memory),
			EncUtil:      uintValue(inst.Utilization.Encoder),
			DecUtil:      uintValue(inst.Utilization.Decoder),
		}
	}
	return copyStructs(&vgpuUtilInfo.vgpuInstanceCount, unsafe.Pointer(vgpuUtilInfo.vgpuUtilArray), samples)
}

//export nvmlDeviceGetVgpuProcessUtilization
func nvmlDeviceGetVgpuProcessUtilization(device C.nvmlDevice_t, lastSeenTimeStamp C.ulonglong, vgpuProcessSamplesCount *C.uint, utilizationSamples *C.nvmlVgpuProcessUtilizationSample_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetVgpuProcessUtilization"); !ok {
		return ret
	}
	if vgpuProcessSamplesCount == nil || (utilizationSamples != nil && *vgpuProcessSamplesCount == 0) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	samples, r := dev.VgpuProcessUtilization(uint64(lastSeenTimeStamp))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	return copyStructs(vgpuProcessSamplesCount, unsafe.Pointer(utilizationSamples), samples)
}

//export nvmlDeviceGetVgpuProcessesUtilizationInfo
func nvmlDeviceGetVgpuProcessesUtilizationInfo(device C.nvmlDevice_t, vgpuProcUtilInfo *C.nvmlVgpuProcessesUtilizationInfo_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetVgpuProcessesUtilizationInfo"); !ok {
		return ret
	}
	if vgpuProcUtilInfo == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if vgpuProcUtilInfo.version != structV1Tag(unsafe.Sizeof(*vgpuProcUtilInfo)) {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	processes, r := dev.VgpuProcessUtilization(uint64(vgpuProcUtilInfo.lastSeenTimeStamp))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	samples := make([]nvml.VgpuProcessUtilizationInfo_v1, len(processes))
	for i, p := range processes {
		samples[i] = nvml.VgpuProcessUtilizationInfo_v1{
			ProcessName:  p.ProcessName,
			TimeStamp:    p.TimeStamp,
			VgpuInstance: p.VgpuInstance,
			Pid:          p.Pid,
			SmUtil:       p.SmUtil,
			MemUtil:      p.MemUtil,
			EncUtil:      p.EncUtil,
			DecUtil:      p.DecUtil,
		}
	}
	return copyStructs(&vgpuProcUtilInfo.vgpuProcessCount, unsafe.Pointer(vgpuProcUtilInfo.vgpuProcUtilArray), samples)
}

// vgpuInstanceSessions serves the session lists, which are empty: no guest
// encodes or captures.
func vgpuInstanceSessions(funcName string, id C.nvmlVgpuInstance_t, sessionCount *C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return ret
	}
	if sessionCount == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if _, ret := lookupVgpuInstance(id); ret != C.NVML_SUCCESS {
		return ret
	}
	*sessionCount = 0
	return C.NVML_SUCCESS
}

//export nvmlVgpuInstanceGetEncoderSessions
func nvmlVgpuInstanceGetEncoderSessions(vgpuInstance C.nvmlVgpuInstance_t, sessionCount *C.uint, _ *C.nvmlEncoderSessionInfo_t) C.nvmlReturn_t {
	return vgpuInstanceSessions("nvmlVgpuInstanceGetEncoderSessions", vgpuInstance, sessionCount)
}

//export nvmlVgpuInstanceGetFBCSessions
func nvmlVgpuInstanceGetFBCSessions(vgpuInstance C.nvmlVgpuInstance_t, sessionCount *C.uint, _ *C.nvmlFBCSessionInfo_t) C.nvmlReturn_t {
	return vgpuInstanceSessions("nvmlVgpuInstanceGetFBCSessions", vgpuInstance, sessionCount)
}

//export nvmlVgpuInstanceGetEncoderCapacity
func nvmlVgpuInstanceGetEncoderCapacity(vgpuInstance C.nvmlVgpuInstance_t, encoderCapacity *C.uint) C.nvmlReturn_t {
	return vgpuInstanceUint("nvmlVgpuInstanceGetEncoderCapacity", vgpuInstance, encoderCapacity,
		func(i engine.VgpuInstance) uint32 { return i.EncoderCapacity })
}

//export nvmlVgpuInstanceSetEncoderCapacity
func nvmlVgpuInstanceSetEncoderCapacity(vgpuInstance C.nvmlVgpuInstance_t, encoderCapacity C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceSetEncoderCapacity"); !ok {
		return ret
	}
	return toReturn(engine.GetEngine().SetVgpuEncoderCapacity(uint32(vgpuInstance), uint32(encoderCapacity)))
}

//export nvmlVgpuInstanceGetGpuPciId
func nvmlVgpuInstanceGetGpuPciId(vgpuInstance C.nvmlVgpuInstance_t, vgpuPciId *C.char, length *C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceGetGpuPciId"); !ok {
		return ret
	}
	if vgpuPciId == nil || length == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	return copySizedString(inst.GuestPciID(), vgpuPciId, length)
}

//export nvmlVgpuInstanceGetMdevUUID
func nvmlVgpuInstanceGetMdevUUID(vgpuInstance C.nvmlVgpuInstance_t, mdevUuid *C.char, size C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceGetMdevUUID"); !ok {
		return ret
	}
	if mdevUuid == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	if inst.MdevUUID == "" {
		return C.NVML_ERROR_NOT_SUPPORTED
	}
	return goStringToC(inst.MdevUUID, mdevUuid, size)
}

//export nvmlVgpuInstanceGetLicenseStatus
func nvmlVgpuInstanceGetLicenseStatus(vgpuInstance C.nvmlVgpuInstance_t, licensed *C.uint) C.nvmlReturn_t {
	return vgpuInstanceUint("nvmlVgpuInstanceGetLicenseStatus", vgpuInstance, licensed,
		func(i engine.VgpuInstance) uint32 { return uint32(i.LicenseInfo().IsLicensed) })
}

//export nvmlVgpuInstanceGetAccountingPids
func nvmlVgpuInstanceGetAccountingPids(vgpuInstance C.nvmlVgpuInstance_t, count *C.uint, pids *C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceGetAccountingPids"); !ok {
		return ret
	}
	if count == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	list, r := inst.AccountingPids()
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	return toReturn(copyIDs((*uint32)(unsafe.Pointer(count)), pids, list))
}

//export nvmlVgpuInstanceGetAccountingStats
func nvmlVgpuInstanceGetAccountingStats(vgpuInstance C.nvmlVgpuInstance_t, pid C.uint, stats *C.nvmlAccountingStats_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceGetAccountingStats"); !ok {
		return ret
	}
	if stats == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	s, r := inst.AccountingStats(uint32(pid))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*stats = accountingStatsToC(s)
	return C.NVML_SUCCESS
}

//export nvmlVgpuInstanceClearAccountingPids
func nvmlVgpuInstanceClearAccountingPids(vgpuInstance C.nvmlVgpuInstance_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceClearAccountingPids"); !ok {
		return ret
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	return toReturn(inst.ClearAccountingPids())
}

//export nvmlVgpuTypeGetBAR1Info
func nvmlVgpuTypeGetBAR1Info(vgpuTypeId C.nvmlVgpuTypeId_t, bar1Info *C.nvmlVgpuTypeBar1Info_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuTypeGetBAR1Info"); !ok {
		return ret
	}
	if bar1Info == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if bar1Info.version != structV1Tag(unsafe.Sizeof(*bar1Info)) {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	t, ret := lookupVgpuType(vgpuTypeId)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	bar1Info.bar1Size = C.ulonglong(t.BAR1MiB)
	return C.NVML_SUCCESS
}

// vgpuTypeUlonglong holds the checks every per-type size getter makes, so the
// framebuffer reservation and GSP heap getters cannot drift apart in the
// errors they return.
func vgpuTypeUlonglong(funcName string, id C.nvmlVgpuTypeId_t, out *C.ulonglong, field func(engine.VgpuType) uint64) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return ret
	}
	if out == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	t, ret := lookupVgpuType(id)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	*out = C.ulonglong(field(t))
	return C.NVML_SUCCESS
}

//export nvmlVgpuTypeGetFbReservation
func nvmlVgpuTypeGetFbReservation(vgpuTypeId C.nvmlVgpuTypeId_t, fbReservation *C.ulonglong) C.nvmlReturn_t {
	return vgpuTypeUlonglong("nvmlVgpuTypeGetFbReservation", vgpuTypeId, fbReservation,
		func(t engine.VgpuType) uint64 { return t.FBReservationBytes })
}

//export nvmlVgpuTypeGetGspHeapSize
func nvmlVgpuTypeGetGspHeapSize(vgpuTypeId C.nvmlVgpuTypeId_t, gspHeapSize *C.ulonglong) C.nvmlReturn_t {
	return vgpuTypeUlonglong("nvmlVgpuTypeGetGspHeapSize", vgpuTypeId, gspHeapSize,
		func(t engine.VgpuType) uint64 { return t.GSPHeapBytes })
}

//export nvmlVgpuTypeGetCapabilities
func nvmlVgpuTypeGetCapabilities(vgpuTypeId C.nvmlVgpuTypeId_t, capability C.nvmlVgpuCapability_t, capResult *C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuTypeGetCapabilities"); !ok {
		return ret
	}
	if capResult == nil || capability >= C.nvmlVgpuCapability_t(nvml.VGPU_CAP_COUNT) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	t, ret := lookupVgpuType(vgpuTypeId)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	*capResult = 0
	if t.Capabilities[capability] {
		*capResult = 1
	}
	return C.NVML_SUCCESS
}
