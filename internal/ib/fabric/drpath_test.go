// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"testing"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/protocol"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/registry"
	"github.com/stretchr/testify/require"
)

func TestPeerAtOutbound_FirstHopRemote(t *testing.T) {
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0001", LID: 0x101, CAName: "mlx5_0"},
		{PortGUID: "a088:c203:00ab:0011", LID: 0x111, CAName: "mlx5_1"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {LID: 0x102, CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0012": {LID: 0x112, CAName: "mlx5_1", PodIP: "10.0.0.3"},
	}
	g := Build(local, peers)
	from, ok := g.ByCAName("mlx5_0")
	require.True(t, ok, "local port")
	peer, ok := g.PeerAtOutbound(from, 1, 0)
	require.True(t, ok, "peer: %+v ok=%v", peer, ok)
	require.False(t, peer.Local, "peer: %+v ok=%v", peer, ok)
	require.Equal(t, "a088:c203:00ab:0002", peer.PortGUID, "peer: %+v ok=%v", peer, ok)
}

func TestPeerAtOutbound_SecondHopDifferentPod(t *testing.T) {
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0001", LID: 0x101, CAName: "mlx5_0"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {LID: 0x102, CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0003": {LID: 0x103, CAName: "mlx5_0", PodIP: "10.0.0.3"},
	}
	g := Build(local, peers)
	from, _ := g.ByCAName("mlx5_0")
	first, ok := g.PeerAtOutbound(from, 1, 0)
	require.True(t, ok, "first hop")
	second, ok := g.PeerAtOutbound(first, 1, 1)
	require.True(t, ok, "second hop")
	require.NotEqual(t, first.PortGUID, second.PortGUID, "second hop must be a different port, got %s", second.PortGUID)
	require.NotEqual(t, first.PodIP, second.PodIP, "second hop must be a different pod")
}

// A direct route reaches only InfiniBand ports when the graph has any: a RoCE
// port of the same device name on a peer is no hop.
func TestPeerAtOutbound_SkipsRoCEPorts(t *testing.T) {
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0010", LID: 0x110, CAName: "mlx5_0"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0003": {LID: 0x103, CAName: "mlx5_0", PodIP: "10.0.0.3"},
		"a088:c203:00ab:0004": {CAName: "mlx5_0", PodIP: "10.0.0.4"},
		"a088:c203:00ab:0005": {LID: 0x105, CAName: "mlx5_0", PodIP: "10.0.0.5"},
	}
	g := Build(local, peers)
	from, _ := g.ByCAName("mlx5_0")
	for out := uint8(1); out <= 4; out++ {
		first, ok := g.PeerAtOutbound(from, out, 0)
		require.True(t, ok)
		require.NotZero(t, first.LID, "first hop on port %d", out)
		second, ok := g.PeerAtOutbound(first, out, 1)
		require.True(t, ok)
		require.NotZero(t, second.LID, "second hop on port %d", out)
	}
}
