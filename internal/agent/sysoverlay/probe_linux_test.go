// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sysoverlay

import (
	"os"
	"path/filepath"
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
	require.Contains(t, mountinfo(t), foreignDst, "the foreign bind mount must show up in the process mount table")

	require.NoError(t, probeOverlay(layer, "/sys/devices"))
	require.Empty(t, probeMounts(t, layer), "the probe mounts only in its own namespace")

	refused := t.TempDir()
	require.Error(t, probeOverlay(refused, "/nonexistent"))
	require.Empty(t, probeMounts(t, refused), "a refused probe mounts only in its own namespace")
}

// probeMounts returns the mountinfo lines that belong to this probe: a mount
// on the layer, a mount on the probe's temp dir, or an overlay whose
// lowerdir names the layer.
func probeMounts(t *testing.T, layer string) string {
	t.Helper()

	var hits []string
	for _, line := range strings.Split(mountinfo(t), "\n") {
		if probeMountLine(line, layer) {
			hits = append(hits, line)
		}
	}
	return strings.Join(hits, "\n")
}

func mountinfo(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)
	return string(data)
}

// probeMountLine reports whether a mountinfo line is this probe's mount.
// Field 5 is the mount point. Super options after " - " carry overlay
// lowerdir.
func probeMountLine(line, layer string) bool {
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return false
	}

	mountPoint := fields[4]
	if mountPoint == layer || strings.HasPrefix(mountPoint, layer+"/") {
		return true
	}
	if strings.HasPrefix(filepath.Base(mountPoint), "sys-overlay-probe-") {
		return true
	}

	_, super, ok := strings.Cut(line, " - ")
	return ok && strings.Contains(super, layer)
}
