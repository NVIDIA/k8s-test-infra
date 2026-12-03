// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package staginggate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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

// The agent removes what the plugin may point at only while no plugin runs,
// and a plugin that starts meanwhile waits until the removal is done.
func TestWhilePluginStoppedExcludesThePlugin(t *testing.T) {
	t.Parallel()

	path := PluginLockPath(filepath.Join(t.TempDir(), FileName))
	ran, err := WhilePluginStopped(path, func() error { return nil })
	require.NoError(t, err)
	require.True(t, ran, "no plugin ever ran")

	require.NoError(t, CreatePluginLock(path))
	held, err := HoldPlugin(path)
	require.NoError(t, err)
	ran, err = WhilePluginStopped(path, func() error { t.Fatal("ran while the plugin holds the lock"); return nil })
	require.NoError(t, err)
	require.False(t, ran)
	require.NoError(t, held.Close())

	ran, err = WhilePluginStopped(path, func() error {
		probe, err := os.Open(path)
		require.NoError(t, err)
		defer func() { _ = probe.Close() }()
		require.ErrorIs(t, unix.Flock(int(probe.Fd()), unix.LOCK_SH|unix.LOCK_NB), unix.EWOULDBLOCK,
			"a plugin starting now must wait")
		return errors.New("removal failed")
	})
	require.True(t, ran)
	require.EqualError(t, err, "removal failed")
}

func TestPluginRunningFollowsThePluginLock(t *testing.T) {
	t.Parallel()

	path := PluginLockPath(filepath.Join(t.TempDir(), FileName))
	running, err := PluginRunning(path)
	require.NoError(t, err)
	require.False(t, running, "no plugin ever ran")

	_, err = HoldPlugin(path)
	require.Error(t, err, "the plugin cannot create the file on its read-only mount")

	require.NoError(t, CreatePluginLock(path))
	held, err := HoldPlugin(path)
	require.NoError(t, err)
	running, err = PluginRunning(path)
	require.NoError(t, err)
	require.True(t, running)

	require.NoError(t, held.Close())
	running, err = PluginRunning(path)
	require.NoError(t, err)
	require.False(t, running, "a stopped plugin releases the lock")
}
