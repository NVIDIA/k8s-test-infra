// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

// Device-state setters an operator flips when reconfiguring a node: compute
// mode (`nvidia-smi -c`), GPU operation mode (`--gom`), the API restriction
// (`-acp`), the target temperature (`-gtt`), the virtualization mode and the
// RUSD polling mask. Each validates its argument against what the profile
// allows and records the write in the override document, so the matching
// getter reads it back in every process on the node.

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// The states api_restrictions takes.
const (
	apiRestricted   = "restricted"
	apiUnrestricted = "unrestricted"
)

// SetComputeMode records the compute mode, which takes effect at once.
//
// Exclusive-thread mode is refused because the driver removed it. On a GPU with
// MIG on, NVML takes the mode per MIG device; the mock keeps one mode per
// physical GPU, so it refuses the call there rather than apply it to every MIG
// device at once.
func (d *ConfigurableDevice) SetComputeMode(mode nvml.ComputeMode) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetComputeMode(%d)", mode)
	var name string
	switch mode {
	case nvml.COMPUTEMODE_DEFAULT:
		name = "default"
	case nvml.COMPUTEMODE_PROHIBITED:
		name = "prohibited"
	case nvml.COMPUTEMODE_EXCLUSIVE_PROCESS:
		name = "exclusive_process"
	case nvml.COMPUTEMODE_EXCLUSIVE_THREAD:
		debugLog("[NVML] %s -> NOT_SUPPORTED (exclusive thread mode was removed)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	default:
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	if d.migPartitioned() {
		debugLog("[NVML] %s -> NOT_SUPPORTED (MIG compute mode is not simulated)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	return recordSetterWrite(op, func(w OverrideWriter) error { return w.SetComputeMode(d.PhysicalIndex(), name) })
}

// SetGpuOperationMode records the mode the next GPU reset applies. The current
// mode stays what it is, as on hardware, where the change needs a reboot.
func (d *ConfigurableDevice) SetGpuOperationMode(mode nvml.GpuOperationMode) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetGpuOperationMode(%d)", mode)
	if ret := d.unsupportedWhenAbsent(op, d.cfg().GPUOperationMode != nil); ret != nvml.SUCCESS {
		return ret
	}
	var name string
	switch mode {
	case nvml.GOM_ALL_ON:
		name = "all_on"
	case nvml.GOM_COMPUTE:
		name = "compute"
	case nvml.GOM_LOW_DP:
		name = "low_dp"
	default:
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	return recordSetterWrite(op,
		func(w OverrideWriter) error { return w.SetGpuOperationModePending(d.PhysicalIndex(), name) })
}

// SetVirtualizationMode records the virtualization mode.
//
// A vGPU guest cannot change the mode the hypervisor gave it. A GPU can become
// a vGPU host only when its profile declares the vGPU types and host mode a
// host needs, and never while MIG is on, which the config load refuses on a
// host too. The writer checks MIG again under its lock, which is what keeps a
// concurrent nvmlDeviceSetMigMode in another process from slipping in between.
func (d *ConfigurableDevice) SetVirtualizationMode(mode nvml.GpuVirtualizationMode) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetVirtualizationMode(%d)", mode)
	v := d.cfg().Virtualization
	if v != nil && v.Mode == VirtualizationModeVGPU {
		debugLog("[NVML] %s -> NO_PERMISSION (vGPU guest)\n", op)
		return nvml.ERROR_NO_PERMISSION
	}
	name, ret := virtualizationModeName(mode)
	if ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d\n", op, ret)
		return ret
	}
	if name == VirtualizationModeHostVGPU && (!d.declaresVgpuHost(v) || d.migPartitioned()) {
		debugLog("[NVML] %s -> NOT_SUPPORTED (no vGPU host in the profile, or MIG on)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	return recordSetterWrite(op,
		func(w OverrideWriter) error { return w.SetVirtualizationMode(d.PhysicalIndex(), name, d.BaseConfig()) })
}

// virtualizationModeName is the config name of a mode a GPU may switch itself
// to. Becoming a guest, or the vSGA mode the mock does not model, is not
// supported.
func virtualizationModeName(mode nvml.GpuVirtualizationMode) (string, nvml.Return) {
	switch mode {
	case nvml.GPU_VIRTUALIZATION_MODE_NONE:
		return "none", nvml.SUCCESS
	case nvml.GPU_VIRTUALIZATION_MODE_PASSTHROUGH:
		return "passthrough", nvml.SUCCESS
	case nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU:
		return VirtualizationModeHostVGPU, nvml.SUCCESS
	case nvml.GPU_VIRTUALIZATION_MODE_VGPU, nvml.GPU_VIRTUALIZATION_MODE_HOST_VSGA:
		return "", nvml.ERROR_NOT_SUPPORTED
	default:
		return "", nvml.ERROR_INVALID_ARGUMENT
	}
}

// declaresVgpuHost reports whether the block would pass the config load as a
// host, whatever mode it currently names, so a write never produces a host the
// next load would refuse.
func (d *ConfigurableDevice) declaresVgpuHost(v *VirtualizationConfig) bool {
	if v == nil {
		return false
	}
	return validateVGPUHost(v, d.vgpuBoardMiB()) == nil
}

// vgpuBoardMiB is the framebuffer vGPU instances share, or 0 when the
// profile sets no memory total and so leaves it unbounded.
func (d *ConfigurableDevice) vgpuBoardMiB() uint64 {
	if m := d.cfg().Memory; m != nil {
		return m.TotalBytes >> 20
	}
	return 0
}

// GetAPIRestriction reports whether only root may call a restrictable API.
// Applications clocks are restricted unless a write or the profile lifts it.
// Auto boost answers NOT_SUPPORTED, as the auto-boost calls themselves do.
func (d *ConfigurableDevice) GetAPIRestriction(api nvml.RestrictedAPI) (nvml.EnableState, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return 0, ret
	}
	r, ret := d.apiRestrictions("nvmlDeviceGetAPIRestriction", api)
	if ret != nvml.SUCCESS {
		return 0, ret
	}
	state := nvml.FEATURE_ENABLED
	if r != nil && r.ApplicationsClocks == apiUnrestricted {
		state = nvml.FEATURE_DISABLED
	}
	debugLog("[NVML] nvmlDeviceGetAPIRestriction(%d) -> %d\n", api, state)
	return state, nvml.SUCCESS
}

// SetAPIRestriction records whether only root may call a restrictable API. The
// mock does not model the caller's privileges, so the restriction is reported
// back but does not refuse anyone.
func (d *ConfigurableDevice) SetAPIRestriction(api nvml.RestrictedAPI, restricted nvml.EnableState) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetAPIRestriction(%d, %d)", api, restricted)
	if _, ret := d.apiRestrictions(op, api); ret != nvml.SUCCESS {
		return ret
	}
	if !validEnableState(restricted) {
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	return recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetApplicationsClocksRestriction(d.PhysicalIndex(), restricted == nvml.FEATURE_ENABLED)
	})
}

// apiRestrictions is the gate both restriction calls share: the API has to be
// one NVML defines and one the device supports.
func (d *ConfigurableDevice) apiRestrictions(op string, api nvml.RestrictedAPI) (*APIRestrictionsConfig, nvml.Return) {
	switch api {
	case nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS:
	case nvml.RESTRICTED_API_SET_AUTO_BOOSTED_CLOCKS:
		debugLog("[NVML] %s -> NOT_SUPPORTED (auto boost)\n", op)
		return nil, nvml.ERROR_NOT_SUPPORTED
	default:
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	c := d.cfg()
	if ret := d.unsupportedWhenAbsent(op, c.APIRestrictions != nil); ret != nvml.SUCCESS {
		return nil, ret
	}
	return c.APIRestrictions, nvml.SUCCESS
}

// SetTemperatureThreshold records the target temperature, the one threshold
// NVML lets an operator move (`nvidia-smi -gtt`). The value has to fall in the
// range the acoustic minimum and maximum report.
func (d *ConfigurableDevice) SetTemperatureThreshold(threshold nvml.TemperatureThresholds, celsius int) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetTemperatureThreshold(%d, %d)", threshold, celsius)
	if threshold < 0 || threshold >= nvml.TEMPERATURE_THRESHOLD_COUNT {
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	thermal := d.cfg().Thermal
	if threshold != nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR || thermal == nil {
		debugLog("[NVML] %s -> NOT_SUPPORTED\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	if ret := d.unsupportedWhenAbsent(op, declaresThreshold(thermal, threshold)); ret != nvml.SUCCESS {
		return ret
	}
	lo, hi := targetTemperatureRange(thermal)
	if celsius < lo || celsius > hi {
		debugLog("[NVML] %s -> INVALID_ARGUMENT (outside %d..%d)\n", op, lo, hi)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	return recordSetterWrite(op,
		func(w OverrideWriter) error { return w.SetTargetTemperature(d.PhysicalIndex(), celsius) })
}

// acousticThreshold answers the three acoustic thresholds: the target
// temperature and the range a write may move it in. ok is false for any other
// threshold.
func (d *ConfigurableDevice) acousticThreshold(thermal *ThermalConfig, threshold nvml.TemperatureThresholds) (celsius int, ok bool) {
	lo, hi := targetTemperatureRange(thermal)
	switch threshold {
	case nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MIN:
		return lo, true
	case nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR:
		return d.targetTemperature(thermal), true
	case nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MAX:
		return hi, true
	default:
		return 0, false
	}
}

// targetTemperatureRange is the range the acoustic minimum and maximum report.
// A bound the profile leaves out reads the maximum operating temperature, which
// is what both reported before the range had keys of its own.
func targetTemperatureRange(thermal *ThermalConfig) (lo, hi int) {
	lo, hi = thermal.MaxOperating_C, thermal.MaxOperating_C
	if thermal.TargetTemperatureMin_C != 0 {
		lo = thermal.TargetTemperatureMin_C
	}
	if thermal.TargetTemperatureMax_C != 0 {
		hi = thermal.TargetTemperatureMax_C
	}
	return lo, hi
}

// targetTemperature is the acoustic threshold currently in force. A target
// written through nvmlDeviceSetTemperatureThreshold wins on every profile.
// Otherwise a not_supported profile reports its configured target, and a
// legacy profile keeps the maximum operating temperature it always reported,
// so the shipped profiles whose target differs from it do not change.
func (d *ConfigurableDevice) targetTemperature(thermal *ThermalConfig) int {
	if thermal.AppliedTargetTemperature_C != nil {
		return *thermal.AppliedTargetTemperature_C
	}
	if d.absentNotSupported && thermal.TargetTemperature_C != nil {
		return *thermal.TargetTemperature_C
	}
	return thermal.MaxOperating_C
}

// SetCpuAffinity reports success for a device whose CPU affinity
// GetCpuAffinity can answer. The calling thread's scheduler affinity is left
// alone: the mock's CPU topology is simulated, so pinning a real thread to it
// could bind the consumer to CPUs the host does not have.
func (d *ConfigurableDevice) SetCpuAffinity() nvml.Return {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return ret
	}
	if d.fabric == nil || !d.fabric.HasPCIeTopology() {
		debugLog("[NVML] nvmlDeviceSetCpuAffinity -> NOT_SUPPORTED (no topology)\n")
		return nvml.ERROR_NOT_SUPPORTED
	}
	debugLog("[NVML] nvmlDeviceSetCpuAffinity -> SUCCESS (scheduler affinity untouched)\n")
	return nvml.SUCCESS
}

// ClearCpuAffinity reports success without touching the calling thread's
// scheduler affinity, for the reason SetCpuAffinity leaves it alone.
func (d *ConfigurableDevice) ClearCpuAffinity() nvml.Return {
	if ret := d.handleLookupReturn(); ret != nvml.SUCCESS {
		return ret
	}
	debugLog("[NVML] nvmlDeviceClearCpuAffinity -> SUCCESS (scheduler affinity untouched)\n")
	return nvml.SUCCESS
}

// SetRusdSettings_v1 records the read-only user shared data polling mask. NVML
// has no getter for it, so the override document is where the write shows.
// The caller's struct version is checked by the bridge, which knows the C size.
func (d *ConfigurableDevice) SetRusdSettings_v1(settings nvml.RusdSettings_v1) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	return recordSetterWrite(fmt.Sprintf("nvmlDeviceSetRusdSettings_v1(0x%x)", settings.PollMask),
		func(w OverrideWriter) error { return w.SetRusdPollMask(d.PhysicalIndex(), settings.PollMask) })
}
