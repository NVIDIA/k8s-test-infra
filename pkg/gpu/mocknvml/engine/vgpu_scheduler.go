// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// vGPU scheduler of a host GPU.
//
// The time-sliced vGPUs on a host GPU share it under one policy: best effort,
// or the equal share and fixed share policies, which run a strict (adaptive)
// round robin tuned by a scheduling frequency and an averaging factor. The
// state is reported, not enforced: no simulated work is ever scheduled.
//
// Adaptive round robin (ARR) can no longer be disabled on a real host, so the
// mock never models it off: the v1 calls report it enabled, and a v1 set of a
// share policy that asks for it off is refused.
//
// The getters follow the rest of the vGPU surface and do not advance the
// failure-injection counter; the setters do.

const (
	vgpuSchedulerBestEffort = "best_effort"
	vgpuSchedulerEqualShare = "equal_share"
	vgpuSchedulerFixedShare = "fixed_share"

	// What the driver runs a share policy with when no average factor or
	// frequency was set. The frequency depends on how many vGPUs share the
	// GPU: 480 Hz below eight, 960 Hz from eight.
	defaultVgpuSchedulerAvgFactor   = 33
	defaultVgpuSchedulerFrequencyHz = 480
	denseVgpuSchedulerFrequencyHz   = 960
	denseVgpuSchedulerInstanceCount = 8

	// The driver's capabilities, as nvidia-smi vgpu -sc reports them.
	defaultVgpuSchedulerMinTimeslice = 1_000_000
	defaultVgpuSchedulerMaxTimeslice = 30_000_000
	defaultVgpuSchedulerMinFrequency = 63
	defaultVgpuSchedulerMaxFrequency = 960
	defaultVgpuSchedulerMinAvgFactor = 1
	defaultVgpuSchedulerMaxAvgFactor = 60

	nanosecondsPerSecond = 1_000_000_000
)

// ErrNotVgpuHost is why a writer refuses a vGPU host setting for a GPU that,
// under the write's lock, is no longer a host. recordSetterWrite answers it as
// NOT_SUPPORTED, which is what the driver reports off a host.
var ErrNotVgpuHost = errors.New("the GPU is not a vGPU host")

// ErrVgpuInstancesRunning is why the scheduler cannot change: the driver lets
// it change only while no VM runs on the GPU. recordSetterWrite answers it as
// NOT_SUPPORTED, which is what the header documents.
var ErrVgpuInstancesRunning = errors.New("vGPU instances are running on the GPU")

// ErrVgpuSchedulerUnsupported is why a writer refuses a scheduler policy the
// GPU's capabilities do not offer. recordSetterWrite answers it as
// INVALID_ARGUMENT, the answer the setter gives when it can tell up front.
var ErrVgpuSchedulerUnsupported = errors.New("the vGPU scheduler policy is not in the GPU's capabilities")

// vgpuSchedulerPolicies maps the config name of each policy to its NVML value,
// in the order the capabilities report them by default.
var vgpuSchedulerPolicies = []struct {
	name  string
	value uint32
}{
	{vgpuSchedulerBestEffort, nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT},
	{vgpuSchedulerEqualShare, nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE},
	{vgpuSchedulerFixedShare, nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE},
}

// vgpuSchedulerPolicyValue is the NVML value of a policy name; an omitted one
// is best effort, the driver default, and an unknown one is UNKNOWN.
func vgpuSchedulerPolicyValue(name string) uint32 {
	if name == "" {
		return nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT
	}
	for _, p := range vgpuSchedulerPolicies {
		if p.name == name {
			return p.value
		}
	}
	return nvml.VGPU_SCHEDULER_POLICY_UNKNOWN
}

func vgpuSchedulerPolicyName(value uint32) (string, bool) {
	for _, p := range vgpuSchedulerPolicies {
		if p.value == value {
			return p.name, true
		}
	}
	return "", false
}

// vgpuSchedulerCapabilities resolves the capabilities block, every omitted
// field taking the driver's value.
func vgpuSchedulerCapabilities(c *VGPUSchedulerCapabilitiesConfig) nvml.VgpuSchedulerCapabilities {
	if c == nil {
		c = &VGPUSchedulerCapabilitiesConfig{}
	}
	caps := nvml.VgpuSchedulerCapabilities{IsArrModeSupported: 1}
	if len(c.Policies) == 0 {
		for i, p := range vgpuSchedulerPolicies {
			caps.SupportedSchedulers[i] = p.value
		}
	}
	for i, name := range c.Policies {
		if i == len(caps.SupportedSchedulers) {
			break
		}
		caps.SupportedSchedulers[i] = vgpuSchedulerPolicyValue(name)
	}
	caps.MinTimeslice, caps.MaxTimeslice = rangeOr(c.TimesliceNs, defaultVgpuSchedulerMinTimeslice, defaultVgpuSchedulerMaxTimeslice)
	caps.MinFrequencyForARR, caps.MaxFrequencyForARR = rangeOr(c.FrequencyHz, defaultVgpuSchedulerMinFrequency, defaultVgpuSchedulerMaxFrequency)
	caps.MinAvgFactorForARR, caps.MaxAvgFactorForARR = rangeOr(c.AvgFactor, defaultVgpuSchedulerMinAvgFactor, defaultVgpuSchedulerMaxAvgFactor)
	return caps
}

func rangeOr(r *VGPUSchedulerRange, minDefault, maxDefault uint32) (uint32, uint32) {
	if r == nil {
		return minDefault, maxDefault
	}
	return r.Min, r.Max
}

func supportsVgpuSchedulerPolicy(caps nvml.VgpuSchedulerCapabilities, policy uint32) bool {
	return policy != nvml.VGPU_SCHEDULER_POLICY_UNKNOWN && slices.Contains(caps.SupportedSchedulers[:], policy)
}

// vgpuSchedulerState is the scheduler as a host GPU reports it.
type vgpuSchedulerState struct {
	policy uint32
	// avgFactor and timeslice are zero when there is no active round-robin
	// scheduling: no instance runs, or the policy is best effort.
	avgFactor uint32
	timeslice uint32
	// log is reported only while instances run; an idle GPU has no runlist.
	log []VGPUSchedulerLogEntryConfig
}

// vgpuScheduler resolves the scheduler of a host GPU. MIG answers
// NOT_SUPPORTED, as the driver does: a MIG host schedules per GPU instance.
func (d *ConfigurableDevice) vgpuScheduler() (nvml.VgpuSchedulerCapabilities, vgpuSchedulerState, nvml.Return) {
	v, ret := d.vgpuHost()
	if ret != nvml.SUCCESS {
		return nvml.VgpuSchedulerCapabilities{}, vgpuSchedulerState{}, ret
	}
	if d.migPartitioned() {
		return nvml.VgpuSchedulerCapabilities{}, vgpuSchedulerState{}, nvml.ERROR_NOT_SUPPORTED
	}
	cfg := v.VGPU.Scheduler
	if cfg == nil {
		cfg = &VGPUSchedulerConfig{}
	}
	caps := vgpuSchedulerCapabilities(cfg.Capabilities)
	state := vgpuSchedulerState{policy: vgpuSchedulerPolicyValue(cfg.Policy)}
	running := len(d.vgpuInstances(v.VGPU))
	if running == 0 {
		return caps, state, nvml.SUCCESS
	}
	state.log = cfg.Log
	if state.policy == nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT {
		return caps, state, nvml.SUCCESS
	}
	state.avgFactor = cfg.AvgFactor
	if state.avgFactor == 0 {
		state.avgFactor = clampUint32(defaultVgpuSchedulerAvgFactor, caps.MinAvgFactorForARR, caps.MaxAvgFactorForARR)
	}
	frequency := cfg.FrequencyHz
	if frequency == 0 {
		frequency = defaultVgpuSchedulerFrequencyHz
		if running >= denseVgpuSchedulerInstanceCount {
			frequency = denseVgpuSchedulerFrequencyHz
		}
		frequency = clampUint32(frequency, caps.MinFrequencyForARR, caps.MaxFrequencyForARR)
	}
	if frequency > 0 {
		state.timeslice = nanosecondsPerSecond / frequency
	}
	return caps, state, nvml.SUCCESS
}

// checkVgpuSchedulerParams checks a profile's share policy parameters against
// the capabilities. Zero asks for the default, which is always in range.
func checkVgpuSchedulerParams(caps nvml.VgpuSchedulerCapabilities, avgFactor, frequency uint32) error {
	if avgFactor != 0 && (avgFactor < caps.MinAvgFactorForARR || avgFactor > caps.MaxAvgFactorForARR) {
		return fmt.Errorf("avg_factor: %d is outside %d..%d", avgFactor, caps.MinAvgFactorForARR, caps.MaxAvgFactorForARR)
	}
	if frequency != 0 && (frequency < caps.MinFrequencyForARR || frequency > caps.MaxFrequencyForARR) {
		return fmt.Errorf("frequency_hz: %d is outside %d..%d", frequency, caps.MinFrequencyForARR, caps.MaxFrequencyForARR)
	}
	return nil
}

// clampVgpuSchedulerParams brings a set's share policy parameters into the
// capabilities, as the driver does rather than refuse them. Zero asks for the
// default and stays zero.
func clampVgpuSchedulerParams(caps nvml.VgpuSchedulerCapabilities, avgFactor, frequency uint32) (uint32, uint32) {
	if avgFactor != 0 {
		avgFactor = clampUint32(avgFactor, caps.MinAvgFactorForARR, caps.MaxAvgFactorForARR)
	}
	if frequency != 0 {
		frequency = clampUint32(frequency, caps.MinFrequencyForARR, caps.MaxFrequencyForARR)
	}
	return avgFactor, frequency
}

func clampUint32(v, lo, hi uint32) uint32 {
	return max(lo, min(v, hi))
}

// arrParams packs the averaging factor and the second word, the timeslice on
// the get side and the frequency on the set side, the way the params union
// lays them out with ARR on.
func arrParams(avgFactor, second uint32) [8]byte {
	var p [8]byte
	binary.NativeEndian.PutUint32(p[0:4], avgFactor)
	binary.NativeEndian.PutUint32(p[4:8], second)
	return p
}

// GetVgpuSchedulerCapabilities overrides the embedded mock. They describe the
// graphics engine; the header leaves the video engines at best effort.
func (d *ConfigurableDevice) GetVgpuSchedulerCapabilities() (nvml.VgpuSchedulerCapabilities, nvml.Return) {
	caps, _, ret := d.vgpuScheduler()
	return caps, ret
}

// GetVgpuSchedulerState reports ARR enabled under every policy, because a
// current host cannot disable it.
func (d *ConfigurableDevice) GetVgpuSchedulerState() (nvml.VgpuSchedulerGetState, nvml.Return) {
	_, s, ret := d.vgpuScheduler()
	if ret != nvml.SUCCESS {
		return nvml.VgpuSchedulerGetState{}, ret
	}
	return nvml.VgpuSchedulerGetState{
		SchedulerPolicy: s.policy,
		ArrMode:         nvml.VGPU_SCHEDULER_ARR_ENABLE,
		SchedulerParams: arrParams(s.avgFactor, s.timeslice),
	}, nvml.SUCCESS
}

// GetVgpuSchedulerState_v2 overrides the embedded mock. The caller names the
// engine; a video engine runs best effort with no parameters.
func (d *ConfigurableDevice) GetVgpuSchedulerState_v2(info nvml.VgpuSchedulerStateInfo_v2) (nvml.VgpuSchedulerStateInfo_v2, nvml.Return) {
	_, s, ret := d.vgpuScheduler()
	if ret != nvml.SUCCESS {
		return info, ret
	}
	s, ret = vgpuSchedulerOnEngine(info.EngineId, s)
	if ret != nvml.SUCCESS {
		return info, ret
	}
	return nvml.VgpuSchedulerStateInfo_v2{
		EngineId:        info.EngineId,
		SchedulerPolicy: s.policy,
		AvgFactor:       s.avgFactor,
		Timeslice:       s.timeslice,
	}, nvml.SUCCESS
}

// GetVgpuSchedulerLog overrides the embedded mock. It reports the graphics
// engine, the only one the v1 call can name.
func (d *ConfigurableDevice) GetVgpuSchedulerLog() (nvml.VgpuSchedulerLog, nvml.Return) {
	_, s, ret := d.vgpuScheduler()
	if ret != nvml.SUCCESS {
		return nvml.VgpuSchedulerLog{}, ret
	}
	out := nvml.VgpuSchedulerLog{
		EngineId:        nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS,
		SchedulerPolicy: s.policy,
		ArrMode:         nvml.VGPU_SCHEDULER_ARR_ENABLE,
		SchedulerParams: arrParams(s.avgFactor, s.timeslice),
	}
	for i, e := range s.log[:min(len(s.log), len(out.LogEntries))] {
		out.LogEntries[i] = nvml.VgpuSchedulerLogEntry{
			Timestamp:                e.TimestampNs,
			TimeRunTotal:             e.TimeRunTotalNs,
			TimeRun:                  e.TimeRunNs,
			SwRunlistId:              e.SWRunlistID,
			TargetTimeSlice:          e.TargetTimesliceNs,
			CumulativePreemptionTime: e.CumulativePreemptionNs,
		}
		out.EntriesCount++
	}
	return out, nvml.SUCCESS
}

// GetVgpuSchedulerLog_v2 is the log of the engine the caller names. Only the
// graphics engine keeps one, so a video encoder's is empty.
func (d *ConfigurableDevice) GetVgpuSchedulerLog_v2(info nvml.VgpuSchedulerLogInfo_v2) (nvml.VgpuSchedulerLogInfo_v2, nvml.Return) {
	_, s, ret := d.vgpuScheduler()
	if ret != nvml.SUCCESS {
		return info, ret
	}
	s, ret = vgpuSchedulerOnEngine(info.EngineId, s)
	if ret != nvml.SUCCESS {
		return info, ret
	}
	out := nvml.VgpuSchedulerLogInfo_v2{
		EngineId:        info.EngineId,
		SchedulerPolicy: s.policy,
		AvgFactor:       s.avgFactor,
		Timeslice:       s.timeslice,
	}
	for i, e := range s.log[:min(len(s.log), len(out.LogEntries))] {
		out.LogEntries[i] = nvml.VgpuSchedulerLogEntry_v2{
			Timestamp:                e.TimestampNs,
			TimeRunTotal:             e.TimeRunTotalNs,
			TimeRun:                  e.TimeRunNs,
			SwRunlistId:              e.SWRunlistID,
			TargetTimeSlice:          e.TargetTimesliceNs,
			CumulativePreemptionTime: e.CumulativePreemptionNs,
			Weight:                   e.Weight,
		}
		out.EntriesCount++
	}
	return out, nvml.SUCCESS
}

// vgpuSchedulerOnEngine narrows the GPU's scheduler to one engine. The
// configured scheduler is the graphics engine's; the video encoders only run
// best effort and keep no log of their own.
func vgpuSchedulerOnEngine(engineID uint32, s vgpuSchedulerState) (vgpuSchedulerState, nvml.Return) {
	switch engineID {
	case nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS:
		return s, nvml.SUCCESS
	case nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC0, nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1:
		return vgpuSchedulerState{policy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}, nvml.SUCCESS
	default:
		return vgpuSchedulerState{}, nvml.ERROR_INVALID_ARGUMENT
	}
}

// SetVgpuSchedulerState overrides the embedded mock. ARR cannot be disabled,
// so a share policy asking for it off is refused; otherwise the parameters are
// the averaging factor and the frequency. Best effort takes no parameters and
// ignores the ARR mode, which does not apply to it.
func (d *ConfigurableDevice) SetVgpuSchedulerState(state *nvml.VgpuSchedulerSetState) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	if state == nil {
		return nvml.ERROR_INVALID_ARGUMENT
	}
	avgFactor := binary.NativeEndian.Uint32(state.SchedulerParams[0:4])
	frequency := binary.NativeEndian.Uint32(state.SchedulerParams[4:8])
	op := fmt.Sprintf("nvmlDeviceSetVgpuSchedulerState(policy=%d, arrMode=%d, avgFactor=%d, frequency=%d)",
		state.SchedulerPolicy, state.EnableARRMode, avgFactor, frequency)
	if ret := d.vgpuSchedulerSettable(op); ret != nvml.SUCCESS {
		return ret
	}
	if state.SchedulerPolicy != nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT {
		switch state.EnableARRMode {
		case nvml.VGPU_SCHEDULER_ARR_DEFAULT, nvml.VGPU_SCHEDULER_ARR_ENABLE:
		default:
			debugLog("[NVML] %s -> INVALID_ARGUMENT (ARR cannot be disabled)\n", op)
			return nvml.ERROR_INVALID_ARGUMENT
		}
	}
	return d.setVgpuScheduler(op, state.SchedulerPolicy, avgFactor, frequency)
}

// SetVgpuSchedulerState_v2 overrides the embedded mock. A video encoder only
// runs best effort, so asking it for that changes nothing.
func (d *ConfigurableDevice) SetVgpuSchedulerState_v2(state *nvml.VgpuSchedulerState_v2) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	if state == nil {
		return nvml.ERROR_INVALID_ARGUMENT
	}
	op := fmt.Sprintf("nvmlDeviceSetVgpuSchedulerState_v2(engine=%d, policy=%d, avgFactor=%d, frequency=%d)",
		state.EngineId, state.SchedulerPolicy, state.AvgFactor, state.Frequency)
	if ret := d.vgpuSchedulerSettable(op); ret != nvml.SUCCESS {
		return ret
	}
	switch state.EngineId {
	case nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS:
		return d.setVgpuScheduler(op, state.SchedulerPolicy, state.AvgFactor, state.Frequency)
	case nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC0, nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1:
		if state.SchedulerPolicy != nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT {
			debugLog("[NVML] %s -> INVALID_ARGUMENT (a video engine runs best effort only)\n", op)
			return nvml.ERROR_INVALID_ARGUMENT
		}
		debugLog("[NVML] %s -> SUCCESS (video engine already best effort)\n", op)
		return nvml.SUCCESS
	default:
		debugLog("[NVML] %s -> INVALID_ARGUMENT (unknown engine)\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
}

// vgpuSchedulerSettable answers whether the scheduler may change now: only on
// a host with MIG off and no VM running.
func (d *ConfigurableDevice) vgpuSchedulerSettable(op string) nvml.Return {
	v, ret := d.vgpuHost()
	if ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d\n", op, ret)
		return ret
	}
	if d.migPartitioned() {
		debugLog("[NVML] %s -> NOT_SUPPORTED (MIG on)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	if len(d.vgpuInstances(v.VGPU)) > 0 {
		debugLog("[NVML] %s -> NOT_SUPPORTED (vGPU instances running)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	return nvml.SUCCESS
}

// setVgpuScheduler validates a graphics-engine write on a settable GPU against
// the capabilities and records it. Best effort takes no parameters, so they
// are cleared; a zero parameter of a share policy asks for the driver default.
// The writer clamps the others into the range it reads under its lock, since
// another process may have changed the range since this one cached it.
func (d *ConfigurableDevice) setVgpuScheduler(op string, policy, avgFactor, frequency uint32) nvml.Return {
	caps, _, ret := d.vgpuScheduler()
	if ret != nvml.SUCCESS {
		return ret
	}
	name, ok := vgpuSchedulerPolicyName(policy)
	if !ok || !supportsVgpuSchedulerPolicy(caps, policy) {
		debugLog("[NVML] %s -> INVALID_ARGUMENT (policy not supported)\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	if policy == nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT {
		avgFactor, frequency = 0, 0
	}
	return recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetVgpuSchedulerState(d.PhysicalIndex(), name, avgFactor, frequency, d.BaseConfig())
	})
}

// VgpuSchedulerSettable reports why the scheduler of a GPU with this config
// cannot change to policy, or nil when it can, along with the averaging
// factor and frequency clamped into the capabilities. A writer judges it
// under its lock from the config the document resolves to, since another
// process may have turned MIG on, started instances or narrowed the
// capabilities since the caller last looked.
func (c *DeviceConfig) VgpuSchedulerSettable(policy string, avgFactor, frequencyHz uint32) (uint32, uint32, error) {
	if !c.IsVgpuHost() {
		return 0, 0, ErrNotVgpuHost
	}
	if c.MIGEnabled() {
		return 0, 0, ErrMIGOnVGPUHost
	}
	vgpu := c.Virtualization.VGPU
	if len(vgpu.Instances) > 0 {
		return 0, 0, ErrVgpuInstancesRunning
	}
	var capsCfg *VGPUSchedulerCapabilitiesConfig
	if vgpu.Scheduler != nil {
		capsCfg = vgpu.Scheduler.Capabilities
	}
	caps := vgpuSchedulerCapabilities(capsCfg)
	if !supportsVgpuSchedulerPolicy(caps, vgpuSchedulerPolicyValue(policy)) {
		return 0, 0, fmt.Errorf("%w: policy %q", ErrVgpuSchedulerUnsupported, policy)
	}
	avgFactor, frequencyHz = clampVgpuSchedulerParams(caps, avgFactor, frequencyHz)
	return avgFactor, frequencyHz, nil
}
