// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package staginggate coordinates node-agent staging with NRI adjustments.
package staginggate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// FileName is the lock file inside the gate directory. The directory must not
// be part of the overlay NRI injects: any process that can open the file can
// hold a shared lock and stall staging.
const FileName = "nri-staging.lock"

// retryInterval paces Exclusive's attempts. Shared holders are single NRI
// adjustment decisions, which release within milliseconds.
const retryInterval = 20 * time.Millisecond

// Lock serializes node-agent staging against NRI adjustment decisions. It
// covers the decision only: the runtime applies an adjustment's mounts after
// NRI releases its shared lock, so a teardown starting in that gap is still
// possible. The gate narrows the window to that gap rather than closing it.
type Lock struct{ file *os.File }

// Exclusive waits for in-flight adjustment decisions before staging or
// teardown. It gives up when ctx ends so a lock holder cannot hang the agent.
func Exclusive(ctx context.Context, path string) (*Lock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open staging lock %s: %w", path, err)
	}

	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &Lock{file: file}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = file.Close()
			return nil, fmt.Errorf("lock staging tree %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, fmt.Errorf("lock staging tree %s: %w", path, ctx.Err())
		case <-ticker.C:
		}
	}
}

// sharedRetryInterval paces SharedWithin's attempts. It is finer than
// retryInterval: a container creation waits on it, and a short staging wave
// should cost it little more than the wave itself.
const sharedRetryInterval = 5 * time.Millisecond

// Shared returns acquired=false while staging is in progress, without
// waiting.
func Shared(path string) (lock *Lock, acquired bool, err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, false, fmt.Errorf("open staging lock %s: %w", path, err)
	}
	acquired, err = trySharedLock(file, path)
	if !acquired {
		_ = file.Close()
		return nil, false, err
	}
	return &Lock{file: file}, true, nil
}

// SharedWithin waits for a staging wave in progress to finish, and returns
// acquired=false if it still runs when ctx ends. NRI then fails open: ctx
// bounds how long a container creation waits behind a long wave.
func SharedWithin(ctx context.Context, path string) (lock *Lock, acquired bool, err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, false, fmt.Errorf("open staging lock %s: %w", path, err)
	}
	ticker := time.NewTicker(sharedRetryInterval)
	defer ticker.Stop()
	for {
		acquired, err := trySharedLock(file, path)
		if acquired {
			return &Lock{file: file}, true, nil
		}
		if err != nil {
			_ = file.Close()
			return nil, false, err
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, false, nil
		case <-ticker.C:
		}
	}
}

// trySharedLock takes the shared side of file's lock without waiting. It
// returns acquired=false and no error while staging holds the lock.
func trySharedLock(file *os.File, path string) (acquired bool, err error) {
	err = unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock staged tree %s: %w", path, err)
	}
	return true, nil
}

// Close releases the lock and its file descriptor.
func (l *Lock) Close() error {
	if err := l.file.Close(); err != nil {
		return fmt.Errorf("close staging lock: %w", err)
	}
	return nil
}

// PluginFileName is the lock the NRI plugin holds, shared, for as long as it
// runs, beside FileName. The node agent uses it to tell whether the plugin
// still runs: it withdraws the procfs hook's serving marker only once the
// plugin has stopped, so the node keeps serving across an agent restart.
const PluginFileName = "nri-plugin.lock"

// PluginLockPath returns the plugin lock that sits beside the staging lock at
// stagingLockPath.
func PluginLockPath(stagingLockPath string) string {
	return filepath.Join(filepath.Dir(stagingLockPath), PluginFileName)
}

// CreatePluginLock creates the plugin lock file, so the plugin, which mounts
// the gate directory read-only, can open it. The node agent calls it when it
// starts; a plugin that started first takes the lock on its next container.
func CreatePluginLock(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create plugin lock %s: %w", path, err)
	}
	return file.Close()
}

// ErrPluginLockBusy is HoldPlugin's error while the node agent holds the
// plugin lock exclusively, in WhilePluginStopped.
var ErrPluginLockBusy = errors.New("the node agent holds the NRI plugin lock")

// HoldPlugin takes the plugin's shared lock for the life of the returned
// Lock. It never waits, since the plugin calls it while deciding on a
// container: it fails while the file does not exist yet, and with
// ErrPluginLockBusy while the agent holds the lock exclusively.
func HoldPlugin(path string) (*Lock, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open plugin lock %s: %w", path, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock %s: %w", path, ErrPluginLockBusy)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{file: file}, nil
}

// WhilePluginStopped runs fn only if no plugin holds the lock at path, and
// holds the lock exclusively while fn runs, so a plugin that starts meanwhile
// cannot take it: HoldPlugin fails without waiting, and that container gets
// no hook, as when the file is missing; the next decision tries again. It
// reports whether fn ran. A
// missing file means no plugin ever ran beside this agent, and one that
// starts now injects nothing until the agent creates the file.
func WhilePluginStopped(path string, fn func() error) (bool, error) {
	file, err := os.Open(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return true, fn()
	}
	if err != nil {
		return false, fmt.Errorf("open plugin lock %s: %w", path, err)
	}
	defer func() { _ = file.Close() }() // releases the exclusive lock
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe plugin lock %s: %w", path, err)
	}
	return true, fn()
}
