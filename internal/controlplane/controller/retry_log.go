// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"sync"
	"time"

	"go.uber.org/zap"
)

// stuckRetryInterval is how long one key may keep failing with routine errors
// before it logs at Warn, and how often it warns again: an informer normally
// catches up within seconds.
const stuckRetryInterval = 30 * time.Second

// retryLog logs failed reconciliations. It times each key's routine retries
// instead of counting them: events add a key back at once, so while Nodes keep
// changing, its retry count climbs within milliseconds.
type retryLog struct {
	now func() time.Time

	mu      sync.Mutex
	streaks map[any]retryStreak
}

type retryStreak struct {
	since, warned time.Time
}

func newRetryLog(now func() time.Time) *retryLog {
	return &retryLog{now: now, streaks: make(map[any]retryStreak)}
}

// failed logs a failed reconciliation of key, which its queue has requeued
// requeues times in a row.
func (l *retryLog) failed(err error, key any, requeues int) {
	if !routineRequeue(err) {
		zap.L().Error("Controller reconciliation failed", zap.Error(err), keyField(key))
		return
	}

	retrying, warn := l.retried(key)
	if !warn {
		zap.L().Debug("Controller reconciliation requeued", zap.Error(err), keyField(key))
		return
	}
	zap.L().Warn("Controller reconciliation requeued",
		zap.Error(err),
		keyField(key),
		zap.Int("requeues", requeues),
		zap.Duration("retryingFor", retrying),
	)
}

// retried records a routine retry of key. It returns how long the key has been
// retrying, and whether to warn: once that reaches stuckRetryInterval, and then
// once per interval.
func (l *retryLog) retried(key any) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	streak, retrying := l.streaks[key]
	if !retrying {
		streak.since = now
	}
	warn := now.Sub(streak.since) >= stuckRetryInterval &&
		(streak.warned.IsZero() || now.Sub(streak.warned) >= stuckRetryInterval)
	if warn {
		streak.warned = now
	}
	l.streaks[key] = streak

	return now.Sub(streak.since), warn
}

func (l *retryLog) succeeded(key any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.streaks, key)
}
