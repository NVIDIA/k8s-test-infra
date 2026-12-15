// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

func TestDeliveryCheckpoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	store := deliveryCheckpoint{dir: dir, authority: "https://control-plane.example"}
	node := delivery.NodeIdentity{NodeName: "worker-01", NodeUID: "node-instance-a"}
	_, err := store.load(node)
	require.ErrorIs(t, err, os.ErrNotExist)

	raw, err := os.ReadFile("../../sgpu/delivery/testdata/assigned-a100.json")
	require.NoError(t, err)
	snapshot, err := delivery.DecodeResponse(raw, delivery.Request{Node: node})
	require.NoError(t, err)
	require.NoError(t, store.save(snapshot))
	got, err := store.load(node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, owned: true, snapshot: &snapshot}, got)

	tombstone := delivery.Response{APIVersion: delivery.APIVersion, Node: node, Cursor: delivery.Cursor{AssignmentRevision: 20}, State: delivery.Unassigned}
	require.NoError(t, store.save(tombstone))
	got, err = store.load(node)
	require.NoError(t, err)
	require.Equal(t, checkpointContents{ownershipKnown: true, snapshot: &tombstone}, got)
	info, err := os.Stat(filepath.Join(dir, checkpointName))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	replacement := node
	replacement.NodeUID = "node-instance-b"
	_, err = store.load(replacement)
	require.Error(t, err)
	foreign := store
	foreign.authority = "https://other.example"
	_, err = foreign.load(node)
	require.Error(t, err)
}

func TestDeliveryCheckpointRejectsUnusableFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data string
		mode os.FileMode
	}{
		{name: "incomplete write", data: `{"version":1`, mode: 0o600},
		{name: "unsupported format", data: `{"version":2}`, mode: 0o600},
		{name: "world-readable", data: `{"version":1}`, mode: 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, checkpointName), []byte(tc.data), tc.mode))
			_, err := (deliveryCheckpoint{dir: dir}).load(delivery.NodeIdentity{})
			require.Error(t, err)
		})
	}

	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		target := filepath.Join(dir, "original")
		require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, checkpointName)))
		_, err := (deliveryCheckpoint{dir: dir}).load(delivery.NodeIdentity{})
		require.Error(t, err)
	})
}
