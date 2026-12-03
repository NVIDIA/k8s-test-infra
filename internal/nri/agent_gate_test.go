// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/imex"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// TestClosedGateWarnsForContainersItLeavesUnmocked pins the signal that keeps
// failing open from going unnoticed. A container the gate leaves unmodified is
// logged at Warn with its identity; a container NRI skips anyway is not.
// Not parallel: it swaps the global logger.
func TestClosedGateWarnsForContainersItLeavesUnmocked(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	lock, err := staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	require.NoError(t, lock.Close())

	cfg := DefaultConfig()
	cfg.AgentStagedURL = server.URL + "/stagedz"
	cfg.StagingLockPath = lockPath
	plugin := NewPlugin(cfg)

	excluded := &api.PodSandbox{Name: "system", Namespace: "kube-system"}
	adjustment, _, err := plugin.CreateContainer(t.Context(), excluded, &api.Container{Name: "sidecar"})
	require.NoError(t, err)
	require.Nil(t, adjustment)
	require.Zero(t, logs.Len(), "a container NRI would skip anyway is not a gate skip")

	plain := &api.PodSandbox{Name: "plain", Namespace: "default"}
	adjustment, _, err = plugin.CreateContainer(t.Context(), plain, &api.Container{Name: "main"})
	require.NoError(t, err)
	require.Nil(t, adjustment)
	require.Zero(t, logs.Len(), "a container that asked for no GPU is not a gate skip")

	workload := &api.PodSandbox{
		Name:        "workload",
		Namespace:   "default",
		Annotations: map[string]string{cfg.Inject.DeviceAnnotation: "true"},
	}
	adjustment, _, err = plugin.CreateContainer(t.Context(), workload, &api.Container{Name: "main"})
	require.NoError(t, err)
	require.Nil(t, adjustment, "a closed gate fails open")
	require.Equal(t, 1, logs.Len())
	fields := logs.All()[0].ContextMap()
	require.Equal(t, "default", fields["namespace"])
	require.Equal(t, "workload", fields["pod"])
	require.Equal(t, "main", fields["container"])
	require.Equal(t, "node agent has not staged the driver tree", fields["reason"])

	plugin.health.setRegistered(true)
	require.Equal(t, "not injecting new containers: node agent has not staged the driver tree",
		plugin.Readiness().Reason)
}

func TestAgentRestartSuspendsAdjustments(t *testing.T) {
	t.Parallel()

	var agentReady atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !agentReady.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)

	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	lock, err := staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	require.NoError(t, lock.Close())

	cfg := DefaultConfig()
	cfg.AgentStagedURL = server.URL + "/stagedz"
	cfg.StagingLockPath = lockPath
	plugin := NewPlugin(cfg)
	plugin.health.setRegistered(true)
	pod := &api.PodSandbox{
		Name:        "test",
		Namespace:   "default",
		Annotations: map[string]string{"nvml-mock.nvidia.com/devices": "true"},
	}
	container := &api.Container{Name: "test"}
	adjust := func() *api.ContainerAdjustment {
		adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
		require.NoError(t, err)
		return adjustment
	}

	require.False(t, plugin.Readiness().OK)
	require.Nil(t, adjust(), "an unstaged agent must not produce stale mounts")
	agentReady.Store(true)
	require.True(t, plugin.Readiness().OK)
	require.NotNil(t, adjust())

	lock, err = staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	require.False(t, plugin.Readiness().OK)
	require.Nil(t, adjust(), "an exclusive staging wave must suspend adjustments")
	require.NoError(t, lock.Close())

	agentReady.Store(false)
	require.False(t, plugin.Readiness().OK)
	require.Nil(t, adjust(), "a dead or restarting agent must leave new containers unmodified")
	agentReady.Store(true)
	require.NotNil(t, adjust(), "adjustments resume only after restaging")
}

// The ComputeDomain daemon is adjusted while the node agent stages: NRI would
// not see the container again until it restarts, and the shim tells a
// complete IMEX set from a partial one.
func TestComputeDomainDaemonIsAdjustedBehindAClosedGate(t *testing.T) {
	t.Parallel()

	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	lock, err := staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	overlay := t.TempDir()
	for _, binary := range []string{imex.DaemonBinary, imex.RealDaemonBinary} {
		path := filepath.Join(overlay, imex.BinDir, binary)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o755))
	}

	cfg := DefaultConfig()
	cfg.AgentStagedURL = "http://127.0.0.1:1/stagedz"
	cfg.StagingLockPath = lockPath
	cfg.Inject.HostOverlayPath = overlay
	plugin := NewPlugin(cfg)

	pod := &api.PodSandbox{
		Name:      "compute-domain-daemon-abc",
		Namespace: "nvidia-dra-driver-gpu",
		Labels:    map[string]string{"resource.nvidia.com/computeDomain": "6b4f0c0e-0000-4000-8000-000000000001"},
	}
	adjustment, _, err := plugin.CreateContainer(t.Context(), pod, &api.Container{Name: "compute-domain-daemon"})

	require.NoError(t, err)
	require.NotNil(t, adjustment, "the daemon gets nvidia-imex.real while the node agent stages")
	require.Len(t, adjustment.GetMounts(), 1)
	require.Equal(t, imex.ContainerBinDir+"/"+imex.RealDaemonBinary, adjustment.GetMounts()[0].GetDestination())
}

// A node daemon selected only for the host /sys view gets the procfs hook
// even while the agent restages, but only while the plugin holds its
// lifetime lock: without it the agent may remove the binary the hook names.
// Not parallel: it swaps the global logger.
func TestHostSysHookFollowsThePluginLock(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable) // the agent is restaging
	}))
	t.Cleanup(server.Close)
	gateDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.AgentStagedURL = server.URL + "/stagedz"
	cfg.StagingLockPath = filepath.Join(gateDir, staginggate.FileName)
	cfg.Inject.HostOverlayPath = t.TempDir()
	cfg.Inject.NodeNetworkSurfaces = true
	binary := procfshook.BinaryPath(cfg.Inject.HostOverlayPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("hook"), 0o755))
	require.NoError(t, os.WriteFile(procfshook.ServingPath(cfg.Inject.HostOverlayPath), nil, 0o644))
	plugin := NewPlugin(cfg)

	pod := &api.PodSandbox{Name: "broker", Namespace: "topograph",
		Labels: map[string]string{cfg.Inject.HostSysLabel: "true"}}
	container := &api.Container{Name: "broker", Mounts: []*api.Mount{{Source: "/sys", Destination: "/host/sys", Type: "bind"}}}

	adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	require.Nil(t, adjustment.GetHooks(), "no lock file yet: no hook")
	require.Equal(t, 1, logs.Len())

	// The agent creates the file after the plugin started, as without
	// native sidecars: the next decision takes the lock.
	require.NoError(t, staginggate.CreatePluginLock(staginggate.PluginLockPath(cfg.StagingLockPath)))
	t.Cleanup(plugin.releasePluginLock)
	adjustment, _, err = plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	running, err := staginggate.PluginRunning(staginggate.PluginLockPath(cfg.StagingLockPath))
	require.NoError(t, err)
	require.True(t, running, "the agent sees the plugin")
	require.Len(t, adjustment.GetHooks().GetCreateContainer(), 1, "served behind a closed staging gate")
	require.Equal(t, binary, adjustment.GetHooks().GetCreateContainer()[0].GetPath())
}
