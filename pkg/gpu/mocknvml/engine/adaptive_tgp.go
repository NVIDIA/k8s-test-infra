// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// Adaptive TGP Mode, the Rubin feature `nvidia-smi --set-adaptive-tgp-mode`
// drives. The in-band request is driver state and goes through the override
// document; the out-of-band administrator policy is the board's, so it comes
// from the profile.
//
// The captured VR NVL72 tray answers NOT_SUPPORTED, so a profile has to opt in.

import (
	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/NVIDIA/k8s-test-infra/internal/gpuarch"
)

// adaptiveTGPPower returns the device's power config when it has Adaptive TGP
// Mode, or nil when it does not: NVML documents it for Rubin and newer, and the
// profile must opt in. Callers read everything from the one snapshot returned,
// since a concurrent override can replace the config between two reads.
func (d *ConfigurableDevice) adaptiveTGPPower() *PowerConfig {
	if !gpuarch.Arch(d.Config.Architecture).AtLeast(gpuarch.Rubin) {
		return nil
	}
	p := d.cfg().Power
	if p == nil || p.AdaptiveTGP == nil || !p.AdaptiveTGP.Supported {
		return nil
	}
	return p
}

// GetAdaptiveTgpModeInfo_v1 reports the in-band request, the administrator
// policy, the arbitrated state and, while enabled, the adjusted base power.
//
// NVML does not spell out the arbitration. The mock takes the administrator as
// the final word: nothing is enabled unless it allows the feature, and an
// active override enables it without an in-band request.
func (d *ConfigurableDevice) GetAdaptiveTgpModeInfo_v1() (nvml.AdaptiveTgpModeInfo_v1, nvml.Return) {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return nvml.AdaptiveTgpModeInfo_v1{}, ret
	}
	power := d.adaptiveTGPPower()
	if power == nil {
		debugLog("[NVML] nvmlDeviceGetAdaptiveTgpModeInfo_v1 -> NOT_SUPPORTED\n")
		return nvml.AdaptiveTgpModeInfo_v1{}, nvml.ERROR_NOT_SUPPORTED
	}
	cfg := power.AdaptiveTGP

	requested := cfg.Requested == "enabled"
	allowed := cfg.AllowedByAdmin == nil || *cfg.AllowedByAdmin
	enabled := allowed && (cfg.AdminOverride || requested)

	info := nvml.AdaptiveTgpModeInfo_v1{
		InBandEnableRequest:   enableStateValue(requested),
		FeatureAllowedByAdmin: enableStateValue(allowed),
		AdminOverrideEnabled:  enableStateValue(cfg.AdminOverride),
		EnablementStatus:      enableStateValue(enabled),
	}
	if enabled {
		info.AdjustedLimitMw = adaptiveTGPAdjustedLimit(power)
	}
	debugLog("[NVML] nvmlDeviceGetAdaptiveTgpModeInfo_v1 -> requested=%t allowed=%t override=%t enabled=%t limit=%d mW\n",
		requested, allowed, cfg.AdminOverride, enabled, info.AdjustedLimitMw)
	return info, nvml.SUCCESS
}

// SetAdaptiveTgpMode_v1 records the in-band request. Like the power limit it
// is written to the override document, so another process reads it back.
func (d *ConfigurableDevice) SetAdaptiveTgpMode_v1(mode nvml.EnableState) nvml.Return {
	op := "nvmlDeviceSetAdaptiveTgpMode_v1"
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		debugLog("[NVML] %s(%d) -> %d (injected failure)\n", op, mode, ret)
		return ret
	}
	if d.adaptiveTGPPower() == nil {
		debugLog("[NVML] %s(%d) -> NOT_SUPPORTED\n", op, mode)
		return nvml.ERROR_NOT_SUPPORTED
	}
	var enabled bool
	switch mode {
	case nvml.FEATURE_ENABLED:
		enabled = true
	case nvml.FEATURE_DISABLED:
	default:
		debugLog("[NVML] %s(%d) -> INVALID_ARGUMENT\n", op, mode)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	return recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetAdaptiveTGPRequest(d.PhysicalIndex(), enabled)
	})
}

// adaptiveTGPAdjustedLimit is the configured adjusted base power, falling back
// to the default power limit a profile that names none already declares.
func adaptiveTGPAdjustedLimit(power *PowerConfig) uint32 {
	if power.AdaptiveTGP.AdjustedLimitMW != 0 {
		return power.AdaptiveTGP.AdjustedLimitMW
	}
	return power.DefaultLimitMW
}

func enableStateValue(enabled bool) uint32 {
	if enabled {
		return uint32(nvml.FEATURE_ENABLED)
	}
	return uint32(nvml.FEATURE_DISABLED)
}
