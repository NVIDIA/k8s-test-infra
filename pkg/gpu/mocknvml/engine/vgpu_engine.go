// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// VgpuType resolves a vGPU type ID against the visible GPUs. A type ID names
// the same type on every GPU that declares it, so the first match answers.
func (e *Engine) VgpuType(id uint32) (VgpuType, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 || e.server == nil {
		return VgpuType{}, nvml.ERROR_UNINITIALIZED
	}
	for i, d := range e.server.configurableDevices {
		if d == nil || !e.server.isDeviceVisible(i) {
			continue
		}
		if t, ret := d.VgpuType(id); ret == nvml.SUCCESS {
			return t, nvml.SUCCESS
		}
	}
	return VgpuType{}, nvml.ERROR_INVALID_ARGUMENT
}

// VgpuInstance resolves a vGPU instance ID. NVML reserves INVALID_ARGUMENT
// for ID 0 and answers NOT_FOUND for any other ID that matches no running
// instance. The ID encodes its GPU, so one on a GPU the caller cannot see is
// not found either.
func (e *Engine) VgpuInstance(id uint32) (VgpuInstance, nvml.Return) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 || e.server == nil {
		return VgpuInstance{}, nvml.ERROR_UNINITIALIZED
	}
	if id == 0 {
		return VgpuInstance{}, nvml.ERROR_INVALID_ARGUMENT
	}
	d := e.server.vgpuInstanceDevice(id)
	if d == nil {
		return VgpuInstance{}, nvml.ERROR_NOT_FOUND
	}
	v, ret := d.vgpuHost()
	switch ret {
	case nvml.SUCCESS:
	case nvml.ERROR_NOT_SUPPORTED:
		return VgpuInstance{}, nvml.ERROR_NOT_FOUND
	default:
		return VgpuInstance{}, ret
	}
	inst, ok := d.vgpuInstance(v.VGPU, vgpuInstanceSlot(id))
	if !ok {
		return VgpuInstance{}, nvml.ERROR_NOT_FOUND
	}
	return inst, nvml.SUCCESS
}

// vgpuInstanceDevice returns the GPU an instance ID encodes, or nil when that
// GPU does not exist or is hidden from the caller.
func (s *MockServer) vgpuInstanceDevice(id uint32) *ConfigurableDevice {
	index := vgpuInstanceGPU(id)
	if index < 0 || index >= len(s.configurableDevices) || !s.isDeviceVisible(index) {
		return nil
	}
	return s.configurableDevices[index]
}

// SetVgpuEncoderCapacity records an instance's encoder capacity, in percent.
// The capacity is driver state another process reads back, so it goes to the
// override document like every other setter write.
func (e *Engine) SetVgpuEncoderCapacity(id, percent uint32) nvml.Return {
	if percent > maxVgpuPercent {
		debugLog("[NVML] nvmlVgpuInstanceSetEncoderCapacity(%d, %d) -> INVALID_ARGUMENT\n", id, percent)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	if _, ret := e.VgpuInstance(id); ret != nvml.SUCCESS {
		debugLog("[NVML] nvmlVgpuInstanceSetEncoderCapacity(%d) -> %d\n", id, ret)
		return ret
	}
	index := vgpuInstanceGPU(id)
	return recordSetterWrite(fmt.Sprintf("nvmlVgpuInstanceSetEncoderCapacity(%d, %d)", id, percent),
		func(w OverrideWriter) error { return w.SetVgpuEncoderCapacity(index, id, percent) })
}
