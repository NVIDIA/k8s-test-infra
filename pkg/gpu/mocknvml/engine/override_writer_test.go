// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// persistSetterWrites points the override store at a temp document and installs
// a writer that records setter writes in it, which is the arrangement the
// bridge sets up in production. Without it a setter has nowhere to write and
// every round trip below would assert against a device that refused the write.
//
// Both the store and the writer are process-wide, so a test using this cannot
// run in parallel with another that does.
func persistSetterWrites(t *testing.T) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "overrides.yaml")

	// The clock never advances, so nothing here can pass by waiting out the
	// store's TTL: a getter sees a write only because the setter invalidated
	// the cache, which is what a consumer reading back its own write depends
	// on.
	frozen := time.Unix(0, 0)
	configOverrides = newConfigOverrideStoreAt(
		func() string { return path }, func() time.Time { return frozen })
	t.Cleanup(resetConfigOverrideStoreForTesting)

	SetOverrideWriter(&fileOverrideWriter{path: path})
	t.Cleanup(func() { SetOverrideWriter(nil) })
}

// fileOverrideWriter mirrors the writer the bridge installs, minus the flock a
// test's private temp file does not need. It exists so the engine's round trips
// run against a real document rather than a recording fake; the contract it
// stands in for — when a request counts as present, how an empty one is
// stored — is pinned by the mockctl tests that cover the production writer.
type fileOverrideWriter struct {
	path string
}

func (w *fileOverrideWriter) SetPowerLimit(index int, milliwatts uint32) error {
	return w.mutate(index, func(bucket map[string]any) error {
		deepMergeMaps(bucket, map[string]any{
			"power": map[string]any{"enforced_limit_mw": milliwatts},
		})
		return nil
	})
}

func (w *fileOverrideWriter) SetPersistenceMode(index int, enabled bool) error {
	return w.mutate(index, func(bucket map[string]any) error {
		bucket["persistence_mode"] = enableStateString(enabled)
		return nil
	})
}

func (w *fileOverrideWriter) SetDrainState(index int, draining bool) error {
	return w.mutate(index, func(bucket map[string]any) error {
		bucket["draining"] = draining
		return nil
	})
}

func (w *fileOverrideWriter) SetRemoved(index int, removed bool) error {
	return w.mutate(index, func(bucket map[string]any) error {
		bucket["removed"] = removed
		return nil
	})
}

func enableStateString(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

func (w *fileOverrideWriter) UpdateWorkloadProfiles(
	index int, apply func(base []uint32, present bool) ([]uint32, error),
) error {
	return w.mutate(index, func(bucket map[string]any) error {
		next, err := apply(requestedFromBucket(bucket))
		if err != nil {
			return err
		}
		if next == nil {
			next = []uint32{}
		}
		deepMergeMaps(bucket, map[string]any{
			"power": map[string]any{
				"workload_power_profiles": map[string]any{"requested": next},
			},
		})
		return nil
	})
}

func (w *fileOverrideWriter) SetNvlinkBwMode(index int, mode uint8, allDevices bool) error {
	patch := func(bucket map[string]any) error {
		deepMergeMaps(bucket, map[string]any{"nvlink_bw_mode": mode})
		return nil
	}
	if allDevices {
		// Mirrors mockctl.SetNvlinkBwMode: the write lands in the `all:`
		// bucket, and also drops the per-device copies, which would otherwise
		// outrank `all:` in the merge and mask it.
		return w.write(func(doc *ConfigOverrideDoc) (map[string]any, error) {
			for _, bucket := range doc.Devices {
				delete(bucket, "nvlink_bw_mode")
				delete(bucket, "nvlink_bw_mode_settle_at_ms")
			}
			if doc.All == nil {
				doc.All = map[string]any{}
			}
			return doc.All, nil
		}, patch)
	}
	return w.mutate(index, func(bucket map[string]any) error {
		// Mirrors mockctl.SetNvlinkBwMode: a synchronous set ends any async
		// transition still settling.
		delete(bucket, "nvlink_bw_mode_settle_at_ms")
		return patch(bucket)
	})
}

func (w *fileOverrideWriter) SetNvlinkBwModeAsync(index int, mode uint8, settleAt func() time.Time) (time.Time, error) {
	var at time.Time
	err := w.mutate(index, func(bucket map[string]any) error {
		at = settleAt()
		deepMergeMaps(bucket, map[string]any{
			"nvlink_bw_mode":              mode,
			"nvlink_bw_mode_settle_at_ms": at.UnixMilli(),
		})
		return nil
	})
	return at, err
}

func (w *fileOverrideWriter) SetNvlinkNvleReady(index int, ready bool) error {
	return w.mutate(index, func(bucket map[string]any) error {
		bucket["nvlink_nvle_ready"] = ready
		return nil
	})
}

func (w *fileOverrideWriter) LockNvlinkRemapTable(index int) error {
	return w.mutate(index, func(bucket map[string]any) error {
		bucket["nvlink_remap_table_locked"] = true
		return nil
	})
}

func (w *fileOverrideWriter) AddNvlinkNvleKeyPeer(index int, remoteAlid uint32) error {
	return w.mutate(index, func(bucket map[string]any) error {
		var peers []uint32
		if recorded, ok := bucket["nvlink_nvle_key_peers"].([]any); ok {
			for _, p := range recorded {
				peers = append(peers, uint32(p.(float64)))
			}
		}
		if slices.Contains(peers, remoteAlid) {
			return nil
		}
		peers = append(peers, remoteAlid)
		slices.Sort(peers)
		bucket["nvlink_nvle_key_peers"] = peers
		return nil
	})
}

func (w *fileOverrideWriter) SetNvlinkLowPowerThreshold(index int, threshold *uint32) error {
	return w.mutate(index, func(bucket map[string]any) error {
		if threshold == nil {
			delete(bucket, "nvlink_low_power_threshold")
			return nil
		}
		deepMergeMaps(bucket, map[string]any{"nvlink_low_power_threshold": *threshold})
		return nil
	})
}

func (w *fileOverrideWriter) SetApplicationsClocks(index int, memMHz, graphicsMHz uint32) error {
	return w.mutate(index, func(bucket map[string]any) error {
		deepMergeMaps(bucket, map[string]any{
			"clocks": map[string]any{"memory_app": memMHz, "graphics_app": graphicsMHz},
		})
		return nil
	})
}

func (w *fileOverrideWriter) SetLockedClocks(index int, domain ClockDomain, r *ClockRangeConfig) error {
	key := "locked_" + string(domain)
	return w.mutate(index, func(bucket map[string]any) error {
		if r == nil {
			if clocks, ok := bucket["clocks"].(map[string]any); ok {
				delete(clocks, key)
			}
			return nil
		}
		deepMergeMaps(bucket, map[string]any{
			"clocks": map[string]any{key: map[string]any{"min_mhz": r.MinMHz, "max_mhz": r.MaxMHz}},
		})
		return nil
	})
}

func (w *fileOverrideWriter) SetClockOffset(index int, domain ClockDomain, offsetMHz int32) error {
	return w.mutate(index, func(bucket map[string]any) error {
		deepMergeMaps(bucket, map[string]any{
			"clocks": map[string]any{"offsets": map[string]any{
				string(domain): map[string]any{"offset_mhz": offsetMHz},
			}},
		})
		return nil
	})
}

func (w *fileOverrideWriter) UpdateFanControl(
	index int, apply func(base []FanControlConfig, present bool) ([]FanControlConfig, error),
) error {
	return w.mutate(index, func(bucket map[string]any) error {
		next, err := apply(fanControlsFromBucket(bucket))
		if err != nil {
			return err
		}
		if next == nil {
			next = []FanControlConfig{}
		}
		deepMergeMaps(bucket, map[string]any{
			"fan": map[string]any{"controls": next},
		})
		return nil
	})
}

func (w *fileOverrideWriter) SetPowerMizerMode(index int, mode string) error {
	return w.patch(index, map[string]any{"power": map[string]any{"power_mizer_mode": mode}})
}

func (w *fileOverrideWriter) SetPowerSmoothingState(index int, enabled bool) error {
	return w.patch(index, map[string]any{
		"power": map[string]any{"smoothing": map[string]any{"state": enableStateString(enabled)}},
	})
}

func (w *fileOverrideWriter) SetPowerSmoothingActiveProfile(index int, profileID uint32) error {
	return w.patch(index, map[string]any{
		"power": map[string]any{"smoothing": map[string]any{"active_profile": profileID}},
	})
}

func (w *fileOverrideWriter) SetAdaptiveTGPRequest(index int, enabled bool) error {
	return w.patch(index, map[string]any{
		"power": map[string]any{"adaptive_tgp": map[string]any{"requested": enableStateString(enabled)}},
	})
}

func (w *fileOverrideWriter) SetPowerSmoothingProfileParam(
	index int, profileID uint32, param PowerSmoothingParam, value float64,
) error {
	return w.patch(index, PowerSmoothingProfilePatch(profileID, param, value))
}

func (w *fileOverrideWriter) SetAccountingMode(index int, enabled bool) error {
	accounting := map[string]any{"mode": enableStateString(enabled)}
	if !enabled {
		accounting["terminated"] = []any{}
	}
	return w.patch(index, map[string]any{"accounting": accounting})
}

func (w *fileOverrideWriter) ClearAccountingPids(index int) error {
	return w.patch(index, map[string]any{"accounting": map[string]any{"terminated": []any{}}})
}

func (w *fileOverrideWriter) SetEccModePending(index int, enabled bool) error {
	return w.patch(index, map[string]any{"ecc": map[string]any{"mode_pending": enableStateString(enabled)}})
}

func (w *fileOverrideWriter) ClearEccErrorCounts(index int, scope EccCounterScope) error {
	return w.patch(index, EccClearPatch(scope))
}

func (w *fileOverrideWriter) SetDramEncryptionPending(index int, enabled bool) error {
	return w.patch(index, map[string]any{"ecc": map[string]any{
		"dram_encryption": map[string]any{"mode_pending": enableStateString(enabled)},
	}})
}

func (w *fileOverrideWriter) SetCoCoGpusReady(ready, profileReady, revokes bool) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	if revoked, _ := doc.All["coco_gpus_revoked"].(bool); revoked {
		return ErrCoCoGpusRevoked
	}
	patch := map[string]any{"coco_gpus_ready": ready}
	if !ready && revokes && w.refuseWhileReady(profileReady) != nil {
		patch["coco_gpus_revoked"] = true
	}
	return w.patchAll(patch)
}

// The guarded writer mirrors mockctl: the ready state is judged from the
// document it is about to write, not from the engine's cached snapshot.
func (w *fileOverrideWriter) SetCoCoKeyRotationThreshold(advantage uint64, profileReady bool) error {
	if err := w.refuseWhileReady(profileReady); err != nil {
		return err
	}
	return w.patchAll(map[string]any{"coco_key_rotation_attacker_advantage": advantage})
}

func (w *fileOverrideWriter) refuseWhileReady(profileReady bool) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	ready := profileReady
	if v, ok := doc.All["coco_gpus_ready"].(bool); ok {
		ready = v
	}
	if revoked, _ := doc.All["coco_gpus_revoked"].(bool); ready || revoked {
		return ErrCoCoGpusReady
	}
	return nil
}

// patchAll merges patch into the `all:` bucket, as the node-wide mockctl
// setters do.
func (w *fileOverrideWriter) patchAll(patch map[string]any) error {
	return w.write(func(doc *ConfigOverrideDoc) (map[string]any, error) {
		if doc.All == nil {
			doc.All = map[string]any{}
		}
		return doc.All, nil
	}, func(bucket map[string]any) error {
		deepMergeMaps(bucket, patch)
		return nil
	})
}

func (w *fileOverrideWriter) SetMemoryLimit(index int, namespace string, limit *MemoryLimitConfig) error {
	return w.patch(index, MemoryLimitPatch(namespace, limit))
}

func (w *fileOverrideWriter) SetComputeMode(index int, mode string) error {
	return w.patch(index, map[string]any{"compute_mode": mode})
}

func (w *fileOverrideWriter) SetGpuOperationModePending(index int, mode string) error {
	return w.patch(index, map[string]any{"gpu_operation_mode": map[string]any{"pending": mode}})
}

// Mirrors mockctl.SetVirtualizationMode: MIG is judged from the document it is
// about to write, merged over the profile, not from the engine's snapshot.
func (w *fileOverrideWriter) SetVirtualizationMode(index int, mode string, base *DeviceConfig) error {
	if mode == VirtualizationModeHostVGPU {
		doc, err := w.load()
		if err != nil {
			return err
		}
		dev, err := MergeDeviceConfig(base, doc.DeviceConfigOverride(index))
		if err != nil {
			return err
		}
		if dev.MIGEnabled() {
			return ErrMIGOnVGPUHost
		}
	}
	return w.patch(index, map[string]any{"virtualization": map[string]any{"mode": mode}})
}

// Mirrors mockctl.SetVgpuSchedulerState, judging the write from the document
// merged over the profile.
func (w *fileOverrideWriter) SetVgpuSchedulerState(index int, policy string, avgFactor, frequencyHz uint32, base *DeviceConfig) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	dev, err := MergeDeviceConfig(base, doc.DeviceConfigOverride(index))
	if err != nil {
		return err
	}
	avgFactor, frequencyHz, err = dev.VgpuSchedulerSettable(policy, avgFactor, frequencyHz)
	if err != nil {
		return err
	}
	return w.patch(index, map[string]any{"virtualization": map[string]any{"vgpu": map[string]any{"scheduler": map[string]any{
		"policy": policy, "avg_factor": avgFactor, "frequency_hz": frequencyHz,
	}}}})
}

// Mirrors mockctl.SetVgpuHeterogeneousMode.
func (w *fileOverrideWriter) SetVgpuHeterogeneousMode(index int, enabled bool, base *DeviceConfig) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	dev, err := MergeDeviceConfig(base, doc.DeviceConfigOverride(index))
	if err != nil {
		return err
	}
	if err := dev.VgpuHeterogeneousModeSettable(); err != nil {
		return err
	}
	return w.patch(index, map[string]any{"virtualization": map[string]any{"vgpu": map[string]any{"heterogeneous_mode": enabled}}})
}

// Mirrors mockctl.SetVgpuCapability.
func (w *fileOverrideWriter) SetVgpuCapability(index int, name string, value uint32, base *DeviceConfig) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	dev, err := MergeDeviceConfig(base, doc.DeviceConfigOverride(index))
	if err != nil {
		return err
	}
	if err := dev.VgpuCapabilitySettable(name, value); err != nil {
		return err
	}
	return w.patch(index, map[string]any{"virtualization": map[string]any{"vgpu": map[string]any{"capabilities": map[string]any{name: value}}}})
}

func (w *fileOverrideWriter) SetApplicationsClocksRestriction(index int, restricted bool) error {
	state := apiUnrestricted
	if restricted {
		state = apiRestricted
	}
	return w.patch(index, map[string]any{"api_restrictions": map[string]any{"applications_clocks": state}})
}

func (w *fileOverrideWriter) SetTargetTemperature(index int, celsius int) error {
	return w.patch(index, map[string]any{"thermal": map[string]any{"applied_target_temperature_c": celsius}})
}

func (w *fileOverrideWriter) SetRusdPollMask(index int, mask uint64) error {
	return w.patch(index, map[string]any{"rusd_poll_mask": formatHexID(mask)})
}

func (w *fileOverrideWriter) SetVgpuEncoderCapacity(index int, instanceID, percent uint32) error {
	return w.patch(index, map[string]any{"virtualization": map[string]any{"vgpu": map[string]any{
		"encoder_capacity": map[string]any{strconv.FormatUint(uint64(instanceID), 10): percent},
	}}})
}

func (w *fileOverrideWriter) patch(index int, patch map[string]any) error {
	return w.mutate(index, func(bucket map[string]any) error {
		deepMergeMaps(bucket, patch)
		return nil
	})
}

func (w *fileOverrideWriter) mutate(index int, patch func(bucket map[string]any) error) error {
	return w.write(func(doc *ConfigOverrideDoc) (map[string]any, error) {
		if doc.Devices == nil {
			doc.Devices = map[string]map[string]any{}
		}
		key := strconv.Itoa(index)
		if doc.Devices[key] == nil {
			doc.Devices[key] = map[string]any{}
		}
		return doc.Devices[key], nil
	}, patch)
}

func (w *fileOverrideWriter) write(
	bucket func(*ConfigOverrideDoc) (map[string]any, error),
	patch func(map[string]any) error,
) error {
	doc, err := w.load()
	if err != nil {
		return err
	}
	b, err := bucket(doc)
	if err != nil {
		return err
	}
	if err := patch(b); err != nil {
		return err
	}

	out, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	// Publish atomically, as mockctl does, so concurrent readers never observe
	// a truncated document mid-write.
	tmp, err := os.CreateTemp(filepath.Dir(w.path), ".overrides-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, w.path)
}

func (w *fileOverrideWriter) load() (*ConfigOverrideDoc, error) {
	data, err := os.ReadFile(w.path)
	if errors.Is(err, os.ErrNotExist) {
		return &ConfigOverrideDoc{}, nil
	}
	if err != nil {
		return nil, err
	}
	doc, err := ParseConfigOverride(data)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return &ConfigOverrideDoc{}, nil
	}
	return doc, nil
}

// requestedFromBucket reads the request already recorded for a device, typed,
// and reports whether one was recorded at all.
func requestedFromBucket(bucket map[string]any) (requested []uint32, present bool) {
	merged, err := MergeDeviceConfig(&DeviceConfig{}, bucket)
	if err != nil || merged.Power == nil || merged.Power.WorkloadProfiles == nil ||
		merged.Power.WorkloadProfiles.Requested == nil {
		return nil, false
	}
	return merged.Power.WorkloadProfiles.Requested, true
}

// fanControlsFromBucket reads the per-fan control state already recorded for a
// device, typed, and reports whether any was recorded at all.
func fanControlsFromBucket(bucket map[string]any) (controls []FanControlConfig, present bool) {
	merged, err := MergeDeviceConfig(&DeviceConfig{}, bucket)
	if err != nil || merged.Fan == nil || merged.Fan.Controls == nil {
		return nil, false
	}
	return merged.Fan.Controls, true
}

// TestSetters_DeclineWithoutAWriter covers a consumer that links the engine
// without the bridge that installs a writer. Reporting success for a cap that
// was recorded nowhere is the failure this guards against.
func TestSetters_DeclineWithoutAWriter(t *testing.T) {
	dev := powerCappableDevice(t)

	require.Equal(t, nvml.ERROR_NO_PERMISSION, dev.SetPowerManagementLimit(250000),
		"a setter with nowhere to record the write must not report success")
	require.Equal(t, nvml.ERROR_NO_PERMISSION, dev.SetPersistenceMode(nvml.FEATURE_DISABLED))
}

// TestNvlinkSetters_DeclineWithoutAWriter covers the same contract for the
// NVLink setters. Each is gated on a different part of the profile's nvlink
// block, so each needs its own device to get past the gate and reach the
// writer lookup being asserted here.
func TestNvlinkSetters_DeclineWithoutAWriter(t *testing.T) {
	perDevice := bwDevice(t, bwFabric(t, deviceBwMode(nil, nil)))
	require.Equal(t, nvml.ERROR_NO_PERMISSION, perDevice.SetMockNvlinkBwMode(3, false),
		"bandwidth mode with nowhere to record the write")

	require.Equal(t, nvml.ERROR_NO_PERMISSION, bwSwitchFabricDevice(t).SetMockNvLinkLowPowerThreshold(500),
		"low-power threshold with nowhere to record the write")

	require.Equal(t, nvml.ERROR_NO_PERMISSION, bwEngine(t, systemBwMode(nil, nil)).SystemSetNvlinkBwMode(3),
		"node-wide bandwidth mode with nowhere to record the write")
}
