// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// fixture renders one InfiniBand device and its IPoIB netdev on a function.
func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fn := "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
	require.NoError(t, os.MkdirAll(filepath.Join(root, fn), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, fn, "vendor"), []byte("0x15b3\n"), 0o644))
	nics := &nicstate.NICs{
		Devices: []nicstate.RDMADevice{{
			Name: "mlx5_0", Function: "0000:01:00.0", NodeType: "1: CA", NodeGUID: "0000:0000:0000:0001",
			Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB, Width: 4, LaneSpeed: "NDR", CapMask: "0x0"}},
		}},
		Netdevs: []nicstate.Netdev{{Name: "ibp1s0", Function: "0000:01:00.0", LinkLayer: nicstate.LinkLayerInfiniBand}},
	}
	require.NoError(t, Render(Options{Root: root, NICs: nics, Dirs: map[string]string{"0000:01:00.0": fn}}))
	return root
}

// A run-time writer rewrites the file a consumer already holds open: in
// place, never by rename.
func TestWriteRuntimeInPlace(t *testing.T) {
	root := fixture(t)
	lid := filepath.Join(root, ClassInfiniband, "mlx5_0", "ports/1/lid")
	before, err := os.Stat(lid)
	require.NoError(t, err)

	require.NoError(t, WriteRuntime(root, RDMA, "mlx5_0", "ports/1/lid", "0x12"))
	after, err := os.Stat(lid)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the LID file keeps its inode")
	v, err := ReadRuntime(root, RDMA, "mlx5_0", "ports/1/lid")
	require.NoError(t, err)
	require.Equal(t, "0x12", v)

	require.ErrorContains(t, WriteRuntime(root, RDMA, "mlx5_0", "node_guid", "x"), "not a run-time value")
	require.ErrorIs(t, WriteRuntime(root, RDMA, "mlx5_1", "ports/1/lid", "0x1"), ErrNotRendered)
	require.NoError(t, WriteRuntime(root, Netdev, "ibp1s0", "statistics/rx_bytes", "7"))
}

// Clear takes every entry, its class link and the seed record, and leaves
// the functions.
func TestClear(t *testing.T) {
	root := fixture(t)
	require.FileExists(t, filepath.Join(root, SeedsRelPath))
	require.NoError(t, Clear(root))
	require.NoDirExists(t, filepath.Join(root, ClassInfiniband))
	require.NoDirExists(t, filepath.Join(root, ClassNet))
	require.NoFileExists(t, filepath.Join(root, SeedsRelPath))
	require.NoDirExists(t, filepath.Join(root, "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0/infiniband/mlx5_0"))
	require.FileExists(t, filepath.Join(root, "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0/vendor"))
	require.NoError(t, Clear(t.TempDir()), "nothing rendered, nothing to clear")
}
