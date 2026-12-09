// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func adaptiveTGPDevice(t *testing.T, arch string, cfg *AdaptiveTGPConfig) *ConfigurableDevice {
	t.Helper()
	return newTestDeviceWithConfig(t, &DeviceConfig{
		Architecture: arch,
		Power:        &PowerConfig{DefaultLimitMW: 2_100_000, AdaptiveTGP: cfg},
	})
}

func boolPtr(v bool) *bool { return &v }

// NVML documents the pair for Rubin and newer, and the captured VR NVL72 tray
// declines it too, so only a Rubin profile that opts in has the feature.
func TestAdaptiveTGP_NotSupportedUnlessRubinAndOptedIn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		arch string
		cfg  *AdaptiveTGPConfig
	}{
		{"blackwell opted in", "blackwell", &AdaptiveTGPConfig{Supported: true}},
		{"hopper opted in", "hopper", &AdaptiveTGPConfig{Supported: true}},
		{"rubin without config", "rubin", nil},
		{"rubin not opted in", "rubin", &AdaptiveTGPConfig{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dev := adaptiveTGPDevice(t, tc.arch, tc.cfg)
			_, ret := dev.GetAdaptiveTgpModeInfo_v1()
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetAdaptiveTgpMode_v1(nvml.FEATURE_ENABLED))
		})
	}
}

// The shipped profile matches the capture: the tray answers NOT_SUPPORTED.
func TestVRNVL72Profile_AdaptiveTGPMatchesCapture(t *testing.T) {
	t.Parallel()
	_, ret := shippedProfileDevice(t, "vrnvl72", "").GetAdaptiveTgpModeInfo_v1()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
}

func TestGetAdaptiveTgpModeInfo_Arbitration(t *testing.T) {
	t.Parallel()
	en, dis := uint32(nvml.FEATURE_ENABLED), uint32(nvml.FEATURE_DISABLED)
	cases := []struct {
		name string
		cfg  AdaptiveTGPConfig
		want nvml.AdaptiveTgpModeInfo_v1
	}{
		{
			name: "nothing requested",
			cfg:  AdaptiveTGPConfig{Supported: true},
			want: nvml.AdaptiveTgpModeInfo_v1{FeatureAllowedByAdmin: en},
		},
		{
			name: "requested and allowed",
			cfg:  AdaptiveTGPConfig{Supported: true, Requested: "enabled", AdjustedLimitMW: 1_900_000},
			want: nvml.AdaptiveTgpModeInfo_v1{
				InBandEnableRequest: en, FeatureAllowedByAdmin: en, EnablementStatus: en, AdjustedLimitMw: 1_900_000,
			},
		},
		{
			name: "requested but the admin disallows it",
			cfg: AdaptiveTGPConfig{
				Supported: true, Requested: "enabled", AllowedByAdmin: boolPtr(false), AdjustedLimitMW: 1_900_000,
			},
			want: nvml.AdaptiveTgpModeInfo_v1{InBandEnableRequest: en, FeatureAllowedByAdmin: dis},
		},
		{
			name: "admin override enables it without a request",
			cfg:  AdaptiveTGPConfig{Supported: true, AdminOverride: true, AdjustedLimitMW: 1_900_000},
			want: nvml.AdaptiveTgpModeInfo_v1{
				FeatureAllowedByAdmin: en, AdminOverrideEnabled: en, EnablementStatus: en, AdjustedLimitMw: 1_900_000,
			},
		},
		{
			name: "enabled without an adjusted limit reports the default limit",
			cfg:  AdaptiveTGPConfig{Supported: true, Requested: "enabled"},
			want: nvml.AdaptiveTgpModeInfo_v1{
				InBandEnableRequest: en, FeatureAllowedByAdmin: en, EnablementStatus: en, AdjustedLimitMw: 2_100_000,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info, ret := adaptiveTGPDevice(t, "rubin", &tc.cfg).GetAdaptiveTgpModeInfo_v1()
			require.Equal(t, nvml.SUCCESS, ret)
			require.Equal(t, tc.want, info)
		})
	}
}

// The request is driver state, so it has to survive into a getter that reads
// the override document rather than this process's memory.
func TestSetAdaptiveTgpMode_RoundTrips(t *testing.T) {
	persistSetterWrites(t)
	dev := adaptiveTGPDevice(t, "rubin", &AdaptiveTGPConfig{Supported: true, AdjustedLimitMW: 1_900_000})

	require.Equal(t, nvml.SUCCESS, dev.SetAdaptiveTgpMode_v1(nvml.FEATURE_ENABLED))
	info, ret := dev.GetAdaptiveTgpModeInfo_v1()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), info.InBandEnableRequest)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), info.EnablementStatus)
	require.Equal(t, uint32(1_900_000), info.AdjustedLimitMw)

	require.Equal(t, nvml.SUCCESS, dev.SetAdaptiveTgpMode_v1(nvml.FEATURE_DISABLED))
	info, ret = dev.GetAdaptiveTgpModeInfo_v1()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), info.InBandEnableRequest)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), info.EnablementStatus)
	require.Zero(t, info.AdjustedLimitMw, "the adjusted limit is valid only while enabled")
}

func TestSetAdaptiveTgpMode_RejectsInvalidMode(t *testing.T) {
	persistSetterWrites(t)
	dev := adaptiveTGPDevice(t, "rubin", &AdaptiveTGPConfig{Supported: true})

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetAdaptiveTgpMode_v1(2))

	info, ret := dev.GetAdaptiveTgpModeInfo_v1()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), info.InBandEnableRequest, "a refused write must not land")
}

func TestSetAdaptiveTgpMode_DeclinesWithoutAWriter(t *testing.T) {
	dev := adaptiveTGPDevice(t, "rubin", &AdaptiveTGPConfig{Supported: true})
	require.Equal(t, nvml.ERROR_NO_PERMISSION, dev.SetAdaptiveTgpMode_v1(nvml.FEATURE_ENABLED))
}

func TestAdaptiveTGP_LostGPUReportsLost(t *testing.T) {
	t.Parallel()
	dev := newTestDeviceWithConfig(t, &DeviceConfig{
		Architecture: "rubin",
		Power:        &PowerConfig{AdaptiveTGP: &AdaptiveTGPConfig{Supported: true}},
		Failure:      &FailureInjectionConfig{Mode: FailureModeLost},
	})
	_, ret := dev.GetAdaptiveTgpModeInfo_v1()
	require.Equal(t, nvml.ERROR_GPU_IS_LOST, ret)
	require.Equal(t, nvml.ERROR_GPU_IS_LOST, dev.SetAdaptiveTgpMode_v1(nvml.FEATURE_ENABLED))
}
