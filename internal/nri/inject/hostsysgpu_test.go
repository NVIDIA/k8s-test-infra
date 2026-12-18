// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// hostSysGPUConfig is mergedSysConfig on a node whose agent wrote the
// host-sys GPU spec beside the NRI spec.
func hostSysGPUConfig(t *testing.T) Config {
	t.Helper()
	cfg := mergedSysConfig(t)
	cfg.CDISpecHostPath = filepath.Join(t.TempDir(), "nvml-mock-nri.yaml")
	require.NoError(t, os.WriteFile(hostSysCDISpecPath(cfg), []byte("kind: "+syslayer.GPUCDIKind+"\n"), 0o644))
	return cfg
}

// nodeSysAtSys mounts the node's /sys at the container's own /sys, as
// NVSentinel's metadata collector does, where the GPU spec's mounts land.
var nodeSysAtSys = Mount{Source: "/sys", Destination: "/sys", Type: "bind", Options: []string{"rbind", "ro"}}

func hostSysDaemon(env ...string) Container {
	return Container{Namespace: "nvsentinel", Name: "metadata-collector", Mounts: []Mount{nodeSysAtSys}, Env: env,
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
}

func TestOverlapsGPUSpecSys(t *testing.T) {
	t.Parallel()
	for dest, want := range map[string]bool{
		"/sys": true, "/sys/bus": true, "/sys/devices": true, "/sys/devices/virtual": true,
		"/host/sys": false, "/sys/class": false, "/sysfs": false,
	} {
		require.Equal(t, want, overlapsGPUSpecSys([]string{dest}), dest)
	}
}

// A container that reads the merged /sys at /host/sys keeps the rendered PCI
// tree at its own /sys, so nothing clashes: its value stays as authored, with
// or without the spec copy, and it still gets the merge.
func TestHostSysElsewhereKeepsItsGPUNames(t *testing.T) {
	t.Parallel()
	cfg := hostSysGPUConfig(t)
	daemon := hostSysDaemon("NVIDIA_VISIBLE_DEVICES=all")
	daemon.Mounts = []Mount{hostSys}

	adjustment, ok := Adjust(cfg, daemon)
	require.True(t, ok)
	require.NotEmpty(t, adjustment.Mounts, "the merged /sys at /host/sys")
	require.Empty(t, adjustment.Env)

	require.NoError(t, os.Remove(hostSysCDISpecPath(cfg)))
	adjustment, ok = Adjust(cfg, daemon)
	require.True(t, ok)
	require.NotEmpty(t, adjustment.Mounts, "the merge doesn't need the copy here")
	require.Empty(t, adjustment.Env)
}

func TestRetargetNames(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"all":                       syslayer.GPUCDIKind + "=all",
		"0,1":                       syslayer.GPUCDIKind + "=0," + syslayer.GPUCDIKind + "=1",
		"GPU-abc, nvidia.com/gpu=1": syslayer.GPUCDIKind + "=GPU-abc," + syslayer.GPUCDIKind + "=1",
		"example.com/nic=0":         "example.com/nic=0",
	} {
		require.Equal(t, want, retargetNames(value), value)
	}
}

func TestRuntimeGPUs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env  []string
		want string
		asks bool
	}{
		{env: nil},
		{env: []string{"NVIDIA_VISIBLE_DEVICES="}},
		{env: []string{"NVIDIA_VISIBLE_DEVICES=void"}},
		{env: []string{"NVIDIA_VISIBLE_DEVICES=none"}},
		{env: []string{"NVIDIA_VISIBLE_DEVICES=all"}, want: "all", asks: true},
		{env: []string{"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_VISIBLE_DEVICES=void"}},
		{env: []string{"NVIDIA_VISIBLE_DEVICES=void", "NVIDIA_VISIBLE_DEVICES=0"}, want: "0", asks: true},
	} {
		got, asks := runtimeGPUs(Container{Env: tc.env})
		require.Equal(t, tc.want, got, tc.env)
		require.Equal(t, tc.asks, asks, tc.env)
	}
}

// A selected container that asks the NVIDIA runtime for GPUs gets the merged
// /sys and its GPUs named from the spec that serves no /sys, so the runtime
// leaves the merge in place (#1634).
func TestHostSysContainerAskingForGPUsGetsThemWithoutTheRenderedSys(t *testing.T) {
	t.Parallel()
	cfg := hostSysGPUConfig(t)

	plain, ok := Adjust(cfg, hostSysDaemon())
	require.True(t, ok)
	adjustment, ok := Adjust(cfg, hostSysDaemon("PATH=/bin", "NVIDIA_VISIBLE_DEVICES=all"))
	require.True(t, ok)
	require.Equal(t, plain.Mounts, adjustment.Mounts, "the same merged /sys")
	require.Equal(t, []string{"NVIDIA_VISIBLE_DEVICES=" + syslayer.GPUCDIKind + "=all"}, adjustment.Env)

	for _, env := range [][]string{nil, {"NVIDIA_VISIBLE_DEVICES=none"}, {"NVIDIA_VISIBLE_DEVICES=void"}} {
		adjustment, ok := Adjust(cfg, hostSysDaemon(env...))
		require.True(t, ok)
		require.Equal(t, plain.Mounts, adjustment.Mounts)
		require.Empty(t, adjustment.Env, "no GPU asked for, no edit: %v", env)
	}
}

// Without the spec, the runtime would replace the merged /sys and runc would
// fail the container, so it keeps the node's /sys and starts, and the plugin
// says why.
func TestHostSysContainerAskingForGPUsKeepsTheNodesSysWithoutTheSpec(t *testing.T) {
	cfg := hostSysGPUConfig(t)
	require.NoError(t, os.Remove(hostSysCDISpecPath(cfg)))
	recorder := captureWarnings(t)

	adjustment, ok := Adjust(cfg, hostSysDaemon("NVIDIA_VISIBLE_DEVICES=all"))
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts)
	require.Empty(t, adjustment.Env, "the runtime still delivers the GPUs as asked")
	require.Len(t, adjustment.Hooks, 1, "and /proc/driver, which the runtime does not touch")
	got := recorder.captured()
	require.Len(t, got, 1)
	require.Contains(t, got[0].Message, "the container reads the node's /sys")
	require.Equal(t, "all", got[0].Attrs["NVIDIA_VISIBLE_DEVICES"])

	unselected := hostSysDaemon("NVIDIA_VISIBLE_DEVICES=all")
	unselected.PodLabels = nil
	_, ok = Adjust(cfg, unselected)
	require.False(t, ok, "an unselected container is left as authored")
}
