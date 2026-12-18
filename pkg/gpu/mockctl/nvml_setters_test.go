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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

func overridePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "overrides.yaml")
}

// TestSetPowerLimit_SurvivesReload is the whole point of the change: the write
// has to land in the shared document, not in the writer's memory, so a reader
// that never saw the writing process still observes it.
func TestSetPowerLimit_SurvivesReload(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetPowerLimit(path, 0, 400_000))

	doc, err := Load(path)
	require.NoError(t, err)
	power := doc.Devices["0"]["power"].(map[string]any)
	require.EqualValues(t, 400_000, power["enforced_limit_mw"])
}

func TestSetPersistenceMode_SurvivesReload(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetPersistenceMode(path, 1, false))

	doc, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "disabled", doc.Devices["1"]["persistence_mode"])
}

// TestDrainSetters_ResolveThroughTheEngine checks the fields land where the
// engine reads them, by merging the document the way the running mock does.
func TestDrainSetters_ResolveThroughTheEngine(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetDrainState(path, 1, true))
	require.NoError(t, SetRemoved(path, 2, true))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	for index, want := range map[int]engine.DeviceConfig{
		1: {Draining: true},
		2: {Removed: true},
	} {
		merged, err := engine.MergeDeviceConfig(&engine.DeviceConfig{}, overrides.DeviceConfigOverride(index))
		require.NoError(t, err)
		require.Equal(t, want, *merged, "device %d", index)
	}
}

// TestDeviceStateSetters_ResolveThroughTheEngine checks every device-state
// writer emits keys the engine's strict decode accepts, landing where the
// getters read them. The RUSD mask sets its top bit, which a number in the
// document would lose to float64 rounding.
func TestDeviceStateSetters_ResolveThroughTheEngine(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetComputeMode(path, 0, "exclusive_process"))
	require.NoError(t, SetGpuOperationModePending(path, 0, "compute"))
	require.NoError(t, SetVirtualizationMode(path, 0, "passthrough", nil))
	require.NoError(t, SetApplicationsClocksRestriction(path, 0, false))
	require.NoError(t, SetTargetTemperature(path, 0, 80))
	require.NoError(t, SetRusdPollMask(path, 0, 0x8000_0000_0000_0001))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	base := &engine.DeviceConfig{
		GPUOperationMode: &engine.GPUOperationModeConfig{Current: "all_on", Pending: "all_on"},
		Thermal:          &engine.ThermalConfig{MaxOperating_C: 87, TargetTemperature_C: new(83)},
		Virtualization:   &engine.VirtualizationConfig{Mode: "none"},
	}
	merged, err := engine.MergeDeviceConfig(base, overrides.DeviceConfigOverride(0))
	require.NoError(t, err)

	mask := engine.HexID(0x8000_0000_0000_0001)
	require.Equal(t, "exclusive_process", merged.ComputeMode)
	require.Equal(t, &engine.GPUOperationModeConfig{Current: "all_on", Pending: "compute"}, merged.GPUOperationMode)
	require.Equal(t, "passthrough", merged.Virtualization.Mode)
	require.Equal(t, &engine.APIRestrictionsConfig{ApplicationsClocks: "unrestricted"}, merged.APIRestrictions)
	require.Equal(t, &engine.ThermalConfig{MaxOperating_C: 87, TargetTemperature_C: new(83), AppliedTargetTemperature_C: new(80)}, merged.Thermal)
	require.Equal(t, &mask, merged.RusdPollMask)
}

func TestSetPowerLimit_FailsWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetPowerLimit("", 0, 400_000),
		"a setter that cannot persist must report failure rather than silently succeed")
}

func TestSetNvlinkBwMode_SurvivesReload(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetNvlinkBwMode(path, 1, 3, false))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 3, doc.Devices["1"]["nvlink_bw_mode"])
	require.NotContains(t, doc.All, "nvlink_bw_mode",
		"a per-device set must not land in the bucket the node-wide getter reads")
}

// TestSetNvlinkBwModeAsync_RecordsModeAndSettleTime pins that the async set
// lands the mode and its completion time in the same device bucket, which is
// what lets a reader in another process derive the in-flight fabric state.
func TestSetNvlinkBwModeAsync_RecordsModeAndSettleTime(t *testing.T) {
	t.Parallel()
	path := overridePath(t)
	settleAt := time.UnixMilli(1_800_000_002_000)

	got, err := SetNvlinkBwModeAsync(path, 1, 3, func() time.Time { return settleAt })
	require.NoError(t, err)
	require.Equal(t, settleAt, got, "the recorded time is returned")

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 3, doc.Devices["1"]["nvlink_bw_mode"])
	require.EqualValues(t, settleAt.UnixMilli(), doc.Devices["1"]["nvlink_bw_mode_settle_at_ms"])
}

// TestSetNvlinkBwMode_EndsAsyncTransition pins that a synchronous per-device
// set drops the settle time an async set left, since the synchronous call
// returns only once the mode has changed.
func TestSetNvlinkBwMode_EndsAsyncTransition(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	_, err := SetNvlinkBwModeAsync(path, 1, 3, func() time.Time { return time.UnixMilli(1_800_000_002_000) })
	require.NoError(t, err)
	require.NoError(t, SetNvlinkBwMode(path, 1, 0, false))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 0, doc.Devices["1"]["nvlink_bw_mode"])
	require.NotContains(t, doc.Devices["1"], "nvlink_bw_mode_settle_at_ms")
}

// TestSetNvlinkBwMode_NodeWideEndsAsyncTransition is the node-wide form: the
// write moves every GPU, so it ends every device's transition.
func TestSetNvlinkBwMode_NodeWideEndsAsyncTransition(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	_, err := SetNvlinkBwModeAsync(path, 1, 3, func() time.Time { return time.UnixMilli(1_800_000_002_000) })
	require.NoError(t, err)
	require.NoError(t, SetNvlinkBwMode(path, 0, 0, true))

	doc, err := Load(path)
	require.NoError(t, err)
	require.NotContains(t, doc.Devices["1"], "nvlink_bw_mode_settle_at_ms")
}

// TestSetNvlinkBwModeAsync_DeadlineTakenUnderLock pins that the settle time is
// computed only once the lock is held. Taken before a long wait on the lock,
// it could already have passed when written, and no reader would ever see
// the set in flight.
func TestSetNvlinkBwModeAsync_DeadlineTakenUnderLock(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	unlock, err := LockOverride(path)
	require.NoError(t, err)
	released := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(released)
		unlock()
	}()

	_, err = SetNvlinkBwModeAsync(path, 0, 3, func() time.Time {
		select {
		case <-released:
		default:
			t.Error("settle time computed before the lock was acquired")
		}
		return time.UnixMilli(1)
	})
	require.NoError(t, err)
}

// TestSetNvlinkBwMode_NodeWideTargetsAllBucket pins where the node-wide NVML
// pair records its value. It has to be the `all:` bucket: the getter takes no
// device, and every device must move with it.
func TestSetNvlinkBwMode_NodeWideTargetsAllBucket(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetNvlinkBwMode(path, 0, 2, true))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 2, doc.All["nvlink_bw_mode"])
	require.Empty(t, doc.Devices, "a node-wide set belongs to no single device")
}

// TestSetNvlinkBwMode_NodeWideClearsPerDeviceModes pins that a node-wide set
// moves a device that a per-device set had already moved. The per-device field
// outranks `all:` in the merge, so leaving it in place would have the older
// per-device value keep masking the newer node-wide one — on real hardware the
// node-wide call moves the whole node.
func TestSetNvlinkBwMode_NodeWideClearsPerDeviceModes(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetNvlinkBwMode(path, 0, 3, false))
	threshold := uint32(500)
	require.NoError(t, SetNvlinkLowPowerThreshold(path, 0, &threshold))

	require.NoError(t, SetNvlinkBwMode(path, 0, 1, true))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 1, doc.All["nvlink_bw_mode"], "node-wide mode")
	require.NotContains(t, doc.Devices["0"], "nvlink_bw_mode",
		"a stale per-device mode would outrank the node-wide one")
	require.EqualValues(t, 500, doc.Devices["0"]["nvlink_low_power_threshold"],
		"clearing the mode must not disturb unrelated per-device state")
}

// TestSetNvlinkLowPowerThreshold_ClearsOnReset pins that the reset sentinel
// removes the field rather than recording a zero, so the device falls back to
// the driver default instead of to a threshold nobody asked for.
func TestSetNvlinkLowPowerThreshold_ClearsOnReset(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	threshold := uint32(500)
	require.NoError(t, SetNvlinkLowPowerThreshold(path, 0, &threshold))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 500, doc.Devices["0"]["nvlink_low_power_threshold"])

	require.NoError(t, SetNvlinkLowPowerThreshold(path, 0, nil))

	doc, err = Load(path)
	require.NoError(t, err)
	require.NotContains(t, doc.Devices["0"], "nvlink_low_power_threshold",
		"a reset must remove the recorded threshold")
}

func TestNvlinkSetters_FailWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetNvlinkBwMode("", 0, 3, false), "bandwidth mode")
	require.Error(t, SetNvlinkLowPowerThreshold("", 0, nil), "low-power threshold")
	require.Error(t, SetNvlinkNvleReady("", 0, true), "NVLE ready")
	require.Error(t, LockNvlinkRemapTable("", 0), "remap table lock")
	require.Error(t, AddNvlinkNvleKeyPeer("", 0, 1), "NVLE key peer")
}

// TestNvleSetters_SurviveReload pins that the NVLE bring-up state lands in the
// device's bucket and reads back through the engine's merge.
func TestNvleSetters_SurviveReload(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetNvlinkNvleReady(path, 1, true))
	require.NoError(t, LockNvlinkRemapTable(path, 1))

	doc, err := Load(path)
	require.NoError(t, err)
	dev, err := doc.resolveDevice(1, nil)
	require.NoError(t, err)
	require.NotNil(t, dev.NVLinkNvleReady)
	require.True(t, *dev.NVLinkNvleReady, "ready")
	require.True(t, dev.NVLinkRemapTableLocked, "locked")
	require.NotContains(t, doc.All, "nvlink_nvle_ready", "per device, not node-wide")
}

// TestAddNvlinkNvleKeyPeer_KeepsEveryPeerOnce pins that the peer list grows
// sorted and without duplicates across separate writes.
func TestAddNvlinkNvleKeyPeer_KeepsEveryPeerOnce(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	for _, alid := range []uint32{5, 2, 5, 7} {
		require.NoError(t, AddNvlinkNvleKeyPeer(path, 0, alid))
	}

	doc, err := Load(path)
	require.NoError(t, err)
	dev, err := doc.resolveDevice(0, nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{2, 5, 7}, dev.NVLinkNvleKeyPeers)
}

// TestUpdateWorkloadProfiles_ReportsNoBaseUntilSomethingIsWritten lets the
// caller tell "nobody has written" from "written, then cleared": only the
// former may fall back to the profile's configured request.
func TestUpdateWorkloadProfiles_ReportsNoBaseUntilSomethingIsWritten(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	var gotPresent bool
	var gotBase []uint32
	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func(base []uint32, present bool) ([]uint32, error) {
			gotBase, gotPresent = base, present
			return []uint32{6}, nil
		}))
	require.False(t, gotPresent, "an untouched document carries no request")
	require.Nil(t, gotBase)

	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func(base []uint32, present bool) ([]uint32, error) {
			gotBase, gotPresent = base, present
			return base, nil
		}))
	require.True(t, gotPresent, "the previous write should be visible as the base")
	require.Equal(t, []uint32{6}, gotBase)
}

// TestUpdateWorkloadProfiles_ClearedListIsNotAbsent guards the distinction the
// merge relies on: an empty request must round-trip as an empty list rather
// than as null, which would read back as "nothing was ever written".
func TestUpdateWorkloadProfiles_ClearedListIsNotAbsent(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func([]uint32, bool) ([]uint32, error) { return []uint32{6}, nil }))
	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func([]uint32, bool) ([]uint32, error) { return nil, nil }))

	var gotPresent bool
	var gotBase []uint32
	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func(base []uint32, present bool) ([]uint32, error) {
			gotBase, gotPresent = base, present
			return base, nil
		}))
	require.True(t, gotPresent, "a cleared request is still a request that was written")
	require.Empty(t, gotBase)
}

func TestUpdateWorkloadProfiles_RejectedUpdateLeavesTheFileAlone(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func([]uint32, bool) ([]uint32, error) { return []uint32{6}, nil }))
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.Error(t, UpdateWorkloadProfiles(path, 0,
		func([]uint32, bool) ([]uint32, error) { return nil, errors.New("unsupported profile") }))

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused update must not rewrite the document")
}

// TestUpdateWorkloadProfiles_ConcurrentWritersDoNotLoseUpdates is why the write
// takes the flock: the update is a read-modify-write, so two unsynchronised
// callers would each compute their result from the same base and one would win.
func TestUpdateWorkloadProfiles_ConcurrentWritersDoNotLoseUpdates(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	ids := []uint32{0, 1, 5, 6, 13}
	errs := make([]error, len(ids))

	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			errs[i] = UpdateWorkloadProfiles(path, 0,
				func(base []uint32, _ bool) ([]uint32, error) {
					return append(append([]uint32{}, base...), id), nil
				})
		})
	}
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "writer %d", i)
	}

	var got []uint32
	require.NoError(t, UpdateWorkloadProfiles(path, 0,
		func(base []uint32, _ bool) ([]uint32, error) {
			got = base
			return base, nil
		}))
	require.ElementsMatch(t, ids, got, "a missing id means one writer's update was lost")
}

// TestSetters_DoNotDisturbOtherDevices keeps a per-device write from behaving
// like the node-wide one; nvidia-smi caps one GPU at a time.
// TestClockSetters_ShareTheClocksBlock pins that the clock writes merge into
// one clocks block: `nvidia-smi -ac` followed by `-lgc` must leave both
// recorded, and resetting the lock must not drop the applications clocks.
func TestClockSetters_ShareTheClocksBlock(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetApplicationsClocks(path, 0, 1593, 1410))
	require.NoError(t, SetLockedClocks(path, 0, engine.ClockDomainGraphics, &engine.ClockRangeConfig{MinMHz: 1500, MaxMHz: 1600}))
	require.NoError(t, SetClockOffset(path, 0, engine.ClockDomainMemory, -100))

	doc, err := Load(path)
	require.NoError(t, err)
	clocks := doc.Devices["0"]["clocks"].(map[string]any)
	require.EqualValues(t, 1593, clocks["memory_app"])
	require.EqualValues(t, 1410, clocks["graphics_app"])
	locked := clocks["locked_graphics"].(map[string]any)
	require.EqualValues(t, 1500, locked["min_mhz"])
	require.EqualValues(t, 1600, locked["max_mhz"])
	offset := clocks["offsets"].(map[string]any)["memory"].(map[string]any)
	require.EqualValues(t, -100, offset["offset_mhz"])

	require.NoError(t, SetLockedClocks(path, 0, engine.ClockDomainGraphics, nil))

	doc, err = Load(path)
	require.NoError(t, err)
	clocks = doc.Devices["0"]["clocks"].(map[string]any)
	require.EqualValues(t, 1410, clocks["graphics_app"], "unlocking must not touch the applications clocks")
}

// TestSetLockedClocks_ResetMasksAnInheritedLock resolves the document the way
// the running mock does. A lock the profile or the `all:` bucket declares must
// not survive `nvidia-smi -rgc` on the GPU it was reset on, and must stay on
// the GPUs it was not.
func TestSetLockedClocks_ResetMasksAnInheritedLock(t *testing.T) {
	t.Parallel()
	path := overridePath(t)
	lock := engine.ClockRangeConfig{MinMHz: 1500, MaxMHz: 1500}
	require.NoError(t, mutateDevice(path, func(d *Doc) error {
		d.SetFields(Target{All: true}, LockedClocksPatch(engine.ClockDomainGraphics, &lock))
		return nil
	}))

	require.NoError(t, SetLockedClocks(path, 0, engine.ClockDomainGraphics, nil))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	profileLock := lock
	profile := &engine.DeviceConfig{Clocks: &engine.ClocksConfig{GraphicsMax: 1980, LockedGraphics: &profileLock}}
	resolve := func(index int) *engine.ClocksConfig {
		merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(index))
		require.NoError(t, err)
		return merged.Clocks
	}
	require.Nil(t, resolve(0).LockedGraphics, "the reset GPU reads unlocked")
	require.Equal(t, &lock, resolve(1).LockedGraphics, "the other GPUs keep the inherited lock")
}

// TestPowerPolicySetters_ShareThePowerBlock resolves the document the way the
// running mock does. A power cap, the PowerMizer mode and every smoothing write
// land in one power block, and tuning one preset parameter keeps the rest of
// the preset and the other presets the profile declares.
func TestPowerPolicySetters_ShareThePowerBlock(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetPowerLimit(path, 0, 400_000))
	require.NoError(t, SetPowerMizerMode(path, 0, "prefer_maximum_performance"))
	require.NoError(t, SetPowerSmoothingState(path, 0, true))
	require.NoError(t, SetPowerSmoothingActiveProfile(path, 0, 2))
	require.NoError(t, SetPowerSmoothingProfileParam(path, 0, 1, engine.PowerSmoothingParamRampUpRate, 30000))
	require.NoError(t, SetPowerSmoothingProfileParam(path, 0, 1, engine.PowerSmoothingParamRampDownHysteresis, 250))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	profile := &engine.DeviceConfig{Power: &engine.PowerConfig{
		Smoothing: &engine.PowerSmoothingConfig{Profiles: map[uint32]engine.PowerSmoothingProfileConfig{
			1: {PercentTMPFloor: 40},
			3: {RampDownRateMWPerS: 5000},
		}},
	}}
	merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(0))
	require.NoError(t, err)
	require.Equal(t, &engine.PowerConfig{
		EnforcedLimitMW: 400_000,
		PowerMizerMode:  "prefer_maximum_performance",
		Smoothing: &engine.PowerSmoothingConfig{
			State:         "enabled",
			ActiveProfile: 2,
			Profiles: map[uint32]engine.PowerSmoothingProfileConfig{
				1: {PercentTMPFloor: 40, RampUpRateMWPerS: 30000, RampDownHysteresisMS: 250},
				3: {RampDownRateMWPerS: 5000},
			},
		},
	}, merged.Power)
}

func TestPowerPolicySetters_FailWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetPowerMizerMode("", 0, "auto"))
	require.Error(t, SetPowerSmoothingState("", 0, true))
	require.Error(t, SetPowerSmoothingActiveProfile("", 0, 1))
	require.Error(t, SetPowerSmoothingProfileParam("", 0, 1, engine.PowerSmoothingParamPercentTMPFloor, 50))
	require.Error(t, SetAdaptiveTGPRequest("", 0, true))
}

// The in-band request lands beside the administrator policy the profile
// declares, without replacing it.
func TestSetAdaptiveTGPRequest_KeepsTheProfilePolicy(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetAdaptiveTGPRequest(path, 0, true))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	allowed := false
	profile := &engine.DeviceConfig{Power: &engine.PowerConfig{
		AdaptiveTGP: &engine.AdaptiveTGPConfig{Supported: true, AllowedByAdmin: &allowed, AdjustedLimitMW: 1_900_000},
	}}
	merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(0))
	require.NoError(t, err)
	require.Equal(t, &engine.AdaptiveTGPConfig{
		Supported: true, Requested: "enabled", AllowedByAdmin: &allowed, AdjustedLimitMW: 1_900_000,
	}, merged.Power.AdaptiveTGP)
}

func TestClockSetters_FailWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetApplicationsClocks("", 0, 1593, 1410))
	require.Error(t, SetLockedClocks("", 0, engine.ClockDomainGraphics, nil))
	require.Error(t, SetClockOffset("", 0, engine.ClockDomainGraphics, 0))
}

// TestAccountingSetters_ResolveThroughTheEngine checks the accounting writes
// against a profile that already declares terminated records, by merging the
// document the way the running mock does. The records come from the profile,
// so a clear has to record an empty list that outranks them, and enabling the
// mode afterwards must not bring them back.
func TestAccountingSetters_ResolveThroughTheEngine(t *testing.T) {
	t.Parallel()
	path := overridePath(t)
	profile := &engine.DeviceConfig{Accounting: &engine.AccountingConfig{
		Mode:       "disabled",
		BufferSize: 4000,
		Terminated: []engine.AccountedProcessConfig{{PID: 300, TimeMS: 1000}},
	}}

	require.NoError(t, ClearAccountingPids(path, 0))
	require.NoError(t, SetAccountingMode(path, 0, true))
	require.NoError(t, SetAccountingMode(path, 1, true))
	require.NoError(t, SetAccountingMode(path, 2, false))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	resolve := func(index int) *engine.AccountingConfig {
		merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(index))
		require.NoError(t, err)
		return merged.Accounting
	}

	cleared := resolve(0)
	require.Equal(t, "enabled", cleared.Mode, "the mode write kept the earlier clear")
	require.Empty(t, cleared.Terminated, "the clear outranks the profile's records")
	require.Equal(t, 4000, cleared.BufferSize, "neither write touches the buffer size")

	enabled := resolve(1)
	require.Equal(t, "enabled", enabled.Mode)
	require.Len(t, enabled.Terminated, 1, "enabling accounting keeps what the driver holds")

	disabled := resolve(2)
	require.Equal(t, "disabled", disabled.Mode)
	require.Empty(t, disabled.Terminated, "disabling accounting clears its records")
}

func TestAccountingSetters_FailWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetAccountingMode("", 0, true))
	require.Error(t, ClearAccountingPids("", 0))
}

// TestSetMemoryLimit_ResolvesThroughTheEngine merges the memory limit writes
// over a profile that already declares one, the way the running mock does. Each
// write has to replace the cgroup's whole limit and leave the other cgroups
// alone, and a clear has to outrank the profile.
func TestSetMemoryLimit_ResolvesThroughTheEngine(t *testing.T) {
	t.Parallel()
	const declared, written = "/sys/fs/cgroup/declared", "/sys/fs/cgroup/written"
	path := overridePath(t)
	hard := uint64(2 << 30)
	profile := &engine.DeviceConfig{MemoryLimits: map[string]*engine.MemoryLimitConfig{
		declared: {SoftLimitBytes: 1 << 30, HardLimitBytes: &hard},
	}}

	require.NoError(t, SetMemoryLimit(path, 0, written, &engine.MemoryLimitConfig{SoftLimitBytes: 1 << 30, HardLimitBytes: &hard}))
	require.NoError(t, SetMemoryLimit(path, 0, written, &engine.MemoryLimitConfig{SoftLimitBytes: 3 << 30}))
	require.NoError(t, SetMemoryLimit(path, 1, declared, nil))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	resolve := func(index int) map[string]*engine.MemoryLimitConfig {
		merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(index))
		require.NoError(t, err)
		return merged.MemoryLimits
	}

	require.Equal(t, map[string]*engine.MemoryLimitConfig{
		declared: {SoftLimitBytes: 1 << 30, HardLimitBytes: &hard},
		written:  {SoftLimitBytes: 3 << 30},
	}, resolve(0), "the later write dropped the earlier hard limit and kept the profile's cgroup")
	require.Equal(t, map[string]*engine.MemoryLimitConfig{declared: nil}, resolve(1), "the clear outranks the profile")
}

func TestSetMemoryLimit_FailsWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetMemoryLimit("", 0, "/sys/fs/cgroup/written", nil))
}

// TestEccSetters_ResolveThroughTheEngine merges the ECC writes over a profile
// that already carries counters, the way the running mock does. A clear has to
// outrank the profile's counts, which only a written zero does.
func TestEccSetters_ResolveThroughTheEngine(t *testing.T) {
	t.Parallel()
	path := overridePath(t)
	counts := func(n uint64) *engine.ECCErrorCountsConfig {
		return &engine.ECCErrorCountsConfig{
			DoubleBit: &engine.ECCMemoryErrorsConfig{DeviceMemory: n, Total: n},
		}
	}
	profile := &engine.DeviceConfig{ECC: &engine.ECCConfig{
		ModeCurrent: "enabled",
		ModePending: "enabled",
		Errors:      &engine.ECCErrorsConfig{Volatile: counts(2), Aggregate: counts(9)},
		SRAM: &engine.ECCSramConfig{
			Aggregate:         &engine.ECCSramCountsConfig{UncorrectableParity: 4},
			ThresholdExceeded: true,
		},
		DRAMEncryption: &engine.ECCDRAMEncryptionConfig{ModeCurrent: "disabled", ModePending: "disabled"},
	}}

	require.NoError(t, SetEccModePending(path, 0, false))
	require.NoError(t, ClearEccErrorCounts(path, 0, engine.EccScopeVolatile))
	require.NoError(t, ClearEccErrorCounts(path, 1, engine.EccScopeAggregate))
	require.NoError(t, SetDramEncryptionPending(path, 0, true))

	doc, err := Load(path)
	require.NoError(t, err)
	overrides := &engine.ConfigOverrideDoc{All: doc.All, Devices: doc.Devices}
	resolve := func(index int) *engine.ECCConfig {
		merged, err := engine.MergeDeviceConfig(profile, overrides.DeviceConfigOverride(index))
		require.NoError(t, err)
		return merged.ECC
	}

	volatileCleared := resolve(0)
	require.Equal(t, "enabled", volatileCleared.ModeCurrent, "a pending write leaves the current mode alone")
	require.Equal(t, "disabled", volatileCleared.ModePending)
	require.Zero(t, volatileCleared.Errors.Volatile.DoubleBit.Total)
	require.EqualValues(t, 9, volatileCleared.Errors.Aggregate.DoubleBit.Total)
	require.True(t, volatileCleared.SRAM.ThresholdExceeded, "only the aggregate clear drops the threshold")
	require.Equal(t, "disabled", volatileCleared.DRAMEncryption.ModeCurrent)
	require.Equal(t, "enabled", volatileCleared.DRAMEncryption.ModePending)

	aggregateCleared := resolve(1)
	require.Zero(t, aggregateCleared.Errors.Aggregate.DoubleBit.Total)
	require.EqualValues(t, 2, aggregateCleared.Errors.Volatile.DoubleBit.Total)
	require.Zero(t, aggregateCleared.SRAM.Aggregate.UncorrectableParity)
	require.False(t, aggregateCleared.SRAM.ThresholdExceeded)
}

func TestEccSetters_FailWithoutADocumentPath(t *testing.T) {
	t.Parallel()
	require.Error(t, SetEccModePending("", 0, true))
	require.Error(t, ClearEccErrorCounts("", 0, engine.EccScopeVolatile))
	require.Error(t, SetDramEncryptionPending("", 0, true))
}

func TestSetters_DoNotDisturbOtherDevices(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetPowerLimit(path, 0, 400_000))
	require.NoError(t, SetPowerLimit(path, 1, 300_000))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 400_000, doc.Devices["0"]["power"].(map[string]any)["enforced_limit_mw"])
	require.EqualValues(t, 300_000, doc.Devices["1"]["power"].(map[string]any)["enforced_limit_mw"])
}

// The two node-wide Confidential Compute setters take no device, so both
// record in the `all:` bucket the system getters read.
func TestSetCoCoGpusReady_WritesAllBucket(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetCoCoGpusReady(path, true, false, true))

	doc, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, true, doc.All["coco_gpus_ready"])
	require.Empty(t, doc.Devices, "the ready state belongs to no single device")
}

func TestSetCoCoKeyRotationThreshold_WritesAllBucket(t *testing.T) {
	t.Parallel()
	path := overridePath(t)

	require.NoError(t, SetCoCoKeyRotationThreshold(path, 55, false))

	doc, err := Load(path)
	require.NoError(t, err)
	require.EqualValues(t, 55, doc.All["coco_key_rotation_attacker_advantage"])
	require.Empty(t, doc.Devices, "the threshold belongs to no single device")
}

// The guarded Confidential Compute writer judges the ready state from the
// document they hold the lock on: a recorded state wins, the profile's applies
// only when nothing is recorded, and a refusal leaves the document untouched.
func TestCoCoWriters_RefuseWhileReady(t *testing.T) {
	t.Parallel()

	t.Run("recorded ready", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, true, false, true))

		require.ErrorIs(t, SetCoCoKeyRotationThreshold(path, 55, false), engine.ErrCoCoGpusReady)
		doc, err := Load(path)
		require.NoError(t, err)
		require.NotContains(t, doc.All, "coco_key_rotation_attacker_advantage")
		require.Empty(t, doc.Devices)
	})

	t.Run("profile ready, nothing recorded", func(t *testing.T) {
		t.Parallel()
		require.ErrorIs(t, SetCoCoKeyRotationThreshold(overridePath(t), 55, true), engine.ErrCoCoGpusReady)
	})

	t.Run("recorded not ready outranks a ready profile", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, false, false, true))
		require.NoError(t, SetCoCoKeyRotationThreshold(path, 55, true))
	})
}

// From driver 550, clearing a ready state revokes the GPUs until the driver
// reloads: every later ready-state write refuses with ErrCoCoGpusRevoked, and
// the threshold stays refused. Clearing a state that was never
// ready revokes nothing, and an older driver toggles freely.
func TestSetCoCoGpusReady_Revokes(t *testing.T) {
	t.Parallel()

	t.Run("clearing a recorded ready state", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, true, false, true))
		require.NoError(t, SetCoCoGpusReady(path, false, false, true))

		doc, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, true, doc.All["coco_gpus_revoked"])
		require.Equal(t, false, doc.All["coco_gpus_ready"])

		require.ErrorIs(t, SetCoCoGpusReady(path, true, false, true), engine.ErrCoCoGpusRevoked)
		require.ErrorIs(t, SetCoCoGpusReady(path, false, false, true), engine.ErrCoCoGpusRevoked)
		require.ErrorIs(t, SetCoCoKeyRotationThreshold(path, 55, false), engine.ErrCoCoGpusReady)
	})

	t.Run("clearing a profile that boots ready", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, false, true, true))
		doc, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, true, doc.All["coco_gpus_revoked"])
	})

	t.Run("clearing a state that was never ready", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, false, false, true))
		doc, err := Load(path)
		require.NoError(t, err)
		require.NotContains(t, doc.All, "coco_gpus_revoked")
		require.NoError(t, SetCoCoGpusReady(path, true, false, true))
	})

	t.Run("an older driver toggles", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.NoError(t, SetCoCoGpusReady(path, true, false, false))
		require.NoError(t, SetCoCoGpusReady(path, false, false, false))
		require.NoError(t, SetCoCoGpusReady(path, true, false, false))
		doc, err := Load(path)
		require.NoError(t, err)
		require.NotContains(t, doc.All, "coco_gpus_revoked")
	})
}

// idleVgpuHost is a vGPU host with no instances, whose scheduler can change.
func idleVgpuHost() *engine.DeviceConfig {
	base := vgpuCapableBase()
	base.Virtualization.Mode = engine.VirtualizationModeHostVGPU
	base.Virtualization.VGPU.Scheduler = &engine.VGPUSchedulerConfig{
		Capabilities: &engine.VGPUSchedulerCapabilitiesConfig{Policies: []string{"best_effort", "equal_share"}},
	}
	return base
}

func TestSetVgpuSchedulerState(t *testing.T) {
	t.Parallel()

	t.Run("records the state over the profile", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		require.NoError(t, SetVgpuSchedulerState(path, 0, "equal_share", 10, 200, base))

		doc, err := Load(path)
		require.NoError(t, err)
		cfg, err := engine.MergeDeviceConfig(base, doc.Devices["0"])
		require.NoError(t, err)
		require.Equal(t, &engine.VGPUSchedulerConfig{
			Policy: "equal_share", AvgFactor: 10, FrequencyHz: 200,
			Capabilities: base.Virtualization.VGPU.Scheduler.Capabilities,
		}, cfg.Virtualization.VGPU.Scheduler, "the profile's capabilities survive the write")
		require.Len(t, cfg.Virtualization.VGPU.Types, 1)
	})

	t.Run("refused while instances run", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		base.Virtualization.VGPU.Instances = []engine.VGPUInstanceConfig{{Type: "NVIDIA A100-4C"}}
		require.ErrorIs(t, SetVgpuSchedulerState(path, 0, "equal_share", 0, 0, base), engine.ErrVgpuInstancesRunning)
		requireNoDocument(t, path)
	})

	t.Run("refused on a host whose types declare no placements", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.ErrorIs(t, SetVgpuHeterogeneousMode(path, 0, true, idleVgpuHost()), engine.ErrVgpuCapabilityUnsupported)
		requireNoDocument(t, path)
	})

	t.Run("refused when MIG is on", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		base.MIG = &engine.MIGConfig{ModeCurrent: "enabled"}
		require.ErrorIs(t, SetVgpuSchedulerState(path, 0, "equal_share", 0, 0, base), engine.ErrMIGOnVGPUHost)
		requireNoDocument(t, path)
	})

	t.Run("refused outside the capabilities", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		require.ErrorIs(t, SetVgpuSchedulerState(path, 0, "fixed_share", 0, 0, base), engine.ErrVgpuSchedulerUnsupported)
		requireNoDocument(t, path)
	})

	t.Run("clamps the parameters into the capabilities", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		require.NoError(t, SetVgpuSchedulerState(path, 0, "equal_share", 61, 2000, base))

		doc, err := Load(path)
		require.NoError(t, err)
		cfg, err := engine.MergeDeviceConfig(base, doc.Devices["0"])
		require.NoError(t, err)
		require.Equal(t, uint32(60), cfg.Virtualization.VGPU.Scheduler.AvgFactor)
		require.Equal(t, uint32(960), cfg.Virtualization.VGPU.Scheduler.FrequencyHz)
	})

	t.Run("refused off a host", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.ErrorIs(t, SetVgpuSchedulerState(path, 0, "equal_share", 0, 0, vgpuCapableBase()), engine.ErrNotVgpuHost)
		requireNoDocument(t, path)
	})
}

// requireNoDocument checks that a refused write recorded nothing.
func requireNoDocument(t *testing.T, path string) {
	t.Helper()
	doc, err := Load(path)
	require.NoError(t, err)
	require.NotContains(t, doc.Devices, "0")
}

func TestSetVgpuHeterogeneousMode(t *testing.T) {
	t.Parallel()

	t.Run("records the mode over the profile", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		base.Virtualization.VGPU.Types[0].PlacementSize = 1
		base.Virtualization.VGPU.Types[0].Placements = []uint32{0, 1, 2, 3}
		require.NoError(t, SetVgpuHeterogeneousMode(path, 0, true, base))

		doc, err := Load(path)
		require.NoError(t, err)
		cfg, err := engine.MergeDeviceConfig(base, doc.Devices["0"])
		require.NoError(t, err)
		require.True(t, cfg.Virtualization.VGPU.HeterogeneousMode)
		require.Len(t, cfg.Virtualization.VGPU.Types, 1, "the profile's types survive the write")
	})

	t.Run("refused while instances run", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		base.Virtualization.VGPU.Instances = []engine.VGPUInstanceConfig{{Type: "NVIDIA A100-4C"}}
		require.ErrorIs(t, SetVgpuHeterogeneousMode(path, 0, true, base), engine.ErrVgpuHeterogeneousModeInUse)
		requireNoDocument(t, path)
	})

	t.Run("refused when MIG is on", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		base.MIG = &engine.MIGConfig{ModeCurrent: "enabled"}
		require.ErrorIs(t, SetVgpuHeterogeneousMode(path, 0, true, base), engine.ErrMIGOnVGPUHost)
		requireNoDocument(t, path)
	})

	t.Run("refused off a host", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.ErrorIs(t, SetVgpuHeterogeneousMode(path, 0, true, vgpuCapableBase()), engine.ErrNotVgpuHost)
		requireNoDocument(t, path)
	})
}

func TestSetVgpuCapability(t *testing.T) {
	t.Parallel()

	t.Run("records a settable capability", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		base := idleVgpuHost()
		require.NoError(t, SetVgpuCapability(path, 0, "mini_quarter_gpu", 1, base))

		doc, err := Load(path)
		require.NoError(t, err)
		cfg, err := engine.MergeDeviceConfig(base, doc.Devices["0"])
		require.NoError(t, err)
		require.Equal(t, map[string]uint32{"mini_quarter_gpu": 1}, cfg.Virtualization.VGPU.Capabilities)
	})

	t.Run("refuses a query-only capability", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.ErrorIs(t, SetVgpuCapability(path, 0, "warm_update", 1, idleVgpuHost()), engine.ErrVgpuCapabilityUnsupported)
		requireNoDocument(t, path)
	})

	t.Run("refuses MIG time-slicing the GPU does not support", func(t *testing.T) {
		t.Parallel()
		path := overridePath(t)
		require.ErrorIs(t, SetVgpuCapability(path, 0, "mig_timeslicing_enabled", 1, idleVgpuHost()), engine.ErrVgpuCapabilityUnsupported)
		requireNoDocument(t, path)
	})
}
