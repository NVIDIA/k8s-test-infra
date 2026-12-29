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

// Package mockctl holds the pure config override-mutation logic used by the
// nvml-mock-ctl CLI. It lives outside the engine package so the CLI never
// links the CGo bridge/build tags, while still reusing engine's Go types and
// merge/validation helpers for a single source of truth on the schema.
package mockctl

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// Doc mirrors engine.ConfigOverrideDoc but lives in the CLI package so nvml-mock-ctl
// never links the CGo bridge/build tags. The on-disk schema is identical.
type Doc struct {
	Version int                       `json:"version,omitzero"`
	All     map[string]any            `json:"all,omitempty"`
	Devices map[string]map[string]any `json:"devices,omitempty"`
}

// Target identifies which config override bucket a mutation applies to: the shared
// "all" block, or a specific device index.
type Target struct {
	All   bool
	Index int
}

// Load reads an config override document from path. A missing or empty file yields an
// empty *Doc (never nil) so callers can mutate and write it back.
func Load(path string) (*Doc, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Doc{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return &Doc{}, nil
	}
	var d Doc
	if err := yaml.UnmarshalStrict(data, &d); err != nil {
		return nil, fmt.Errorf("parsing overrides: %w", err)
	}
	return &d, nil
}

// Bytes marshals the document to YAML, defaulting Version to 1.
func (d *Doc) Bytes() ([]byte, error) {
	if d.Version == 0 {
		d.Version = 1
	}
	return yaml.Marshal(d)
}

// bucket returns (creating if needed) the mutable map for the target.
func (d *Doc) bucket(t Target) map[string]any {
	if t.All {
		if d.All == nil {
			d.All = map[string]any{}
		}
		return d.All
	}
	if d.Devices == nil {
		d.Devices = map[string]map[string]any{}
	}
	key := strconv.Itoa(t.Index)
	if d.Devices[key] == nil {
		d.Devices[key] = map[string]any{}
	}
	return d.Devices[key]
}

// SetFields deep-merges kv into the target bucket.
func (d *Doc) SetFields(t Target, kv map[string]any) {
	mergeInto(d.bucket(t), kv)
}

// ClearField removes one top-level field from the target's bucket, so the
// device falls back to its configured value. A setter that has a driver default
// to return to needs this: writing a zero would record a real value, and the
// merge has no way to express "unset".
func (d *Doc) ClearField(t Target, key string) {
	delete(d.bucket(t), key)
}

// ClearDeviceField removes one field from every per-device bucket, leaving the
// shared `all:` bucket and the rest of each device's state untouched.
//
// A setter whose scope is the whole node needs it: the merge gives a per-device
// field precedence over `all:`, so an earlier per-device write would go on
// masking the node-wide value no matter how recent that value is. Doc.Reset
// takes the same position for an `all:` target, where it drops the per-device
// buckets outright.
func (d *Doc) ClearDeviceField(key string) {
	for _, bucket := range d.Devices {
		delete(bucket, key)
	}
}

// Fail records a failure override for the target. mode "healthy" removes any
// existing failure block instead of adding one.
func (d *Doc) Fail(t Target, mode string, afterCalls int, xidCode uint64) error {
	switch mode {
	case engine.FailureModeHealthy, engine.FailureModeLost,
		engine.FailureModeFallenOffBus, engine.FailureModeECCUncorrectable:
	default:
		return fmt.Errorf("invalid mode %q (want healthy|lost|fallen_off_bus|ecc_uncorrectable)", mode)
	}
	if mode == engine.FailureModeHealthy {
		// healthy == remove the failure block for the target.
		b := d.bucket(t)
		delete(b, "failure")
		return nil
	}
	failure := map[string]any{"mode": mode}
	if afterCalls > 0 {
		failure["after_calls"] = afterCalls
	}
	if xidCode > 0 {
		failure["xid"] = map[string]any{"code": xidCode}
	}
	// Authoritative: replace the whole failure block instead of deep-merging
	// it, so parameters from a previous fail (e.g. a stale xid.code) don't
	// linger. This matches the temp/power/fan/util convenience builders.
	d.bucket(t)["failure"] = failure
	return nil
}

// FailureXid reports the Xid code device index would raise under the current
// overrides, or zero for a device that raises none.
//
// The engine resolves it, rather than a rule restated here reading the raw
// document, because the answer has to be what the running mock raises — and
// that includes the mock refusing the document. The merge is a deep one, so a
// per-device failure block does not replace the shared block: a device singled
// out by a `fail` that carries no Xid keeps the one the shared bucket holds.
// It is also typed, so a code that is not a uint64 takes the whole override
// down and leaves the device as it was, raising nothing; read raw, a
// hand-written `code: -5` announced 2^64-5 and `79.5` announced 79, neither of
// which any NVML client would have seen.
func (d *Doc) FailureXid(index int) uint64 {
	overrides := &engine.ConfigOverrideDoc{All: d.All, Devices: d.Devices}

	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, overrides.DeviceConfigOverride(index))
	if err != nil || merged.Failure == nil || merged.Failure.Xid == nil {
		return 0
	}

	return merged.Failure.Xid.Code
}

// TemperaturePatch builds an config override patch that pins the reported GPU
// temperature to celsius. It writes both the static thermal block and a
// zero-variation dynamic block: profiles that enable dynamic metrics (the
// demo/e2e default) drive temperature.gpu through the simulator, which masks
// the static thermal reading, so setting only thermal.temperature_gpu_c would
// have no visible effect. Zeroing ramp_c/variance_c makes the simulator emit
// base_c verbatim, so the reading is deterministic whether or not the profile
// runs the simulator. `reset` removes both, restoring the profile baseline.
func TemperaturePatch(celsius int) map[string]any {
	return map[string]any{
		"thermal": map[string]any{"temperature_gpu_c": celsius},
		"dynamic_metrics": map[string]any{
			"temperature": map[string]any{
				"base_c":     celsius,
				"ramp_c":     0,
				"variance_c": 0,
			},
		},
	}
}

// PowerPatch builds an config override patch that pins the reported power draw to
// milliwatts. Like TemperaturePatch it writes both the static power block and a
// zero-variation dynamic block so the reading is deterministic in either mode.
// The engine still clamps the value to the profile's [min_limit_mw,
// max_limit_mw] envelope, so a value outside that window will read as the
// nearest bound.
func PowerPatch(milliwatts uint32) map[string]any {
	return map[string]any{
		"power": map[string]any{"current_draw_mw": milliwatts},
		"dynamic_metrics": map[string]any{
			"power": map[string]any{
				"base_mw":     milliwatts,
				"variance_mw": 0,
			},
		},
	}
}

// FanPatch builds an config override patch that pins the reported fan speed to percent.
// There is no dynamic fan simulator, so this only touches the static fan block.
// GetFanSpeed reports ERROR_NOT_SUPPORTED (nvidia-smi shows [N/A]) whenever
// count is 0 — the case for every liquid/passively-cooled profile — so we force
// count to at least 1 (preserving a larger baseCount) to make the speed
// observable. speed_percent is a string field in the schema, hence the itoa.
func FanPatch(percent, baseCount int) map[string]any {
	count := baseCount
	if count < 1 {
		count = 1
	}
	return map[string]any{
		"fan": map[string]any{
			"count":         count,
			"speed_percent": strconv.Itoa(percent),
		},
	}
}

// UtilizationPatch builds an config override patch that pins GPU and memory
// utilization to percent. Profiles that enable dynamic metrics (the demo/e2e
// default) drive utilization through the simulator, which masks the static
// UtilizationConfig; unlike temperature/power we cannot pin it with a
// zero-variation dynamic block because the simulator treats min==max==0 as
// "unbounded" (0..100), so `util 0` would not be deterministic. Instead we set
// the static block and disable the dynamic utilization sub-simulator (null), so
// the static value is authoritative for any percent in [0,100]. `reset`
// restores the profile baseline.
func UtilizationPatch(percent int) map[string]any {
	return map[string]any{
		"utilization": map[string]any{"gpu": percent, "memory": percent},
		"dynamic_metrics": map[string]any{
			"utilization": nil,
		},
	}
}

// ClocksPatch builds an config override patch that pins the reported SM and graphics
// clocks to mhz. There is no dynamic clock simulator, so this hot-reloads
// directly from the static clocks block. Memory/video clocks are left at their
// profile baseline (use `set clocks.memory_current=...` to change those). mhz
// is an int (the CLI validates it as non-negative); the generic config override map
// carries it as-is and the JSON round-trip in MergeDeviceConfig decodes it into
// the uint32 schema field.
func ClocksPatch(mhz int) map[string]any {
	return map[string]any{
		"clocks": map[string]any{
			"graphics_current": mhz,
			"sm_current":       mhz,
		},
	}
}

// PStatePatch builds an config override patch that pins the reported performance state
// to P<n>. GetPerformanceState reads the static performance_state string, so it
// hot-reloads directly.
func PStatePatch(n int) map[string]any {
	return map[string]any{"performance_state": fmt.Sprintf("P%d", n)}
}

// NVLinkErrorPatch builds a config override patch that injects NVLink DL error
// accrual on a device's links (nvlink_error block). rate is errors/second; a
// rate of 0 heals the device by pinning the block to a no-op (the engine reads
// rate<=0 as "no injection") without disturbing other overrides. links, when
// non-empty, restricts injection to those link ids; nil injects on every active
// link. The block is authoritative — it replaces any prior nvlink_error so a
// stale link filter never lingers — matching the fail/throttle builders.
func NVLinkErrorPatch(rate float64, links []int) map[string]any {
	block := map[string]any{"rate": rate}
	if len(links) > 0 {
		// []any so the JSON round-trip in MergeDeviceConfig decodes cleanly
		// into the []int schema field.
		ls := make([]any, len(links))
		for i, l := range links {
			ls[i] = l
		}
		block["links"] = ls
	}
	return map[string]any{"nvlink_error": block}
}

// sramErrorTypeKeys maps CLI-friendly SRAM error-type names to the
// ecc.sram counter they fill. Parity and SEC-DED are the two uncorrectable
// flavours hardware distinguishes; correctable errors have no source
// breakdown.
var sramErrorTypeKeys = map[string]string{
	"correctable": "correctable",
	"parity":      "uncorrectable_parity",
	"secded":      "uncorrectable_secded",
}

// sramSourceKeys maps CLI-friendly unit names to the
// ecc.sram.uncorrectable_sources field that attributes errors to them.
var sramSourceKeys = map[string]string{
	"l2":              "l2",
	"sm":              "sm",
	"microcontroller": "microcontroller",
	"mcu":             "microcontroller",
	"pcie":            "pcie",
	"other":           "other",
}

// allSramSourceKeys is the full set of source fields, written as an all-zero
// baseline so a patch represents exactly the requested attribution.
var allSramSourceKeys = []string{"l2", "sm", "microcontroller", "pcie", "other"}

// SramECCPatch builds a config override patch that injects count SRAM ECC
// errors of one type (correctable, uncorrectable parity or uncorrectable
// SEC-DED), attributed to one reporting unit, optionally raising the
// SRAM error threshold flag. A count of 0 heals the device.
//
// The count lands in both the volatile and aggregate scopes: hardware that has
// just taken an SRAM fault reports it in both, and pinning only one would leave
// the other reading as a GPU whose history disagrees with its present.
//
// Only the ecc.sram sub-block is written, never the whole ecc block: replacing
// ecc would drop mode_current, and a GPU with ECC off reports no SRAM counters
// at all, so the injection would erase itself. Within ecc.sram the patch is
// authoritative — every counter and source is written — so repeated
// invocations replace rather than accumulate.
func SramECCPatch(count uint64, errorType, source string, thresholdExceeded bool) (map[string]any, error) {
	counterKey, ok := sramErrorTypeKeys[strings.ToLower(strings.TrimSpace(errorType))]
	if !ok {
		return nil, fmt.Errorf("unknown SRAM error type %q (want correctable|parity|secded)", errorType)
	}
	correctable := counterKey == "correctable"
	source = strings.ToLower(strings.TrimSpace(source))
	if correctable && source != "" {
		return nil, errors.New("--source only applies to uncorrectable SRAM errors")
	}
	sourceKey := ""
	if !correctable {
		if source == "" {
			source = "other" // unattributed errors land in the catch-all bucket
		}
		if sourceKey, ok = sramSourceKeys[source]; !ok {
			return nil, fmt.Errorf("unknown SRAM error source %q (want l2|sm|microcontroller|pcie|other)", source)
		}
	}

	counts := func() map[string]any {
		c := map[string]any{"correctable": 0, "uncorrectable_parity": 0, "uncorrectable_secded": 0}
		c[counterKey] = count
		return c
	}
	sources := map[string]any{}
	for _, k := range allSramSourceKeys {
		sources[k] = 0
	}
	if sourceKey != "" {
		sources[sourceKey] = count
	}
	return map[string]any{
		"ecc": map[string]any{
			"sram": map[string]any{
				"volatile":              counts(),
				"aggregate":             counts(),
				"uncorrectable_sources": sources,
				"threshold_exceeded":    thresholdExceeded,
			},
		},
	}, nil
}

// fabricHealthConditionKeys maps CLI-friendly fabric health condition names to
// the fabric.health boolean they set. The canonical JSON keys are accepted
// directly; the aliases cover how operators say them out loud.
var fabricHealthConditionKeys = map[string]string{
	"degraded_bandwidth":      "degraded_bandwidth",
	"bandwidth":               "degraded_bandwidth",
	"degraded_bw":             "degraded_bandwidth",
	"route_recovery":          "route_recovery",
	"route_unhealthy":         "route_unhealthy",
	"access_timeout_recovery": "access_timeout_recovery",
	"access_timeout":          "access_timeout_recovery",
}

// allFabricHealthConditionKeys is the full set of fabric.health booleans, used
// to write an authoritative all-clear baseline so a FabricHealthPatch
// represents exactly the requested conditions.
var allFabricHealthConditionKeys = []string{
	"degraded_bandwidth", "route_recovery", "route_unhealthy", "access_timeout_recovery",
}

// FabricHealthPatch builds a config override patch that sets a device's NVLink
// fabric health conditions, so a fabric can degrade under a running workload
// (#677). conditions are CLI-friendly names (see fabricHealthConditionKeys)
// plus the incorrect-configuration values the engine accepts
// (engine.FabricIncorrectConfigNames, e.g. "no_partition"); the special
// condition "healthy" clears everything and cannot be combined with others.
//
// Like ThrottlePatch the block is authoritative: every condition is written
// (requested ones faulted, the rest clear) so repeated invocations replace
// rather than accumulate. It also releases fabric.health_summary to "auto",
// because a profile that pins a summary would otherwise keep reporting it no
// matter which condition is injected.
func FabricHealthPatch(conditions []string) (map[string]any, error) {
	if len(conditions) == 0 {
		return nil, errors.New("fabric-health requires at least one condition (or 'healthy')")
	}
	health := map[string]any{"incorrect_configuration": "none"}
	for _, k := range allFabricHealthConditionKeys {
		health[k] = false
	}
	for _, c := range conditions {
		key := strings.ToLower(strings.TrimSpace(c))
		if key == "healthy" || key == "none" {
			if len(conditions) != 1 {
				return nil, errors.New("fabric-health 'healthy' cannot be combined with other conditions")
			}
			break
		}
		if canonical, ok := fabricHealthConditionKeys[key]; ok {
			health[canonical] = true
			continue
		}
		if misconfig, ok := fabricIncorrectConfigName(key); ok {
			health["incorrect_configuration"] = misconfig
			continue
		}
		return nil, fmt.Errorf("unknown fabric health condition %q", c)
	}
	return map[string]any{"fabric": map[string]any{
		"health":         health,
		"health_summary": "auto",
	}}, nil
}

// fabricIncorrectConfigName reports whether name is one of the
// incorrect-configuration values the engine decodes. "not_supported" is
// excluded: it means "this driver does not answer the question", which is a
// profile-level statement rather than something to inject at runtime.
func fabricIncorrectConfigName(name string) (string, bool) {
	for _, known := range engine.FabricIncorrectConfigNames() {
		if known == name && known != "none" && known != "not_supported" {
			return known, true
		}
	}
	return "", false
}

// throttleReasonKeys maps CLI-friendly throttle reason names to the
// clocks_throttle_reasons config field they enable. The canonical JSON keys are
// accepted directly; short aliases cover the common thermal/power cases.
var throttleReasonKeys = map[string]string{
	"gpu_idle":                    "gpu_idle",
	"idle":                        "gpu_idle",
	"applications_clocks_setting": "applications_clocks_setting",
	"app_clocks":                  "applications_clocks_setting",
	"sw_power_cap":                "sw_power_cap",
	"power":                       "sw_power_cap",
	"hw_slowdown":                 "hw_slowdown",
	"hw_thermal_slowdown":         "hw_thermal_slowdown",
	"thermal":                     "hw_thermal_slowdown",
	"hw_power_brake_slowdown":     "hw_power_brake_slowdown",
	"power_brake":                 "hw_power_brake_slowdown",
	"sync_boost":                  "sync_boost",
	"sw_thermal_slowdown":         "sw_thermal_slowdown",
	"sw_thermal":                  "sw_thermal_slowdown",
	"display_clocks_setting":      "display_clocks_setting",
	"display_clocks":              "display_clocks_setting",
}

// allThrottleKeys is the full set of clocks_throttle_reasons config flags, used
// to write an authoritative all-false baseline so a ThrottlePatch represents
// exactly the requested reasons (and "none" clears them all).
var allThrottleKeys = []string{
	"gpu_idle", "applications_clocks_setting", "sw_power_cap", "hw_slowdown",
	"hw_thermal_slowdown", "hw_power_brake_slowdown", "sync_boost",
	"sw_thermal_slowdown", "display_clocks_setting",
}

// ThrottlePatch builds an config override patch that sets the GPU's active clock
// throttle reasons. reasons are CLI-friendly names (see throttleReasonKeys);
// the special reason "none" clears all reasons and cannot be combined with
// others. The patch is authoritative: every known flag is written (requested
// ones true, the rest false) so repeated invocations replace rather than
// accumulate state.
func ThrottlePatch(reasons []string) (map[string]any, error) {
	if len(reasons) == 0 {
		return nil, errors.New("throttle requires at least one reason (or 'none')")
	}
	flags := map[string]any{}
	for _, k := range allThrottleKeys {
		flags[k] = false
	}
	for _, r := range reasons {
		key := strings.ToLower(strings.TrimSpace(r))
		if key == "none" {
			if len(reasons) != 1 {
				return nil, errors.New("throttle 'none' cannot be combined with other reasons")
			}
			break
		}
		canonical, ok := throttleReasonKeys[key]
		if !ok {
			return nil, fmt.Errorf("unknown throttle reason %q", r)
		}
		flags[canonical] = true
	}
	return map[string]any{"clocks_throttle_reasons": flags}, nil
}

// Reset removes overrides for the target, or clears everything when All is set.
func (d *Doc) Reset(t Target) {
	if t.All {
		d.All = nil
		d.Devices = nil
		return
	}
	delete(d.Devices, strconv.Itoa(t.Index))
}

// ParseSet converts ["a.b=1","c=x"] into a nested map, parsing each value as a
// YAML scalar so numbers/bools/strings get their natural type.
func ParseSet(pairs []string) (map[string]any, error) {
	out := map[string]any{}
	for _, p := range pairs {
		eq := strings.IndexByte(p, '=')
		if eq < 0 {
			return nil, fmt.Errorf("invalid set %q (want path=value)", p)
		}
		path, raw := p[:eq], p[eq+1:]
		var val any
		if err := yaml.Unmarshal([]byte(raw), &val); err != nil {
			return nil, fmt.Errorf("parsing value for %q: %w", path, err)
		}
		cur := out
		keys := strings.Split(path, ".")
		for i, k := range keys {
			if k == "" {
				return nil, fmt.Errorf("invalid path %q", path)
			}
			if i == len(keys)-1 {
				cur[k] = val
				break
			}
			next, ok := cur[k].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[k] = next
			}
			cur = next
		}
	}
	return out, nil
}

// Validate wraps engine.MergeDeviceConfig and discards the result, surfacing
// unknown-field/type errors from applying patch over base.
func Validate(base *engine.DeviceConfig, patch map[string]any) error {
	_, err := engine.MergeDeviceConfig(base, patch)
	return err
}

var (
	// ErrUnknownTarget marks a target that names no GPU: an index out of
	// range, or a UUID, serial or bus ID that no device of the profile has.
	ErrUnknownTarget = errors.New("unknown GPU")

	// ErrAmbiguousTarget marks a target that names more than one GPU, as the
	// serial that the two GPUs of a GB200 superchip share does.
	ErrAmbiguousTarget = errors.New("ambiguous GPU")
)

// targetError is a target that names no single GPU. Its text is the whole
// message, worded for both callers, nvml-mock-ctl's --gpu and the fault API's
// path; Unwrap gives the sentinel that classifies it.
type targetError struct {
	kind error
	msg  string
}

func (e *targetError) Error() string { return e.msg }

func (e *targetError) Unwrap() error { return e.kind }

// targetErrorf is a targetError of the given kind.
func targetErrorf(kind error, format string, args ...any) error {
	return &targetError{kind: kind, msg: fmt.Sprintf(format, args...)}
}

// ResolveTarget interprets a --gpu spec: "all", a device index, a UUID,
// "serial:<serial>" or "bdf:<bus id>". Every kind is bounded by cfg.NumDevices,
// the GPUs served, when available, so a typo like `--gpu 8` on an 8-GPU node,
// or the UUID of a GPU the profile lists past the served count, fails loudly
// instead of silently writing overrides to a bucket no device ever reads.
//
// A target that names no GPU matches ErrUnknownTarget, and a serial that
// several GPUs share matches ErrAmbiguousTarget. An empty target, or a
// malformed serial or bus ID, matches neither: it is the caller's mistake,
// whatever the profile holds.
//
//nolint:cyclop // existing complexity; refactor deferred
func ResolveTarget(spec string, cfg *engine.Config) (Target, error) {
	// Before the UUID match, where a GPU whose profile declares no uuid has
	// the empty UUID.
	if spec == "" {
		return Target{}, errors.New("empty GPU target (want 'all', an index, a GPU UUID, serial:<serial> or bdf:<bus id>)")
	}
	if spec == "all" {
		return Target{All: true}, nil
	}
	if idx, err := strconv.Atoi(spec); err == nil {
		if cfg != nil && cfg.NumDevices > 0 && (idx < 0 || idx >= cfg.NumDevices) {
			return Target{}, targetErrorf(ErrUnknownTarget, "GPU index %d out of range [0,%d)", idx, cfg.NumDevices)
		}
		return Target{Index: idx}, nil
	}
	if serial, ok := strings.CutPrefix(spec, "serial:"); ok {
		return resolveSerial(serial, cfg)
	}
	if busID, ok := strings.CutPrefix(spec, "bdf:"); ok {
		return resolveBDF(busID, cfg)
	}
	if cfg != nil && cfg.YAMLConfig != nil {
		for _, dev := range cfg.YAMLConfig.Devices {
			if dev.UUID != spec {
				continue
			}
			// The profile lists the GPU, but the engine serves only the
			// first NumDevices.
			if cfg.NumDevices > 0 && (dev.Index < 0 || dev.Index >= cfg.NumDevices) {
				return Target{}, targetErrorf(ErrUnknownTarget,
					"UUID %q names GPU %d, out of range [0,%d)", spec, dev.Index, cfg.NumDevices)
			}
			return Target{Index: dev.Index}, nil
		}
	}
	return Target{}, targetErrorf(ErrUnknownTarget,
		"cannot resolve GPU target %q (not 'all', an index, a known UUID, serial:<serial> or bdf:<bus id>)", spec)
}

// resolveSerial finds the GPU with the given serial, as the profile declares
// it. The two GPUs of a GB200 superchip report one board serial, so a serial
// that several GPUs share fails instead of picking one of them.
func resolveSerial(serial string, cfg *engine.Config) (Target, error) {
	// Malformed, not unknown: an empty serial must never match a GPU whose
	// profile leaves the serial unset.
	if serial == "" {
		return Target{}, errors.New(`serial target needs a serial after "serial:"`)
	}
	if err := requireProfile(cfg); err != nil {
		return Target{}, err
	}

	var matches []int
	for i := range cfg.NumDevices {
		if cfg.GetDeviceConfig(i).Serial == serial {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 0:
		return Target{}, targetErrorf(ErrUnknownTarget, "no GPU has serial %q", serial)
	case 1:
		return Target{Index: matches[0]}, nil
	default:
		gpus := make([]string, len(matches))
		for k, i := range matches {
			gpus[k] = strconv.Itoa(i)
		}
		return Target{}, targetErrorf(ErrAmbiguousTarget,
			"serial %q matches GPUs %s; use bdf:<bus id>", serial, strings.Join(gpus, ", "))
	}
}

// resolveBDF finds the GPU the engine serves at the given PCI bus ID: the
// profile's pci.bus_id, or the base mock's address for a GPU that declares
// none. Both sides are compared as numbers, so the width of the domain and the
// case of the digits do not matter.
func resolveBDF(busID string, cfg *engine.Config) (Target, error) {
	want, ok := parseBDF(busID)
	if !ok {
		return Target{}, fmt.Errorf("bdf target %q is not a PCI bus ID (expected DDDD:BB:DD.F, DDDDDDDD:BB:DD.F or BB:DD.F)", busID)
	}
	if err := requireProfile(cfg); err != nil {
		return Target{}, err
	}

	for i := range cfg.NumDevices {
		// The served bus ID is read the way the engine reads it to serve the
		// device, so any spelling the engine accepts can match.
		domain, bus, device, function, err := engine.ParsePCIBusID(servedBusID(cfg, i))
		if err == nil && [4]uint32{domain, bus, device, function} == want {
			return Target{Index: i}, nil
		}
	}
	return Target{}, targetErrorf(ErrUnknownTarget, "no GPU has bus ID %q", busID)
}

// parseBDF reads a bus ID as DDDD:BB:DD.F, the way sysfs spells it, with the
// eight-digit domain of NVML's busId, or as BB:DD.F, domain 0, the short form
// engine.ParsePCIBusID and NVML's lookup by bus ID also read, in either case.
// So every bus ID the inventory lists, which a profile may spell short, names
// its GPU. It is stricter than engine.ParsePCIBusID, which takes any number of
// digits and ignores trailing text: a target is input to check, not a profile
// to interpret.
func parseBDF(busID string) ([4]uint32, bool) {
	if strings.Count(busID, ":") == 1 {
		busID = "0000:" + busID // the short form, in domain 0
	}
	domain, rest, _ := strings.Cut(busID, ":")
	bus, rest, _ := strings.Cut(rest, ":")
	device, function, _ := strings.Cut(rest, ".")
	if (len(domain) != 4 && len(domain) != 8) || len(bus) != 2 || len(device) != 2 || len(function) != 1 {
		return [4]uint32{}, false
	}

	var addr [4]uint32
	for i, field := range [...]string{domain, bus, device, function} {
		n, err := strconv.ParseUint(field, 16, 32)
		if err != nil {
			return [4]uint32{}, false
		}
		addr[i] = uint32(n)
	}
	return addr, true
}

// requireProfile fails a serial or bdf target when no profile is loaded:
// serials and bus IDs exist only in the profile.
func requireProfile(cfg *engine.Config) error {
	if cfg == nil || cfg.YAMLConfig == nil {
		return targetErrorf(ErrUnknownTarget, "serial and bdf targets need the profile")
	}
	return nil
}

// mergeInto recursively merges src into dst. Nested maps are merged; all other
// values replace the destination wholesale.
func mergeInto(dst, src map[string]any) {
	for k, sv := range src {
		if sm, ok := sv.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeInto(dm, sm)
				continue
			}
		}
		dst[k] = sv
	}
}
