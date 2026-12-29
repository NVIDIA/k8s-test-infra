// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// readRecoveryAction reads NVML_FI_DEV_GET_GPU_RECOVERY_ACTION (field 230)
// the way the DRA driver does: one field per call, and the action as an
// unsigned int in the first four bytes of the value union.
func readRecoveryAction(t *testing.T, handle unsafe.Pointer) (ret, valueType, action uint32) {
	t.Helper()
	values := []nvml.FieldValue{{FieldId: nvml.FI_DEV_GET_GPU_RECOVERY_ACTION}}
	require.Equal(t, uint32(nvml.SUCCESS), deviceGetFieldValuesForTest(handle, values),
		"the call succeeds; each field carries its own return")
	return values[0].NvmlReturn, values[0].ValueType, binary.LittleEndian.Uint32(values[0].Value[:4])
}

// Field 230 is opt-in. A GPU that no profile, profile entry or override gives
// an action answers it as it did before the field was modeled: NOT_SUPPORTED
// for that entry alone, while the call itself succeeds.
func TestFieldValues_RecoveryActionUnsetIsNotSupported(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))

	ret, _, _ := readRecoveryAction(t, b.handle(t, 0))

	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret)
}

// An explicit none is a value, not the absence of one: it answers NONE.
func TestFieldValues_RecoveryActionExplicitNone(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, "  recovery_action: none\n"))

	ret, valueType, action := readRecoveryAction(t, b.handle(t, 0))

	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(nvml.VALUE_TYPE_UNSIGNED_INT), valueType,
		"the DRA driver rejects any other value type")
	require.Equal(t, uint32(nvml.GPU_RECOVERY_ACTION_NONE), action)
}

// Each name maps to the nvml.h enum value, set per GPU at runtime.
func TestFieldValues_RecoveryActionFollowsOverride(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 2, ""))

	for _, tc := range []struct {
		name string
		want nvml.DeviceGpuRecoveryAction
	}{
		{"none", nvml.GPU_RECOVERY_ACTION_NONE},
		{"gpu_reset", nvml.GPU_RECOVERY_ACTION_GPU_RESET},
		{"node_reboot", nvml.GPU_RECOVERY_ACTION_NODE_REBOOT},
		{"drain_p2p", nvml.GPU_RECOVERY_ACTION_DRAIN_P2P},
		{"drain_and_reset", nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET},
		{"recover_imex_domain", nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN},
		{"bus_reset", nvml.GPU_RECOVERY_ACTION_BUS_RESET},
		{"system_reboot", nvml.GPU_RECOVERY_ACTION_SYSTEM_REBOOT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b.writeOverride(t, "version: 1\ndevices:\n  \"0\":\n    recovery_action: "+tc.name+"\n")

			ret, valueType, action := readRecoveryAction(t, b.handle(t, 0))
			require.Equal(t, uint32(nvml.SUCCESS), ret)
			require.Equal(t, uint32(nvml.VALUE_TYPE_UNSIGNED_INT), valueType)
			require.Equal(t, uint32(tc.want), action)

			otherRet, _, _ := readRecoveryAction(t, b.handle(t, 1))
			require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), otherRet, "the override names GPU 0 only")
		})
	}
}

// A profile can state the action too, for a GPU that boots needing recovery.
func TestFieldValues_RecoveryActionFromProfile(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, "  recovery_action: drain_and_reset\n"))

	ret, _, action := readRecoveryAction(t, b.handle(t, 0))

	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET), action)
}

// A per-device profile entry states the action for its GPU alone.
func TestFieldValues_RecoveryActionFromPerDeviceProfileEntry(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 2, "")+
		"devices:\n  - index: 1\n    recovery_action: node_reboot\n")

	ret0, _, _ := readRecoveryAction(t, b.handle(t, 0))
	ret1, _, gpu1 := readRecoveryAction(t, b.handle(t, 1))

	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret0, "the entry names GPU 1 only")
	require.Equal(t, uint32(nvml.SUCCESS), ret1)
	require.Equal(t, uint32(nvml.GPU_RECOVERY_ACTION_NODE_REBOOT), gpu1)
}

// With an action set, a lost GPU answers field 230 as it answers every other
// query.
func TestFieldValues_RecoveryActionOnLostGPU(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	handle := b.handle(t, 0) // resolved while healthy: a lost GPU has no handle lookup
	b.writeOverride(t, `version: 1
devices:
  "0":
    recovery_action: gpu_reset
    failure:
      mode: lost
`)

	ret, _, _ := readRecoveryAction(t, handle)

	require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), ret)
}

// With no action set, field 230 stays outside the failure model, as it was
// before the field was modeled: a lost GPU still answers NOT_SUPPORTED.
func TestFieldValues_RecoveryActionUnsetOnLostGPU(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	handle := b.handle(t, 0) // resolved while healthy: a lost GPU has no handle lookup
	b.writeOverride(t, "version: 1\ndevices:\n  \"0\":\n    failure:\n      mode: lost\n")

	ret, _, _ := readRecoveryAction(t, handle)

	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret)
}

// Reading field 230 counts toward after_calls only once an action is set: on
// any other GPU it must not bring a configured failure forward.
func TestFieldValues_RecoveryActionIsGuardedOnlyWhenSet(t *testing.T) {
	const tripsOnFirstCall = "  failure: {mode: ecc_uncorrectable, after_calls: 1, xid: {code: 48}}\n"

	for _, tc := range []struct {
		name, action string
		want         nvml.Return
	}{
		{"unset", "", nvml.ERROR_TIMEOUT},
		{"set", "  recovery_action: none\n", nvml.SUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, tripsOnFirstCall+tc.action))

			readRecoveryAction(t, b.handle(t, 0))

			require.Equal(t, uint32(tc.want), eventSetWaitV2DeliveryForTest(0).status,
				"only a guarded call trips the failure that raises the Xid")
		})
	}
}

// A misspelled action is rejected, and the GPU keeps the last valid one
// rather than silently losing it.
func TestFieldValues_RecoveryActionKeepsLastValidOverride(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	b.writeOverride(t, "version: 1\ndevices:\n  \"0\":\n    recovery_action: gpu_reset\n")
	_, _, before := readRecoveryAction(t, b.handle(t, 0))
	require.Equal(t, uint32(nvml.GPU_RECOVERY_ACTION_GPU_RESET), before)

	b.writeOverride(t, "version: 1\ndevices:\n  \"0\":\n    recovery_action: reboot_now\n")
	_, _, after := readRecoveryAction(t, b.handle(t, 0))

	require.Equal(t, uint32(nvml.GPU_RECOVERY_ACTION_GPU_RESET), after)
}
