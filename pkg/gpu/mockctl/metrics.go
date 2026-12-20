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
	"errors"
	"fmt"
	"math"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// The ranges a pinned reading must lie in, for the reading verbs of
// nvml-mock-ctl and for Metrics.Patch alike. Each starts at 0 and includes its
// maximum.
const (
	// MaxTemperatureC bounds a pinned GPU temperature, in degrees Celsius.
	MaxTemperatureC = 200
	// MaxPowerW bounds a pinned power draw, in watts. Real GPUs top out around
	// 1.5kW; this generous cap keeps watts*1000 far under the uint32 milliwatt
	// ceiling (about 4.29e6 W), so the schema-field conversion can never
	// overflow.
	MaxPowerW = 100000
	// MaxPercent bounds a pinned fan speed or utilization, in percent.
	MaxPercent = 100
	// MaxClockMHz bounds the pinned SM and graphics clocks, in MHz.
	MaxClockMHz = 100000
	// MaxPState bounds a pinned performance state: P0 to P15.
	MaxPState = 15
)

// Metrics names the readings to pin, one optional field per reading verb of
// nvml-mock-ctl. A nil field leaves its reading alone.
type Metrics struct {
	Temp      *int     `json:"temp,omitempty"`
	PowerW    *float64 `json:"power_w,omitempty"`
	Fan       *int     `json:"fan,omitempty"`
	Util      *int     `json:"util,omitempty"`
	ClocksMHz *int     `json:"clocks_mhz,omitempty"`
	Throttle  []string `json:"throttle,omitempty"`
	PState    *int     `json:"pstate,omitempty"`
}

// Patch builds one override patch that pins every reading m sets, from the
// patch builders the reading verbs use. base is the device config the patch
// applies to: the fan part keeps its fan count. A value outside its reading's
// range fails, and every error names the JSON field it rejects. A Metrics that
// sets nothing fails as well, since there is nothing to pin.
func (m Metrics) Patch(base *engine.DeviceConfig) (map[string]any, error) {
	p := metricsPatch{patch: map[string]any{}}
	p.addInt("temp", m.Temp, MaxTemperatureC, TemperaturePatch)
	p.addPower(m.PowerW)
	p.addInt("fan", m.Fan, MaxPercent, func(percent int) map[string]any {
		return FanPatch(percent, BaseFanCount(base))
	})
	p.addInt("util", m.Util, MaxPercent, UtilizationPatch)
	p.addInt("clocks_mhz", m.ClocksMHz, MaxClockMHz, ClocksPatch)
	p.addThrottle(m.Throttle)
	p.addInt("pstate", m.PState, MaxPState, PStatePatch)
	if p.err != nil {
		return nil, p.err
	}
	if len(p.patch) == 0 {
		return nil, errors.New("no metric given")
	}
	return p.patch, nil
}

// metricsPatch merges the parts of a Metrics patch. It keeps the first error
// and skips every part after it, so Patch reads as one line per reading.
type metricsPatch struct {
	patch map[string]any
	err   error
}

// addInt adds the part build makes for v, which must lie in [0,maxValue]. A nil
// v adds nothing.
func (p *metricsPatch) addInt(field string, v *int, maxValue int, build func(int) map[string]any) {
	if p.err != nil || v == nil {
		return
	}
	if *v < 0 || *v > maxValue {
		p.err = fmt.Errorf("%s %d out of range [0,%d]", field, *v, maxValue)
		return
	}
	mergeInto(p.patch, build(*v))
}

// addPower adds the power part. The schema stores milliwatts, so the watts
// convert and round as the CLI's power verb does. NaN needs its own check: it
// compares false against both bounds.
func (p *metricsPatch) addPower(watts *float64) {
	if p.err != nil || watts == nil {
		return
	}
	w := *watts
	if math.IsNaN(w) || w < 0 || w > MaxPowerW {
		p.err = fmt.Errorf("power_w %v out of range [0,%d]", w, MaxPowerW)
		return
	}
	mergeInto(p.patch, PowerPatch(uint32(w*1000+0.5)))
}

// addThrottle adds the throttle part, whose reasons ThrottlePatch checks.
func (p *metricsPatch) addThrottle(reasons []string) {
	if p.err != nil || reasons == nil {
		return
	}
	part, err := ThrottlePatch(reasons)
	if err != nil {
		p.err = fmt.Errorf("throttle: %w", err)
		return
	}
	mergeInto(p.patch, part)
}

// BaseFanCount reports the fan count declared by the base config so a fan
// patch can preserve a multi-fan count instead of collapsing it to 1.
func BaseFanCount(base *engine.DeviceConfig) int {
	if base != nil && base.Fan != nil {
		return base.Fan.Count
	}
	return 0
}
