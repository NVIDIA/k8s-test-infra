// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"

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
	plugin.stagingWait = 20 * time.Millisecond // the wave below outlasts it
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

// A container created during a short staging wave, as when dranet moves a
// claimed port into the pod and the agent restages, waits for the wave and is
// adjusted; one created during a wave that outlasts the wait fails open,
// without waiting longer. Not parallel: it swaps the global logger.
func TestContainerWaitsForAShortStagingWave(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	cfg := DefaultConfig()
	cfg.AgentStagedURL = server.URL + "/stagedz"
	cfg.StagingLockPath = lockPath
	plugin := NewPlugin(cfg) // the default wait: the first wave is well inside it
	pod := &api.PodSandbox{
		Name:        "gpu-nic",
		Namespace:   "default",
		Annotations: map[string]string{cfg.Inject.DeviceAnnotation: "true"},
	}
	container := &api.Container{Name: "app"}

	wave, err := staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	released := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		released <- wave.Close()
	}()
	start := time.Now()
	adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	require.NotNil(t, adjustment, "a container created during a short wave must be adjusted once it ends")
	require.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond, "decided while the wave held the lock")
	require.NoError(t, <-released)
	gateSkips := func() *observer.ObservedLogs {
		return logs.FilterMessage("node agent tree unavailable; leaving container unmodified")
	}
	require.Zero(t, gateSkips().Len(), "a container that waited is not left unmocked")

	wave, err = staginggate.Exclusive(t.Context(), lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wave.Close() })
	plugin.stagingWait = 200 * time.Millisecond // so the wave below outlasts it quickly
	start = time.Now()
	adjustment, _, err = plugin.CreateContainer(t.Context(), pod, container)
	waited := time.Since(start)
	require.NoError(t, err)
	require.Nil(t, adjustment, "a wave that outlasts the wait fails open")
	require.GreaterOrEqual(t, waited, plugin.stagingWait)
	require.Less(t, waited, plugin.stagingWait+500*time.Millisecond, "waited past the bound")
	require.Equal(t, 1, gateSkips().Len())
	require.Equal(t, "node agent is still staging after the wait", gateSkips().All()[0].ContextMap()["reason"])

	// Readiness never waits: a probe during the wave reports it at once.
	plugin.health.setRegistered(true)
	start = time.Now()
	require.Equal(t, "not injecting new containers: node agent is staging", plugin.Readiness().Reason)
	require.Less(t, time.Since(start), plugin.stagingWait)
}

// The wait leaves the decision at least half of what is left of the runtime's
// request.
func TestWaitForStagingFitsTheRuntimeRequest(t *testing.T) {
	t.Parallel()

	ctx, cancel := waitForStaging(t.Context(), time.Second)
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.InDelta(t, time.Second, time.Until(deadline), float64(100*time.Millisecond), "no runtime deadline: the whole wait")

	request, cancelRequest := context.WithTimeout(t.Context(), time.Second)
	defer cancelRequest()
	ctx, cancel = waitForStaging(request, time.Second)
	defer cancel()
	deadline, ok = ctx.Deadline()
	require.True(t, ok)
	require.InDelta(t, 500*time.Millisecond, time.Until(deadline), float64(100*time.Millisecond), "half of a shorter request")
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
// lifetime lock: without it the agent may be withdrawing the hook.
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
	serving, err := procfshook.DescribeBinary(binary)
	require.NoError(t, err)
	require.NoError(t, procfshook.WriteServing(procfshook.ServingPath(cfg.Inject.HostOverlayPath), serving))
	plugin := NewPlugin(cfg)

	pod := &api.PodSandbox{Name: "broker", Namespace: "topograph",
		Labels: map[string]string{cfg.Inject.HostSysLabel: "true"}}
	container := &api.Container{Name: "broker", Mounts: []*api.Mount{{Source: "/sys", Destination: "/host/sys", Type: "bind"}}}

	adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	require.Nil(t, adjustment.GetHooks(), "no lock file yet: no hook")
	require.Equal(t, 1, logs.Len())

	// The agent creates the file after the plugin started, as without
	// native sidecars. While the agent holds it to remove the hook, the
	// plugin decides at once, without a hook, instead of waiting.
	lockPath := staginggate.PluginLockPath(cfg.StagingLockPath)
	require.NoError(t, staginggate.CreatePluginLock(lockPath))
	t.Cleanup(plugin.releasePluginLock)
	ran, err := staginggate.WhilePluginStopped(lockPath, func() error {
		decided := make(chan *api.ContainerAdjustment, 1)
		go func() {
			adjustment, _, err := plugin.CreateContainer(t.Context(), pod, container)
			assert.NoError(t, err)
			decided <- adjustment
		}()
		select {
		case adjustment := <-decided:
			require.Nil(t, adjustment.GetHooks(), "the agent holds the lock: no hook")
		case <-time.After(5 * time.Second):
			t.Fatal("the plugin waited for the agent's lock")
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, 2, logs.Len())

	// The next decision takes the lock.
	adjustment, _, err = plugin.CreateContainer(t.Context(), pod, container)
	require.NoError(t, err)
	probe, err := os.Open(lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = probe.Close() })
	require.ErrorIs(t, unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK, "the agent sees the plugin")
	require.Len(t, adjustment.GetHooks().GetCreateContainer(), 1, "served behind a closed staging gate")
	require.Equal(t, binary, adjustment.GetHooks().GetCreateContainer()[0].GetPath())
}
