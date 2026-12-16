// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A render with verbs devices keeps ClassVerbs' abi_version in place, so a
// reader that opens it during the render never misses it. The file stays
// open across the render, which keeps a new file from reusing its inode.
func TestRenderKeepsTheABIVersionInPlace(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	abi := filepath.Join(root, ClassVerbs, ABIVersion)
	held, err := os.Open(abi)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, held.Close()) })
	before, err := held.Stat()
	require.NoError(t, err)

	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))

	after, err := os.Stat(abi)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "abi_version keeps its inode")
}

// A class link to a host device, through a root complex the tree links to
// the node's own (pcisysfs.HostLink), is never the renderer's: a render
// keeps it and never removes below it, and Clear unlinks it alone.
func TestHostEntriesSurviveRenderAndClear(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	sys := t.TempDir()
	hostFn := "devices/pci0001:00/0001:00:1c.0/0001:05:00.0"
	hostDev := filepath.Join(sys, hostFn, "infiniband/mlx5_1")
	require.NoError(t, os.MkdirAll(hostDev, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hostDev, "node_guid"), []byte("0000:0000:0000:0002\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(sys, "devices/pci0001:00"), filepath.Join(root, "sys/devices/pci0001:00")))
	link := filepath.Join(root, ClassInfiniband, "mlx5_1")
	require.NoError(t, os.Symlink(filepath.Join("../..", hostFn, "infiniband/mlx5_1"), link))

	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))
	_, err := os.Lstat(link)
	require.NoError(t, err, "a render keeps the host's class link")
	require.FileExists(t, filepath.Join(hostDev, "node_guid"))
	require.FileExists(t, filepath.Join(root, ClassInfiniband, "mlx5_0", "node_guid"))

	require.NoError(t, Clear(root))
	_, err = os.Lstat(link)
	require.ErrorIs(t, err, os.ErrNotExist, "Clear unlinks it")
	require.NoDirExists(t, filepath.Join(root, ClassInfiniband))
	require.FileExists(t, filepath.Join(hostDev, "node_guid"), "and leaves the host's device alone")
}
