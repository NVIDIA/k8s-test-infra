// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package config

// VirtualizationModeVGPU makes a GPU the vGPU a VM sees.
const VirtualizationModeVGPU = "vgpu"

// Guest returns the guest block when the GPU is a vGPU guest, and nil
// otherwise — including for mode vgpu with no block, which reports the mode
// and nothing else.
func (v *VirtualizationConfig) Guest() *VGPUGuestConfig {
	if v == nil || v.Mode != VirtualizationModeVGPU || v.VGPU == nil {
		return nil
	}
	return v.VGPU.Guest
}

// Licensed reports whether the guest holds its license. A license block with
// no state is licensed: declaring a product is the common case.
func (l *VGPULicenseConfig) Licensed() bool {
	return l != nil && (l.State == "" || l.State == "licensed")
}
