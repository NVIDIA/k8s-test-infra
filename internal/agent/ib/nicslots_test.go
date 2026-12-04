// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// A port that kept its LID across a re-enumeration may hold the LID the sweep
// would give another port: that port takes a free LID of the bucket instead.
func TestSweepLIDsNeverRepeatsAKeptLID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	port := func(dev, lid string) {
		dir := filepath.Join(root, nicsysfs.ClassInfiniband, dev, "ports", "1")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "lid"), []byte(lid+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sm_lid"), []byte("0x0000\n"), 0o644))
	}
	// mlx5_1 kept the LID the sweep gives mlx5_0.
	port("mlx5_0", "0x0000")
	port("mlx5_1", "0x0010")
	port("mlx5_2", "0x0000")

	s := &Simulator{}
	s.ibRootPath.Store(&root)
	s.sweep.Store(&[]sweepPort{
		{device: "mlx5_0", port: 1, lid: 0x10},
		{device: "mlx5_1", port: 1, lid: 0x11},
		{device: "mlx5_2", port: 1, lid: 0x12},
	})
	s.sweepLIDs()

	got := map[string]string{}
	for _, dev := range []string{"mlx5_0", "mlx5_1", "mlx5_2"} {
		v, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, dev, "ports/1/lid")
		require.NoError(t, err)
		got[dev] = v
	}
	require.Equal(t, map[string]string{"mlx5_0": "0x0011", "mlx5_1": "0x0010", "mlx5_2": "0x0012"}, got)
	sm, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, "mlx5_0", "ports/1/sm_lid")
	require.NoError(t, err)
	require.Equal(t, smLID, sm)
}

// Reordering a device's ports changes what mock-ib advertises for each, so the
// shape that restarts it changes too.
func TestNICShapeFollowsPortIdentity(t *testing.T) {
	t.Parallel()
	dev := func(guid1, guid2 string) []nicstate.RDMADevice {
		return []nicstate.RDMADevice{{Name: "mlx5_0", NodeGUID: "a:b:c:d", Ports: []nicstate.Port{
			{Number: 1, Technology: v1alpha1.NICTechnologyIB, GUID: guid1, GIDs: []nicstate.GID{{Index: 0, Address: "fe80::" + guid1}}},
			{Number: 2, Technology: v1alpha1.NICTechnologyIB, GUID: guid2, GIDs: []nicstate.GID{{Index: 0, Address: "fe80::" + guid2}}},
		}}}
	}
	require.NotEqual(t, nicShape(dev("1", "2")), nicShape(dev("2", "1")))
}

// A device pcibus leaves out is not swept, and the others keep the LIDs they
// have with it.
func TestSweepPortsSkipsAnUnplacedDevice(t *testing.T) {
	t.Parallel()
	ib := func(name string) nicstate.RDMADevice {
		return nicstate.RDMADevice{Name: name, Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB}}}
	}
	state := &agent.State{NICs: nicstate.NICs{Devices: []nicstate.RDMADevice{ib("mlx5_0"), ib("mlx5_1"), ib("mlx5_2")}}}
	state.Node.NodeName = "node-a"
	// The legacy tree's LIDs for node-a's ports 0 and 2 of 3, read once from
	// a run; counted over the two placed ports alone they would be 0x7126
	// and 0x7127.
	require.Equal(t, []sweepPort{{device: "mlx5_0", port: 1, lid: 0x7009}, {device: "mlx5_2", port: 1, lid: 0x700b}},
		sweepPorts(state, []nicstate.RDMADevice{ib("mlx5_0"), ib("mlx5_2")}, true))
	require.Empty(t, sweepPorts(state, state.NICs.Devices, false))
}
