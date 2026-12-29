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

// eventDelivery is what one nvmlEventSetWait_v2 call returned and wrote into
// the caller's nvmlEventData_t.
type eventDelivery struct {
	status            uint32
	device            unsafe.Pointer
	eventType         uint64
	eventData         uint64
	gpuInstanceID     uint32
	computeInstanceID uint32
}

// eventSetWaitV2DeliveryForTest drives the exported _v2 wait against the
// engine singleton with no stubbed claim, so a test sees what a configured
// event becomes on the C ABI a client reads.
func eventSetWaitV2DeliveryForTest(timeoutms uint32) eventDelivery {
	var set C.nvmlEventSet_t
	if ret := nvmlEventSetCreate(&set); ret != C.NVML_SUCCESS {
		return eventDelivery{status: uint32(ret)}
	}
	defer nvmlEventSetFree(set)

	var data C.nvmlEventData_t
	status := nvmlEventSetWait_v2(set, &data, C.uint(timeoutms))
	return eventDelivery{
		status:            uint32(status),
		device:            unsafe.Pointer(data.device.handle),
		eventType:         uint64(data.eventType),
		eventData:         uint64(data.eventData),
		gpuInstanceID:     uint32(data.gpuInstanceId),
		computeInstanceID: uint32(data.computeInstanceId),
	}
}

// deviceGetFieldValuesForTest drives nvmlDeviceGetFieldValues with go-nvml's
// mirror of nvmlFieldValue_t, the bytes go-nvml hands the real library.
func deviceGetFieldValuesForTest(handle unsafe.Pointer, values []nvml.FieldValue) uint32 {
	device := C.nvmlDevice_t{handle: (*C.struct_nvmlDevice_st)(handle)}
	if len(values) == 0 {
		return uint32(nvmlDeviceGetFieldValues(device, 0, nil))
	}
	return uint32(nvmlDeviceGetFieldValues(device, C.int(len(values)),
		(*C.nvmlFieldValue_t)(unsafe.Pointer(&values[0]))))
}
