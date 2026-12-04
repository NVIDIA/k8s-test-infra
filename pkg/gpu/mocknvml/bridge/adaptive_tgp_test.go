// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// driverWithAdaptiveTGP is the earliest branch seen exporting the pair.
const driverWithAdaptiveTGP = "615.71.09"

func adaptiveTGPProfile(driverVersion string) string {
	return profile(driverVersion, 2, ""+
		"  architecture: rubin\n"+
		"  power:\n"+
		"    default_limit_mw: 2100000\n"+
		"    adaptive_tgp:\n"+
		"      supported: true\n"+
		"      adjusted_limit_mw: 1900000\n")
}

// The request goes through the C struct and the override document, and comes
// back on a fresh read with every field in its own slot.
func TestAdaptiveTGP_RoundTripsThroughTheCStruct(t *testing.T) {
	b := newBridgeEngine(t, adaptiveTGPProfile(driverWithAdaptiveTGP))
	handle := b.handle(t, 0)

	require.Equal(t, uint32(nvml.SUCCESS), adaptiveTGPSetForTest(handle, uint32(nvml.FEATURE_ENABLED)))

	info, status := adaptiveTGPGetForTest(handle)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, nvml.AdaptiveTgpModeInfo_v1{
		InBandEnableRequest:   uint32(nvml.FEATURE_ENABLED),
		FeatureAllowedByAdmin: uint32(nvml.FEATURE_ENABLED),
		AdminOverrideEnabled:  uint32(nvml.FEATURE_DISABLED),
		EnablementStatus:      uint32(nvml.FEATURE_ENABLED),
		AdjustedLimitMw:       1_900_000,
	}, info)

	other, status := adaptiveTGPGetForTest(b.handle(t, 1))
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), other.InBandEnableRequest, "the request is per device")
}

func TestAdaptiveTGP_RejectsInvalidArguments(t *testing.T) {
	b := newBridgeEngine(t, adaptiveTGPProfile(driverWithAdaptiveTGP))
	handle := b.handle(t, 0)

	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), adaptiveTGPGetNilForTest(handle))
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), adaptiveTGPSetForTest(handle, 2))
}

// No 580 driver exports the pair, so a consumer on one must see the symbol
// as missing rather than a device that declines it.
func TestAdaptiveTGP_FunctionNotFoundBefore615(t *testing.T) {
	b := newBridgeEngine(t, adaptiveTGPProfile(driverWithHostname))
	handle := b.handle(t, 0)

	_, status := adaptiveTGPGetForTest(handle)
	require.Equal(t, uint32(nvml.ERROR_FUNCTION_NOT_FOUND), status)
	require.Equal(t, uint32(nvml.ERROR_FUNCTION_NOT_FOUND), adaptiveTGPSetForTest(handle, uint32(nvml.FEATURE_ENABLED)))
}
