// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

func TestNICCharDevMissingAndBack(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)

	out, errOut, code := runNIC(t, root, "chardev", "--device", "mlx5_1")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: mlx5_1 character devices missing\n", out)
	require.Equal(t, []faults.CharDeviceFault{{Device: "mlx5_1"}}, loadFaults(t, root).MissingCharDevices)
	require.Equal(t, 3, loadFaults(t, root).Version)

	_, _, code = runNIC(t, root, "chardev", "--device", "mlx5_1")
	require.Equal(t, 0, code, "taking them again is not an error")
	require.Len(t, loadFaults(t, root).MissingCharDevices, 1)

	out, _, code = runNIC(t, root, "chardev", "--device", "mlx5_1", "--clear")
	require.Equal(t, 0, code)
	require.Equal(t, "ok: mlx5_1 character devices back\n", out)
	require.NoFileExists(t, filepath.Join(root, faults.RelPath), "no fault left, no document")

	_, _, code = runNIC(t, root, "chardev", "--device", "mlx5_7", "--clear")
	require.Equal(t, 0, code, "bringing back what is there is not an error")
}

func TestNICCharDevRejectsADeviceWithoutCharacterDevices(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	for _, device := range []string{"mlx5_7", "../mlx5_0"} {
		_, errOut, code := runNIC(t, root, "chardev", "--device", device)
		require.Equal(t, exitUsage, code, device)
		require.NotEmpty(t, errOut)
	}
	require.NoFileExists(t, filepath.Join(root, faults.RelPath))
}

// status says whether the merged /sys lacks the device's entries.
func TestNICStatusShowsMissingCharDevices(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	uverbs := filepath.Join(syslayer.Dir(root), syslayer.ClassInfinibandVerbsRelPath, "uverbs0")
	require.NoError(t, os.MkdirAll(uverbs, 0o755))
	_, _, code := runNIC(t, root, "chardev", "--device", "mlx5_0")
	require.Equal(t, 0, code)

	out, _, code := runNIC(t, root, "status")
	require.Equal(t, 0, code)
	require.Contains(t, out, "mlx5_0 character devices: missing, not applied yet")

	require.NoError(t, os.Remove(uverbs))
	out, _, _ = runNIC(t, root, "status")
	require.Equal(t, "mlx5_0 character devices: missing, applied\n", out)
}
