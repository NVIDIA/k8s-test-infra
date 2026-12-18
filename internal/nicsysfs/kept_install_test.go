// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/installid"
)

// stopWithMarker is an agent of install own stopping on a node whose marker
// names marker, after a writer faulted a port: Clear is its shutdown. It
// reports whether the kept values were written. Not parallel: the agent's
// own install is process-wide.
func stopWithMarker(t *testing.T, own, marker string) bool {
	t.Helper()
	root := fixture(t)
	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/state", "1: DOWN"))
	require.NoError(t, os.WriteFile(filepath.Join(root, installid.RelPath), []byte(marker+"\n"), 0o644))
	installid.SetOwn(own)
	t.Cleanup(func() { installid.SetOwn("") })

	require.NoError(t, Clear(root))

	_, err := os.Stat(filepath.Join(root, KeptRelPath))
	return err == nil
}

// An agent still stopping after an uninstall, with the next install's agent
// already on the node, writes no kept values: the next install dropped them.
func TestAnAgentOfAnotherInstallKeepsNothing(t *testing.T) {
	require.False(t, stopWithMarker(t, "ds-1", "ds-2"))
}

// An agent stopping on a node that is still its install's keeps its values.
func TestAnAgentOfThisInstallKeepsItsValues(t *testing.T) {
	require.True(t, stopWithMarker(t, "ds-1", "ds-1"))
}

// An agent that never learned its install keeps its values, as before
// install IDs.
func TestAnAgentOfAnUnknownInstallKeepsItsValues(t *testing.T) {
	require.True(t, stopWithMarker(t, "", "ds-2"))
}
