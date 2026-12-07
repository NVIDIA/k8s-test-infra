// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFieldAvailable_PowerSmoothingNeedsDriver570(t *testing.T) {
	t.Parallel()
	for _, id := range []uint32{fiPwrSmoothingEnabled, fiPwrSmoothingProfilePercentTMPFloor,
		fiPwrSmoothingAdminOverrideRampDownHyst} {
		require.False(t, FieldAvailable(id, "550.163.01"), "field %d on 550", id)
		require.True(t, FieldAvailable(id, "570.0"), "field %d on 570", id)
		require.True(t, FieldAvailable(id, "580.65.06"), "field %d on 580", id)
	}
	require.True(t, FieldAvailable(fiPwrSmoothingEnabled-1, "550.163.01"),
		"a field outside the power smoothing range keeps its availability")
}

func TestFieldAvailable_BankRemapperNeedsDriver615(t *testing.T) {
	t.Parallel()
	for id := uint32(fiActiveBankRemappings); id <= fiPendingBankRemapping; id++ {
		require.False(t, FieldAvailable(id, "580.95.05"), "field %d on 580", id)
		require.True(t, FieldAvailable(id, "615.71.09"), "field %d on 615", id)
	}
	require.True(t, FieldAvailable(fiActiveBankRemappings-1, "580.95.05"),
		"a field outside the bank remapper range keeps its availability")
}

func TestCompareDriverVersions(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want int // -1, 0, 1
	}{
		// Equal versions
		{"equal full", "550.163.01", "550.163.01", 0},
		{"equal major only", "550", "550", 0},
		{"equal major.minor", "550.163", "550.163", 0},

		// Major version differences
		{"major less", "550.163.01", "560.28.03", -1},
		{"major greater", "560.28.03", "550.163.01", 1},

		// Minor version differences
		{"minor less", "550.100.01", "550.163.01", -1},
		{"minor greater", "550.163.01", "550.100.01", 1},

		// Patch version differences
		{"patch less", "550.163.01", "550.163.02", -1},
		{"patch greater", "550.163.02", "550.163.01", 1},

		// Mixed formats (major-only vs full)
		{"major-only vs full equal major", "550", "550.163.01", -1},
		{"full vs major-only equal major", "550.163.01", "550", 1},
		{"major-only vs major.minor", "550", "550.0", 0},

		// Edge cases
		{"leading zeros in patch", "550.163.01", "550.163.1", 0},
		{"zero patch", "550.163.0", "550.163", 0},

		// Boundary versions from NVML data
		{"331 vs 470", "331.0", "470.0", -1},
		{"510 vs 535", "510.0", "535.0", -1},
		{"535 vs 560", "535.0", "560.0", -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CompareDriverVersions(tt.a, tt.b)
			require.Equal(t, tt.want, got, "CompareDriverVersions(%q, %q)", tt.a, tt.b)
		})
	}
}

func TestFunctionAvailable(t *testing.T) {
	tests := []struct {
		name          string
		driverVersion string
		funcName      string
		want          bool
	}{
		// Function added in 470.x, configured at 550.x -> available
		{"available after added", "550.163.01", "nvmlDeviceGetArchitecture", true},

		// Function added in 560.x, configured at 550.x -> NOT available
		{"not available before added", "550.163.01", "nvmlDeviceGetPlatformInfo", false},

		// Function added in 510.x, configured at 510.x -> available (exact match)
		{"available at exact version", "510.0", "nvmlDeviceGetMemoryInfo_v2", true},

		// Function added in 510.x, configured at 470.x -> NOT available
		{"not available before version", "470.0", "nvmlDeviceGetMemoryInfo_v2", false},

		// Unknown function -> defaults to available (backwards compat)
		{"unknown function available", "550.163.01", "nvmlSomeUnknownFunction", true},

		// Very old driver, basic functions still available
		{"basic function on old driver", "331.0", "nvmlInit_v2", true},

		// Function added in 535.x
		{"gpm not available on 510", "510.0", "nvmlGpmQueryDeviceSupport", false},
		{"gpm available on 535", "535.0", "nvmlGpmQueryDeviceSupport", true},
		{"gpm available on 560", "560.0", "nvmlGpmQueryDeviceSupport", true},
		{"gpm mig sample not available on 530", "530.30.02", "nvmlGpmMigSampleGet", false},
		{"gpm mig sample available on 535", "535.0", "nvmlGpmMigSampleGet", true},
		{"gpm streaming not available on 550", "550.163.01", "nvmlGpmQueryIfStreamingEnabled", false},
		{"gpm streaming available on 555", "555.0", "nvmlGpmQueryIfStreamingEnabled", true},

		// Confidential Compute arrived with Hopper CC in 525.x, so a profile on
		// an older driver must miss the symbol rather than answer for it.
		{"cc memsize not available on 470", "470.0", "nvmlDeviceGetConfComputeMemSizeInfo", false},
		{"cc memsize available on 525", "525.0", "nvmlDeviceGetConfComputeMemSizeInfo", true},
		{"cc protected usage not available on 470", "470.0", "nvmlDeviceGetConfComputeProtectedMemoryUsage", false},
		{"cc protected usage available on 580", "580.173.02", "nvmlDeviceGetConfComputeProtectedMemoryUsage", true},

		// The v4 fabric struct is newer than every 580 driver, so a consumer
		// on one must fall back to nvmlDeviceGetGpuFabricInfoV.
		{"fabric info v4 not available on 580", "580.65.06", "nvmlDeviceGetGpuFabricInfo_v4", false},
		{"fabric info v4 available on 615", "615.71.09", "nvmlDeviceGetGpuFabricInfo_v4", true},

		// The rest of the CC surface arrived with the NVML 12.2 header (driver
		// 535); settings and key rotation with 12.4 (driver 550).
		{"nvmlSystemGetConfComputeCapabilities not available on 530", "530.30.02", "nvmlSystemGetConfComputeCapabilities", false},
		{"nvmlSystemGetConfComputeCapabilities available on 535", "535.0", "nvmlSystemGetConfComputeCapabilities", true},
		{"nvmlSystemGetConfComputeState not available on 530", "530.30.02", "nvmlSystemGetConfComputeState", false},
		{"nvmlSystemGetConfComputeState available on 535", "535.0", "nvmlSystemGetConfComputeState", true},
		{"nvmlSystemGetConfComputeGpusReadyState not available on 530", "530.30.02", "nvmlSystemGetConfComputeGpusReadyState", false},
		{"nvmlSystemGetConfComputeGpusReadyState available on 535", "535.0", "nvmlSystemGetConfComputeGpusReadyState", true},
		{"nvmlSystemSetConfComputeGpusReadyState not available on 530", "530.30.02", "nvmlSystemSetConfComputeGpusReadyState", false},
		{"nvmlSystemSetConfComputeGpusReadyState available on 535", "535.0", "nvmlSystemSetConfComputeGpusReadyState", true},
		{"nvmlDeviceGetConfComputeGpuCertificate not available on 530", "530.30.02", "nvmlDeviceGetConfComputeGpuCertificate", false},
		{"nvmlDeviceGetConfComputeGpuCertificate available on 535", "535.0", "nvmlDeviceGetConfComputeGpuCertificate", true},
		{"nvmlDeviceGetConfComputeGpuAttestationReport not available on 530", "530.30.02", "nvmlDeviceGetConfComputeGpuAttestationReport", false},
		{"nvmlDeviceGetConfComputeGpuAttestationReport available on 535", "535.0", "nvmlDeviceGetConfComputeGpuAttestationReport", true},
		{"nvmlDeviceSetConfComputeUnprotectedMemSize not available on 530", "530.30.02", "nvmlDeviceSetConfComputeUnprotectedMemSize", false},
		{"nvmlDeviceSetConfComputeUnprotectedMemSize available on 535", "535.0", "nvmlDeviceSetConfComputeUnprotectedMemSize", true},
		{"nvmlSystemGetConfComputeSettings not available on 545", "545.29.06", "nvmlSystemGetConfComputeSettings", false},
		{"nvmlSystemGetConfComputeSettings available on 550", "550.0", "nvmlSystemGetConfComputeSettings", true},
		{"nvmlSystemGetConfComputeKeyRotationThresholdInfo not available on 545", "545.29.06", "nvmlSystemGetConfComputeKeyRotationThresholdInfo", false},
		{"nvmlSystemGetConfComputeKeyRotationThresholdInfo available on 550", "550.0", "nvmlSystemGetConfComputeKeyRotationThresholdInfo", true},
		{"nvmlSystemSetConfComputeKeyRotationThresholdInfo not available on 545", "545.29.06", "nvmlSystemSetConfComputeKeyRotationThresholdInfo", false},
		{"nvmlSystemSetConfComputeKeyRotationThresholdInfo available on 550", "550.0", "nvmlSystemSetConfComputeKeyRotationThresholdInfo", true},
		{"bank remapper not available on 580", "580.95.05", "nvmlDeviceGetBankRemapperStatus_v1", false},
		{"bank remapper available on 615", "615.71.09", "nvmlDeviceGetBankRemapperStatus_v1", true},

		{"adaptive tgp not available on 580", "580.95.05", "nvmlDeviceGetAdaptiveTgpModeInfo_v1", false},
		{"adaptive tgp setter not available on 580", "580.95.05", "nvmlDeviceSetAdaptiveTgpMode_v1", false},
		{"adaptive tgp available on 615", "615.71.09", "nvmlDeviceGetAdaptiveTgpModeInfo_v1", true},
		{"adaptive tgp setter available on 615", "615.71.09", "nvmlDeviceSetAdaptiveTgpMode_v1", true},

		// 610 is the last branch whose library lacks the symbol, so the gate
		// must sit above it rather than at the r600 header boundary.
		{"perf metric samples not available on 610", "610.57.04", "nvmlDevicePerfMetricsGetSamples_v1", false},
		{"perf metric samples available on 615", "615.71.09", "nvmlDevicePerfMetricsGetSamples_v1", true},

		// A consumer on a 580 driver must stay on nvmlEventSetWait_v2.
		{"event wait v3 not available on 580", "580.95.05", "nvmlEventSetWait_v3", false},
		{"event wait v3 available on 615", "615.71.09", "nvmlEventSetWait_v3", true},
		{"operational event registration not available on 580", "580.95.05", "nvmlEventSetRegisterGpuOperationalEvents_v1", false},
		{"operational event registration available on 615", "615.71.09", "nvmlEventSetRegisterGpuOperationalEvents_v1", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FunctionAvailable(tt.funcName, tt.driverVersion)
			require.Equal(t, tt.want, got, "FunctionAvailable(%q, %q)", tt.funcName, tt.driverVersion)
		})
	}
}

func TestFunctionRegistry_Coverage(t *testing.T) {
	// Verify that expected functions exist in the registry
	expectedFunctions := []string{
		"nvmlInit_v2",
		"nvmlDeviceGetCount_v2",
		"nvmlDeviceGetHandleByIndex_v2",
		"nvmlDeviceGetMemoryInfo_v2",
		"nvmlDeviceGetArchitecture",
		"nvmlDeviceGetComputeRunningProcesses_v3",
		"nvmlDeviceGetGraphicsRunningProcesses_v3",
		"nvmlDeviceGetGpuMaxPcieLinkGeneration",
		"nvmlDeviceGetRemappedRows",
		"nvmlDeviceGetRemappedRows_v2",
		"nvmlDeviceGetGspFirmwareMode",
		"nvmlGpmQueryDeviceSupport",
		"nvmlGpmQueryIfStreamingEnabled",
		"nvmlGpmSetStreamingEnabled",
		"nvmlDeviceGetPlatformInfo",
		"nvmlDeviceGetVgpuSchedulerLog_v2",
		"nvmlDeviceGetVgpuSchedulerState_v2",
		"nvmlDeviceSetVgpuSchedulerState_v2",
		"nvmlDeviceVgpuForceGspUnload",
		"nvmlGpuInstanceGetVgpuSchedulerLog_v2",
		"nvmlGpuInstanceGetVgpuSchedulerState_v2",
		"nvmlGpuInstanceSetVgpuSchedulerState_v2",
	}

	registry := GetFunctionRegistry()
	for _, name := range expectedFunctions {
		_, ok := registry[name]
		require.True(t, ok, "expected function %q not found in registry", name)
	}
}

// TestFunctionAvailable_NvlinkBwMode pins the registry entries for the NVLink
// bandwidth-mode family. Without an entry, FunctionAvailable defaults to
// "available" for every driver version, which would have an ancient driver
// claim a Blackwell-era symbol.
func TestFunctionAvailable_NvlinkBwMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		funcName      string
		driverVersion string
		want          bool
	}{
		{"nvmlDeviceGetNvlinkBwMode", "570.0", true},
		{"nvmlDeviceGetNvlinkBwMode", "560.0", false},
		{"nvmlDeviceSetNvlinkBwMode", "580.65", true},
		{"nvmlDeviceSetNvlinkBwMode", "535.0", false},
		{"nvmlDeviceGetNvlinkSupportedBwModes", "570.0", true},
		{"nvmlSystemGetNvlinkBwMode", "535.0", true},
		{"nvmlSystemGetNvlinkBwMode", "525.0", false},
		{"nvmlSystemSetNvlinkBwMode", "535.0", true},
		{"nvmlDeviceSetNvLinkDeviceLowPowerThreshold", "525.0", true},
		{"nvmlDeviceSetNvLinkDeviceLowPowerThreshold", "510.0", false},
		{"nvmlDeviceGetNvLinkInfo", "580.0", true},
		{"nvmlDeviceGetNvLinkInfo", "570.0", false},
		{"nvmlDeviceGetNvLinkTelemetrySamples_v1", "600.0", true},
		{"nvmlDeviceGetNvLinkTelemetrySamples_v1", "580.65.06", false},
		{"nvmlDeviceSetNvlinkBwModeAsync_v1", "600.0", true},
		{"nvmlDeviceSetNvlinkBwModeAsync_v1", "580.65.06", false},
	}
	for _, tt := range cases {
		t.Run(tt.funcName+"@"+tt.driverVersion, func(t *testing.T) {
			t.Parallel()
			got := FunctionAvailable(tt.funcName, tt.driverVersion)
			require.Equal(t, tt.want, got, "FunctionAvailable(%q, %q)", tt.funcName, tt.driverVersion)
		})
	}
}
