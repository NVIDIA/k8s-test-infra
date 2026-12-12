// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// A port's rate and a netdev's speed are its width times the lane rate the
// declaration accepts, fractional rates included, as the kernel reports them.
func TestRateAndSpeedFollowTheLaneRate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		width     int32
		speed     v1alpha1.LaneSpeed
		rate      string
		netdevMbs string
	}{
		{1, "SDR", "2.5 Gb/sec (1X SDR)", "2500"},
		{4, "SDR", "10 Gb/sec (4X SDR)", "10000"},
		{4, "FDR10", "40 Gb/sec (4X FDR10)", "40000"},
		{4, "NDR", "400 Gb/sec (4X NDR)", "400000"},
	} {
		dev := &nicstate.RDMADevice{Ports: []nicstate.Port{{Number: 1, Width: tc.width, LaneSpeed: tc.speed}}}
		require.Equal(t, tc.rate, valueOf(t, rdmaFiles(dev, ""), "ports/1/rate"))
		nd := &nicstate.Netdev{Width: tc.width, LaneSpeed: tc.speed}
		require.Equal(t, tc.netdevMbs, valueOf(t, netdevFiles(nd), "speed"))
	}
}

// node_desc is "<host> <device>" as rdma-ndd writes it, or empty on a node
// without it; netdevs carry the attributes every mlx5 netdev in the captures
// has, with IPoIB's MTU and port index.
func TestNodeDescAndNetdevAttributes(t *testing.T) {
	t.Parallel()
	dev := &nicstate.RDMADevice{Name: "mlx5_0"}
	require.Equal(t, "node-a mlx5_0", valueOf(t, rdmaFiles(dev, "node-a"), "node_desc"))
	require.Empty(t, valueOf(t, rdmaFiles(dev, ""), "node_desc"))

	eth := netdevFiles(&nicstate.Netdev{LinkLayer: nicstate.LinkLayerEthernet})
	ipoib := netdevFiles(&nicstate.Netdev{LinkLayer: nicstate.LinkLayerInfiniBand, DevPort: 1})
	for rel, want := range map[string][2]string{
		"mtu": {"1500", "2044"}, "duplex": {"full", "full"}, "dev_id": {"0x0", "0x0"}, "dev_port": {"0", "1"},
	} {
		require.Equal(t, want[0], valueOf(t, eth, rel), "Ethernet %s", rel)
		require.Equal(t, want[1], valueOf(t, ipoib, rel), "IPoIB %s", rel)
	}
}

func valueOf(t *testing.T, files []file, rel string) string {
	t.Helper()
	for _, f := range files {
		if f.rel == rel {
			return f.value
		}
	}
	require.Failf(t, "no file", "%s", rel)
	return ""
}

// A verbs device's dev file names the number of the uverbsN device file the
// ib simulator stages for it, which libibverbs checks the file against.
func TestVerbsDevIsTheStagedDeviceFilesNumber(t *testing.T) {
	t.Parallel()
	dev := &nicstate.RDMADevice{Name: "mlx5_3"}
	require.Equal(t, rdmadev.Verbs(3).String(), valueOf(t, verbsFiles(3, dev), "dev"))
	require.Equal(t, "mlx5_3", valueOf(t, verbsFiles(3, dev), "ibdev"))
}
