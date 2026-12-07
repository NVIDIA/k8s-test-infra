// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nri

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

// A runtime that is down, as containerd is while the container toolkit
// restarts it, keeps the plugin retrying in-process rather than exiting into
// the kubelet's crash backoff.
func TestRunRetriesWhileTheRuntimeIsDown(t *testing.T) {
	t.Parallel()

	cfg := DefaultConfig()
	cfg.SocketPath = filepath.Join(t.TempDir(), "nri.sock")
	plugin := NewPlugin(cfg)
	// Take start before the deadline is fixed: a start taken after it sits
	// later than the deadline's own origin, so the elapsed time can fall just
	// short of the timeout even when Run waits for the context.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*reregisterInterval)
	defer cancel()

	require.NoError(t, plugin.Run(ctx))

	require.GreaterOrEqual(t, time.Since(start), 3*reregisterInterval, "Run returned before it was stopped")
	require.False(t, plugin.Readiness().OK, "not registered while the runtime is down")
}

// A configuration the stub rejects never registers, so the plugin exits with
// the reason instead of retrying it as if the runtime were down.
func TestRunReturnsAConfigurationTheStubRejects(t *testing.T) {
	t.Parallel()

	cfg := DefaultConfig()
	cfg.SocketPath = filepath.Join(t.TempDir(), "nri.sock")
	cfg.PluginIndex = "x"
	ctx, cancel := context.WithTimeout(context.Background(), 10*reregisterInterval)
	defer cancel()

	err := NewPlugin(cfg).Run(ctx)

	require.ErrorIs(t, err, errCreateStub)
	require.NoError(t, ctx.Err(), "Run retried until it was stopped")
}

// A runtime that stays down warns once a minute, not on every attempt.
func TestReregisterWarningsAreThrottled(t *testing.T) {
	t.Parallel()

	var warnings throttle
	start := time.Now()

	require.True(t, warnings.allow(start), "the first failure warns")
	require.False(t, warnings.allow(start.Add(reregisterInterval)))
	require.False(t, warnings.allow(start.Add(reregisterWarnInterval-time.Millisecond)))
	require.True(t, warnings.allow(start.Add(reregisterWarnInterval)))
}

// Ignored host /sys pod selectors show as their own /readyz component and
// never fail the probe: GPU injection and the other ways to opt in still
// work. The probe's own verdict and reason stay those of injection.
func TestIgnoredPodSelectorsShowAsAComponent(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Inject.InvalidHostSysPodSelectors = errors.New("host /sys pod selector 0 {}: bad")
	plugin := NewPlugin(cfg)
	plugin.health.setRegistered(true)
	readiness := plugin.Readiness()
	require.True(t, readiness.OK, "ignored selectors must not fail readiness")
	require.Equal(t, health.Probe{Reason: "ignored: host /sys pod selector 0 {}: bad"},
		readiness.Components[HostSysPodSelectorsComponent])

	// When the node agent keeps it from injecting, the probe fails for that
	// reason, not the selectors'.
	cfg.AgentStagedURL = "http://127.0.0.1:1/stagedz"
	cfg.StagingLockPath = filepath.Join(t.TempDir(), "missing", "staging.lock")
	plugin = NewPlugin(cfg)
	plugin.health.setRegistered(true)
	readiness = plugin.Readiness()
	require.False(t, readiness.OK)
	require.Contains(t, readiness.Reason, "not injecting new containers: ")
	require.Contains(t, readiness.Components, HostSysPodSelectorsComponent)

	plugin = NewPlugin(DefaultConfig())
	plugin.health.setRegistered(true)
	readiness = plugin.Readiness()
	require.True(t, readiness.OK)
	require.Empty(t, readiness.Components, "valid configuration adds no component")
}
