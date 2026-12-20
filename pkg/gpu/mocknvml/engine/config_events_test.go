// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func xidEvent(id string, code int) map[string]any {
	return map[string]any{"id": id, "type": "xid_critical_error", "data": code}
}

// Every merge marshals the previous config back to JSON, so events and the
// recovery action must survive that round trip unchanged. Compute instance 0
// in particular must not be dropped: omitted, it would read as the whole-GPU
// sentinel on the next merge.
func TestMergeDeviceConfig_EventsAndRecoveryActionRoundTrip(t *testing.T) {
	t.Parallel()

	merged, err := MergeDeviceConfig(&DeviceConfig{}, map[string]any{
		"events": []any{
			map[string]any{
				"id": "mig", "type": "xid_critical_error", "data": 45,
				"gpu_instance_id": 3, "compute_instance_id": 0,
			},
			xidEvent("whole-gpu", 79),
		},
		"recovery_action": "gpu_reset",
	})
	require.NoError(t, err)

	encoded, err := json.Marshal(merged)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(encoded, &doc))
	require.Equal(t, []any{
		map[string]any{
			"id": "mig", "type": "xid_critical_error", "data": float64(45),
			"gpu_instance_id": float64(3), "compute_instance_id": float64(0),
		},
		map[string]any{"id": "whole-gpu", "type": "xid_critical_error", "data": float64(79)},
	}, doc["events"])
	require.Equal(t, "gpu_reset", doc["recovery_action"])

	again, err := MergeDeviceConfig(merged, nil)
	require.NoError(t, err)
	require.Equal(t, merged, again)
}

// A rejected document keeps the previous config, so each mistake must fail the
// merge with a message that names it.
func TestMergeDeviceConfig_RejectsInvalidEventsAndRecoveryAction(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		patch map[string]any
		want  string
	}{
		{
			name:  "duplicate id",
			patch: map[string]any{"events": []any{xidEvent("a", 43), xidEvent("a", 48)}},
			want:  `decoding merged config: events[1]: duplicate id "a"`,
		},
		{
			name:  "missing id",
			patch: map[string]any{"events": []any{map[string]any{"type": "xid_critical_error", "data": 43}}},
			want:  `decoding merged config: events[0]: id is required`,
		},
		{
			name:  "missing type",
			patch: map[string]any{"events": []any{map[string]any{"id": "a", "data": 43}}},
			want:  `decoding merged config: events[0]: type is required`,
		},
		{
			name:  "event type not supported yet",
			patch: map[string]any{"events": []any{map[string]any{"id": "a", "type": "single_bit_ecc_error"}}},
			want:  `decoding merged config: events[0]: unsupported type "single_bit_ecc_error" (supported: xid_critical_error)`,
		},
		{
			name:  "xid without a code",
			patch: map[string]any{"events": []any{map[string]any{"id": "a", "type": "xid_critical_error"}}},
			want:  `decoding merged config: events[0]: xid_critical_error needs data, the Xid code`,
		},
		{
			name:  "xid code wider than 32 bits",
			patch: map[string]any{"events": []any{xidEvent("a", 1<<32+79)}},
			want:  `decoding merged config: events[0]: xid_critical_error data 4294967375 does not fit in 32 bits`,
		},
		{
			name:  "unknown recovery action",
			patch: map[string]any{"recovery_action": "reboot_now"},
			want: `decoding merged config: unknown recovery_action "reboot_now" ` +
				`(want none, gpu_reset, node_reboot, drain_p2p, drain_and_reset, ` +
				`recover_imex_domain, bus_reset or system_reboot)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := MergeDeviceConfig(&DeviceConfig{}, tc.patch)
			require.EqualError(t, err, tc.want)
		})
	}
}

// The widest code nvmlEventSetWait_v3 can carry is still a valid Xid.
func TestMergeDeviceConfig_AcceptsTheWidestXidCode(t *testing.T) {
	t.Parallel()

	merged, err := MergeDeviceConfig(&DeviceConfig{}, map[string]any{
		"events": []any{xidEvent("widest", math.MaxUint32)},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxUint32), merged.Events[0].Data)
}

// A misspelled or out-of-range event field fails the merge instead of being
// dropped, which would turn a MIG-scoped event into a whole-GPU one.
func TestMergeDeviceConfig_RejectsMalformedEventFields(t *testing.T) {
	t.Parallel()

	misspelled := xidEvent("a", 43)
	misspelled["gpu_instance"] = 3
	_, err := MergeDeviceConfig(&DeviceConfig{}, map[string]any{"events": []any{misspelled}})
	require.ErrorContains(t, err, `unknown field "gpu_instance"`)

	outOfRange := xidEvent("a", 43)
	outOfRange["gpu_instance_id"] = int64(1) << 32
	_, err = MergeDeviceConfig(&DeviceConfig{}, map[string]any{"events": []any{outOfRange}})
	require.ErrorContains(t, err, "gpu_instance_id")
}
