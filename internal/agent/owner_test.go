// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// fileSim stages one file at a path shared by every pod on the node, as
// gpudriver does with nvidia-smi, and publishes another one on Apply.
type fileSim struct {
	staged, applied string
	// onRevoke, when set, runs from Revoke.
	onRevoke func()
}

func (s *fileSim) Name() string { return "file" }
func (s *fileSim) Ready() bool  { return true }
func (s *fileSim) Stage(context.Context, *State) error {
	return os.WriteFile(s.staged, []byte("staged"), 0o600)
}
func (s *fileSim) Discard(context.Context) error { return os.Remove(s.staged) }
func (s *fileSim) Apply(context.Context, *State) error {
	return os.WriteFile(s.applied, []byte("applied"), 0o600)
}
func (s *fileSim) Revoke(context.Context) error {
	err := os.Remove(s.applied)
	if s.onRevoke != nil {
		s.onRevoke()
	}
	return err
}

// startOwner runs the agent of pod uid on the node at root until it has
// applied, and returns a func that stops it and waits for its teardown.
func startOwner(t *testing.T, root, uid string, onRevoke func()) func() {
	t.Helper()

	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators: []Simulator{&fileSim{
			staged:   filepath.Join(root, "staged"),
			applied:  filepath.Join(root, "applied"),
			onRevoke: onRevoke,
		}},
		Source:    &chanSource{ch: updates},
		Log:       zap.NewNop(),
		Owner:     uid,
		OwnerPath: filepath.Join(root, OwnerRelPath),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	require.Eventually(t, func() bool { return a.Started().OK }, time.Second, time.Millisecond)

	return func() {
		cancel()
		require.NoError(t, <-done)
	}
}

func TestReplacedAgentLeavesTheNewPodsSetup(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stopOld := startOwner(t, root, "old", nil)
	stopNew := startOwner(t, root, "new", nil)

	stopOld()
	require.FileExists(t, filepath.Join(root, "staged"), "the old pod must not discard the new pod's files")
	require.FileExists(t, filepath.Join(root, "applied"), "the old pod must not revoke what the new pod published")

	stopNew()
	require.NoFileExists(t, filepath.Join(root, "staged"))
	require.NoFileExists(t, filepath.Join(root, "applied"))
	require.NoFileExists(t, filepath.Join(root, OwnerRelPath), "the last pod must leave the node clean")
}

func TestAgentReplacedDuringRevokeDoesNotDiscard(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	var stopNew func()
	stopOld := startOwner(t, root, "old", func() { stopNew = startOwner(t, root, "new", nil) })

	stopOld()
	require.FileExists(t, filepath.Join(root, "staged"))

	stopNew()
	require.NoFileExists(t, filepath.Join(root, "staged"))
}

// newOwner returns the agent of pod uid on the node at root, not yet running.
func newOwner(root, uid string) *Agent {
	return New(Config{
		Simulators: []Simulator{&fileSim{
			staged:  filepath.Join(root, "staged"),
			applied: filepath.Join(root, "applied"),
		}},
		Log:       zap.NewNop(),
		Owner:     uid,
		OwnerPath: filepath.Join(root, OwnerRelPath),
	})
}

func requireOwner(t *testing.T, root, uid string) {
	t.Helper()

	owner, err := os.ReadFile(filepath.Join(root, OwnerRelPath))
	require.NoError(t, err)
	require.Equal(t, uid, string(owner))
}

func TestStoppingAgentDoesNotTakeTheNodeBack(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	older, newer := newOwner(root, "old"), newOwner(root, "new")
	require.NoError(t, older.reconcile(t.Context(), &State{}))
	require.NoError(t, newer.reconcile(t.Context(), &State{}))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, older.reconcile(ctx, &State{}), context.Canceled)
	requireOwner(t, root, "new")
}

func TestReplacedAgentDoesNotRestage(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	older, newer := newOwner(root, "old"), newOwner(root, "new")
	require.NoError(t, older.reconcile(t.Context(), &State{}))
	require.NoError(t, newer.reconcile(t.Context(), &State{}))

	staged := filepath.Join(root, "staged")
	require.NoError(t, os.WriteFile(staged, []byte("new pod"), 0o600))
	require.NoError(t, older.reconcile(t.Context(), &State{}))
	requireOwner(t, root, "new")
	content, err := os.ReadFile(staged)
	require.NoError(t, err)
	require.Equal(t, "new pod", string(content), "a replaced agent must not overwrite the new pod's files")

	// The new pod leaves first and releases the node.
	newer.releaseNode()
	require.NoError(t, older.reconcile(t.Context(), &State{}))
	requireOwner(t, root, "old")
}
