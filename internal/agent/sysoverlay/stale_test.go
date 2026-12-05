// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Each new list of containers that need a restart is one Warning Event on
// the node agent's pod, naming them; the same list again, or an empty one,
// records nothing.
func TestWarnsOnceForEachListOfStaleContainers(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "containers")
	ev := &events{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { WatchStalePorts(ctx, path, time.Millisecond, ev); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	write := func(content string) { require.NoError(t, os.WriteFile(path, []byte(content), 0o644)) }

	write("")
	write("topograph/topograph-abcde/topograph\nnfd/nfd-worker-x/worker")
	want := "Warning " + ReasonStalePorts + ": restart these selected containers to see the network ports again; they started before the node agent re-created the ports: topograph/topograph-abcde/topograph, nfd/nfd-worker-x/worker"
	require.Eventually(t, func() bool { return len(ev.list()) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{want}, ev.list())

	time.Sleep(20 * time.Millisecond)
	require.Len(t, ev.list(), 1, "an unchanged list records no new Event")

	write("")
	time.Sleep(20 * time.Millisecond)
	write("nfd/nfd-worker-x/worker")
	require.Eventually(t, func() bool { return len(ev.list()) == 2 }, 5*time.Second, time.Millisecond)
	require.Contains(t, ev.list()[1], ": nfd/nfd-worker-x/worker")
}

// An agent that cannot record Kubernetes Events still logs the list.
func TestWatchesWithoutEvents(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "containers")
	require.NoError(t, os.WriteFile(path, []byte("topograph/topograph-abcde/topograph"), 0o644))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	WatchStalePorts(ctx, path, time.Millisecond, nil)
}
