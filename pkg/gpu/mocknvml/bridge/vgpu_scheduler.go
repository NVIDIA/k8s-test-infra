// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

/*
#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// vGPU scheduler exports. The engine owns the state; these marshal it. The C
// structs share go-nvml's layout, which vgpu_layout_test.go pins, so each is
// written through its go-nvml twin.

func vgpuSchedulerDevice(funcName string, device C.nvmlDevice_t, out unsafe.Pointer) (*engine.ConfigurableDevice, C.nvmlReturn_t) {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return nil, ret
	}
	if out == nil {
		return nil, C.NVML_ERROR_INVALID_ARGUMENT
	}
	return lookupVgpuDevice(device)
}

//export nvmlDeviceGetVgpuSchedulerCapabilities
func nvmlDeviceGetVgpuSchedulerCapabilities(device C.nvmlDevice_t, pCapabilities *C.nvmlVgpuSchedulerCapabilities_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceGetVgpuSchedulerCapabilities", device, unsafe.Pointer(pCapabilities))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	caps, r := dev.GetVgpuSchedulerCapabilities()
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*(*nvml.VgpuSchedulerCapabilities)(unsafe.Pointer(pCapabilities)) = caps
	return C.NVML_SUCCESS
}

//export nvmlDeviceGetVgpuSchedulerState
func nvmlDeviceGetVgpuSchedulerState(device C.nvmlDevice_t, pSchedulerState *C.nvmlVgpuSchedulerGetState_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceGetVgpuSchedulerState", device, unsafe.Pointer(pSchedulerState))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	state, r := dev.GetVgpuSchedulerState()
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*(*nvml.VgpuSchedulerGetState)(unsafe.Pointer(pSchedulerState)) = state
	return C.NVML_SUCCESS
}

//export nvmlDeviceGetVgpuSchedulerState_v2
func nvmlDeviceGetVgpuSchedulerState_v2(device C.nvmlDevice_t, pSchedulerStateInfo *C.nvmlVgpuSchedulerStateInfo_v2_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceGetVgpuSchedulerState_v2", device, unsafe.Pointer(pSchedulerStateInfo))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	info := (*nvml.VgpuSchedulerStateInfo_v2)(unsafe.Pointer(pSchedulerStateInfo))
	state, r := dev.GetVgpuSchedulerState_v2(*info)
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*info = state
	return C.NVML_SUCCESS
}

//export nvmlDeviceGetVgpuSchedulerLog
func nvmlDeviceGetVgpuSchedulerLog(device C.nvmlDevice_t, pSchedulerLog *C.nvmlVgpuSchedulerLog_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceGetVgpuSchedulerLog", device, unsafe.Pointer(pSchedulerLog))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	log, r := dev.GetVgpuSchedulerLog()
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*(*nvml.VgpuSchedulerLog)(unsafe.Pointer(pSchedulerLog)) = log
	return C.NVML_SUCCESS
}

//export nvmlDeviceGetVgpuSchedulerLog_v2
func nvmlDeviceGetVgpuSchedulerLog_v2(device C.nvmlDevice_t, pSchedulerLogInfo *C.nvmlVgpuSchedulerLogInfo_v2_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceGetVgpuSchedulerLog_v2", device, unsafe.Pointer(pSchedulerLogInfo))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	info := (*nvml.VgpuSchedulerLogInfo_v2)(unsafe.Pointer(pSchedulerLogInfo))
	log, r := dev.GetVgpuSchedulerLog_v2(nvml.VgpuSchedulerLogInfo_v2{EngineId: info.EngineId})
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*info = log
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetVgpuSchedulerState
func nvmlDeviceSetVgpuSchedulerState(device C.nvmlDevice_t, pSchedulerState *C.nvmlVgpuSchedulerSetState_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceSetVgpuSchedulerState", device, unsafe.Pointer(pSchedulerState))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	state := *(*nvml.VgpuSchedulerSetState)(unsafe.Pointer(pSchedulerState))
	return toReturn(dev.SetVgpuSchedulerState(&state))
}

//export nvmlDeviceSetVgpuSchedulerState_v2
func nvmlDeviceSetVgpuSchedulerState_v2(device C.nvmlDevice_t, pSchedulerState *C.nvmlVgpuSchedulerState_v2_t) C.nvmlReturn_t {
	dev, ret := vgpuSchedulerDevice("nvmlDeviceSetVgpuSchedulerState_v2", device, unsafe.Pointer(pSchedulerState))
	if ret != C.NVML_SUCCESS {
		return ret
	}
	state := *(*nvml.VgpuSchedulerState_v2)(unsafe.Pointer(pSchedulerState))
	return toReturn(dev.SetVgpuSchedulerState_v2(&state))
}

// The GPU-instance scheduler calls serve MIG-backed vGPU, which is not
// simulated (#1601): a vGPU host refuses MIG, so no GPU instance is ever on
// one, and NOT_SUPPORTED is what the driver answers for a GPU instance off a
// host. The arguments are still checked first, as on a host.

// gpuInstanceVgpuScheduler checks a GPU-instance scheduler call's arguments.
// version is the tag the caller stamped, and want the one its struct needs;
// the _v2 structs carry none and pass zero for both.
func gpuInstanceVgpuScheduler(funcName string, gpuInstance C.nvmlGpuInstance_t, out unsafe.Pointer, version, want uint32) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return ret
	}
	if out == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if version != want {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	if _, _, ret := engine.GetEngine().GpuInstanceGetInfo(unsafe.Pointer(gpuInstance)); ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	debugLog("[NVML] %s -> NOT_SUPPORTED (MIG-backed vGPU is not simulated)\n", funcName)
	return C.NVML_ERROR_NOT_SUPPORTED
}

//export nvmlGpuInstanceGetVgpuSchedulerState
func nvmlGpuInstanceGetVgpuSchedulerState(gpuInstance C.nvmlGpuInstance_t, pSchedulerStateInfo *C.nvmlVgpuSchedulerStateInfo_t) C.nvmlReturn_t {
	var version uint32
	if pSchedulerStateInfo != nil {
		version = uint32(pSchedulerStateInfo.version)
	}
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceGetVgpuSchedulerState", gpuInstance, unsafe.Pointer(pSchedulerStateInfo),
		version, structVersionV1(unsafe.Sizeof(*pSchedulerStateInfo)))
}

//export nvmlGpuInstanceGetVgpuSchedulerState_v2
func nvmlGpuInstanceGetVgpuSchedulerState_v2(gpuInstance C.nvmlGpuInstance_t, pSchedulerStateInfo *C.nvmlVgpuSchedulerStateInfo_v2_t) C.nvmlReturn_t {
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceGetVgpuSchedulerState_v2", gpuInstance, unsafe.Pointer(pSchedulerStateInfo), 0, 0)
}

//export nvmlGpuInstanceGetVgpuSchedulerLog
func nvmlGpuInstanceGetVgpuSchedulerLog(gpuInstance C.nvmlGpuInstance_t, pSchedulerLogInfo *C.nvmlVgpuSchedulerLogInfo_t) C.nvmlReturn_t {
	var version uint32
	if pSchedulerLogInfo != nil {
		version = uint32(pSchedulerLogInfo.version)
	}
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceGetVgpuSchedulerLog", gpuInstance, unsafe.Pointer(pSchedulerLogInfo),
		version, structVersionV1(unsafe.Sizeof(*pSchedulerLogInfo)))
}

//export nvmlGpuInstanceGetVgpuSchedulerLog_v2
func nvmlGpuInstanceGetVgpuSchedulerLog_v2(gpuInstance C.nvmlGpuInstance_t, pSchedulerLogInfo *C.nvmlVgpuSchedulerLogInfo_v2_t) C.nvmlReturn_t {
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceGetVgpuSchedulerLog_v2", gpuInstance, unsafe.Pointer(pSchedulerLogInfo), 0, 0)
}

//export nvmlGpuInstanceSetVgpuSchedulerState
func nvmlGpuInstanceSetVgpuSchedulerState(gpuInstance C.nvmlGpuInstance_t, pScheduler *C.nvmlVgpuSchedulerState_t) C.nvmlReturn_t {
	var version uint32
	if pScheduler != nil {
		version = uint32(pScheduler.version)
	}
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceSetVgpuSchedulerState", gpuInstance, unsafe.Pointer(pScheduler),
		version, structVersionV1(unsafe.Sizeof(*pScheduler)))
}

//export nvmlGpuInstanceSetVgpuSchedulerState_v2
func nvmlGpuInstanceSetVgpuSchedulerState_v2(gpuInstance C.nvmlGpuInstance_t, pSchedulerState *C.nvmlVgpuSchedulerState_v2_t) C.nvmlReturn_t {
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceSetVgpuSchedulerState_v2", gpuInstance, unsafe.Pointer(pSchedulerState), 0, 0)
}
