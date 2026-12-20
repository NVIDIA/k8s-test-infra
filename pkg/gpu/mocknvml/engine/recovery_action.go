// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"encoding/json"
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// GPURecoveryAction names a value of nvml.h's nvmlDeviceGpuRecoveryAction_t,
// the action NVML_FI_DEV_GET_GPU_RECOVERY_ACTION (field 230) reports: the enum
// name without its NVML_GPU_RECOVERY_ACTION_ prefix, in lower case. Empty is
// unset, which leaves field 230 unmodeled.
type GPURecoveryAction string

// The recovery actions, in nvmlDeviceGpuRecoveryAction_t order.
const (
	GPURecoveryActionNone              GPURecoveryAction = "none"
	GPURecoveryActionGPUReset          GPURecoveryAction = "gpu_reset"
	GPURecoveryActionNodeReboot        GPURecoveryAction = "node_reboot"
	GPURecoveryActionDrainP2P          GPURecoveryAction = "drain_p2p"
	GPURecoveryActionDrainAndReset     GPURecoveryAction = "drain_and_reset"
	GPURecoveryActionRecoverIMEXDomain GPURecoveryAction = "recover_imex_domain"
	GPURecoveryActionBusReset          GPURecoveryAction = "bus_reset"
	GPURecoveryActionSystemReboot      GPURecoveryAction = "system_reboot"
)

// recoveryActionNames lists the accepted names for an error message.
const recoveryActionNames = "none, gpu_reset, node_reboot, drain_p2p, drain_and_reset, " +
	"recover_imex_domain, bus_reset or system_reboot"

// nvmlValue returns the nvml.h value a recovery action reports, and false for
// a name nvml.h does not define, the empty name included.
func (a GPURecoveryAction) nvmlValue() (nvml.DeviceGpuRecoveryAction, bool) {
	switch a {
	case GPURecoveryActionNone:
		return nvml.GPU_RECOVERY_ACTION_NONE, true
	case GPURecoveryActionGPUReset:
		return nvml.GPU_RECOVERY_ACTION_GPU_RESET, true
	case GPURecoveryActionNodeReboot:
		return nvml.GPU_RECOVERY_ACTION_NODE_REBOOT, true
	case GPURecoveryActionDrainP2P:
		return nvml.GPU_RECOVERY_ACTION_DRAIN_P2P, true
	case GPURecoveryActionDrainAndReset:
		return nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET, true
	case GPURecoveryActionRecoverIMEXDomain:
		return nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN, true
	case GPURecoveryActionBusReset:
		return nvml.GPU_RECOVERY_ACTION_BUS_RESET, true
	case GPURecoveryActionSystemReboot:
		return nvml.GPU_RECOVERY_ACTION_SYSTEM_REBOOT, true
	default:
		return 0, false
	}
}

// UnmarshalJSON rejects a name nvml.h does not define, the empty name
// included, so a misspelled action fails the document instead of changing
// what field 230 answers.
func (a *GPURecoveryAction) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return fmt.Errorf("recovery_action: %w", err)
	}
	if _, ok := GPURecoveryAction(name).nvmlValue(); !ok {
		return fmt.Errorf("unknown recovery_action %q (want %s)", name, recoveryActionNames)
	}
	*a = GPURecoveryAction(name)
	return nil
}

// recoveryActionFieldValue answers NVML_FI_DEV_GET_GPU_RECOVERY_ACTION. The
// field is opt-in: with no action set it answers as it did before it was
// modeled, through the default case of getDeviceFieldValue, so the entry is
// NOT_SUPPORTED and the query is no guarded call. With an action set, a lost
// GPU answers ERROR_GPU_IS_LOST, as it does every other guarded query.
func (d *ConfigurableDevice) recoveryActionFieldValue() (FieldValueType, uint64, nvml.Return, bool) {
	action := d.cfg().RecoveryAction
	if action == "" {
		return FieldValueUnsupported, 0, nvml.ERROR_NOT_SUPPORTED, false
	}
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return FieldValueUnsupported, 0, ret, true
	}
	value, ok := action.nvmlValue()
	if !ok {
		return FieldValueUnsupported, 0, nvml.ERROR_UNKNOWN, true
	}
	return FieldValueUint, uint64(value), nvml.SUCCESS, true
}
