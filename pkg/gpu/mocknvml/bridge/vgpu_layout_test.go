// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// The vGPU exports write these structs straight into buffers callers
// allocate from go-nvml's Go types, so a size mismatch writes past the
// caller's allocation.
func TestVgpuStructLayouts_MatchGoNvml(t *testing.T) {
	t.Parallel()
	require.Equal(t, unsafe.Sizeof(nvml.VgpuLicenseInfo{}), vgpuLicenseInfoSizeForTest(),
		"nvmlVgpuLicenseInfo_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.GridLicensableFeature{}), gridLicensableFeatureSizeForTest(),
		"nvmlGridLicensableFeature_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.GridLicensableFeatures{}), gridLicensableFeaturesSizeForTest(),
		"nvmlGridLicensableFeatures_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.FBCStats{}), fbcStatsSizeForTest(),
		"nvmlFBCStats_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuInstanceUtilizationSample{}), vgpuInstanceUtilizationSampleSizeForTest(),
		"nvmlVgpuInstanceUtilizationSample_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuInstanceUtilizationInfo_v1{}), vgpuInstanceUtilizationInfoSizeForTest(),
		"nvmlVgpuInstanceUtilizationInfo_v1_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuInstancesUtilizationInfo_v1{}), vgpuInstancesUtilizationInfoSizeForTest(),
		"nvmlVgpuInstancesUtilizationInfo_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuProcessUtilizationSample{}), vgpuProcessUtilizationSampleSizeForTest(),
		"nvmlVgpuProcessUtilizationSample_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuProcessUtilizationInfo_v1{}), vgpuProcessUtilizationInfoSizeForTest(),
		"nvmlVgpuProcessUtilizationInfo_v1_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuProcessesUtilizationInfo_v1{}), vgpuProcessesUtilizationInfoSizeForTest(),
		"nvmlVgpuProcessesUtilizationInfo_t no longer matches go-nvml — ABI drift")
	require.Equal(t, unsafe.Sizeof(nvml.VgpuTypeBar1Info_v1{}), vgpuTypeBar1InfoSizeForTest(),
		"nvmlVgpuTypeBar1Info_t no longer matches go-nvml — ABI drift")
}

// The scheduler exports write through each struct's go-nvml twin, so its size
// and the log entries' offset must agree with go-nvml's.
func TestVgpuSchedulerStructLayouts_MatchGoNvml(t *testing.T) {
	t.Parallel()
	want := map[string]uintptr{
		"nvmlVgpuSchedulerCapabilities_t":          unsafe.Sizeof(nvml.VgpuSchedulerCapabilities{}),
		"nvmlVgpuSchedulerGetState_t":              unsafe.Sizeof(nvml.VgpuSchedulerGetState{}),
		"nvmlVgpuSchedulerSetState_t":              unsafe.Sizeof(nvml.VgpuSchedulerSetState{}),
		"nvmlVgpuSchedulerLog_t":                   unsafe.Sizeof(nvml.VgpuSchedulerLog{}),
		"nvmlVgpuSchedulerLog_t.logEntries":        unsafe.Offsetof(nvml.VgpuSchedulerLog{}.LogEntries),
		"nvmlVgpuSchedulerStateInfo_t":             unsafe.Sizeof(nvml.VgpuSchedulerStateInfo{}),
		"nvmlVgpuSchedulerLogInfo_t":               unsafe.Sizeof(nvml.VgpuSchedulerLogInfo{}),
		"nvmlVgpuSchedulerState_t":                 unsafe.Sizeof(nvml.VgpuSchedulerState{}),
		"nvmlVgpuSchedulerStateInfo_v2_t":          unsafe.Sizeof(nvml.VgpuSchedulerStateInfo_v2{}),
		"nvmlVgpuSchedulerLogInfo_v2_t":            unsafe.Sizeof(nvml.VgpuSchedulerLogInfo_v2{}),
		"nvmlVgpuSchedulerLogInfo_v2_t.logEntries": unsafe.Offsetof(nvml.VgpuSchedulerLogInfo_v2{}.LogEntries),
		"nvmlVgpuSchedulerState_v2_t":              unsafe.Sizeof(nvml.VgpuSchedulerState_v2{}),
	}
	require.Equal(t, want, vgpuSchedulerLayoutsForTest(), "vGPU scheduler layout no longer matches go-nvml — ABI drift")
}

// Upstream NVML hands out vGPU instances as plain IDs. An opaque pointer
// typedef would make every instance-scoped export read a 64-bit argument the
// caller passed as 32 bits.
func TestVgpuInstanceIsAPlainID(t *testing.T) {
	t.Parallel()
	require.Equal(t, uintptr(4), vgpuInstanceSizeForTest())
}
