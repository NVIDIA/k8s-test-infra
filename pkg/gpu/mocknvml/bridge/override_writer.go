// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Wiring the engine's setter writes to the override document, so a cap or a
// profile request set in one process is visible to every other one — which is
// how the same write behaves against a real driver.
//
// The engine declares the port and this installs the implementation because the
// writer lives in mockctl, and mockctl imports the engine. It is the same
// document, lock and writer `nvml-mock-ctl` and the GPU reset in gpu_reset.go
// use, rather than a second way of mutating one file.
package main

import (
	"time"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

func init() {
	engine.SetOverrideWriter(overrideWriter{})
}

type overrideWriter struct{}

// SetPowerLimit records the cap nvmlDeviceSetPowerManagementLimit applied.
func (overrideWriter) SetPowerLimit(index int, milliwatts uint32) error {
	return mockctl.SetPowerLimit(engine.ConfigOverridePath(), index, milliwatts)
}

// SetPersistenceMode records the mode nvmlDeviceSetPersistenceMode applied.
func (overrideWriter) SetPersistenceMode(index int, enabled bool) error {
	return mockctl.SetPersistenceMode(engine.ConfigOverridePath(), index, enabled)
}

// SetDrainState records the state nvmlDeviceModifyDrainState applied.
func (overrideWriter) SetDrainState(index int, draining bool) error {
	return mockctl.SetDrainState(engine.ConfigOverridePath(), index, draining)
}

// SetRemoved records a GPU nvmlDeviceRemoveGpu detached or
// nvmlDeviceDiscoverGpus brought back.
func (overrideWriter) SetRemoved(index int, removed bool) error {
	return mockctl.SetRemoved(engine.ConfigOverridePath(), index, removed)
}

// UpdateWorkloadProfiles records the request the workload profile setters left
// behind, folding the update in under the same lock that guards the write.
func (overrideWriter) UpdateWorkloadProfiles(
	index int, apply func(base []uint32, present bool) ([]uint32, error),
) error {
	return mockctl.UpdateWorkloadProfiles(engine.ConfigOverridePath(), index, apply)
}

// SetNvlinkBwMode records the mode nvmlDeviceSetNvlinkBwMode or
// nvmlSystemSetNvlinkBwMode applied.
func (overrideWriter) SetNvlinkBwMode(index int, mode uint8, allDevices bool) error {
	return mockctl.SetNvlinkBwMode(engine.ConfigOverridePath(), index, mode, allDevices)
}

// SetNvlinkBwModeAsync records the mode nvmlDeviceSetNvlinkBwModeAsync_v1
// applied and when the set completes.
func (overrideWriter) SetNvlinkBwModeAsync(index int, mode uint8, settleAt func() time.Time) (time.Time, error) {
	return mockctl.SetNvlinkBwModeAsync(engine.ConfigOverridePath(), index, mode, settleAt)
}

// SetNvlinkLowPowerThreshold records the threshold
// nvmlDeviceSetNvLinkDeviceLowPowerThreshold applied.
func (overrideWriter) SetNvlinkLowPowerThreshold(index int, threshold *uint32) error {
	return mockctl.SetNvlinkLowPowerThreshold(engine.ConfigOverridePath(), index, threshold)
}

// SetNvlinkNvleReady records the state nvmlDeviceSetNvlinkNvleReady_v1 set.
func (overrideWriter) SetNvlinkNvleReady(index int, ready bool) error {
	return mockctl.SetNvlinkNvleReady(engine.ConfigOverridePath(), index, ready)
}

// LockNvlinkRemapTable records the lock nvmlDeviceLockNvlinkRemapTable_v1 took.
func (overrideWriter) LockNvlinkRemapTable(index int) error {
	return mockctl.LockNvlinkRemapTable(engine.ConfigOverridePath(), index)
}

// AddNvlinkNvleKeyPeer records the peer nvmlDeviceSetupNvlinkNvleEncryptionKey_v1
// set a key up with.
func (overrideWriter) AddNvlinkNvleKeyPeer(index int, remoteAlid uint32) error {
	return mockctl.AddNvlinkNvleKeyPeer(engine.ConfigOverridePath(), index, remoteAlid)
}

// SetApplicationsClocks records the pair nvmlDeviceSetApplicationsClocks or
// nvmlDeviceResetApplicationsClocks applied.
func (overrideWriter) SetApplicationsClocks(index int, memMHz, graphicsMHz uint32) error {
	return mockctl.SetApplicationsClocks(engine.ConfigOverridePath(), index, memMHz, graphicsMHz)
}

// SetLockedClocks records or clears the range a locked-clock setter applied.
func (overrideWriter) SetLockedClocks(index int, domain engine.ClockDomain, r *engine.ClockRangeConfig) error {
	return mockctl.SetLockedClocks(engine.ConfigOverridePath(), index, domain, r)
}

// SetClockOffset records the offset nvmlDeviceSetClockOffsets applied.
func (overrideWriter) SetClockOffset(index int, domain engine.ClockDomain, offsetMHz int32) error {
	return mockctl.SetClockOffset(engine.ConfigOverridePath(), index, domain, offsetMHz)
}

// UpdateFanControl records the policy and duty cycle the fan setters left
// behind, folding the update in under the same lock that guards the write.
func (overrideWriter) UpdateFanControl(
	index int, apply func(base []engine.FanControlConfig, present bool) ([]engine.FanControlConfig, error),
) error {
	return mockctl.UpdateFanControl(engine.ConfigOverridePath(), index, apply)
}

// SetPowerMizerMode records the mode nvmlDeviceSetPowerMizerMode_v1 applied.
func (overrideWriter) SetPowerMizerMode(index int, mode string) error {
	return mockctl.SetPowerMizerMode(engine.ConfigOverridePath(), index, mode)
}

// SetPowerSmoothingState records the state nvmlDevicePowerSmoothingSetState
// applied.
func (overrideWriter) SetPowerSmoothingState(index int, enabled bool) error {
	return mockctl.SetPowerSmoothingState(engine.ConfigOverridePath(), index, enabled)
}

// SetPowerSmoothingActiveProfile records the preset
// nvmlDevicePowerSmoothingActivatePresetProfile made active.
func (overrideWriter) SetPowerSmoothingActiveProfile(index int, profileID uint32) error {
	return mockctl.SetPowerSmoothingActiveProfile(engine.ConfigOverridePath(), index, profileID)
}

// SetPowerSmoothingProfileParam records the preset parameter
// nvmlDevicePowerSmoothingUpdatePresetProfileParam tuned.
func (overrideWriter) SetPowerSmoothingProfileParam(
	index int, profileID uint32, param engine.PowerSmoothingParam, value float64,
) error {
	return mockctl.SetPowerSmoothingProfileParam(engine.ConfigOverridePath(), index, profileID, param, value)
}

// SetAdaptiveTGPRequest records the request nvmlDeviceSetAdaptiveTgpMode_v1
// applied.
func (overrideWriter) SetAdaptiveTGPRequest(index int, enabled bool) error {
	return mockctl.SetAdaptiveTGPRequest(engine.ConfigOverridePath(), index, enabled)
}

// SetAccountingMode records the mode nvmlDeviceSetAccountingMode applied.
func (overrideWriter) SetAccountingMode(index int, enabled bool) error {
	return mockctl.SetAccountingMode(engine.ConfigOverridePath(), index, enabled)
}

// SetEccModePending records the mode nvmlDeviceSetEccMode applied.
func (overrideWriter) SetEccModePending(index int, enabled bool) error {
	return mockctl.SetEccModePending(engine.ConfigOverridePath(), index, enabled)
}

// ClearEccErrorCounts records the clear nvmlDeviceClearEccErrorCounts applied.
func (overrideWriter) ClearEccErrorCounts(index int, scope engine.EccCounterScope) error {
	return mockctl.ClearEccErrorCounts(engine.ConfigOverridePath(), index, scope)
}

// SetDramEncryptionPending records the mode nvmlDeviceSetDramEncryptionMode
// applied.
func (overrideWriter) SetDramEncryptionPending(index int, enabled bool) error {
	return mockctl.SetDramEncryptionPending(engine.ConfigOverridePath(), index, enabled)
}

// SetMemoryLimit records the limit nvmlDeviceSetMemoryLimits_v1 applied or
// cleared.
func (overrideWriter) SetMemoryLimit(index int, namespace string, limit *engine.MemoryLimitConfig) error {
	return mockctl.SetMemoryLimit(engine.ConfigOverridePath(), index, namespace, limit)
}

// SetVgpuEncoderCapacity records the capacity
// nvmlVgpuInstanceSetEncoderCapacity applied.
func (overrideWriter) SetVgpuEncoderCapacity(index int, instanceID, percent uint32) error {
	return mockctl.SetVgpuEncoderCapacity(engine.ConfigOverridePath(), index, instanceID, percent)
}

// ClearAccountingPids records the clear nvmlDeviceClearAccountingPids applied.
func (overrideWriter) ClearAccountingPids(index int) error {
	return mockctl.ClearAccountingPids(engine.ConfigOverridePath(), index)
}

// SetCoCoGpusReady records the state
// nvmlSystemSetConfComputeGpusReadyState applied.
func (overrideWriter) SetCoCoGpusReady(ready, profileReady, revokes bool) error {
	return mockctl.SetCoCoGpusReady(engine.ConfigOverridePath(), ready, profileReady, revokes)
}

// SetCoCoKeyRotationThreshold records the threshold
// nvmlSystemSetConfComputeKeyRotationThresholdInfo applied.
func (overrideWriter) SetCoCoKeyRotationThreshold(advantage uint64, profileReady bool) error {
	return mockctl.SetCoCoKeyRotationThreshold(engine.ConfigOverridePath(), advantage, profileReady)
}

// SetComputeMode records the mode nvmlDeviceSetComputeMode applied.
func (overrideWriter) SetComputeMode(index int, mode string) error {
	return mockctl.SetComputeMode(engine.ConfigOverridePath(), index, mode)
}

// SetGpuOperationModePending records the mode nvmlDeviceSetGpuOperationMode
// applied.
func (overrideWriter) SetGpuOperationModePending(index int, mode string) error {
	return mockctl.SetGpuOperationModePending(engine.ConfigOverridePath(), index, mode)
}

// SetVirtualizationMode records the mode nvmlDeviceSetVirtualizationMode
// applied.
func (overrideWriter) SetVirtualizationMode(index int, mode string, base *engine.DeviceConfig) error {
	return mockctl.SetVirtualizationMode(engine.ConfigOverridePath(), index, mode, base)
}

// SetVgpuSchedulerState records the scheduler nvmlDeviceSetVgpuSchedulerState
// applied.
func (overrideWriter) SetVgpuSchedulerState(index int, policy string, avgFactor, frequencyHz uint32, base *engine.DeviceConfig) error {
	return mockctl.SetVgpuSchedulerState(engine.ConfigOverridePath(), index, policy, avgFactor, frequencyHz, base)
}

// SetVgpuHeterogeneousMode records the mode
// nvmlDeviceSetVgpuHeterogeneousMode applied.
func (overrideWriter) SetVgpuHeterogeneousMode(index int, enabled bool, base *engine.DeviceConfig) error {
	return mockctl.SetVgpuHeterogeneousMode(engine.ConfigOverridePath(), index, enabled, base)
}

// SetVgpuCapability records the capability nvmlDeviceSetVgpuCapabilities
// applied.
func (overrideWriter) SetVgpuCapability(index int, name string, value uint32, base *engine.DeviceConfig) error {
	return mockctl.SetVgpuCapability(engine.ConfigOverridePath(), index, name, value, base)
}

// SetApplicationsClocksRestriction records the restriction
// nvmlDeviceSetAPIRestriction applied.
func (overrideWriter) SetApplicationsClocksRestriction(index int, restricted bool) error {
	return mockctl.SetApplicationsClocksRestriction(engine.ConfigOverridePath(), index, restricted)
}

// SetTargetTemperature records the target nvmlDeviceSetTemperatureThreshold
// applied.
func (overrideWriter) SetTargetTemperature(index int, celsius int) error {
	return mockctl.SetTargetTemperature(engine.ConfigOverridePath(), index, celsius)
}

// SetRusdPollMask records the mask nvmlDeviceSetRusdSettings_v1 applied.
func (overrideWriter) SetRusdPollMask(index int, mask uint64) error {
	return mockctl.SetRusdPollMask(engine.ConfigOverridePath(), index, mask)
}
