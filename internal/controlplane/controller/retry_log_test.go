// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpustatus "github.com/NVIDIA/k8s-test-infra/internal/sgpu/status"
	"github.com/stretchr/testify/require"
)

func TestRetryLogWarnsOncePerIntervalWhileAKeyKeepsRetrying(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	start := time.Unix(100, 0)
	now := start
	retries := newRetryLog(func() time.Time { return now })
	behind := fmt.Errorf("update rack %q status: %w", "rack", sgpustatus.ErrManifestBehind)

	for requeues, at := range []time.Duration{
		0,
		stuckRetryInterval - time.Millisecond,
		stuckRetryInterval,
		2*stuckRetryInterval - time.Millisecond,
		2 * stuckRetryInterval,
	} {
		now = start.Add(at)
		retries.failed(behind, "rack", requeues+1)
	}

	requeued := logs.FilterMessage("Controller reconciliation requeued").All()
	require.Len(t, requeued, 5)
	for index, level := range []zapcore.Level{
		zap.DebugLevel, zap.DebugLevel, zap.WarnLevel, zap.DebugLevel, zap.WarnLevel,
	} {
		require.Equal(t, level, requeued[index].Level, "retry %d", index)
	}
	require.Equal(t, int64(3), requeued[2].ContextMap()["requeues"])
	require.Equal(t, stuckRetryInterval, requeued[2].ContextMap()["retryingFor"])
	require.Equal(t, 2*stuckRetryInterval, requeued[4].ContextMap()["retryingFor"])
}

func TestRetryLogIgnoresHowOftenAKeyRetries(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	start := time.Unix(100, 0)
	now := start
	retries := newRetryLog(func() time.Time { return now })
	group := allocate.RackGroupKey{InventoryName: "inventory", InventoryUID: "inventory-uid", RackGroup: "compute"}
	changed := fmt.Errorf("plan rack group %q: %w", "compute", sgpuinventory.ErrAllocationInputChanged)

	// While Nodes keep changing, their events add a rack group back at once, so
	// it can retry a thousand times within the interval.
	for requeues := range 1000 {
		now = start.Add(time.Duration(requeues) * (stuckRetryInterval / 1000))
		retries.failed(changed, group, requeues+1)
	}

	require.Len(t, logs.FilterMessage("Controller reconciliation requeued").All(), 1000)
	require.Empty(t, logs.FilterLevelExact(zap.WarnLevel).All(), "retries within the interval are routine however many")
}

func TestRetryLogStartsAgainAfterASuccess(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	start := time.Unix(100, 0)
	now := start
	retries := newRetryLog(func() time.Time { return now })
	behind := fmt.Errorf("update rack %q status: %w", "rack", sgpustatus.ErrManifestBehind)

	retries.failed(behind, "rack", 1)
	now = start.Add(stuckRetryInterval)
	retries.failed(behind, "other rack", 1)
	retries.succeeded("rack")
	retries.failed(behind, "rack", 1)
	now = start.Add(2*stuckRetryInterval - time.Millisecond)
	retries.failed(behind, "rack", 2)
	retries.failed(behind, "other rack", 2)

	require.Len(t, logs.FilterMessage("Controller reconciliation requeued").All(), 5)
	require.Empty(t, logs.FilterLevelExact(zap.WarnLevel).All(),
		"each key times its own retries, from its last success")
}
