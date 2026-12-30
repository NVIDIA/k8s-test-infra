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
	staged, applied, pod string
	// onDiscard, when set, runs before Discard removes the staged file.
	onDiscard func()
}

func (s *fileSim) Name() string { return "file" }
func (s *fileSim) Ready() bool  { return true }
func (s *fileSim) Stage(context.Context, *State) error {
	return os.WriteFile(s.staged, []byte(s.pod), 0o600)
}
func (s *fileSim) Discard(context.Context) error {
	if s.onDiscard != nil {
		s.onDiscard()
	}
	return os.Remove(s.staged)
}
func (s *fileSim) Apply(context.Context, *State) error {
	return os.WriteFile(s.applied, []byte(s.pod), 0o600)
}
func (s *fileSim) Revoke(context.Context) error { return os.Remove(s.applied) }

// runPod runs the agent of a pod on the node at root, and returns it with a
// func that stops it and waits for its teardown.
func runPod(t *testing.T, root, pod string, onDiscard func()) (*Agent, func()) {
	t.Helper()

	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators: []Simulator{&fileSim{
			staged:    filepath.Join(root, "staged"),
			applied:   filepath.Join(root, "applied"),
			pod:       pod,
			onDiscard: onDiscard,
		}},
		Source:       &chanSource{ch: updates},
		Log:          zap.NewNop(),
		NodeLockPath: filepath.Join(root, NodeLockRelPath),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	return a, func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the agent did not stop")
		}
	}
}

func requireStarted(t *testing.T, a *Agent) {
	t.Helper()
	require.Eventually(t, func() bool { return a.Started().OK }, 5*time.Second, time.Millisecond)
}

func requireSetupOf(t *testing.T, root, pod string) {
	t.Helper()
	for _, name := range []string{"staged", "applied"} {
		content, err := os.ReadFile(filepath.Join(root, name))
		require.NoError(t, err)
		require.Equal(t, pod, string(content))
	}
}

func TestNewPodWaitsForTheOldPodsTeardown(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	var newer *Agent
	older, stopOld := runPod(t, root, "old", func() {
		// The old pod is mid-teardown: the new one must not have staged yet.
		if newer.Started().OK {
			t.Error("the new pod staged before the old pod's teardown was done")
		}
	})
	requireStarted(t, older)

	newer, stopNew := runPod(t, root, "new", nil)
	require.Never(t, func() bool { return newer.Started().OK }, 100*time.Millisecond, 5*time.Millisecond,
		"two pods must not configure one node together")
	require.True(t, newer.Liveness().OK, "the kubelet must not restart a pod that waits")
	requireSetupOf(t, root, "old")

	stopOld()
	requireStarted(t, newer)
	requireSetupOf(t, root, "new")

	stopNew()
	require.NoFileExists(t, filepath.Join(root, "staged"))
	require.NoFileExists(t, filepath.Join(root, "applied"))
	require.FileExists(t, filepath.Join(root, NodeLockRelPath), "removing the lock file would let two agents hold it")
}

func TestPodStoppedWhileWaitingLeavesTheNodeAlone(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	older, stopOld := runPod(t, root, "old", nil)
	requireStarted(t, older)

	_, stopNew := runPod(t, root, "new", func() { t.Error("a pod that never staged must not discard") })
	stopNew()
	requireSetupOf(t, root, "old")

	stopOld()
	require.NoFileExists(t, filepath.Join(root, "staged"))
}

func TestAgentFailsWhenItCannotLockTheNode(t *testing.T) {
	t.Parallel()

	a := New(Config{Log: zap.NewNop(), NodeLockPath: t.TempDir()})
	require.ErrorContains(t, a.Run(t.Context()), "hold node")
}
