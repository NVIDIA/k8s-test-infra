// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func schedulerParams(p [8]byte) (uint32, uint32) {
	return binary.NativeEndian.Uint32(p[0:4]), binary.NativeEndian.Uint32(p[4:8])
}

func setSchedulerParams(avgFactor, frequency uint32) [8]byte {
	var p [8]byte
	binary.NativeEndian.PutUint32(p[0:4], avgFactor)
	binary.NativeEndian.PutUint32(p[4:8], frequency)
	return p
}

// idleVgpuHost is a host with no VM running, the only state in which the
// scheduler may change.
func idleVgpuHost() *VirtualizationConfig {
	v := vgpuHostVirtualization(0)
	v.VGPU.Instances = nil
	return v
}

func TestVgpuScheduler_DefaultCapabilities(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, idleVgpuHost()), 0)

	caps, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.VgpuSchedulerCapabilities{
		SupportedSchedulers: [3]uint32{
			nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT,
			nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
			nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE,
		},
		MaxTimeslice:       30_000_000,
		MinTimeslice:       1_000_000,
		IsArrModeSupported: 1,
		MaxFrequencyForARR: 960,
		MinFrequencyForARR: 63,
		MaxAvgFactorForARR: 60,
		MinAvgFactorForARR: 1,
	}, caps)
}

func TestVgpuScheduler_CapabilitiesFromProfile(t *testing.T) {
	t.Parallel()
	virt := idleVgpuHost()
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{
		Policies:    []string{vgpuSchedulerBestEffort, vgpuSchedulerFixedShare},
		FrequencyHz: &VGPUSchedulerRange{Min: 100, Max: 500},
	}}
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	caps, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, [3]uint32{nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT, nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE, 0},
		caps.SupportedSchedulers)
	require.Equal(t, uint32(100), caps.MinFrequencyForARR)
	require.Equal(t, uint32(500), caps.MaxFrequencyForARR)
	require.Equal(t, uint32(1), caps.MinAvgFactorForARR, "an omitted range keeps the driver's")
	require.Equal(t, uint32(60), caps.MaxAvgFactorForARR)
}

// An idle host runs best effort with no round-robin parameters and no
// runlist, as nvidia-smi vgpu -ss reports a GPU with no VM.
func TestVgpuScheduler_IdleHostDefaults(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, idleVgpuHost()), 0)

	state, ret := d.GetVgpuSchedulerState()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT), state.SchedulerPolicy)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_ARR_ENABLE), state.ArrMode)
	avg, ts := schedulerParams(state.SchedulerParams)
	require.Zero(t, avg)
	require.Zero(t, ts)

	log, ret := d.GetVgpuSchedulerLog()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Zero(t, log.EntriesCount)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS), log.EngineId)
}

// A share policy has no runlist to tune with no VM running, so an idle host
// reports neither its parameters nor its log.
func TestVgpuScheduler_IdleHostSharePolicy(t *testing.T) {
	t.Parallel()
	virt := idleVgpuHost()
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{
		Policy:      vgpuSchedulerEqualShare,
		AvgFactor:   20,
		FrequencyHz: 250,
		Log:         []VGPUSchedulerLogEntryConfig{{SWRunlistID: 1}},
	}
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	state, ret := d.GetVgpuSchedulerState()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE), state.SchedulerPolicy)
	avg, ts := schedulerParams(state.SchedulerParams)
	require.Zero(t, avg)
	require.Zero(t, ts)

	log, ret := d.GetVgpuSchedulerLog()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Zero(t, log.EntriesCount)
}

// With VMs running, a share policy reports the driver's averaging factor and
// the time slice of its default frequency, which doubles from eight vGPUs.
func TestVgpuScheduler_SharePolicyDefaultsWhileInstancesRun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		instances     int
		wantTimeslice uint32
	}{
		"a few vGPUs": {2, 1_000_000_000 / 480},
		"eight vGPUs": {8, 1_000_000_000 / 960},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			virt := vgpuHostVirtualization(tc.instances)
			virt.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: vgpuSchedulerEqualShare}
			d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

			state, ret := d.GetVgpuSchedulerState()
			require.Equal(t, nvml.SUCCESS, ret)
			require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE), state.SchedulerPolicy)
			avg, ts := schedulerParams(state.SchedulerParams)
			require.Equal(t, uint32(33), avg)
			require.Equal(t, tc.wantTimeslice, ts)

			v2, ret := d.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
			require.Equal(t, nvml.SUCCESS, ret)
			require.Equal(t, nvml.VgpuSchedulerStateInfo_v2{
				EngineId:        nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS,
				SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
				AvgFactor:       33,
				Timeslice:       tc.wantTimeslice,
			}, v2, "v1 and v2 report the same state")
		})
	}
}

// The driver defaults fall back into the capabilities a profile narrows.
func TestVgpuScheduler_SharePolicyDefaultsClampedToCapabilities(t *testing.T) {
	t.Parallel()
	virt := vgpuHostVirtualization(2)
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{
		Policy: vgpuSchedulerEqualShare,
		Capabilities: &VGPUSchedulerCapabilitiesConfig{
			AvgFactor:   &VGPUSchedulerRange{Min: 1, Max: 20},
			FrequencyHz: &VGPUSchedulerRange{Min: 100, Max: 300},
		},
	}
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	state, ret := d.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(20), state.AvgFactor)
	require.Equal(t, uint32(1_000_000_000/300), state.Timeslice)
}

func TestVgpuScheduler_ProfileStateAndLog(t *testing.T) {
	t.Parallel()
	virt := vgpuHostVirtualization(2)
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{
		Policy:      vgpuSchedulerFixedShare,
		AvgFactor:   20,
		FrequencyHz: 250,
		Log: []VGPUSchedulerLogEntryConfig{
			{SWRunlistID: 1, TimestampNs: 100, TimeRunTotalNs: 4_000_000, TimeRunNs: 4_000_000,
				TargetTimesliceNs: 4_000_000, CumulativePreemptionNs: 7, Weight: 5},
			{SWRunlistID: 2, TimestampNs: 200, TimeRunTotalNs: 8_000_000, TimeRunNs: 4_000_000,
				TargetTimesliceNs: 4_000_000},
		},
	}
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	log, ret := d.GetVgpuSchedulerLog()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), log.SchedulerPolicy)
	avg, ts := schedulerParams(log.SchedulerParams)
	require.Equal(t, uint32(20), avg)
	require.Equal(t, uint32(4_000_000), ts)
	require.Equal(t, uint32(2), log.EntriesCount)
	require.Equal(t, nvml.VgpuSchedulerLogEntry{
		Timestamp: 100, TimeRunTotal: 4_000_000, TimeRun: 4_000_000, SwRunlistId: 1,
		TargetTimeSlice: 4_000_000, CumulativePreemptionTime: 7,
	}, log.LogEntries[0])

	v2, ret := d.GetVgpuSchedulerLog_v2(nvml.VgpuSchedulerLogInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), v2.SchedulerPolicy)
	require.Equal(t, uint32(20), v2.AvgFactor)
	require.Equal(t, uint32(4_000_000), v2.Timeslice)
	require.Equal(t, uint32(2), v2.EntriesCount)
	require.Equal(t, uint32(5), v2.LogEntries[0].Weight)
	require.Equal(t, uint32(2), v2.LogEntries[1].SwRunlistId)
}

// The configured scheduler is the graphics engine's; the video encoders run
// best effort, with nothing to log.
func TestVgpuScheduler_V2Engines(t *testing.T) {
	t.Parallel()
	virt := vgpuHostVirtualization(2)
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: vgpuSchedulerEqualShare,
		Log: []VGPUSchedulerLogEntryConfig{{SWRunlistID: 1}}}
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	for _, engineID := range []uint32{nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC0, nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1} {
		state, ret := d.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: engineID})
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, nvml.VgpuSchedulerStateInfo_v2{EngineId: engineID, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}, state)

		log, ret := d.GetVgpuSchedulerLog_v2(nvml.VgpuSchedulerLogInfo_v2{EngineId: engineID})
		require.Equal(t, nvml.SUCCESS, ret)
		require.Zero(t, log.EntriesCount)
	}

	_, ret := d.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: 0})
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	_, ret = d.GetVgpuSchedulerLog_v2(nvml.VgpuSchedulerLogInfo_v2{EngineId: 4})
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
}

func TestVgpuScheduler_NotSupportedOffAHost(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, &VirtualizationConfig{Mode: "none"}), 0)

	_, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerState()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerLog()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerLog_v2(nvml.VgpuSchedulerLogInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}))
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}))
}

// A runtime override can turn MIG on behind a host's back; the driver then
// schedules per GPU instance and the whole-GPU calls answer NOT_SUPPORTED.
func TestVgpuScheduler_NotSupportedWithMIGOn(t *testing.T) {
	persistSetterWrites(t)
	cfg := a100MIGConfig()
	cfg.Virtualization = idleVgpuHost()
	d := newTestDeviceWithConfig(t, cfg)
	require.NoError(t, os.WriteFile(configOverrides.pathFn(),
		[]byte("devices:\n  \"0\":\n    mig:\n      mode_current: enabled\n      mode_pending: enabled\n"), 0o600))
	configOverrides.invalidateAfterLocalWrite()
	require.True(t, d.IsVgpuHost(), "reading the config applies the override")
	require.True(t, d.migPartitioned())

	_, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerState()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuSchedulerLog()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE}))
}

func TestVgpuScheduler_SetRoundTrips(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: idleVgpuHost()})

	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId:        nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS,
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE,
		AvgFactor:       10,
		Frequency:       200,
	}))
	got := d.cfg().Virtualization.VGPU.Scheduler
	require.Equal(t, &VGPUSchedulerConfig{Policy: vgpuSchedulerFixedShare, AvgFactor: 10, FrequencyHz: 200}, got)

	state, ret := d.GetVgpuSchedulerState()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), state.SchedulerPolicy)

	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		EnableARRMode:   nvml.VGPU_SCHEDULER_ARR_ENABLE,
		SchedulerParams: setSchedulerParams(0, 900),
	}))
	require.Equal(t, &VGPUSchedulerConfig{Policy: vgpuSchedulerEqualShare, FrequencyHz: 900},
		d.cfg().Virtualization.VGPU.Scheduler, "a zero parameter asks for the default")

	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT,
		SchedulerParams: setSchedulerParams(5, 100),
	}))
	require.Equal(t, &VGPUSchedulerConfig{Policy: vgpuSchedulerBestEffort},
		d.cfg().Virtualization.VGPU.Scheduler, "best effort takes no parameters")
}

// The state is written to the override document, so another process sharing
// it reads the new scheduler back.
func TestVgpuScheduler_SetIsSeenByAnotherProcess(t *testing.T) {
	persistSetterWrites(t)
	cfg := &DeviceConfig{Virtualization: idleVgpuHost()}
	writer := newTestDeviceWithConfig(t, cfg)
	reader := newTestDeviceWithConfig(t, cfg)

	require.Equal(t, nvml.SUCCESS, writer.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
	}))

	data, err := os.ReadFile(configOverrides.pathFn())
	require.NoError(t, err)
	require.Contains(t, string(data), "equal_share")
	state, ret := reader.GetVgpuSchedulerState_v2(nvml.VgpuSchedulerStateInfo_v2{EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS})
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE), state.SchedulerPolicy)
}

func TestVgpuScheduler_SetValidatesAgainstCapabilities(t *testing.T) {
	persistSetterWrites(t)
	virt := idleVgpuHost()
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{
		Policies: []string{vgpuSchedulerBestEffort, vgpuSchedulerEqualShare},
	}}
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: virt})

	for name, state := range map[string]nvml.VgpuSchedulerState_v2{
		"unknown policy":      {SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_UNKNOWN},
		"out-of-range policy": {SchedulerPolicy: 7},
		"unsupported policy":  {SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE},
	} {
		state.EngineId = nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState_v2(&state), name)
	}
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: 9, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}), "unknown engine")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC0, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE}),
		"a video engine runs best effort only")
	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		EnableARRMode:   nvml.VGPU_SCHEDULER_ARR_DISABLE,
		SchedulerParams: setSchedulerParams(2_000_000, 0),
	}), "ARR cannot be disabled")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState(nil))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState_v2(nil))

	_, err := os.Stat(configOverrides.pathFn())
	require.ErrorIs(t, err, os.ErrNotExist, "a refused write leaves the document alone")
}

// As nvidia-smi vgpu set-scheduler-state documents, the driver raises a
// parameter below its range to the minimum and caps one above it at the
// maximum rather than refuse it.
func TestVgpuScheduler_SetClampsParamsToCapabilities(t *testing.T) {
	for name, tc := range map[string]struct {
		avgFactor, frequency         uint32
		wantAvgFactor, wantFrequency uint32
	}{
		"avg factor too large": {61, 0, 60, 0},
		"frequency too low":    {0, 62, 0, 63},
		"both too large":       {99, 2000, 60, 960},
	} {
		t.Run(name, func(t *testing.T) {
			persistSetterWrites(t)
			d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: idleVgpuHost()})

			require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
				SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
				EnableARRMode:   nvml.VGPU_SCHEDULER_ARR_ENABLE,
				SchedulerParams: setSchedulerParams(tc.avgFactor, tc.frequency),
			}))
			require.Equal(t, &VGPUSchedulerConfig{
				Policy: vgpuSchedulerEqualShare, AvgFactor: tc.wantAvgFactor, FrequencyHz: tc.wantFrequency,
			}, d.cfg().Virtualization.VGPU.Scheduler)
		})
	}
}

// A GPU that cannot change its scheduler says so before the arguments are
// looked at, so v1 and v2 agree off a host.
func TestVgpuScheduler_SetChecksSettableBeforeArguments(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, &VirtualizationConfig{Mode: "none"}), 0)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		EnableARRMode:   nvml.VGPU_SCHEDULER_ARR_DISABLE,
	}), "ARR off")
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: 9, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}), "unknown engine")
}

// The driver changes the scheduler only while no VM runs on the GPU.
func TestVgpuScheduler_SetRefusedWhileInstancesRun(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: vgpuHostVirtualization(1)})

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE}))
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState(&nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE}))
	for _, engineID := range []uint32{nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC0, nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1} {
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
			EngineId: engineID, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}),
			"a video engine changes nothing, but is still refused while instances run")
	}
}

// Another process can start a VM after this one last read the document. The
// write judges the instances from the document under its lock, so it still
// refuses.
func TestVgpuScheduler_SetRefusedWhenAnotherProcessStartedInstances(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: idleVgpuHost()})
	require.True(t, d.IsVgpuHost())

	path := configOverrides.pathFn()
	doc := "devices:\n  \"0\":\n    virtualization:\n      vgpu:\n        instances:\n          - type: \"NVIDIA A100-4C\"\n"
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "scheduler")
}

// Another process can narrow the capabilities after this one last read the
// document. The write judges the state against the capabilities the document
// holds under its lock, so it refuses a policy the GPU no longer offers and
// clamps a parameter into the narrowed range.
func TestVgpuScheduler_SetJudgedAgainstCapabilitiesAnotherProcessNarrowed(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: idleVgpuHost()})
	caps, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Contains(t, caps.SupportedSchedulers, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE),
		"this process caches the default capabilities")

	path := configOverrides.pathFn()
	doc := "devices:\n  \"0\":\n    virtualization:\n      vgpu:\n        scheduler:\n" +
		"          capabilities:\n            policies: [best_effort, equal_share]\n" +
		"            frequency_hz: {min: 100, max: 200}\n"
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "policy:", "a refused write records nothing")

	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		Frequency: 900}))
	require.Equal(t, uint32(200), d.cfg().Virtualization.VGPU.Scheduler.FrequencyHz)
}

// Another process can also widen the capabilities after this one last read
// the document. The request reaches the write unclamped, so it is clamped
// only against the range the document holds under the lock.
func TestVgpuScheduler_SetJudgedAgainstCapabilitiesAnotherProcessWidened(t *testing.T) {
	persistSetterWrites(t)
	virt := idleVgpuHost()
	virt.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{
		FrequencyHz: &VGPUSchedulerRange{Min: 100, Max: 200},
	}}
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: virt})
	caps, ret := d.GetVgpuSchedulerCapabilities()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(200), caps.MaxFrequencyForARR, "this process caches the narrow range")

	path := configOverrides.pathFn()
	doc := "devices:\n  \"0\":\n    virtualization:\n      vgpu:\n        scheduler:\n" +
		"          capabilities:\n            frequency_hz: {min: 100, max: 960}\n"
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))

	require.Equal(t, nvml.SUCCESS, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		Frequency: 900}))
	require.Equal(t, uint32(900), d.cfg().Virtualization.VGPU.Scheduler.FrequencyHz)
}

func TestVgpuScheduler_SetTicksFailureInjection(t *testing.T) {
	t.Parallel()
	e := newVgpuEngineWithFailure(t, 1, idleVgpuHost(),
		&FailureInjectionConfig{Mode: FailureModeLost, AfterCalls: 1})
	d := vgpuDevice(t, e, 0)

	for range 3 {
		_, ret := d.GetVgpuSchedulerCapabilities()
		require.Equal(t, nvml.SUCCESS, ret, "getters do not advance the counter")
		_, ret = d.GetVgpuSchedulerState()
		require.Equal(t, nvml.SUCCESS, ret)
		_, ret = d.GetVgpuSchedulerLog()
		require.Equal(t, nvml.SUCCESS, ret)
	}
	require.Equal(t, nvml.ERROR_GPU_IS_LOST, d.SetVgpuSchedulerState_v2(&nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT}))
}
