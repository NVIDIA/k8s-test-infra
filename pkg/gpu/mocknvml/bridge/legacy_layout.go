// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Test hooks for the legacy unversioned exports. Each one hands the export a
// buffer exactly the legacy struct's size followed by guard bytes, so a write
// in a newer, larger layout shows up as a damaged guard rather than passing
// unnoticed into memory the caller never allocated.

package main

/*
#include <stdlib.h>
#include <string.h>
#include "nvml_types.h"
*/
import "C"
import (
	"unsafe"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

const (
	// legacyGuardBytes outruns the largest growth between a legacy layout and
	// its successor: GridLicensableFeatures, 416 bytes to _v4's 860.
	legacyGuardBytes = 512
	legacyGuardFill  = 0xA5
)

// guardedCall runs call on a guarded T and returns what it wrote, its return
// code, and whether every guard byte survived.
func guardedCall[T any](call func(*T) C.nvmlReturn_t) (T, uint32, bool) {
	var zero T
	size := unsafe.Sizeof(zero)
	total := size + legacyGuardBytes
	buf := C.malloc(C.size_t(total))
	if buf == nil {
		panic("guardedCall: malloc failed")
	}
	defer C.free(buf)
	C.memset(buf, legacyGuardFill, C.size_t(total))

	ret := call((*T)(buf))
	out := *(*T)(buf)
	for _, b := range unsafe.Slice((*byte)(unsafe.Add(buf, size)), legacyGuardBytes) {
		if b != legacyGuardFill {
			return out, uint32(ret), false
		}
	}
	return out, uint32(ret), true
}

func legacyLayoutSizesForTest() map[string]uintptr {
	return map[string]uintptr{
		"ProcessInfo_v1":         unsafe.Sizeof(C.nvmlProcessInfo_v1_t{}),
		"PciInfo":                unsafe.Sizeof(C.nvmlLegacyPciInfo_t{}),
		"EventData":              unsafe.Sizeof(C.nvmlLegacyEventData_t{}),
		"DeviceAttributes":       unsafe.Sizeof(C.nvmlLegacyDeviceAttributes_t{}),
		"ComputeInstanceInfo":    unsafe.Sizeof(C.nvmlLegacyComputeInstanceInfo_t{}),
		"VgpuLicenseInfo":        unsafe.Sizeof(C.nvmlLegacyVgpuLicenseInfo_t{}),
		"GridLicensableFeatures": unsafe.Sizeof(C.nvmlLegacyGridLicensableFeatures_t{}),
	}
}

type legacyPciInfoResult struct {
	busID                                            string
	domain, bus, device, pciDeviceID, pciSubSystemID uint32
}

func toLegacyPciInfoResult(p *C.nvmlLegacyPciInfo_t) legacyPciInfoResult {
	return legacyPciInfoResult{
		busID:          C.GoString(&p.busId[0]),
		domain:         uint32(p.domain),
		bus:            uint32(p.bus),
		device:         uint32(p.device),
		pciDeviceID:    uint32(p.pciDeviceId),
		pciSubSystemID: uint32(p.pciSubSystemId),
	}
}

// legacyPciInfoForTest calls nvmlDeviceGetPciInfo, or its _v2 when v2 is set.
func legacyPciInfoForTest(handle unsafe.Pointer, v2 bool) (legacyPciInfoResult, uint32, bool) {
	export := nvmlDeviceGetPciInfo
	if v2 {
		export = nvmlDeviceGetPciInfo_v2
	}
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyPciInfo_t) C.nvmlReturn_t {
		return export(deviceForTest(handle), p)
	})
	return toLegacyPciInfoResult(&out), ret, intact
}

func legacyNvLinkRemotePciInfoForTest(handle unsafe.Pointer, link uint32) (legacyPciInfoResult, uint32, bool) {
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyPciInfo_t) C.nvmlReturn_t {
		return nvmlDeviceGetNvLinkRemotePciInfo(deviceForTest(handle), C.uint(link), p)
	})
	return toLegacyPciInfoResult(&out), ret, intact
}

var legacyRunningProcessExports = map[string]func(C.nvmlDevice_t, *C.uint, *C.nvmlProcessInfo_v1_t) C.nvmlReturn_t{
	"compute":  nvmlDeviceGetComputeRunningProcesses,
	"graphics": nvmlDeviceGetGraphicsRunningProcesses,
	"mps":      nvmlDeviceGetMPSComputeRunningProcesses,
}

// legacyRunningProcessForTest fills a one-entry array through the unversioned
// list of the given kind ("compute", "graphics" or "mps").
func legacyRunningProcessForTest(handle unsafe.Pointer, kind string) (pid uint32, usedGpuMemory uint64, count, ret uint32, intact bool) {
	n := C.uint(1)
	out, ret, intact := guardedCall(func(p *C.nvmlProcessInfo_v1_t) C.nvmlReturn_t {
		return legacyRunningProcessExports[kind](deviceForTest(handle), &n, p)
	})
	return uint32(out.pid), uint64(out.usedGpuMemory), uint32(n), ret, intact
}

func legacyDeviceAttributesForTest(handle unsafe.Pointer) ([6]uint32, uint32, bool) {
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyDeviceAttributes_t) C.nvmlReturn_t {
		return nvmlDeviceGetAttributes(deviceForTest(handle), p)
	})
	return [6]uint32{
		uint32(out.multiprocessorCount), uint32(out.sharedCopyEngineCount),
		uint32(out.sharedDecoderCount), uint32(out.sharedEncoderCount),
		uint32(out.sharedJpegCount), uint32(out.sharedOfaCount),
	}, ret, intact
}

type legacyComputeInstanceInfoResult struct {
	device, gpuInstance unsafe.Pointer
	id, profileID       uint32
}

func legacyComputeInstanceInfoForTest(computeInstance unsafe.Pointer) (legacyComputeInstanceInfoResult, uint32, bool) {
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyComputeInstanceInfo_t) C.nvmlReturn_t {
		return nvmlComputeInstanceGetInfo(C.nvmlComputeInstance_t(computeInstance), p)
	})
	return legacyComputeInstanceInfoResult{
		device:      unsafe.Pointer(out.device.handle),
		gpuInstance: unsafe.Pointer(out.gpuInstance),
		id:          uint32(out.id),
		profileID:   uint32(out.profileId),
	}, ret, intact
}

func legacyVgpuLicenseInfoForTest(instance uint32) (isLicensed, expiryStatus uint8, ret uint32, intact bool) {
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyVgpuLicenseInfo_t) C.nvmlReturn_t {
		return nvmlVgpuInstanceGetLicenseInfo(C.nvmlVgpuInstance_t(instance), p)
	})
	return uint8(out.isLicensed), uint8(out.licenseExpiry.status), ret, intact
}

type legacyGridFeaturesResult struct {
	supported                 int32
	count                     uint32
	featureCode, featureState uint32
}

func legacyGridLicensableFeaturesForTest(handle unsafe.Pointer) (legacyGridFeaturesResult, uint32, bool) {
	out, ret, intact := guardedCall(func(p *C.nvmlLegacyGridLicensableFeatures_t) C.nvmlReturn_t {
		return nvmlDeviceGetGridLicensableFeatures(deviceForTest(handle), p)
	})
	return legacyGridFeaturesResult{
		supported:    int32(out.isGridLicenseSupported),
		count:        uint32(out.licensableFeaturesCount),
		featureCode:  uint32(out.gridLicensableFeatures[0].featureCode),
		featureState: uint32(out.gridLicensableFeatures[0].featureState),
	}, ret, intact
}

// lookupConfigurableForTest is the engine device behind a handle.
func lookupConfigurableForTest(handle unsafe.Pointer) *engine.ConfigurableDevice {
	return engine.GetEngine().LookupConfigurableDevice(handle)
}
