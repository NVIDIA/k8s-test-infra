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

package mockctl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

func TestParseSet_TypesAndNesting(t *testing.T) {
	m, err := ParseSet([]string{"ecc.mode_current=disabled", "failure.after_calls=1", "failure.mode=lost"})
	require.NoError(t, err)
	ecc := m["ecc"].(map[string]any)
	require.Equal(t, "disabled", ecc["mode_current"])
	fail := m["failure"].(map[string]any)
	require.Contains(t, []any{float64(1), 1}, fail["after_calls"], "after_calls should parse numeric")
}

func TestDocFail_SetsFailureForIndex(t *testing.T) {
	d := &Doc{}
	require.NoError(t, d.Fail(Target{Index: 2}, "ecc_uncorrectable", 1, 79))
	f := d.Devices["2"]["failure"].(map[string]any)
	require.Equal(t, "ecc_uncorrectable", f["mode"])
}

func TestDocFail_RejectsBadMode(t *testing.T) {
	require.Error(t, (&Doc{}).Fail(Target{All: true}, "banana", 0, 0), "expected invalid mode error")
}

func TestDocFail_IsAuthoritative(t *testing.T) {
	d := &Doc{}
	require.NoError(t, d.Fail(Target{Index: 0}, "ecc_uncorrectable", 1, 79))
	// Re-failing with a different mode and no xid must replace the whole
	// failure block, not deep-merge, so the stale xid/after_calls are gone.
	require.NoError(t, d.Fail(Target{Index: 0}, "lost", 0, 0))
	f := d.Devices["0"]["failure"].(map[string]any)
	require.Equal(t, "lost", f["mode"])
	require.NotContains(t, f, "xid", "stale xid should be cleared")
	require.NotContains(t, f, "after_calls", "stale after_calls should be cleared")
}

func TestReset_All(t *testing.T) {
	d := &Doc{All: map[string]any{"x": 1}, Devices: map[string]map[string]any{"0": {"y": 2}}}
	d.Reset(Target{All: true})
	require.Nil(t, d.All)
	require.Empty(t, d.Devices)
}

func TestValidate_RejectsUnknownField(t *testing.T) {
	require.Error(t, Validate(&engine.DeviceConfig{}, map[string]any{"nope": 1}), "expected validation error")
}

func TestTemperaturePatch_MergesStaticAndDynamic(t *testing.T) {
	base := &engine.DeviceConfig{
		Thermal: &engine.ThermalConfig{TemperatureGPU_C: 40, ShutdownThreshold_C: 95},
		DynamicMetrics: &engine.DynamicMetricsConfig{
			Temperature: &engine.DynamicTemperatureConfig{BaseC: 55, RampC: 10, VarianceC: 3},
		},
	}
	patch := TemperaturePatch(85)
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, 85, merged.Thermal.TemperatureGPU_C)
	// Shutdown threshold from the base must survive the merge.
	require.Equal(t, 95, merged.Thermal.ShutdownThreshold_C, "base shutdown threshold preserved")
	dt := merged.DynamicMetrics.Temperature
	require.Equal(t, 85, dt.BaseC)
	require.Zero(t, dt.RampC)
	require.Zero(t, dt.VarianceC)
}

func TestPowerPatch_MergesStaticAndDynamic(t *testing.T) {
	base := &engine.DeviceConfig{
		Power: &engine.PowerConfig{CurrentDrawMW: 100000, MinLimitMW: 50000, MaxLimitMW: 700000},
		DynamicMetrics: &engine.DynamicMetricsConfig{
			Power: &engine.DynamicPowerConfig{BaseMW: 120000, VarianceMW: 20000},
		},
	}
	patch := PowerPatch(350000)
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, uint32(350000), merged.Power.CurrentDrawMW)
	require.Equal(t, uint32(700000), merged.Power.MaxLimitMW, "base max limit preserved")
	dp := merged.DynamicMetrics.Power
	require.Equal(t, uint32(350000), dp.BaseMW)
	require.Zero(t, dp.VarianceMW)
}

func TestFanPatch_ForcesCountAndStringSpeed(t *testing.T) {
	// Liquid-cooled base (count 0) must be forced to a visible fan.
	patch := FanPatch(60, 0)
	fan := patch["fan"].(map[string]any)
	require.Equal(t, 1, fan["count"], "count forced from 0")
	require.Equal(t, "60", fan["speed_percent"])

	// A larger baseline fan count is preserved.
	require.Equal(t, 3, FanPatch(30, 3)["fan"].(map[string]any)["count"], "baseline count preserved")

	base := &engine.DeviceConfig{Fan: &engine.FanConfig{Count: 0, SpeedPercent: "N/A"}}
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, 1, merged.Fan.Count)
	require.Equal(t, "60", merged.Fan.SpeedPercent)
}

func TestUtilizationPatch_PinsStaticAndDisablesDynamic(t *testing.T) {
	base := &engine.DeviceConfig{
		Utilization: &engine.UtilizationConfig{GPU: 10, Memory: 5},
		DynamicMetrics: &engine.DynamicMetricsConfig{
			Utilization: &engine.DynamicUtilizationConfig{Pattern: "busy", GPUMax: 90},
		},
	}
	patch := UtilizationPatch(90)
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, uint32(90), merged.Utilization.GPU)
	require.Equal(t, uint32(90), merged.Utilization.Memory)
	require.Nil(t, merged.DynamicMetrics.Utilization, "dynamic utilization should be disabled")
}

func TestUtilizationPatch_ZeroIsDeterministic(t *testing.T) {
	// 0% must not fall through the simulator's min==max==0 "unbounded" rule.
	base := &engine.DeviceConfig{
		Utilization: &engine.UtilizationConfig{GPU: 50},
		DynamicMetrics: &engine.DynamicMetricsConfig{
			Utilization: &engine.DynamicUtilizationConfig{Pattern: "steady", GPUMin: 20, GPUMax: 80},
		},
	}
	merged, err := engine.MergeDeviceConfig(base, UtilizationPatch(0))
	require.NoError(t, err)
	require.Zero(t, merged.Utilization.GPU)
	require.Nil(t, merged.DynamicMetrics.Utilization)
}

func TestClocksPatch_PinsSMAndGraphics(t *testing.T) {
	base := &engine.DeviceConfig{
		Clocks: &engine.ClocksConfig{GraphicsCurrent: 300, SMCurrent: 300, MemoryCurrent: 1200},
	}
	patch := ClocksPatch(1980)
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, uint32(1980), merged.Clocks.GraphicsCurrent)
	require.Equal(t, uint32(1980), merged.Clocks.SMCurrent)
	require.Equal(t, uint32(1200), merged.Clocks.MemoryCurrent, "base memory clock preserved")
}

func TestPStatePatch_FormatsPState(t *testing.T) {
	patch := PStatePatch(8)
	require.Equal(t, "P8", patch["performance_state"])
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, PStatePatch(12))
	require.NoError(t, err)
	require.Equal(t, "P12", merged.PerformanceState)
}

func TestNVLinkErrorPatch_MergesRateAndLinks(t *testing.T) {
	patch := NVLinkErrorPatch(250, []int{0, 3, 7})
	require.NoError(t, Validate(&engine.DeviceConfig{}, patch))
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, patch)
	require.NoError(t, err)
	require.NotNil(t, merged.NVLinkError)
	require.InDelta(t, float64(250), merged.NVLinkError.Rate, 1e-9)
	require.Equal(t, []int{0, 3, 7}, merged.NVLinkError.Links)
}

func TestNVLinkErrorPatch_NoLinksOmitsFilter(t *testing.T) {
	patch := NVLinkErrorPatch(100, nil)
	block, ok := patch["nvlink_error"].(map[string]any)
	require.True(t, ok)
	_, hasLinks := block["links"]
	require.False(t, hasLinks, "empty links must be omitted so injection targets all active links")
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, patch)
	require.NoError(t, err)
	require.Nil(t, merged.NVLinkError.Links)
}

func TestNVLinkErrorPatch_ZeroRateHeals(t *testing.T) {
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, NVLinkErrorPatch(0, nil))
	require.NoError(t, err)
	require.NotNil(t, merged.NVLinkError)
	require.InDelta(t, float64(0), merged.NVLinkError.Rate, 1e-9, "rate 0 is the healthy/no-injection value")
}

func TestSramECCPatch_InjectsCountsAndSource(t *testing.T) {
	patch, err := SramECCPatch(5, "secded", "sm", true)
	require.NoError(t, err)
	require.NoError(t, Validate(&engine.DeviceConfig{}, patch))

	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, patch)
	require.NoError(t, err)
	sram := merged.ECC.SRAM
	require.NotNil(t, sram)
	require.Equal(t, uint64(5), sram.Volatile.UncorrectableSECDED)
	require.Equal(t, uint64(5), sram.Aggregate.UncorrectableSECDED)
	require.Zero(t, sram.Aggregate.UncorrectableParity, "only the requested error type is injected")
	require.Equal(t, uint64(5), sram.UncorrectableSources.SM, "the breakdown must attribute the errors to --source")
	require.Zero(t, sram.UncorrectableSources.L2)
	require.True(t, sram.ThresholdExceeded)
}

// TestSramECCPatch_PreservesEccMode guards the trap in patching a nested block:
// clobbering ecc wholesale would turn ECC off, and an ECC-off GPU reports no
// SRAM counters at all — the injection would silently undo itself.
func TestSramECCPatch_PreservesEccMode(t *testing.T) {
	base := &engine.DeviceConfig{
		ECC: &engine.ECCConfig{ModeCurrent: "enabled", ModePending: "enabled"},
	}
	patch, err := SramECCPatch(3, "parity", "l2", false)
	require.NoError(t, err)

	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Equal(t, "enabled", merged.ECC.ModeCurrent)
	require.Equal(t, uint64(3), merged.ECC.SRAM.Aggregate.UncorrectableParity)
	require.Equal(t, uint64(3), merged.ECC.SRAM.UncorrectableSources.L2)
}

func TestSramECCPatch_ZeroCountHeals(t *testing.T) {
	base := &engine.DeviceConfig{
		ECC: &engine.ECCConfig{
			ModeCurrent: "enabled",
			SRAM: &engine.ECCSramConfig{
				Aggregate:            &engine.ECCSramCountsConfig{UncorrectableSECDED: 9},
				UncorrectableSources: &engine.ECCSramSourcesConfig{SM: 9},
				ThresholdExceeded:    true,
			},
		},
	}
	patch, err := SramECCPatch(0, "secded", "", false)
	require.NoError(t, err)

	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.Zero(t, merged.ECC.SRAM.Aggregate.UncorrectableSECDED, "count 0 is the healthy value")
	require.Zero(t, merged.ECC.SRAM.UncorrectableSources.SM, "healing must clear the source breakdown too")
	require.False(t, merged.ECC.SRAM.ThresholdExceeded, "healing must clear the threshold flag")
}

func TestSramECCPatch_Errors(t *testing.T) {
	_, err := SramECCPatch(1, "banana", "", false)
	require.Error(t, err, "expected error for unknown error type")
	_, err = SramECCPatch(1, "secded", "banana", false)
	require.Error(t, err, "expected error for unknown source")
	_, err = SramECCPatch(1, "correctable", "sm", false)
	require.Error(t, err, "the source breakdown only covers uncorrectable errors")
}

func TestThrottlePatch_AuthoritativeFlags(t *testing.T) {
	patch, err := ThrottlePatch([]string{"thermal"})
	require.NoError(t, err)
	base := &engine.DeviceConfig{
		ClocksThrottleReasons: &engine.ClocksThrottleReasonsConfig{SWPowerCap: true},
	}
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	ctr := merged.ClocksThrottleReasons
	require.True(t, ctr.HWThermalSlowdown, "hw_thermal_slowdown should be true")
	// Authoritative: a previously-set reason must be cleared.
	require.False(t, ctr.SWPowerCap, "sw_power_cap should be cleared by authoritative patch")
}

func TestThrottlePatch_NoneClearsAll(t *testing.T) {
	patch, err := ThrottlePatch([]string{"none"})
	require.NoError(t, err)
	merged, err := engine.MergeDeviceConfig(
		&engine.DeviceConfig{ClocksThrottleReasons: &engine.ClocksThrottleReasonsConfig{HWSlowdown: true}},
		patch,
	)
	require.NoError(t, err)
	require.False(t, merged.ClocksThrottleReasons.HWSlowdown, "none should clear all reasons")
}

func TestThrottlePatch_Errors(t *testing.T) {
	_, err := ThrottlePatch(nil)
	require.Error(t, err, "expected error for no reasons")
	_, err = ThrottlePatch([]string{"banana"})
	require.Error(t, err, "expected error for unknown reason")
	_, err = ThrottlePatch([]string{"none", "thermal"})
	require.Error(t, err, "expected error combining none with other reasons")
}

func TestFabricHealthPatch_InjectsOneCondition(t *testing.T) {
	patch, err := FabricHealthPatch([]string{"route_unhealthy"})
	require.NoError(t, err)
	base := &engine.DeviceConfig{Fabric: &engine.FabricConfig{CliqueID: 4, State: "auto"}}
	require.NoError(t, Validate(base, patch))
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)

	require.NotNil(t, merged.Fabric.Health)
	require.True(t, merged.Fabric.Health.RouteUnhealthy, "route_unhealthy")
	require.False(t, merged.Fabric.Health.RouteRecovery, "neighbouring conditions must stay healthy")
	require.False(t, merged.Fabric.Health.DegradedBandwidth, "neighbouring conditions must stay healthy")
	// Fabric identity is a separate concern and must survive the patch.
	require.Equal(t, uint32(4), merged.Fabric.CliqueID, "clique")
	require.Equal(t, "auto", merged.Fabric.State, "state")
}

// TestFabricHealthPatch_Authoritative pins the same replace-not-accumulate
// contract the throttle command has: a second invocation must describe the
// whole health state, not add to it.
func TestFabricHealthPatch_Authoritative(t *testing.T) {
	patch, err := FabricHealthPatch([]string{"degraded_bandwidth"})
	require.NoError(t, err)
	base := &engine.DeviceConfig{Fabric: &engine.FabricConfig{
		Health: &engine.FabricHealthConfig{RouteUnhealthy: true, IncorrectConfiguration: "no_partition"},
	}}
	merged, err := engine.MergeDeviceConfig(base, patch)
	require.NoError(t, err)
	require.True(t, merged.Fabric.Health.DegradedBandwidth, "degraded_bandwidth")
	require.False(t, merged.Fabric.Health.RouteUnhealthy, "a stale condition must be cleared")
	require.Equal(t, "none", merged.Fabric.Health.IncorrectConfiguration, "a stale misconfiguration must be cleared")
}

func TestFabricHealthPatch_HealthyClears(t *testing.T) {
	patch, err := FabricHealthPatch([]string{"healthy"})
	require.NoError(t, err)
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{Fabric: &engine.FabricConfig{
		Health: &engine.FabricHealthConfig{RouteUnhealthy: true},
	}}, patch)
	require.NoError(t, err)
	require.False(t, merged.Fabric.Health.RouteUnhealthy, "healthy must clear every condition")
}

// TestFabricHealthPatch_ReleasesPinnedSummary covers the interaction with a
// profile that pins fabric.health_summary: the injected conditions would
// otherwise have no effect on the summary nvidia-smi reports, so the patch
// hands the summary back to derivation.
func TestFabricHealthPatch_ReleasesPinnedSummary(t *testing.T) {
	patch, err := FabricHealthPatch([]string{"route_unhealthy"})
	require.NoError(t, err)
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{Fabric: &engine.FabricConfig{
		HealthSummary: "healthy",
	}}, patch)
	require.NoError(t, err)
	require.Equal(t, "auto", merged.Fabric.HealthSummary, "summary must follow the injected conditions")
}

func TestFabricHealthPatch_NamedMisconfiguration(t *testing.T) {
	patch, err := FabricHealthPatch([]string{"no_partition"})
	require.NoError(t, err)
	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, patch)
	require.NoError(t, err)
	require.Equal(t, "no_partition", merged.Fabric.Health.IncorrectConfiguration)
}

func TestFabricHealthPatch_Errors(t *testing.T) {
	_, err := FabricHealthPatch(nil)
	require.Error(t, err, "expected error for no conditions")
	_, err = FabricHealthPatch([]string{"banana"})
	require.Error(t, err, "expected error for unknown condition")
	_, err = FabricHealthPatch([]string{"healthy", "route_unhealthy"})
	require.Error(t, err, "expected error combining healthy with a fault")
}

func TestResolveTarget_UUID(t *testing.T) {
	cfg := &engine.Config{YAMLConfig: &engine.YAMLConfig{
		Devices: []engine.DeviceOverride{{Index: 3, UUID: "GPU-abc"}},
	}}
	tg, err := ResolveTarget("GPU-abc", cfg)
	require.NoError(t, err)
	require.Equal(t, 3, tg.Index)
}

func TestResolveTarget_IndexBounds(t *testing.T) {
	cfg := &engine.Config{NumDevices: 8}

	tg, err := ResolveTarget("7", cfg)
	require.NoError(t, err)
	require.Equal(t, 7, tg.Index)

	_, err = ResolveTarget("8", cfg)
	require.Error(t, err, "index == NumDevices is out of range")
	_, err = ResolveTarget("-1", cfg)
	require.Error(t, err, "negative index is out of range")

	// Without a resolved config (NumDevices unknown) the check is skipped.
	tg, err = ResolveTarget("99", nil)
	require.NoError(t, err)
	require.Equal(t, 99, tg.Index)
}

// shippedProfiles is where the chart keeps the profiles a node serves.
const shippedProfiles = "../../../deployments/nvml-mock/helm/nvml-mock/profiles"

// loadProfile loads a shipped profile the way nvml-mock-ctl loads --config.
func loadProfile(t *testing.T, name string) *engine.Config {
	t.Helper()
	cfg, err := LoadConfig(filepath.Join(shippedProfiles, name+".yaml"))
	require.NoError(t, err)
	return cfg
}

// trimmedProfile loads a shipped profile with system.num_devices set to n, as
// the agent stages it when GPU_COUNT serves fewer GPUs than the profile lists:
// the devices past n stay in the list.
func trimmedProfile(t *testing.T, name string, n int) *engine.Config {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(shippedProfiles, name+".yaml"))
	require.NoError(t, err)
	trimmed := strings.Replace(string(data), "\nsystem:\n", fmt.Sprintf("\nsystem:\n  num_devices: %d\n", n), 1)
	require.NotEqual(t, string(data), trimmed, "%s.yaml has no system block", name)

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(trimmed), 0o600))
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.Equal(t, n, cfg.NumDevices)
	return cfg
}

// A GPU past the served count is not there, so no kind of target names it,
// though the profile still lists its UUID, serial and bus ID. A target that
// named it would write a fault no served GPU reads, and the fault would wake
// up once the count grows. GPU 6 of h100.yaml is past a count of 4, and GPU 3
// is served.
func TestResolveTargetRefusesGPUsPastTheServedCount(t *testing.T) {
	t.Parallel()
	trimmed := trimmedProfile(t, "h100", 4)

	for _, tc := range []struct{ spec, want string }{
		{spec: "6", want: "GPU index 6 out of range [0,4)"},
		{
			spec: "GPU-01000100-0000-0000-0000-000000000006",
			want: `UUID "GPU-01000100-0000-0000-0000-000000000006" names GPU 6, out of range [0,4)`,
		},
		{spec: "serial:1562821083906", want: `no GPU has serial "1562821083906"`},
		{spec: "bdf:0000:CA:00.0", want: `no GPU has bus ID "0000:CA:00.0"`},
	} {
		t.Run("past "+tc.spec, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget(tc.spec, trimmed)
			require.ErrorIs(t, err, ErrUnknownTarget)
			require.EqualError(t, err, tc.want)
		})
	}

	for _, spec := range []string{
		"3", "GPU-01000100-0000-0000-0000-000000000003", "serial:1562821083903", "bdf:0000:4B:00.0",
	} {
		t.Run("served "+spec, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveTarget(spec, trimmed)
			require.NoError(t, err)
			require.Equal(t, Target{Index: 3}, got)
		})
	}
}

// A GPU can be named by the serial its profile declares. The two GPUs of a
// GB200 superchip report one board serial, so a shared serial fails as
// ambiguous instead of picking one of the pair.
func TestResolveTargetSerial(t *testing.T) {
	t.Parallel()
	h100 := loadProfile(t, "h100")

	for _, tc := range []struct {
		spec string
		want Target
	}{
		{spec: "serial:1562821083900", want: Target{Index: 0}},
		{spec: "serial:1562821083901", want: Target{Index: 1}},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveTarget(tc.spec, h100)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("a serial no GPU has", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveTarget("serial:nope", h100)
		require.ErrorIs(t, err, ErrUnknownTarget)
		require.EqualError(t, err, `no GPU has serial "nope"`)
	})

	t.Run("a serial two GPUs share", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveTarget("serial:1562849103700", loadProfile(t, "gb200"))
		require.ErrorIs(t, err, ErrAmbiguousTarget)
		require.NotErrorIs(t, err, ErrUnknownTarget)
		require.EqualError(t, err, `serial "1562849103700" matches GPUs 0, 1; use bdf:<bus id>`)
	})

	// An empty serial is malformed, not a lookup, so it never matches a GPU
	// whose profile leaves the serial unset, as this one does.
	t.Run("an empty serial", func(t *testing.T) {
		t.Parallel()
		noSerial := &engine.Config{NumDevices: 1, YAMLConfig: &engine.YAMLConfig{}}
		_, err := ResolveTarget("serial:", noSerial)
		require.EqualError(t, err, `serial target needs a serial after "serial:"`)
		require.NotErrorIs(t, err, ErrUnknownTarget)
	})

	// The prefix is lowercase. Any other spelling is read as a UUID.
	t.Run("an uppercase prefix", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveTarget("SERIAL:1562821083900", h100)
		require.EqualError(t, err,
			`cannot resolve GPU target "SERIAL:1562821083900" (not 'all', an index, a known UUID, serial:<serial> or bdf:<bus id>)`)
	})
}

// A GPU can be named by the PCI bus ID its profile declares, with the
// four-digit domain of sysfs or the eight-digit one of NVML, or in the short
// BB:DD.F form, domain 0, that the engine and NVML also read, in either case.
func TestResolveTargetBDF(t *testing.T) {
	t.Parallel()
	h100 := loadProfile(t, "h100")

	for _, tc := range []struct {
		spec string
		want Target
	}{
		{spec: "bdf:0000:1A:00.0", want: Target{Index: 0}},
		{spec: "bdf:00000000:1a:00.0", want: Target{Index: 0}},
		{spec: "bdf:0000:1b:00.0", want: Target{Index: 1}},
		{spec: "bdf:1a:00.0", want: Target{Index: 0}},
		{spec: "bdf:1B:00.0", want: Target{Index: 1}},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveTarget(tc.spec, h100)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	// All four numbers count: the first bus ID is on no GPU's bus, and each
	// of the others differs from GPU 0's 0000:1A:00.0 in one other number.
	for _, busID := range []string{"0000:ff:00.0", "0001:1a:00.0", "0000:1a:01.0", "0000:1a:00.1"} {
		t.Run("unknown "+busID, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget("bdf:"+busID, h100)
			require.ErrorIs(t, err, ErrUnknownTarget)
			require.EqualError(t, err, `no GPU has bus ID "`+busID+`"`)
		})
	}

	// A malformed bus ID is the caller's mistake, not an unknown GPU: the
	// fault API answers it with 400. The domain, when present, has four or
	// eight digits, the bus and device two, the function one, and nothing may
	// follow it.
	for _, busID := range []string{
		"zz", "", "000:1a:00.0", "0000:01a:00.0", "0000:1a:000.0", "0000:1a:00.00",
		"0000:1a:00.0x", "0000:1a:00:0", "1:00.0", "1a:0.0", "1a:00.00", "1a:00.0x", ":1a:00.0",
	} {
		t.Run("malformed "+busID, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget("bdf:"+busID, h100)
			require.EqualError(t, err,
				`bdf target "`+busID+`" is not a PCI bus ID (expected DDDD:BB:DD.F, DDDDDDDD:BB:DD.F or BB:DD.F)`)
			require.NotErrorIs(t, err, ErrUnknownTarget)
		})
	}

	t.Run("an uppercase prefix", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveTarget("BDF:0000:1a:00.0", h100)
		require.EqualError(t, err,
			`cannot resolve GPU target "BDF:0000:1a:00.0" (not 'all', an index, a known UUID, serial:<serial> or bdf:<bus id>)`)
	})
}

// Serials and bus IDs come only from the profile. Without one, these targets
// name no GPU, whatever the device count.
func TestResolveTargetSerialAndBDFNeedTheProfile(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]*engine.Config{
		"nil config": nil,
		"no profile": {NumDevices: 8},
	} {
		for _, spec := range []string{"serial:1562821083900", "bdf:0000:1a:00.0"} {
			t.Run(name+" "+spec, func(t *testing.T) {
				t.Parallel()
				_, err := ResolveTarget(spec, cfg)
				require.ErrorIs(t, err, ErrUnknownTarget)
				require.EqualError(t, err, "serial and bdf targets need the profile")
			})
		}
	}

	// The syntax is checked first: a malformed target stays malformed with
	// or without a profile.
	for _, tc := range []struct{ spec, want string }{
		{spec: "bdf:zz", want: `bdf target "zz" is not a PCI bus ID (expected DDDD:BB:DD.F, DDDDDDDD:BB:DD.F or BB:DD.F)`},
		{spec: "serial:", want: `serial target needs a serial after "serial:"`},
	} {
		t.Run("malformed without a profile "+tc.spec, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget(tc.spec, nil)
			require.EqualError(t, err, tc.want)
			require.NotErrorIs(t, err, ErrUnknownTarget)
		})
	}
}

// An empty target is malformed, not a lookup: it must not reach the UUID
// match, where a GPU whose profile declares no uuid has the empty UUID. The
// fault API is the first caller that can pass one, and answers it 400.
func TestResolveTargetRefusesAnEmptySpec(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]*engine.Config{
		"a GPU without a uuid": {NumDevices: 2, YAMLConfig: &engine.YAMLConfig{
			Devices: []engine.DeviceOverride{{Index: 1}},
		}},
		"no config": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget("", cfg)
			require.EqualError(t, err,
				"empty GPU target (want 'all', an index, a GPU UUID, serial:<serial> or bdf:<bus id>)")
			require.NotErrorIs(t, err, ErrUnknownTarget)
		})
	}
}

// The index and UUID errors match ErrUnknownTarget, so a caller can tell an
// unknown GPU from a malformed target without parsing the text. Their text
// suits both callers, nvml-mock-ctl's --gpu and the fault API's path, and
// lists every form a target takes.
func TestResolveTargetUnknownMessages(t *testing.T) {
	t.Parallel()
	h100 := loadProfile(t, "h100")

	for _, tc := range []struct{ spec, want string }{
		{spec: "8", want: "GPU index 8 out of range [0,8)"},
		{spec: "-1", want: "GPU index -1 out of range [0,8)"},
		{
			spec: "GPU-ffffffff-0000-0000-0000-000000000000",
			want: `cannot resolve GPU target "GPU-ffffffff-0000-0000-0000-000000000000" (not 'all', an index, a known UUID, serial:<serial> or bdf:<bus id>)`,
		},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveTarget(tc.spec, h100)
			require.EqualError(t, err, tc.want)
			require.ErrorIs(t, err, ErrUnknownTarget)
		})
	}
}

// What the node agent reads back to decide whether a device has a new Xid to
// announce on the kernel log.
func TestDoc_FailureXid(t *testing.T) {
	t.Parallel()

	doc := &Doc{}
	require.Zero(t, doc.FailureXid(0), "an empty document injects nothing")

	require.NoError(t, doc.Fail(Target{Index: 0}, engine.FailureModeLost, 0, 79))
	require.Equal(t, uint64(79), doc.FailureXid(0))
	require.Zero(t, doc.FailureXid(1), "one device's failure is not another's")

	// The shared bucket stands in for every device that has no failure of its
	// own, the way the engine merges the two.
	require.NoError(t, doc.Fail(Target{All: true}, engine.FailureModeECCUncorrectable, 0, 48))
	require.Equal(t, uint64(79), doc.FailureXid(0), "the device's own failure wins")
	require.Equal(t, uint64(48), doc.FailureXid(1))

	require.NoError(t, doc.Fail(Target{Index: 0}, engine.FailureModeHealthy, 0, 0))
	require.Equal(t, uint64(48), doc.FailureXid(0), "recovered, so the shared bucket applies again")

	// A failure without an Xid raises none: the device fails, silently.
	require.NoError(t, doc.Fail(Target{All: true}, engine.FailureModeLost, 0, 0))
	require.Zero(t, doc.FailureXid(1))
}

// The engine deep-merges the shared bucket into the per-device one, so a
// per-device failure does not replace the shared one field by field: a device
// singled out by a `fail` that carries no Xid keeps the shared bucket's. Read
// as shadowing instead, this reported no Xid for exactly the device an operator
// had just targeted, while the mock went on raising one through NVML.
func TestDoc_FailureXidFollowsTheEnginesMerge(t *testing.T) {
	t.Parallel()

	doc := &Doc{}
	require.NoError(t, doc.Fail(Target{All: true}, engine.FailureModeLost, 0, 79))
	require.NoError(t, doc.Fail(Target{Index: 0}, engine.FailureModeLost, 0, 0))

	require.Equal(t, uint64(79), doc.FailureXid(0),
		"the device singled out keeps the shared bucket's Xid, as it does in the mock")
	require.Equal(t, uint64(79), doc.FailureXid(1))
}

// A document nobody wrote through Fail is not bound by what Fail accepts, and a
// code the engine cannot decode into its uint64 takes the whole override down
// with it: the device keeps the state it had, raising nothing. Announcing such
// a code would put an Xid on the node's kernel log that no NVML client ever
// saw — the one thing this document is read to avoid.
func TestDoc_FailureXidRefusesWhatTheEngineRefuses(t *testing.T) {
	t.Parallel()

	for name, code := range map[string]any{
		"negative":     -5,
		"fractional":   79.5,
		"not a number": "79",
		"past uint64":  1e20,
	} {
		doc := &Doc{Devices: map[string]map[string]any{"0": {"failure": map[string]any{
			"mode": engine.FailureModeLost,
			"xid":  map[string]any{"code": code},
		}}}}

		overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
		_, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, overrides.DeviceConfigOverride(0))
		require.Errorf(t, err, "%s: the engine must refuse it, or this test asserts nothing", name)

		require.Zerof(t, doc.FailureXid(0), "%s", name)
	}
}

// A document that has been through YAML carries numbers as float64, so reading
// the code back has to survive the round trip rather than only work in memory.
func TestDoc_FailureXidSurvivesTheFile(t *testing.T) {
	t.Parallel()

	doc := &Doc{}
	require.NoError(t, doc.Fail(Target{Index: 3}, engine.FailureModeLost, 0, 79))
	data, err := doc.Bytes()
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "overrides.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o644))

	reloaded, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, uint64(79), reloaded.FailureXid(3))
}
