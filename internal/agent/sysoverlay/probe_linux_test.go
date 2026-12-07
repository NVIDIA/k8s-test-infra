// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sysoverlay

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The probe mounts what the plugin would, the layer over the node's sysfs,
// and leaves no mount behind in the agent's namespace.
//
// Not parallel: it compares the process's mount table before and after, which
// a mount by another test would change.
func TestProbeMountsTheLayerOverSysfs(t *testing.T) { //nolint:paralleltest // see above
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount; run with make test-privileged")
	}
	before, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)

	require.NoError(t, probeOverlay(t.TempDir(), "/sys/devices"))

	after, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "the probe mounts only in its own namespace")
	require.Error(t, probeOverlay(t.TempDir(), "/nonexistent"))
}
