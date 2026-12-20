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
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// TestMetricsPatch reads the patch back through the merge the running mock
// applies, at the fields the CLI tests pin in the published document.
func TestMetricsPatch(t *testing.T) {
	t.Parallel()

	// Temperature and power both write dynamic_metrics, so this also pins that
	// the parts are merged rather than one replacing the other.
	t.Run("temperature and power", func(t *testing.T) {
		t.Parallel()
		base := &engine.DeviceConfig{}

		patch, err := Metrics{Temp: new(91), PowerW: new(350.5)}.Patch(base)
		require.NoError(t, err)

		merged, err := engine.MergeDeviceConfig(base, patch)
		require.NoError(t, err)
		require.Equal(t, &engine.ThermalConfig{TemperatureGPU_C: 91}, merged.Thermal)
		require.Equal(t, &engine.PowerConfig{CurrentDrawMW: 350500}, merged.Power)
		require.Equal(t, &engine.DynamicMetricsConfig{
			Temperature: &engine.DynamicTemperatureConfig{BaseC: 91},
			Power:       &engine.DynamicPowerConfig{BaseMW: 350500},
		}, merged.DynamicMetrics)
	})

	// The same watts must publish the same milliwatts from either writer, so
	// the conversion rounds to the nearest milliwatt as the CLI's power verb does.
	t.Run("power rounds to the nearest milliwatt", func(t *testing.T) {
		t.Parallel()
		base := &engine.DeviceConfig{}

		patch, err := Metrics{PowerW: new(350.0006)}.Patch(base)
		require.NoError(t, err)

		merged, err := engine.MergeDeviceConfig(base, patch)
		require.NoError(t, err)
		require.Equal(t, &engine.PowerConfig{CurrentDrawMW: 350001}, merged.Power)
	})

	t.Run("fan, utilization, clocks, throttle and pstate", func(t *testing.T) {
		t.Parallel()
		base := &engine.DeviceConfig{
			Fan:            &engine.FanConfig{Count: 2},
			DynamicMetrics: &engine.DynamicMetricsConfig{Utilization: &engine.DynamicUtilizationConfig{Pattern: "busy"}},
		}

		patch, err := Metrics{
			Fan: new(60), Util: new(90), ClocksMHz: new(1980), Throttle: []string{"thermal"}, PState: new(8),
		}.Patch(base)
		require.NoError(t, err)

		merged, err := engine.MergeDeviceConfig(base, patch)
		require.NoError(t, err)
		require.Equal(t, &engine.FanConfig{Count: 2, SpeedPercent: "60"}, merged.Fan, "a two-fan board keeps both fans")
		require.Equal(t, &engine.UtilizationConfig{GPU: 90, Memory: 90}, merged.Utilization)
		require.Nil(t, merged.DynamicMetrics.Utilization, "the simulator would mask the pinned utilization")
		require.Equal(t, uint32(1980), merged.Clocks.GraphicsCurrent)
		require.Equal(t, uint32(1980), merged.Clocks.SMCurrent)
		require.Equal(t, &engine.ClocksThrottleReasonsConfig{HWThermalSlowdown: true}, merged.ClocksThrottleReasons)
		require.Equal(t, "P8", merged.PerformanceState)
	})
}

// TestMetricsPatchRanges pins the bounds the reading verbs enforce: zero and
// the maximum are accepted, and a value outside fails, naming its JSON field.
func TestMetricsPatchRanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		metrics Metrics
		wantErr string
	}{
		{name: "temp over", metrics: Metrics{Temp: new(201)}, wantErr: "temp 201 out of range [0,200]"},
		{name: "fan over", metrics: Metrics{Fan: new(101)}, wantErr: "fan 101 out of range [0,100]"},
		{name: "util under", metrics: Metrics{Util: new(-1)}, wantErr: "util -1 out of range [0,100]"},
		{
			name:    "clocks over",
			metrics: Metrics{ClocksMHz: new(100001)},
			wantErr: "clocks_mhz 100001 out of range [0,100000]",
		},
		{name: "pstate over", metrics: Metrics{PState: new(16)}, wantErr: "pstate 16 out of range [0,15]"},
		{
			name:    "power over",
			metrics: Metrics{PowerW: new(100000.1)},
			wantErr: "power_w 100000.1 out of range [0,100000]",
		},
		{name: "power under", metrics: Metrics{PowerW: new(-0.5)}, wantErr: "power_w -0.5 out of range [0,100000]"},
		{
			name:    "power not a number",
			metrics: Metrics{PowerW: new(math.NaN())},
			wantErr: "power_w NaN out of range [0,100000]",
		},
		{
			name:    "throttle unknown",
			metrics: Metrics{Throttle: []string{"nope"}},
			wantErr: `throttle: unknown throttle reason "nope"`,
		},
		{
			name: "every maximum",
			metrics: Metrics{
				Temp: new(200), PowerW: new(100000.0), Fan: new(100), Util: new(100), ClocksMHz: new(100000), PState: new(15),
			},
		},
		{
			name: "every zero",
			metrics: Metrics{
				Temp: new(0), PowerW: new(0.0), Fan: new(0), Util: new(0), ClocksMHz: new(0), PState: new(0),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := tc.metrics.Patch(&engine.DeviceConfig{})

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestMetricsPatchEmpty(t *testing.T) {
	t.Parallel()

	_, err := Metrics{}.Patch(&engine.DeviceConfig{})

	require.EqualError(t, err, "no metric given")
}
