// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sysoverlay

import (
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// The probe mounts what the plugin would, the layer over the node's sysfs,
// and leaves no mount behind in the agent's namespace.
//
// Not parallel: it inspects this process's mount table, and it holds a bind
// mount of its own for the length of the check.
func TestProbeMountsTheLayerOverSysfs(t *testing.T) { //nolint:paralleltest // see above
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount; run with make test-privileged")
	}

	layer := t.TempDir()

	// make test-privileged runs packages in parallel in one container, so a
	// bind mount from another package can appear while the probe runs. That
	// mount is not the probe's, and must not fail this check.
	foreignSrc := t.TempDir()
	foreignDst := t.TempDir()
	require.NoError(t, syscall.Mount(foreignSrc, foreignDst, "", syscall.MS_BIND, ""))
	t.Cleanup(func() { require.NoError(t, syscall.Unmount(foreignDst, 0)) })

	require.NoError(t, probeOverlay(layer, "/sys/devices"))
	require.Empty(t, probeMounts(t, layer), "the probe mounts only in its own namespace")
	require.Error(t, probeOverlay(t.TempDir(), "/nonexistent"))
}

// probeMounts returns the mountinfo lines that belong to this probe: the
// layer it offered as a lower directory, or the temp dir it mounts onto.
func probeMounts(t *testing.T, layer string) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)

	var hits []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		if strings.Contains(line, layer) || strings.Contains(line, "sys-overlay-probe-") {
			hits = append(hits, line)
		}
	}
	return strings.Join(hits, "\n")
}
