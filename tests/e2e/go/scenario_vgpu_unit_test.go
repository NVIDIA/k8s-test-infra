//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Captured from nvidia-smi 580 against the mock.
const vgpuQueryCapture = `GPU 00000000:00:00.0
    Active vGPUs                          : 2
    vGPU ID                               : 1001
        MDEV UUID                         : 3a897e9d-4f5a-08aa-dd9c-53b73380389f
        Accounting Mode                   : Enabled
        Utilization
            GPU                           : 40 %
    vGPU ID                               : 1002
        Accounting Mode                   : Disabled
        Utilization
            GPU                           : 0 %
`

func TestVgpuQueryInstances(t *testing.T) {
	t.Parallel()
	blocks := vgpuQueryInstances(vgpuQueryCapture)
	require.Len(t, blocks, 2)
	require.Contains(t, blocks["1001"], "Accounting Mode                   : Enabled")
	require.Contains(t, blocks["1001"], "40 %")
	require.NotContains(t, blocks["1001"], "Disabled", "a block ends where the next instance starts")
	require.Contains(t, blocks["1002"], "Disabled")
	require.Regexp(t, mdevUUIDLine, blocks["1001"])
	require.NotRegexp(t, mdevUUIDLine, blocks["1002"])
}

func TestParseVgpuSampleRows(t *testing.T) {
	t.Parallel()
	util := parseVgpuSampleRows(`# GPU       vGPU    sm   mem   enc   dec   jpg   ofa
# Idx         Id     %     %     %     %     %     %
    0       1001    40    25    10     5     0     0
    0       1002     0     0     0     0     0     0
`)
	require.Equal(t, map[string][]string{
		"1001": {"40", "25", "10", "5", "0", "0"},
		"1002": {"0", "0", "0", "0", "0", "0"},
	}, util)

	pmon := parseVgpuSampleRows(`# GPU       vGPU    process    sm   mem   enc   dec   jpg   ofa   process
# Idx         Id         Id     %     %     %     %     %     %   name
    0          -          -     -     -     -     -     -     -   -
    0          -          -     -     -     -     -     -     -   -
`)
	require.Len(t, pmon, 2, "rows naming no instance are kept apart")
	for _, cols := range pmon {
		require.Equal(t, []string{"-", "-", "-", "-", "-", "-", "-", "-"}, cols)
	}
}
