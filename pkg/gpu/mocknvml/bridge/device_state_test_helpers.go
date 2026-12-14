// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

/*
#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Tests cannot import C. These wrappers call the device-state exports with
// their C argument types, so a test can hand them the NULL pointers and
// struct versions a C caller can.

func deviceStateNilArgumentsForTest(handle unsafe.Pointer) (getAPIRestriction, setTemperatureThreshold, setRusdSettings nvml.Return) {
	device := C.nvmlDevice_t{handle: (*C.struct_nvmlDevice_st)(handle)}
	return nvml.Return(nvmlDeviceGetAPIRestriction(device, C.nvmlRestrictedAPI_t(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS), nil)),
		nvml.Return(nvmlDeviceSetTemperatureThreshold(device, C.nvmlTemperatureThresholds_t(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR), nil)),
		nvml.Return(nvmlDeviceSetRusdSettings_v1(device, nil))
}

func rusdSettingsSetForTest(handle unsafe.Pointer, version uint32, pollMask uint64) nvml.Return {
	device := C.nvmlDevice_t{handle: (*C.struct_nvmlDevice_st)(handle)}
	settings := C.nvmlRusdSettings_v1_t{version: C.uint(version), pollMask: C.ulonglong(pollMask)}
	return nvml.Return(nvmlDeviceSetRusdSettings_v1(device, &settings))
}
