// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package main provides the device-state setters an operator flips when
// reconfiguring a node: compute mode, GPU operation mode, virtualization mode,
// API restriction, target temperature, CPU affinity and the RUSD polling mask.
// The engine records each write in the override document, so the matching
// getter reads it back in every process. See issue NVIDIA/k8s-test-infra#1039.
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

func rusdSettingsVersion() uint32 {
	return structVersionV1(unsafe.Sizeof(C.nvmlRusdSettings_v1_t{}))
}

// lookupStateDevice resolves the handle after the driver-version gate, which
// every call below applies first.
func lookupStateDevice(name string, device C.nvmlDevice_t) (*engine.ConfigurableDevice, C.nvmlReturn_t) {
	if ret, ok := bridgeVersionCheck(name); !ok {
		return nil, ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return nil, C.NVML_ERROR_INVALID_ARGUMENT
	}
	return dev, C.NVML_SUCCESS
}

//export nvmlDeviceSetComputeMode
func nvmlDeviceSetComputeMode(device C.nvmlDevice_t, mode C.nvmlComputeMode_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetComputeMode", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.SetComputeMode(nvml.ComputeMode(mode)))
}

//export nvmlDeviceSetGpuOperationMode
func nvmlDeviceSetGpuOperationMode(device C.nvmlDevice_t, mode C.nvmlGpuOperationMode_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetGpuOperationMode", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.SetGpuOperationMode(nvml.GpuOperationMode(mode)))
}

//export nvmlDeviceSetVirtualizationMode
func nvmlDeviceSetVirtualizationMode(device C.nvmlDevice_t, virtualMode C.nvmlGpuVirtualizationMode_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetVirtualizationMode", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.SetVirtualizationMode(nvml.GpuVirtualizationMode(virtualMode)))
}

//export nvmlDeviceGetAPIRestriction
func nvmlDeviceGetAPIRestriction(device C.nvmlDevice_t, apiType C.nvmlRestrictedAPI_t, isRestricted *C.nvmlEnableState_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceGetAPIRestriction", device)
	if dev == nil {
		return ret
	}
	if isRestricted == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	state, r := dev.GetAPIRestriction(nvml.RestrictedAPI(apiType))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*isRestricted = C.nvmlEnableState_t(state)
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetAPIRestriction
func nvmlDeviceSetAPIRestriction(device C.nvmlDevice_t, apiType C.nvmlRestrictedAPI_t, isRestricted C.nvmlEnableState_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetAPIRestriction", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.SetAPIRestriction(nvml.RestrictedAPI(apiType), nvml.EnableState(isRestricted)))
}

//export nvmlDeviceSetTemperatureThreshold
func nvmlDeviceSetTemperatureThreshold(device C.nvmlDevice_t, thresholdType C.nvmlTemperatureThresholds_t, temp *C.int) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetTemperatureThreshold", device)
	if dev == nil {
		return ret
	}
	if temp == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return toReturn(dev.SetTemperatureThreshold(nvml.TemperatureThresholds(thresholdType), int(*temp)))
}

//export nvmlDeviceSetCpuAffinity
func nvmlDeviceSetCpuAffinity(device C.nvmlDevice_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetCpuAffinity", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.SetCpuAffinity())
}

//export nvmlDeviceClearCpuAffinity
func nvmlDeviceClearCpuAffinity(device C.nvmlDevice_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceClearCpuAffinity", device)
	if dev == nil {
		return ret
	}
	return toReturn(dev.ClearCpuAffinity())
}

//export nvmlDeviceSetRusdSettings_v1
func nvmlDeviceSetRusdSettings_v1(device C.nvmlDevice_t, settings *C.nvmlRusdSettings_v1_t) C.nvmlReturn_t {
	dev, ret := lookupStateDevice("nvmlDeviceSetRusdSettings_v1", device)
	if dev == nil {
		return ret
	}
	if settings == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if uint32(settings.version) != rusdSettingsVersion() {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	return toReturn(dev.SetRusdSettings_v1(nvml.RusdSettings_v1{
		Version:  uint32(settings.version),
		PollMask: uint64(settings.pollMask),
	}))
}
