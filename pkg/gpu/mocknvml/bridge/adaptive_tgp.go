// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// The Adaptive TGP Mode pair behind `nvidia-smi --set-adaptive-tgp-mode` and
// `--get-adaptive-tgp-mode-info`.
package main

/*
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

//export nvmlDeviceGetAdaptiveTgpModeInfo_v1
func nvmlDeviceGetAdaptiveTgpModeInfo_v1(device C.nvmlDevice_t, info *C.nvmlAdaptiveTgpModeInfo_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetAdaptiveTgpModeInfo_v1"); !ok {
		return ret
	}
	if info == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	got, ret := dev.GetAdaptiveTgpModeInfo_v1()
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	info.inBandEnableRequest = C.nvmlEnableState_t(got.InBandEnableRequest)
	info.featureAllowedByAdmin = C.nvmlEnableState_t(got.FeatureAllowedByAdmin)
	info.adminOverrideEnabled = C.nvmlEnableState_t(got.AdminOverrideEnabled)
	info.enablementStatus = C.nvmlEnableState_t(got.EnablementStatus)
	info.adjustedLimitMw = C.uint(got.AdjustedLimitMw)
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetAdaptiveTgpMode_v1
func nvmlDeviceSetAdaptiveTgpMode_v1(device C.nvmlDevice_t, mode C.nvmlEnableState_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceSetAdaptiveTgpMode_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return toReturn(dev.SetAdaptiveTgpMode_v1(nvml.EnableState(mode)))
}

// Test hooks: a _test.go file cannot name nvmlDevice_t or the C struct.

func adaptiveTGPGetForTest(handle unsafe.Pointer) (nvml.AdaptiveTgpModeInfo_v1, uint32) {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	var info C.nvmlAdaptiveTgpModeInfo_v1_t
	status := uint32(nvmlDeviceGetAdaptiveTgpModeInfo_v1(device, &info))
	return nvml.AdaptiveTgpModeInfo_v1{
		InBandEnableRequest:   uint32(info.inBandEnableRequest),
		FeatureAllowedByAdmin: uint32(info.featureAllowedByAdmin),
		AdminOverrideEnabled:  uint32(info.adminOverrideEnabled),
		EnablementStatus:      uint32(info.enablementStatus),
		AdjustedLimitMw:       uint32(info.adjustedLimitMw),
	}, status
}

func adaptiveTGPGetNilForTest(handle unsafe.Pointer) uint32 {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	return uint32(nvmlDeviceGetAdaptiveTgpModeInfo_v1(device, nil))
}

func adaptiveTGPSetForTest(handle unsafe.Pointer, mode uint32) uint32 {
	var device C.nvmlDevice_t
	device.handle = (*C.struct_nvmlDevice_st)(handle)
	return uint32(nvmlDeviceSetAdaptiveTgpMode_v1(device, C.nvmlEnableState_t(mode)))
}
