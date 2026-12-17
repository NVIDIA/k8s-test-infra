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

// Persisting the writes NVML setters make, for the same reason ResetDevice
// exists: the mock library serves them from a CGo callback with no command
// dispatcher around it.
//
// On real hardware these are driver-level writes visible to the whole node.
// Every consumer loads its own copy of the mock, so holding them in process
// memory made a read-after-write across two processes report the old value —
// `nvidia-smi -pl` followed by a separate `nvidia-smi` being the obvious case.
// Routing them through the override document puts them in the only state the
// processes share.

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// errNoOverrideDocument reports a mock with nowhere to persist to. Unlike a
// reset, which has nothing to do when no state was ever injected, a setter that
// cannot record its write has failed and must say so.
var errNoOverrideDocument = errors.New("no override document configured")

// SetPowerLimit persists a power cap for one device. The engine still clamps
// the value to the profile's [min_limit_mw, max_limit_mw] envelope on read, so
// callers that need the clamped value must read it back.
func SetPowerLimit(path string, index int, milliwatts uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, PowerLimitPatch(milliwatts))
		return nil
	})
}

// SetPersistenceMode persists whether persistence mode is enabled on one device.
func SetPersistenceMode(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{"persistence_mode": enableState(enabled)})
		return nil
	})
}

// SetDrainState persists the drain state nvmlDeviceModifyDrainState applied.
func SetDrainState(path string, index int, draining bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{"draining": draining})
		return nil
	})
}

// SetRemoved persists whether a GPU was removed from the driver, the state
// nvmlDeviceRemoveGpu sets and nvmlDeviceDiscoverGpus clears.
func SetRemoved(path string, index int, removed bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{"removed": removed})
		return nil
	})
}

// SetPowerMizerMode persists the PowerMizer mode nvmlDeviceSetPowerMizerMode_v1
// applied, spelled the way the profile schema names it.
func SetPowerMizerMode(path string, index int, mode string) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{"power": map[string]any{"power_mizer_mode": mode}})
		return nil
	})
}

// SetPowerSmoothingState persists whether power smoothing is enabled on one
// device.
func SetPowerSmoothingState(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, powerSmoothingPatch(map[string]any{"state": enableState(enabled)}))
		return nil
	})
}

// SetPowerSmoothingActiveProfile persists the preset profile
// nvmlDevicePowerSmoothingActivatePresetProfile made active.
func SetPowerSmoothingActiveProfile(path string, index int, profileID uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, powerSmoothingPatch(map[string]any{"active_profile": profileID}))
		return nil
	})
}

// SetPowerSmoothingProfileParam persists one preset profile parameter. Only
// that parameter is written, so the rest of the preset stays the profile's.
func SetPowerSmoothingProfileParam(
	path string, index int, profileID uint32, param engine.PowerSmoothingParam, value float64,
) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, engine.PowerSmoothingProfilePatch(profileID, param, value))
		return nil
	})
}

func powerSmoothingPatch(fields map[string]any) map[string]any {
	return map[string]any{"power": map[string]any{"smoothing": fields}}
}

// SetAdaptiveTGPRequest persists the in-band Adaptive TGP Mode request
// nvmlDeviceSetAdaptiveTgpMode_v1 applied. The administrator policy stays the
// profile's.
func SetAdaptiveTGPRequest(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{
			"power": map[string]any{"adaptive_tgp": map[string]any{"requested": enableState(enabled)}},
		})
		return nil
	})
}

// SetAccountingMode persists whether per-process accounting is enabled on one
// device. Disabling also records an empty terminated list, because turning
// accounting off clears every record the driver held.
func SetAccountingMode(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		patch := map[string]any{"mode": enableState(enabled)}
		if !enabled {
			patch[accountingTerminatedKey] = []any{}
		}
		d.SetFields(Target{Index: index}, map[string]any{"accounting": patch})
		return nil
	})
}

// ClearAccountingPids persists the clear nvmlDeviceClearAccountingPids applied.
// It records an empty list rather than deleting the key, because the records it
// clears may come from the profile, and only an explicit empty list outranks
// them in the merge.
func ClearAccountingPids(path string, index int) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{
			"accounting": map[string]any{accountingTerminatedKey: []any{}},
		})
		return nil
	})
}

// SetEccModePending persists the ECC mode that applies after the next GPU
// reset. The current mode is not written: a mode change is a reset away on
// hardware, so the two diverge until then.
func SetEccModePending(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{
			"ecc": map[string]any{"mode_pending": enableState(enabled)},
		})
		return nil
	})
}

// SetCoCoGpusReady persists the Confidential Compute GPUs ready state
// nvmlSystemSetConfComputeGpusReadyState applied. It is node-wide, so it lands
// in the `all:` bucket the system getter reads.
//
// With revokes set, clearing a ready state revokes the GPUs instead, and once
// revoked every write refuses with engine.ErrCoCoGpusRevoked. Both are judged
// under the write's lock, as cocoGpusReady judges the ready state.
func SetCoCoGpusReady(path string, ready, profileReady, revokes bool) error {
	return mutateDevice(path, func(d *Doc) error {
		if cocoGpusRevoked(d) {
			return engine.ErrCoCoGpusRevoked
		}
		fields := map[string]any{cocoGpusReadyKey: ready}
		if !ready && revokes && cocoGpusReady(d, profileReady) {
			fields[cocoGpusRevokedKey] = true
		}
		d.SetFields(Target{All: true}, fields)
		return nil
	})
}

// ClearEccErrorCounts persists the zeroing of one scope of ECC counters.
func ClearEccErrorCounts(path string, index int, scope engine.EccCounterScope) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, engine.EccClearPatch(scope))
		return nil
	})
}

// SetCoCoKeyRotationThreshold persists the key rotation attacker
// advantage nvmlSystemSetConfComputeKeyRotationThresholdInfo applied, in the
// `all:` bucket for the same reason as the ready state. It refuses with
// engine.ErrCoCoGpusReady while the GPUs are ready; see
// cocoGpusReady.
func SetCoCoKeyRotationThreshold(path string, advantage uint64, profileReady bool) error {
	return mutateDevice(path, func(d *Doc) error {
		if cocoGpusReady(d, profileReady) || cocoGpusRevoked(d) {
			return engine.ErrCoCoGpusReady
		}
		d.SetFields(Target{All: true}, map[string]any{cocoKeyRotationKey: advantage})
		return nil
	})
}

// SetDramEncryptionPending persists the DRAM encryption mode the next reboot
// applies.
func SetDramEncryptionPending(path string, index int, enabled bool) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{
			"ecc": map[string]any{"dram_encryption": map[string]any{"mode_pending": enableState(enabled)}},
		})
		return nil
	})
}

// Override keys of the node-wide Confidential Compute state.
const (
	cocoGpusReadyKey   = "coco_gpus_ready"
	cocoGpusRevokedKey = "coco_gpus_revoked"
	cocoKeyRotationKey = "coco_key_rotation_attacker_advantage"
)

// cocoGpusReady reports whether the GPUs are accepting work, read from
// the document under the caller's lock: the recorded ready state, or the
// profile's when none is recorded. The engine has already checked a cached
// snapshot, but another process may have made the GPUs ready since, and only
// a decision made under the lock that commits the write is current.
func cocoGpusReady(d *Doc, profileReady bool) bool {
	if v, ok := d.All[cocoGpusReadyKey].(bool); ok {
		return v
	}
	return profileReady
}

// cocoGpusRevoked reports whether the GPUs were revoked, read from the
// document under the caller's lock.
func cocoGpusRevoked(d *Doc) bool {
	v, _ := d.All[cocoGpusRevokedKey].(bool)
	return v
}

// SetMemoryLimit persists the GPU memory limit nvmlDeviceSetMemoryLimits_v1
// applied to one cgroup on one device. A nil limit is the clear.
func SetMemoryLimit(path string, index int, namespace string, limit *engine.MemoryLimitConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, engine.MemoryLimitPatch(namespace, limit))
		return nil
	})
}

// SetComputeMode persists the compute mode nvmlDeviceSetComputeMode applied.
func SetComputeMode(path string, index int, mode string) error {
	return setDeviceFields(path, index, map[string]any{"compute_mode": mode})
}

// SetGpuOperationModePending persists the GPU operation mode the next GPU reset
// applies.
func SetGpuOperationModePending(path string, index int, mode string) error {
	return setDeviceFields(path, index, map[string]any{
		"gpu_operation_mode": map[string]any{"pending": mode},
	})
}

// SetVirtualizationMode persists the virtualization mode
// nvmlDeviceSetVirtualizationMode applied.
//
// Becoming a vGPU host is refused with engine.ErrMIGOnVGPUHost when MIG is on,
// judged under the write's lock from the document merged over base, the
// device's profile config. MIGTx.VgpuHost holds the mirror check, so of two
// processes racing to turn on MIG and host mode, the second always refuses.
func SetVirtualizationMode(path string, index int, mode string, base *engine.DeviceConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		if mode == engine.VirtualizationModeHostVGPU {
			dev, err := d.resolveDevice(index, base)
			if err != nil {
				return err
			}
			if dev.MIGEnabled() {
				return engine.ErrMIGOnVGPUHost
			}
		}
		d.SetFields(Target{Index: index}, map[string]any{
			"virtualization": map[string]any{"mode": mode},
		})
		return nil
	})
}

// SetVgpuSchedulerState persists the vGPU scheduler
// nvmlDeviceSetVgpuSchedulerState set, its parameters clamped into the
// capabilities. It refuses, under the lock, a GPU that the document has since
// made a non-host, put in MIG mode, started instances on or whose
// capabilities it has narrowed to exclude the policy; the errors are
// DeviceConfig.VgpuSchedulerSettable's.
func SetVgpuSchedulerState(path string, index int, policy string, avgFactor, frequencyHz uint32, base *engine.DeviceConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		dev, err := d.resolveDevice(index, base)
		if err != nil {
			return err
		}
		avgFactor, frequencyHz, err = dev.VgpuSchedulerSettable(policy, avgFactor, frequencyHz)
		if err != nil {
			return err
		}
		d.SetFields(Target{Index: index}, map[string]any{
			"virtualization": map[string]any{"vgpu": map[string]any{"scheduler": map[string]any{
				"policy":       policy,
				"avg_factor":   avgFactor,
				"frequency_hz": frequencyHz,
			}}},
		})
		return nil
	})
}

// SetVgpuHeterogeneousMode persists the vGPU heterogeneous mode
// nvmlDeviceSetVgpuHeterogeneousMode set. It refuses, under the lock, a GPU
// that the document has since made a non-host, put in MIG mode or started
// instances on; the errors are DeviceConfig.VgpuHeterogeneousModeSettable's.
func SetVgpuHeterogeneousMode(path string, index int, enabled bool, base *engine.DeviceConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		dev, err := d.resolveDevice(index, base)
		if err != nil {
			return err
		}
		if err := dev.VgpuHeterogeneousModeSettable(); err != nil {
			return err
		}
		d.SetFields(Target{Index: index}, map[string]any{
			"virtualization": map[string]any{"vgpu": map[string]any{"heterogeneous_mode": enabled}},
		})
		return nil
	})
}

// SetVgpuCapability persists the device vGPU capability
// nvmlDeviceSetVgpuCapabilities set, by its config name. It refuses, under
// the lock, a GPU that the document has since made a non-host or no longer
// lets take the value; the errors are DeviceConfig.VgpuCapabilitySettable's.
func SetVgpuCapability(path string, index int, name string, value uint32, base *engine.DeviceConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		dev, err := d.resolveDevice(index, base)
		if err != nil {
			return err
		}
		if err := dev.VgpuCapabilitySettable(name, value); err != nil {
			return err
		}
		d.SetFields(Target{Index: index}, map[string]any{
			"virtualization": map[string]any{"vgpu": map[string]any{"capabilities": map[string]any{name: value}}},
		})
		return nil
	})
}

// resolveDevice is the config the engine will run device index on, merging
// the document over base, the device's profile config, the way the engine
// does. A writer judging its write against the device's state reads it here,
// under its lock, rather than from the engine's possibly stale view.
func (d *Doc) resolveDevice(index int, base *engine.DeviceConfig) (*engine.DeviceConfig, error) {
	if base == nil {
		base = &engine.DeviceConfig{}
	}
	overrides := &engine.ConfigOverrideDoc{All: d.All, Devices: d.Devices}
	dev, err := engine.MergeDeviceConfig(base, overrides.DeviceConfigOverride(index))
	if err != nil {
		return nil, fmt.Errorf("resolving device %d: %w", index, err)
	}
	return dev, nil
}

// SetApplicationsClocksRestriction persists whether only root may change the
// applications clocks, as nvmlDeviceSetAPIRestriction set it.
func SetApplicationsClocksRestriction(path string, index int, restricted bool) error {
	state := "unrestricted"
	if restricted {
		state = "restricted"
	}
	return setDeviceFields(path, index, map[string]any{
		"api_restrictions": map[string]any{"applications_clocks": state},
	})
}

// SetTargetTemperature persists the target temperature
// nvmlDeviceSetTemperatureThreshold applied.
func SetTargetTemperature(path string, index int, celsius int) error {
	return setDeviceFields(path, index, map[string]any{
		"thermal": map[string]any{"applied_target_temperature_c": celsius},
	})
}

// SetRusdPollMask persists the polling mask nvmlDeviceSetRusdSettings_v1 set.
// It is written as the quoted hex string the config schema takes, because a
// number would pass through a float64 and lose the mask's upper bits.
func SetRusdPollMask(path string, index int, mask uint64) error {
	return setDeviceFields(path, index, map[string]any{
		"rusd_poll_mask": fmt.Sprintf("0x%016x", mask),
	})
}

func setDeviceFields(path string, index int, fields map[string]any) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, fields)
		return nil
	})
}

// accountingTerminatedKey is the accounting field both accounting setters
// empty.
const accountingTerminatedKey = "terminated"

// enableState spells a toggle the way the profile schema does.
func enableState(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

// UpdateWorkloadProfiles persists a new requested workload power profile list
// for one device, computed by apply from the list already on disk.
//
// The caller supplies apply rather than a finished list because the NVML
// operations are read-modify-write — SET adds to the request — and the base has
// to be read under the same lock as the write, or two concurrent callers each
// compute from the same base and one update is lost.
//
// present distinguishes "nothing has been written" from "written, then
// cleared". Only the former may fall back to the request configured in the
// profile; the latter is a caller that deliberately asked for none.
func UpdateWorkloadProfiles(
	path string, index int, apply func(base []uint32, present bool) ([]uint32, error),
) error {
	return mutateDevice(path, func(d *Doc) error {
		next, err := apply(d.WorkloadRequestedProfiles(index))
		if err != nil {
			return err
		}
		d.SetFields(Target{Index: index}, WorkloadProfilesPatch(next))
		return nil
	})
}

// SetNvlinkBwMode persists an NVLink Reduced Bandwidth Mode. allDevices routes
// the write to the `all:` bucket, which is how the node-wide NVML pair records
// a mode that belongs to the node rather than to one GPU.
//
// A node-wide write also drops the mode any per-device write left behind, so
// that every GPU reports the new one. On real hardware the node-wide call moves
// the whole node, and the per-device field outranks `all:` in the merge — so
// without this an earlier per-device set would keep masking a later node-wide
// one. Only the bandwidth mode is cleared; the rest of a device's injected
// state has nothing to do with this API.
func SetNvlinkBwMode(path string, index int, mode uint8, allDevices bool) error {
	return mutateDevice(path, func(d *Doc) error {
		// A synchronous set returns once the mode has changed, so it
		// supersedes an async set still settling rather than leaving the
		// fabric announcing that set's transition.
		if allDevices {
			d.ClearDeviceField(nvlinkBwModeKey)
			d.ClearDeviceField(nvlinkBwModeSettleAtKey)
		} else {
			d.ClearField(Target{Index: index}, nvlinkBwModeSettleAtKey)
		}
		d.SetFields(nvlinkTarget(index, allDevices), NvlinkBwModePatch(mode))
		return nil
	})
}

// SetNvlinkBwModeAsync persists a per-device bandwidth mode set by
// nvmlDeviceSetNvlinkBwModeAsync_v1, together with when it completes, and
// returns that time. Both go in one write so a reader in another process
// never sees the new mode without the in-flight fabric state that announces
// it.
//
// settleAt is called once the document lock is held rather than before: a
// deadline taken before a long wait on the lock could already have passed by
// the time it is written, and no reader would ever see the set in flight.
func SetNvlinkBwModeAsync(path string, index int, mode uint8, settleAt func() time.Time) (time.Time, error) {
	var at time.Time
	err := mutateDevice(path, func(d *Doc) error {
		at = settleAt()
		patch := NvlinkBwModePatch(mode)
		patch[nvlinkBwModeSettleAtKey] = at.UnixMilli()
		d.SetFields(Target{Index: index}, patch)
		return nil
	})
	return at, err
}

// UpdateFanControl persists new per-fan control state for one device, computed
// by apply from the state already on disk.
//
// apply takes the whole list for the same reason UpdateWorkloadProfiles does:
// the NVML fan setters address one fan while the recorded state covers every
// one, so the base has to be read under the same lock as the write or two
// callers writing different fans lose one of the two writes.
func UpdateFanControl(
	path string, index int,
	apply func(base []engine.FanControlConfig, present bool) ([]engine.FanControlConfig, error),
) error {
	return mutateDevice(path, func(d *Doc) error {
		next, err := apply(d.FanControls(index))
		if err != nil {
			return err
		}
		d.SetFields(Target{Index: index}, FanControlPatch(next))
		return nil
	})
}

// SetNvlinkLowPowerThreshold persists an NVLink low-power threshold for one
// device. A nil threshold removes the recorded value so the device falls back
// to the driver default, which is what the setter's reset sentinel means.
func SetNvlinkLowPowerThreshold(path string, index int, threshold *uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		if threshold == nil {
			d.ClearField(Target{Index: index}, nvlinkLowPowerThresholdKey)
			return nil
		}
		d.SetFields(Target{Index: index}, NvlinkLowPowerThresholdPatch(*threshold))
		return nil
	})
}

// SetNvlinkNvleReady persists whether NVLE is ready on one device, as
// nvmlDeviceSetNvlinkNvleReady_v1 set it.
func SetNvlinkNvleReady(path string, index int, ready bool) error {
	return setDeviceFields(path, index, map[string]any{nvlinkNvleReadyKey: ready})
}

// LockNvlinkRemapTable persists that nvmlDeviceLockNvlinkRemapTable_v1 locked
// one device's NVLink remap table.
func LockNvlinkRemapTable(path string, index int) error {
	return setDeviceFields(path, index, map[string]any{nvlinkRemapTableLockedKey: true})
}

// AddNvlinkNvleKeyPeer persists that one device set an NVLE key up with the GPU
// of remoteAlid. The recorded list is read under the same lock as the write,
// so concurrent setups with different peers each keep theirs.
func AddNvlinkNvleKeyPeer(path string, index int, remoteAlid uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		peers, err := d.nvleKeyPeers(index)
		if err != nil {
			return err
		}
		if slices.Contains(peers, remoteAlid) {
			return nil
		}
		peers = append(peers, remoteAlid)
		slices.Sort(peers)
		d.SetFields(Target{Index: index}, map[string]any{nvlinkNvleKeyPeersKey: peers})
		return nil
	})
}

// nvleKeyPeers is the peer list the running mock would read for device index.
func (d *Doc) nvleKeyPeers(index int) ([]uint32, error) {
	merged, err := d.resolveDevice(index, nil)
	if err != nil {
		return nil, err
	}
	return slices.Clone(merged.NVLinkNvleKeyPeers), nil
}

// SetApplicationsClocks persists the applications clocks for one device. A
// reset writes the board defaults through here too, so the pair is always
// recorded rather than cleared.
func SetApplicationsClocks(path string, index int, memMHz, graphicsMHz uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, ApplicationsClocksPatch(memMHz, graphicsMHz))
		return nil
	})
}

// SetLockedClocks persists the range one clock domain is locked to. A nil
// range is the reset setters, and records an explicit unlock rather than
// deleting the device's lock: unlike a power cap, whose reset falls back to the
// profile's value, an unlocked GPU is the driver default, so a lock inherited
// from the profile or the `all:` bucket must not reappear through the merge.
func SetLockedClocks(path string, index int, domain engine.ClockDomain, r *engine.ClockRangeConfig) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, LockedClocksPatch(domain, r))
		return nil
	})
}

// SetClockOffset persists the offset applied to one clock domain.
func SetClockOffset(path string, index int, domain engine.ClockDomain, offsetMHz int32) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, ClockOffsetPatch(domain, offsetMHz))
		return nil
	})
}

// ApplicationsClocksPatch builds an override patch recording the applications
// clocks nvmlDeviceSetApplicationsClocks applied.
func ApplicationsClocksPatch(memMHz, graphicsMHz uint32) map[string]any {
	return map[string]any{
		"clocks": map[string]any{"memory_app": memMHz, "graphics_app": graphicsMHz},
	}
}

// LockedClocksPatch builds an override patch recording the range
// nvmlDeviceSetGpuLockedClocks or nvmlDeviceSetMemoryLockedClocks applied, or
// for a nil range the unlock their resets applied.
func LockedClocksPatch(domain engine.ClockDomain, r *engine.ClockRangeConfig) map[string]any {
	var lock any
	if r != nil {
		lock = map[string]any{"min_mhz": r.MinMHz, "max_mhz": r.MaxMHz}
	}
	return map[string]any{"clocks": map[string]any{lockedClocksKey(domain): lock}}
}

// ClockOffsetPatch builds an override patch recording the offset
// nvmlDeviceSetClockOffsets applied. Only offset_mhz is written: the range it
// was validated against belongs to the board and stays the profile's.
func ClockOffsetPatch(domain engine.ClockDomain, offsetMHz int32) map[string]any {
	return map[string]any{
		"clocks": map[string]any{
			"offsets": map[string]any{string(domain): map[string]any{"offset_mhz": offsetMHz}},
		},
	}
}

// lockedClocksKey is the clocks field a domain's lock is recorded under.
func lockedClocksKey(domain engine.ClockDomain) string {
	return "locked_" + string(domain)
}

// nvlinkTarget selects the bucket an NVLink write lands in.
func nvlinkTarget(index int, allDevices bool) Target {
	if allDevices {
		return Target{All: true}
	}
	return Target{Index: index}
}

// mutateDevice runs mutate against the document under the flock every writer of
// this file takes, re-reading inside the lock so a concurrent injection cannot
// interleave. A mutate that returns an error leaves the file untouched.
func mutateDevice(path string, mutate func(*Doc) error) error {
	if path == "" {
		return errNoOverrideDocument
	}

	unlock, err := LockOverride(path)
	if err != nil {
		return fmt.Errorf("lock %s: %w", path, err)
	}
	defer unlock()

	doc, err := Load(path)
	if err != nil {
		return err
	}
	if err := mutate(doc); err != nil {
		return err
	}
	return WriteAtomic(path, doc)
}

// PowerLimitPatch builds an override patch that caps the device at milliwatts,
// the state nvmlDeviceSetPowerManagementLimit leaves behind.
func PowerLimitPatch(milliwatts uint32) map[string]any {
	return map[string]any{
		"power": map[string]any{"enforced_limit_mw": milliwatts},
	}
}

// WorkloadProfilesPatch builds an override patch that replaces the requested
// profile list. A nil list is normalised to an empty one: nil marshals to null,
// which reads back as "nothing was ever requested" and would make a caller who
// cleared every profile indistinguishable from one who never wrote at all.
func WorkloadProfilesPatch(requested []uint32) map[string]any {
	if requested == nil {
		requested = []uint32{}
	}
	return map[string]any{
		"power": map[string]any{
			"workload_power_profiles": map[string]any{"requested": requested},
		},
	}
}

// nvlinkLowPowerThresholdKey is the override field the low-power setter writes,
// named once because the reset path deletes the same key the set path writes.
const nvlinkLowPowerThresholdKey = "nvlink_low_power_threshold"

// The override fields the NVLE bring-up setters write.
const (
	nvlinkNvleReadyKey        = "nvlink_nvle_ready"
	nvlinkRemapTableLockedKey = "nvlink_remap_table_locked"
	nvlinkNvleKeyPeersKey     = "nvlink_nvle_key_peers"
)

// nvlinkBwModeKey is the override field both bandwidth-mode setters write,
// named once because a node-wide write deletes from the per-device buckets the
// same key a per-device write records.
const nvlinkBwModeKey = "nvlink_bw_mode"

// nvlinkBwModeSettleAtKey records when an asynchronous bandwidth-mode set
// completes, in Unix milliseconds.
const nvlinkBwModeSettleAtKey = "nvlink_bw_mode_settle_at_ms"

// NvlinkBwModePatch builds an override patch recording the bandwidth mode
// nvmlDeviceSetNvlinkBwMode or nvmlSystemSetNvlinkBwMode applied.
func NvlinkBwModePatch(mode uint8) map[string]any {
	return map[string]any{nvlinkBwModeKey: mode}
}

// NvlinkLowPowerThresholdPatch builds an override patch recording the threshold
// nvmlDeviceSetNvLinkDeviceLowPowerThreshold applied.
func NvlinkLowPowerThresholdPatch(threshold uint32) map[string]any {
	return map[string]any{nvlinkLowPowerThresholdKey: threshold}
}

// WorkloadRequestedProfiles reports the profiles requested of device index by a
// previous setter, and whether any setter has written at all.
//
// Like FailureXid it resolves through the engine rather than reading the raw
// document, so the answer is what the running mock would act on: the merge is a
// deep one, and a per-device request does not replace a shared `all:` one.
func (d *Doc) WorkloadRequestedProfiles(index int) (requested []uint32, present bool) {
	overrides := &engine.ConfigOverrideDoc{All: d.All, Devices: d.Devices}

	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, overrides.DeviceConfigOverride(index))
	if err != nil || merged.Power == nil || merged.Power.WorkloadProfiles == nil {
		return nil, false
	}
	// Distinguishing nil from empty is the whole point: an empty list is a
	// caller who cleared everything, nil is a document that never carried one.
	if merged.Power.WorkloadProfiles.Requested == nil {
		return nil, false
	}
	return merged.Power.WorkloadProfiles.Requested, true
}

// FanControlPatch builds an override patch that replaces a device's per-fan
// control state. A nil list is normalised to an empty one for the same reason
// WorkloadProfilesPatch does: nil marshals to null, which reads back as
// "nothing was ever written" and would make a caller who released every fan
// indistinguishable from one that never wrote.
func FanControlPatch(controls []engine.FanControlConfig) map[string]any {
	if controls == nil {
		controls = []engine.FanControlConfig{}
	}
	return map[string]any{"fan": map[string]any{"controls": controls}}
}

// FanControls reports the per-fan control state written for device index by a
// previous fan setter, and whether any setter has written at all.
//
// Like WorkloadRequestedProfiles it resolves through the engine rather than
// reading the raw document, so the answer is what the running mock would act
// on — including the mock refusing a malformed document, which leaves the
// device with the control state its profile declares.
func (d *Doc) FanControls(index int) (controls []engine.FanControlConfig, present bool) {
	overrides := &engine.ConfigOverrideDoc{All: d.All, Devices: d.Devices}

	merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, overrides.DeviceConfigOverride(index))
	if err != nil || merged.Fan == nil || merged.Fan.Controls == nil {
		return nil, false
	}
	return merged.Fan.Controls, true
}

// SetVgpuEncoderCapacity persists the encoder capacity of one vGPU instance on
// device index. The capacity is keyed by instance ID, so writing one instance
// leaves the others' recorded capacities alone.
func SetVgpuEncoderCapacity(path string, index int, instanceID, percent uint32) error {
	return mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{Index: index}, map[string]any{
			"virtualization": map[string]any{"vgpu": map[string]any{
				"encoder_capacity": map[string]any{strconv.FormatUint(uint64(instanceID), 10): percent},
			}},
		})
		return nil
	})
}
