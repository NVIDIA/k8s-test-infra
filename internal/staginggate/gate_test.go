// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package staginggate

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStagingLockExcludesAdjustments(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), FileName)
	exclusive, err := Exclusive(t.Context(), path)
	require.NoError(t, err)
	shared, acquired, err := Shared(path)
	require.NoError(t, err)
	require.False(t, acquired, "NRI must not inspect a tree being staged")
	require.Nil(t, shared)
	require.NoError(t, exclusive.Close())

	shared, acquired, err = Shared(path)
	require.NoError(t, err)
	require.True(t, acquired)
	started := make(chan struct{})
	type result struct {
		lock *Lock
		err  error
	}
	locked := make(chan result, 1)
	go func() {
		close(started)
		lock, lockErr := Exclusive(t.Context(), path)
		locked <- result{lock: lock, err: lockErr}
	}()
	<-started
	require.Never(t, func() bool { return len(locked) != 0 }, 30*time.Millisecond, time.Millisecond,
		"agent teardown must wait for in-flight adjustments")
	require.NoError(t, shared.Close())
	select {
	case next := <-locked:
		require.NoError(t, next.err)
		require.NoError(t, next.lock.Close())
	case <-time.After(time.Second):
		t.Fatal("agent did not acquire the lock after NRI released it")
	}
}

func TestExclusiveGivesUpWhenContextEnds(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), FileName)
	holder, err := Exclusive(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, holder.Close())
	shared, acquired, err := Shared(path)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, shared.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	lock, err := Exclusive(ctx, path)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a held shared lock must not hang the agent")
	require.Nil(t, lock)
}

// A staging wave that ends within the wait hands the lock to the waiting
// decision; one that outlasts it leaves the decision without the lock.
func TestSharedWithinWaitsForStaging(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), FileName)
	exclusive, err := Exclusive(t.Context(), path)
	require.NoError(t, err)

	// The clock starts before the deadline does, so the elapsed time can't
	// read shorter than the wait.
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	shared, acquired, err := SharedWithin(ctx, path)
	require.NoError(t, err)
	require.False(t, acquired, "a wave longer than the wait leaves NRI to fail open")
	require.Nil(t, shared)
	require.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond, "gave up before the wait ended")

	start = time.Now()
	released := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		released <- exclusive.Close()
	}()
	// Bounded, so a lock that is never released fails the test instead of
	// hanging the package.
	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	shared, acquired, err = SharedWithin(ctx, path)
	require.NoError(t, err)
	require.True(t, acquired, "a wave that ends within the wait must hand NRI the lock")
	require.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "took the lock while staging held it")
	require.NoError(t, <-released)
	other, acquired, err := Shared(path)
	require.NoError(t, err)
	require.True(t, acquired, "concurrent decisions share the lock")
	require.NoError(t, other.Close())

	// The shared lock it returns keeps the next wave out, like Shared's.
	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = Exclusive(ctx, path)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, shared.Close())
}

// The agent removes what the plugin may point at only while no plugin runs,
// and a plugin that starts meanwhile cannot take the lock until the removal
// is done.
func TestWhilePluginStoppedExcludesThePlugin(t *testing.T) {
	t.Parallel()

	path := PluginLockPath(filepath.Join(t.TempDir(), FileName))
	ran, err := WhilePluginStopped(path, func() error { return nil })
	require.NoError(t, err)
	require.True(t, ran, "no plugin ever ran")
	_, err = HoldPlugin(path)
	require.Error(t, err, "the plugin cannot create the file on its read-only mount")

	require.NoError(t, CreatePluginLock(path))
	held, err := HoldPlugin(path)
	require.NoError(t, err)
	ran, err = WhilePluginStopped(path, func() error { t.Fatal("ran while the plugin holds the lock"); return nil })
	require.NoError(t, err)
	require.False(t, ran)
	require.NoError(t, held.Close())

	ran, err = WhilePluginStopped(path, func() error {
		// A plugin deciding now fails at once rather than waiting.
		_, err := HoldPlugin(path)
		require.ErrorIs(t, err, ErrPluginLockBusy)
		return errors.New("removal failed")
	})
	require.True(t, ran)
	require.EqualError(t, err, "removal failed")
}
