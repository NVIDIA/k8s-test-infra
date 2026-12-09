// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Layout test for the RUSD settings struct. The C side is pinned by a
// _Static_assert in nvml_types.h; this pins go-nvml's side and the version tag.

package main

import (
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func TestRusdSettingsLayout(t *testing.T) {
	require.Equal(t, uintptr(16), unsafe.Sizeof(nvml.RusdSettings_v1{}),
		"go-nvml's RusdSettings_v1 drifted from the 16-byte C layout")
	require.Equal(t, nvml.STRUCT_VERSION(nvml.RusdSettings_v1{}, 1), rusdSettingsVersion(),
		"a caller built on go-nvml must not meet ARGUMENT_VERSION_MISMATCH")
}
