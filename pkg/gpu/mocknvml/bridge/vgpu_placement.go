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

// vGPU placement, heterogeneous mode and device vGPU capability exports. The
// engine owns the model; these check the versioned structs and marshal it.

func placementListVersion() uint32 {
	return FabricStructVersion(unsafe.Sizeof(C.nvmlVgpuPlacementList_t{}), 2)
}

func heterogeneousModeVersion() uint32 {
	return structVersionV1(unsafe.Sizeof(C.nvmlVgpuHeterogeneousMode_t{}))
}

func placementIDVersion() uint32 {
	return structVersionV1(unsafe.Sizeof(C.nvmlVgpuPlacementId_t{}))
}

// vgpuPlacementList serves the two placement queries: it checks the list's
// version, asks get for the placements, and writes them under NVML's
// two-call array contract, placementSize included either way.
func vgpuPlacementList(funcName string, device C.nvmlDevice_t, list *C.nvmlVgpuPlacementList_t,
	get func(dev *engine.ConfigurableDevice, homogeneous bool) (uint32, []uint32, nvml.Return),
) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return ret
	}
	if list == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if uint32(list.version) != placementListVersion() {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	homogeneous := uint32(list.mode) == nvml.VGPU_PGPU_HOMOGENEOUS_MODE
	size, ids, r := get(dev, homogeneous)
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	list.placementSize = C.uint(size)
	return toReturn(copyIDs((*uint32)(unsafe.Pointer(&list.count)), (*uint32)(unsafe.Pointer(list.placementIds)), ids))
}

//export nvmlDeviceGetVgpuTypeSupportedPlacements
func nvmlDeviceGetVgpuTypeSupportedPlacements(device C.nvmlDevice_t, vgpuTypeId C.nvmlVgpuTypeId_t, pPlacementList *C.nvmlVgpuPlacementList_t) C.nvmlReturn_t {
	return vgpuPlacementList("nvmlDeviceGetVgpuTypeSupportedPlacements", device, pPlacementList,
		func(dev *engine.ConfigurableDevice, homogeneous bool) (uint32, []uint32, nvml.Return) {
			return dev.VgpuTypeSupportedPlacements(uint32(vgpuTypeId), homogeneous)
		})
}

// The creatable list ignores mode: what can be created follows the GPU's own
// heterogeneous mode, not the caller's view.
//
//export nvmlDeviceGetVgpuTypeCreatablePlacements
func nvmlDeviceGetVgpuTypeCreatablePlacements(device C.nvmlDevice_t, vgpuTypeId C.nvmlVgpuTypeId_t, pPlacementList *C.nvmlVgpuPlacementList_t) C.nvmlReturn_t {
	return vgpuPlacementList("nvmlDeviceGetVgpuTypeCreatablePlacements", device, pPlacementList,
		func(dev *engine.ConfigurableDevice, _ bool) (uint32, []uint32, nvml.Return) {
			return dev.VgpuTypeCreatablePlacements(uint32(vgpuTypeId))
		})
}

func heterogeneousModeDevice(funcName string, device C.nvmlDevice_t, mode *C.nvmlVgpuHeterogeneousMode_t) (*engine.ConfigurableDevice, C.nvmlReturn_t) {
	if ret, ok := bridgeVersionCheck(funcName); !ok {
		return nil, ret
	}
	if mode == nil {
		return nil, C.NVML_ERROR_INVALID_ARGUMENT
	}
	if uint32(mode.version) != heterogeneousModeVersion() {
		return nil, C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	return lookupVgpuDevice(device)
}

//export nvmlDeviceGetVgpuHeterogeneousMode
func nvmlDeviceGetVgpuHeterogeneousMode(device C.nvmlDevice_t, pHeterogeneousMode *C.nvmlVgpuHeterogeneousMode_t) C.nvmlReturn_t {
	dev, ret := heterogeneousModeDevice("nvmlDeviceGetVgpuHeterogeneousMode", device, pHeterogeneousMode)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	mode, r := dev.GetVgpuHeterogeneousMode()
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	pHeterogeneousMode.mode = C.uint(mode.Mode)
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetVgpuHeterogeneousMode
func nvmlDeviceSetVgpuHeterogeneousMode(device C.nvmlDevice_t, pHeterogeneousMode *C.nvmlVgpuHeterogeneousMode_t) C.nvmlReturn_t {
	dev, ret := heterogeneousModeDevice("nvmlDeviceSetVgpuHeterogeneousMode", device, pHeterogeneousMode)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	return toReturn(dev.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{
		Version: uint32(pHeterogeneousMode.version),
		Mode:    uint32(pHeterogeneousMode.mode),
	}))
}

// The GPU-instance heterogeneous mode serves MIG-backed vGPU, which is not
// simulated: they check their arguments as the scheduler's GPU-instance calls
// do, then answer NOT_SUPPORTED.

//export nvmlGpuInstanceGetVgpuHeterogeneousMode
func nvmlGpuInstanceGetVgpuHeterogeneousMode(gpuInstance C.nvmlGpuInstance_t, pHeterogeneousMode *C.nvmlVgpuHeterogeneousMode_t) C.nvmlReturn_t {
	var version uint32
	if pHeterogeneousMode != nil {
		version = uint32(pHeterogeneousMode.version)
	}
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceGetVgpuHeterogeneousMode", gpuInstance, unsafe.Pointer(pHeterogeneousMode),
		version, heterogeneousModeVersion())
}

//export nvmlGpuInstanceSetVgpuHeterogeneousMode
func nvmlGpuInstanceSetVgpuHeterogeneousMode(gpuInstance C.nvmlGpuInstance_t, pHeterogeneousMode *C.nvmlVgpuHeterogeneousMode_t) C.nvmlReturn_t {
	var version uint32
	if pHeterogeneousMode != nil {
		version = uint32(pHeterogeneousMode.version)
	}
	return gpuInstanceVgpuScheduler("nvmlGpuInstanceSetVgpuHeterogeneousMode", gpuInstance, unsafe.Pointer(pHeterogeneousMode),
		version, heterogeneousModeVersion())
}

//export nvmlVgpuInstanceGetPlacementId
func nvmlVgpuInstanceGetPlacementId(vgpuInstance C.nvmlVgpuInstance_t, pPlacement *C.nvmlVgpuPlacementId_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlVgpuInstanceGetPlacementId"); !ok {
		return ret
	}
	if pPlacement == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if uint32(pPlacement.version) != placementIDVersion() {
		return C.NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	}
	inst, ret := lookupVgpuInstance(vgpuInstance)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	pPlacement.placementId = C.uint(inst.PlacementID)
	return C.NVML_SUCCESS
}

//export nvmlDeviceGetVgpuCapabilities
func nvmlDeviceGetVgpuCapabilities(device C.nvmlDevice_t, capability C.nvmlDeviceVgpuCapability_t, capResult *C.uint) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetVgpuCapabilities"); !ok {
		return ret
	}
	if capResult == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	value, r := dev.VgpuCapability(nvml.DeviceVgpuCapability(capability))
	if r != nvml.SUCCESS {
		return toReturn(r)
	}
	*capResult = C.uint(value)
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetVgpuCapabilities
func nvmlDeviceSetVgpuCapabilities(device C.nvmlDevice_t, capability C.nvmlDeviceVgpuCapability_t, state C.nvmlEnableState_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlDeviceSetVgpuCapabilities"); !ok {
		return ret
	}
	dev, ret := lookupVgpuDevice(device)
	if ret != C.NVML_SUCCESS {
		return ret
	}
	return toReturn(dev.SetVgpuCapabilities(nvml.DeviceVgpuCapability(capability), nvml.EnableState(state)))
}
