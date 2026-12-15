// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// schedulerHost is an idle vGPU host: no instances run, so the scheduler can
// be set.
func schedulerHost(driverVersion string) string {
	return profile(driverVersion, 1, `  virtualization:
    mode: host_vgpu
    host_vgpu_mode: sriov
    vgpu:
      types:
        - {id: 474, name: "NVIDIA A100-4C", framebuffer_mib: 4096, max_instances: 10}
`)
}

func TestVgpuSchedulerExports_RoundTripThroughTheCStructs(t *testing.T) {
	b := newBridgeEngine(t, schedulerHost(driverWithSystemEvents))
	h := b.handle(t, 0)

	caps, ret := vgpuSchedulerCapabilitiesForTest(h, true)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), caps.SupportedSchedulers[2])
	require.Equal(t, uint32(1), caps.IsArrModeSupported)

	require.Equal(t, nvml.SUCCESS, vgpuSchedulerSetV2ForTest(h, nvml.VgpuSchedulerState_v2{
		EngineId:        nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS,
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE,
		AvgFactor:       10,
		Frequency:       200,
	}))

	state, ret := vgpuSchedulerStateForTest(h)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), state.SchedulerPolicy)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_ARR_ENABLE), state.ArrMode)

	stateV2, ret := vgpuSchedulerStateV2ForTest(h, nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS), stateV2.EngineId)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_FIXED_SHARE), stateV2.SchedulerPolicy)

	var params [8]byte
	binary.NativeEndian.PutUint32(params[4:], 900)
	require.Equal(t, nvml.SUCCESS, vgpuSchedulerSetForTest(h, nvml.VgpuSchedulerSetState{
		SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE,
		EnableARRMode:   nvml.VGPU_SCHEDULER_ARR_ENABLE,
		SchedulerParams: params,
	}))
	log, ret := vgpuSchedulerLogForTest(h)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_EQUAL_SHARE), log.SchedulerPolicy)
	require.Zero(t, log.EntriesCount, "an idle host has nothing to log")

	logV2, ret := vgpuSchedulerLogV2ForTest(h, nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_ENGINE_TYPE_NVENC1), logV2.EngineId)
	require.Equal(t, uint32(nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT), logV2.SchedulerPolicy)

	_, ret = vgpuSchedulerStateV2ForTest(h, 99)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "an unknown engine")
	_, ret = vgpuSchedulerCapabilitiesForTest(h, false)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "a NULL buffer")
}

// The _v2 calls arrived with NVML 13.0, so an older driver does not export
// them, while the v1 calls still answer.
func TestVgpuSchedulerExports_V2GatedOnTheDriver(t *testing.T) {
	b := newBridgeEngine(t, schedulerHost("550.163.01"))
	h := b.handle(t, 0)

	_, ret := vgpuSchedulerStateV2ForTest(h, nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS)
	require.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = vgpuSchedulerStateForTest(h)
	require.Equal(t, nvml.SUCCESS, ret)
}

func TestVgpuSchedulerExports_NotSupportedOffAHost(t *testing.T) {
	b := newBridgeEngine(t, profile(driverWithSystemEvents, 1, ""))
	h := b.handle(t, 0)

	_, ret := vgpuSchedulerCapabilitiesForTest(h, true)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, vgpuSchedulerSetV2ForTest(h, nvml.VgpuSchedulerState_v2{
		EngineId: nvml.VGPU_SCHEDULER_ENGINE_TYPE_GRAPHICS, SchedulerPolicy: nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT,
	}))
}

// MIG-backed vGPU is not simulated, so a real GPU instance answers
// NOT_SUPPORTED once its arguments check out.
func TestGpuInstanceVgpuSchedulerExports(t *testing.T) {
	config := strings.Replace(migOffConfig, `driver_version: "550.163.01"`, `driver_version: "580.65.06"`, 1)
	device := bootMIGEngine(t, config, filepath.Join(t.TempDir(), "overrides.yaml"))
	ret, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.SUCCESS, ret)
	gi, ret := migCreateGpuInstance(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)
	_, _, ret = engine.GetEngine().GpuInstanceGetInfo(gi)
	require.Equal(t, nvml.SUCCESS, ret)

	for name, got := range gpuInstanceVgpuSchedulerForTest(gi, true) {
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, got, name)
	}
	for name, got := range gpuInstanceVgpuSchedulerForTest(gi, false) {
		if !strings.HasSuffix(name, "_v2") {
			require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, got, name+" with an unstamped struct")
		}
	}

	var notAnInstance int
	for name, got := range gpuInstanceVgpuSchedulerForTest(unsafe.Pointer(&notAnInstance), true) {
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, got, name+" with a handle that is not a GPU instance")
	}
}
