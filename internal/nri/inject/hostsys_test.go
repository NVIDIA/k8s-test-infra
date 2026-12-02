// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
)

// hostSysConfig serves the host /sys view on a node whose agent installed the
// procfs hook under a temporary overlay root.
func hostSysConfig(t *testing.T, selectors string) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.HostOverlayPath = t.TempDir()
	cfg.NodeNetworkSurfaces = true
	parsed, err := ParseHostSysSelectors(selectors)
	require.NoError(t, err)
	cfg.HostSysSelectors = parsed
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("hook"), 0o755))
	require.NoError(t, os.WriteFile(procfshook.ServingPath(cfg.HostOverlayPath), nil, 0o644))
	return cfg
}

var hostSys = Mount{Source: "/sys", Destination: "/host/sys", Type: "bind", Options: []string{"rbind", "ro"}}

func TestHostSysSelectionRule(t *testing.T) {
	t.Parallel()

	const selectors = `[
		{"matchLabels": {"app.kubernetes.io/name": "node-data-broker"}},
		{"matchLabels": {"app": "nfd", "role": "worker"}},
		{"matchExpressions": [{"key": "tier", "operator": "In", "values": ["node-daemons"]}]}
	]`
	ownSysfs := Mount{Source: "sysfs", Destination: "/sys", Type: "sysfs"}
	mokkaRoot := Mount{Source: "/var/lib/nvml-mock", Destination: "/var/lib/nvml-mock", Type: "bind"}
	labeled := map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}

	for _, tc := range []struct {
		name   string
		ns     string
		labels map[string]string
		mounts []Mount
		gate   bool
		want   bool
	}{
		{"label and hostPath /sys", "default", labeled, []Mount{ownSysfs, hostSys}, true, true},
		{"label without hostPath /sys", "default", labeled, []Mount{ownSysfs}, true, false},
		{"selector and hostPath /sys", "topograph", map[string]string{"app.kubernetes.io/name": "node-data-broker"}, []Mount{hostSys}, true, true},
		{"selector without hostPath /sys", "topograph", map[string]string{"app.kubernetes.io/name": "node-data-broker"}, nil, true, false},
		{"every key of a selector", "nfd", map[string]string{"app": "nfd", "role": "worker"}, []Mount{hostSys}, true, true},
		{"part of a selector", "nfd", map[string]string{"app": "nfd", "role": "master"}, []Mount{hostSys}, true, false},
		{"selector expression", "monitoring", map[string]string{"tier": "node-daemons"}, []Mount{hostSys}, true, true},
		{"hostPath /sys alone", "monitoring", map[string]string{"app": "node-exporter"}, []Mount{hostSys}, true, false},
		{"hostPath /sys at /sys", "default", labeled, []Mount{{Source: "/sys", Destination: "/sys", Type: "bind"}}, true, true},
		{"a subdirectory of /sys", "default", labeled, []Mount{{Source: "/sys/class/net", Destination: "/host/net", Type: "bind"}}, true, false},
		{"Mokka's own pod", "default", labeled, []Mount{hostSys, mokkaRoot}, true, false},
		{"kube-system", "kube-system", labeled, []Mount{hostSys}, true, false},
		{"gate off", "default", labeled, []Mount{hostSys}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := hostSysConfig(t, selectors)
			cfg.HostOverlayPath = "/var/lib/nvml-mock"
			cfg.NodeNetworkSurfaces = tc.gate
			sel, _, skipped := decide(withDefaults(cfg), Container{Namespace: tc.ns, PodLabels: tc.labels, Mounts: tc.mounts})
			require.Equal(t, tc.want, !skipped && sel.hostSys)
		})
	}
}

func TestHostSysGetsTheProcfsHookAndNothingElse(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, "")
	container := Container{Name: "broker", Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	adjustment, ok := Adjust(cfg, container)
	require.True(t, ok)
	require.Empty(t, adjustment.Mounts, "no overlay: a node daemon reads the node, not the mock driver tree")
	require.Empty(t, adjustment.Env)
	require.Empty(t, adjustment.Devices)
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	require.Equal(t, []Hook{{
		Path: binary,
		Args: []string{
			binary,
			"--source=" + filepath.Join(cfg.HostOverlayPath, "driver/proc/driver"),
			"--report=" + filepath.Join(cfg.HostOverlayPath, "procfs-hook/last-run.json"),
			"--deadline=2s",
			"--wait=1.5s",
		},
		Timeout: procfshook.Timeout,
	}}, adjustment.Hooks)
	require.Less(t, procfshook.Wait, procfshook.Deadline)
	require.Less(t, procfshook.Deadline, procfshook.Timeout, "the hook gives up before the runtime kills it")
}

// A node that serves no /proc/driver says no by the agent's marker: a node
// without NIC slots has none, and one that just stopped serving withdrew it
// while the binary stays for hooks already handed to the runtime. A hook the
// runtime cannot run would fail the container, so a missing binary says no
// too.
func TestNoHookWhereTheNodeServesNone(t *testing.T) {
	t.Parallel()
	container := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}

	for name, remove := range map[string]func(root string) string{
		"no marker": procfshook.ServingPath,
		"no binary": procfshook.BinaryPath,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := hostSysConfig(t, "")
			require.NoError(t, os.Remove(remove(cfg.HostOverlayPath)))

			adjustment, ok := Adjust(cfg, container)
			require.True(t, ok)
			require.Empty(t, adjustment.Hooks)
		})
	}
}

// A container selected for the host /sys view alone is decided without the
// staging gate, so a node daemon created while the agent restages its GPUs
// is still served. One that also asks for the overlay waits as before.
func TestHostSysAloneIsNotGated(t *testing.T) {
	t.Parallel()
	cfg := hostSysConfig(t, "")
	daemon := Container{Namespace: "default", Mounts: []Mount{hostSys},
		PodLabels: map[string]string{"nvml-mock.nvidia.com/host-sys": "true"}}
	require.False(t, Gated(cfg, daemon))

	daemon.PodAnnotations = map[string]string{"nvml-mock.nvidia.com/devices": "true"}
	require.True(t, Gated(cfg, daemon))
}

func TestParseHostSysSelectorsRefusesWhatSelectsEverything(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`[{}]`, `[{"matchLabels": {}}]`} {
		_, err := ParseHostSysSelectors(raw)
		require.ErrorContains(t, err, "empty selector", raw)
	}
	_, err := ParseHostSysSelectors(`[{"matchExpressions": [{"key": "a", "operator": "Bogus"}]}]`)
	require.Error(t, err)
	selectors, err := ParseHostSysSelectors("  ")
	require.NoError(t, err)
	require.Empty(t, selectors)
}
