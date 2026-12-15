// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// An unknown handle lists no supported clocks and rejects the call.
func TestInvalidDeviceSupportedClocks(t *testing.T) {
	clocks, ret := InvalidDeviceInstance.GetSupportedMemoryClocks()
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	require.Empty(t, clocks)

	clocks, ret = InvalidDeviceInstance.GetSupportedGraphicsClocks(1593)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	require.Empty(t, clocks)
}
