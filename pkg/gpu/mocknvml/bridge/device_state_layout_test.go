// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Tests for the device-state exports' C boundary: the RUSD settings struct
// layout, whose C side is pinned by a _Static_assert in nvml_types.h, and the
// answers to the NULL pointers and struct versions only a C caller can pass.

package main

import (
	"os"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mockctl"
)

func TestRusdSettingsLayout(t *testing.T) {
	require.Equal(t, uintptr(16), unsafe.Sizeof(nvml.RusdSettings_v1{}),
		"go-nvml's RusdSettings_v1 drifted from the 16-byte C layout")
	require.Equal(t, nvml.STRUCT_VERSION(nvml.RusdSettings_v1{}, 1), rusdSettingsVersion(),
		"a caller built on go-nvml must not meet ARGUMENT_VERSION_MISMATCH")
}

// A C caller can pass NULL where go-nvml never would; each export answers it
// rather than dereferencing it.
func TestDeviceState_RejectNilArguments(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))

	getAPI, setThreshold, setRusd := deviceStateNilArgumentsForTest(b.handle(t, 0))
	for name, ret := range map[string]nvml.Return{
		"nvmlDeviceGetAPIRestriction":       getAPI,
		"nvmlDeviceSetTemperatureThreshold": setThreshold,
		"nvmlDeviceSetRusdSettings_v1":      setRusd,
	} {
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, name)
	}
}

// The struct version is checked before the mask is read: a caller built
// against another layout gets ARGUMENT_VERSION_MISMATCH and nothing is
// recorded, while the version go-nvml sends goes through.
func TestRusdSettings_VersionMismatch(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	handle := b.handle(t, 0)

	for name, version := range map[string]uint32{
		"unversioned": 0,
		"v2":          nvml.STRUCT_VERSION(nvml.RusdSettings_v1{}, 2),
		"bare size":   uint32(unsafe.Sizeof(nvml.RusdSettings_v1{})),
	} {
		require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, rusdSettingsSetForTest(handle, version, 0x3), name)
	}
	_, err := os.Stat(b.overridePath)
	require.ErrorIs(t, err, os.ErrNotExist, "a refused call must record nothing")

	require.Equal(t, nvml.SUCCESS, rusdSettingsSetForTest(handle, rusdSettingsVersion(), 0x3))
	doc, err := mockctl.Load(b.overridePath)
	require.NoError(t, err)
	require.Equal(t, "0x0000000000000003", doc.Devices["0"]["rusd_poll_mask"])
}
