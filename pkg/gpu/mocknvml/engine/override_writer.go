// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// Where the writes NVML setters make are recorded.
//
// On real hardware a cap or a profile request is driver state: set it in one
// process and every other process on the node sees it. Each consumer loads its
// own copy of the mock, so state kept on ConfigurableDevice was private to the
// writer and a read-after-write across two processes reported the old value.
// The override document is the only state those processes share, so that is
// where the writes go.
//
// The engine declares the port and the bridge installs the implementation,
// rather than calling the writer directly, because the writer lives in mockctl
// and mockctl imports this package.

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// OverrideWriter records setter writes in the shared override document.
type OverrideWriter interface {
	// SetPowerLimit records a power cap, in milliwatts, for one device.
	SetPowerLimit(index int, milliwatts uint32) error

	// SetPersistenceMode records whether persistence mode is enabled.
	SetPersistenceMode(index int, enabled bool) error

	// SetDrainState records whether the device is draining.
	SetDrainState(index int, draining bool) error

	// SetRemoved records whether the device was removed from the driver.
	SetRemoved(index int, removed bool) error

	// UpdateWorkloadProfiles replaces a device's requested profile list with
	// the one apply computes from the list already recorded.
	//
	// The caller passes apply rather than a finished list because the NVML
	// operations are read-modify-write, and the base has to be read under the
	// same lock as the write or concurrent callers lose an update. present
	// separates "nothing has been written" from "written, then cleared": only
	// the first may fall back to the profile's configured request.
	UpdateWorkloadProfiles(index int, apply func(base []uint32, present bool) ([]uint32, error)) error

	// SetNvlinkBwMode records an NVLink Reduced Bandwidth Mode. allDevices
	// selects the `all:` bucket, which is how the node-wide NVML pair writes
	// a value that is not about one device; otherwise it applies to index.
	SetNvlinkBwMode(index int, mode uint8, allDevices bool) error

	// SetNvlinkBwModeAsync records a per-device bandwidth mode together with
	// the time the asynchronous set completes, in one write so a reader never
	// sees the new mode without its in-flight state. settleAt is called with
	// the document locked, so waiting on the lock does not eat into the
	// settle period; the recorded time is returned.
	SetNvlinkBwModeAsync(index int, mode uint8, settleAt func() time.Time) (time.Time, error)

	// SetNvlinkLowPowerThreshold records an NVLink low-power threshold for one
	// device. A nil threshold clears the recorded value, which is what the
	// setter's reset sentinel asks for — the field has a driver default to
	// fall back to, so clearing it is meaningful rather than ambiguous.
	SetNvlinkLowPowerThreshold(index int, threshold *uint32) error

	// SetNvlinkNvleReady records whether NVLE is ready on one device.
	SetNvlinkNvleReady(index int, ready bool) error

	// LockNvlinkRemapTable records that one device's NVLink remap table is
	// locked.
	LockNvlinkRemapTable(index int) error

	// AddNvlinkNvleKeyPeer records that one device set an NVLE key up with the
	// GPU of the given ALID. A peer already recorded is left as is. The list
	// is read and written under one lock, so concurrent setups with different
	// peers do not lose one.
	AddNvlinkNvleKeyPeer(index int, remoteAlid uint32) error

	// SetApplicationsClocks records the memory and graphics applications
	// clocks for one device.
	SetApplicationsClocks(index int, memMHz, graphicsMHz uint32) error

	// SetLockedClocks records the range one clock domain is locked to. A nil
	// range clears the lock, which is what the reset setters ask for: unlocked
	// is the absence of a range, not a range of its own.
	SetLockedClocks(index int, domain ClockDomain, r *ClockRangeConfig) error

	// SetClockOffset records the offset applied to one clock domain.
	SetClockOffset(index int, domain ClockDomain, offsetMHz int32) error

	// UpdateFanControl replaces a device's per-fan control state with the one
	// apply computes from the state already recorded.
	//
	// apply is passed the whole list rather than one fan's entry because the
	// fan setters address a single fan while the recorded state covers every
	// one, so the fold has to happen under the write's lock for the same
	// reason UpdateWorkloadProfiles does. present separates "nothing has been
	// written" from "written, then emptied"; only the first falls back to the
	// control state the profile declares.
	UpdateFanControl(index int, apply func(base []FanControlConfig, present bool) ([]FanControlConfig, error)) error

	// SetPowerMizerMode records the PowerMizer mode, by its config name, for
	// one device.
	SetPowerMizerMode(index int, mode string) error

	// SetPowerSmoothingState records whether power smoothing is enabled.
	SetPowerSmoothingState(index int, enabled bool) error

	// SetPowerSmoothingActiveProfile records the preset profile in force.
	SetPowerSmoothingActiveProfile(index int, profileID uint32) error

	// SetPowerSmoothingProfileParam records one parameter of one preset
	// profile. The value has already been validated for param.
	SetPowerSmoothingProfileParam(index int, profileID uint32, param PowerSmoothingParam, value float64) error

	// SetAdaptiveTGPRequest records the in-band Adaptive TGP Mode request.
	SetAdaptiveTGPRequest(index int, enabled bool) error

	// SetAccountingMode records whether per-process accounting is enabled.
	// Disabling also empties the terminated records, because turning
	// accounting off clears every record the driver held.
	SetAccountingMode(index int, enabled bool) error

	// ClearAccountingPids empties the records of processes that have exited.
	ClearAccountingPids(index int) error

	// SetEccModePending records the ECC mode that applies after the next GPU
	// reset. The current mode is left alone, as it is on hardware.
	SetEccModePending(index int, enabled bool) error

	// ClearEccErrorCounts records the zeroing of one scope of ECC error
	// counters, DRAM and SRAM alike.
	ClearEccErrorCounts(index int, scope EccCounterScope) error

	// SetDramEncryptionPending records the DRAM encryption mode that applies
	// after the next reboot.
	SetDramEncryptionPending(index int, enabled bool) error

	// SetCoCoGpusReady records the node-wide Confidential Compute
	// GPUs ready state in the `all:` bucket. With revokes set, clearing a
	// ready state, judged under the write's lock as SetCoCoKeyRotationThreshold
	// judges it, records the GPUs as revoked instead; once they are, it refuses
	// every write with ErrCoCoGpusRevoked.
	SetCoCoGpusReady(ready, profileReady, revokes bool) error

	// SetCoCoKeyRotationThreshold records the node-wide key rotation
	// attacker advantage in the `all:` bucket. The value is already validated.
	//
	// It refuses with ErrCoCoGpusReady when the GPUs are ready, judged
	// under the write's lock from the recorded ready state, or from
	// profileReady when none is recorded: another process may have made them
	// ready since this one last read the document.
	SetCoCoKeyRotationThreshold(advantage uint64, profileReady bool) error

	// SetMemoryLimit records the GPU memory limit of one cgroup on one device.
	// A nil limit clears it.
	SetMemoryLimit(index int, namespace string, limit *MemoryLimitConfig) error

	// SetComputeMode records the compute mode, by its config name.
	SetComputeMode(index int, mode string) error

	// SetGpuOperationModePending records the GPU operation mode, by its config
	// name, that applies after the next GPU reset. The current mode is left
	// alone, as it is on hardware.
	SetGpuOperationModePending(index int, mode string) error

	// SetVirtualizationMode records the virtualization mode, by its config
	// name. The rest of the virtualization block is left alone.
	//
	// Becoming a vGPU host is refused with ErrMIGOnVGPUHost when MIG is on,
	// judged under the write's lock from the document merged over base, the
	// device's profile config: another process may have turned MIG on since
	// this one last read the document.
	SetVirtualizationMode(index int, mode string, base *DeviceConfig) error

	// SetVgpuSchedulerState records the vGPU scheduler of a host GPU: the
	// policy by its config name, and the averaging factor and frequency, zero
	// for the driver default and otherwise clamped into the capabilities. The
	// rest of the vGPU block is left alone.
	//
	// It refuses with the error DeviceConfig.VgpuSchedulerSettable returns
	// for the document merged over base, judged under the write's lock:
	// another process may have turned MIG on, started instances or narrowed
	// the capabilities since this one last read the document.
	SetVgpuSchedulerState(index int, policy string, avgFactor, frequencyHz uint32, base *DeviceConfig) error

	// SetVgpuHeterogeneousMode records whether a host GPU runs in vGPU
	// heterogeneous mode. It refuses with the error
	// DeviceConfig.VgpuHeterogeneousModeSettable returns for the document
	// merged over base, judged under the write's lock: another process may
	// have started instances or turned MIG on since this one last looked.
	SetVgpuHeterogeneousMode(index int, enabled bool, base *DeviceConfig) error

	// SetVgpuCapability records one device vGPU capability of a host GPU, by
	// its config name. It refuses with the error
	// DeviceConfig.VgpuCapabilitySettable returns for the document merged
	// over base, judged under the write's lock.
	SetVgpuCapability(index int, name string, value uint32, base *DeviceConfig) error

	// SetApplicationsClocksRestriction records whether only root may change
	// the applications clocks.
	SetApplicationsClocksRestriction(index int, restricted bool) error

	// SetTargetTemperature records the target temperature, in degrees C.
	SetTargetTemperature(index int, celsius int) error

	// SetRusdPollMask records the read-only user shared data polling mask.
	SetRusdPollMask(index int, mask uint64) error

	// SetVgpuEncoderCapacity records the encoder capacity, in percent, of
	// one vGPU instance on device index.
	SetVgpuEncoderCapacity(index int, instanceID, percent uint32) error
}

// ErrCoCoGpusReady is what a Confidential Compute writer returns when
// the GPUs turned out to be ready under the write's lock. recordSetterWrite
// answers it as INVALID_STATE, which is what the driver reports for a change
// to the key rotation threshold under accepted work.
var ErrCoCoGpusReady = errors.New("confidential compute GPUs are accepting work")

// ErrCoCoGpusRevoked is what the ready-state writer returns once the GPUs
// were revoked, found under the write's lock. recordSetterWrite answers it as
// INVALID_ARGUMENT, which is what the driver reports for any ready-state set
// until it reloads.
var ErrCoCoGpusRevoked = errors.New("confidential compute GPUs are revoked until the driver reloads")

// ClockDomain names a clock domain the locked-clock and offset setters write
// under: the key of its locked_<domain> range and of its offsets.<domain> entry.
type ClockDomain string

// The clock domains a setter can write. Graphics covers the SM clock too,
// which is derived from the GPC clock it names.
const (
	ClockDomainGraphics ClockDomain = "graphics"
	ClockDomainMemory   ClockDomain = "memory"
)

// overrideWriterRef is atomic because it is installed once at load time but
// read by every setter call, which NVML makes from arbitrary consumer threads.
var overrideWriterRef atomic.Pointer[OverrideWriter]

// SetOverrideWriter installs the writer the setters persist through. A nil
// writer uninstalls, which is what a test restoring the previous one passes.
func SetOverrideWriter(w OverrideWriter) {
	if w == nil {
		overrideWriterRef.Store(nil)
		return
	}
	overrideWriterRef.Store(&w)
}

// overrideWriter returns the installed writer, or nil when a consumer links the
// engine without the bridge that installs one.
func overrideWriter() OverrideWriter {
	if w := overrideWriterRef.Load(); w != nil {
		return *w
	}
	return nil
}

// recordSetterWrite runs one setter write against the override writer and
// invalidates the cache so the write is visible to the next read in this
// process. A setter with nowhere to record has failed and must say so.
func recordSetterWrite(op string, write func(OverrideWriter) error) nvml.Return {
	w := overrideWriter()
	if w == nil {
		warnLog("[NVML] %s -> NO_PERMISSION (no override writer)\n", op)
		return nvml.ERROR_NO_PERMISSION
	}
	if err := write(w); err != nil {
		return setterErrorReturn(op, err)
	}
	configOverrides.invalidateAfterLocalWrite()
	debugLog("[NVML] %s\n", op)
	return nvml.SUCCESS
}

// setterErrors maps the sentinel errors a writer refuses with to the NVML
// return the driver documents for the same refusal.
var setterErrors = []struct {
	err error
	ret nvml.Return
}{
	{ErrCoCoGpusReady, nvml.ERROR_INVALID_STATE},
	{ErrCoCoGpusRevoked, nvml.ERROR_INVALID_ARGUMENT},
	{ErrVgpuHeterogeneousModeInUse, nvml.ERROR_IN_USE},
	{ErrMIGOnVGPUHost, nvml.ERROR_NOT_SUPPORTED},
	{ErrNotVgpuHost, nvml.ERROR_NOT_SUPPORTED},
	{ErrVgpuInstancesRunning, nvml.ERROR_NOT_SUPPORTED},
	{ErrVgpuCapabilityUnsupported, nvml.ERROR_NOT_SUPPORTED},
	{ErrVgpuSchedulerUnsupported, nvml.ERROR_INVALID_ARGUMENT},
}

// setterErrorReturn answers a refused write. Any other failure means the
// document could not be written, which NVML reports as NO_PERMISSION.
func setterErrorReturn(op string, err error) nvml.Return {
	for _, m := range setterErrors {
		if errors.Is(err, m.err) {
			debugLog("[NVML] %s -> %d: %v\n", op, m.ret, err)
			return m.ret
		}
	}
	warnLog("[NVML] %s -> NO_PERMISSION: %v\n", op, err)
	return nvml.ERROR_NO_PERMISSION
}
