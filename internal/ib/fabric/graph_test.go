// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"testing"

	"github.com/NVIDIA/k8s-test-infra/internal/ib/protocol"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/registry"
	"github.com/stretchr/testify/require"
)

func TestGraph_BuildAndLookup(t *testing.T) {
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0001", LID: 0x101, CAName: "mlx5_0"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {LID: 0x102, CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0003": {LID: 0x103, CAName: "mlx5_1", PodIP: "10.0.0.2"},
	}
	g := Build(local, peers)
	require.Len(t, g.Ports(), 3, "ports")
	remote, ok := g.ByLID(0x102)
	require.True(t, ok, "ByLID: %+v ok=%v", remote, ok)
	require.Equal(t, "10.0.0.2", remote.PodIP, "ByLID: %+v ok=%v", remote, ok)
}

func TestGraph_MasterSM(t *testing.T) {
	// Local and peer ports given out of GUID order; MasterSM must elect the
	// lowest PortGUID across the merged graph so every pod agrees on one SM.
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0005", LID: 0x105, CAName: "mlx5_1"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {LID: 0x102, CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0009": {LID: 0x109, CAName: "mlx5_1", PodIP: "10.0.0.3"},
	}
	g := Build(local, peers)
	sm, ok := g.MasterSM()
	require.True(t, ok, "MasterSM ok")
	require.Equal(t, "a088:c203:00ab:0002", sm.PortGUID, "lowest PortGUID elected")

	_, ok = Build(nil, nil).MasterSM()
	require.False(t, ok, "empty graph has no master SM")
}

// TestGraph_RemoteNodeGUID pins a remote port's node GUID to the one its
// device advertised. A NIC slot's first port carries the node GUID itself,
// which may be odd, and its other ports their own GUIDs, so neither yields
// the node GUID by clearing bit 0 of the port GUID.
func TestGraph_RemoteNodeGUID(t *testing.T) {
	const node = "1a2b:3c4d:5e6f:7a81" // odd, as a hashed GUID may be
	peers := map[string]registry.Peer{
		node:                  {LID: 0x201, CAName: "mlx5_0", NodeGUID: node, Port: 1, PodIP: "10.0.0.2"},
		"9f00:1122:3344:5566": {LID: 0x202, CAName: "mlx5_0", NodeGUID: node, Port: 2, PodIP: "10.0.0.2"},
	}
	g := Build(nil, peers)

	first, ok := g.ByLID(0x201)
	require.True(t, ok)
	require.Equal(t, node, first.NodeGUID, "an odd node GUID stays as advertised")
	second, ok := g.ByLID(0x202)
	require.True(t, ok)
	require.Equal(t, node, second.NodeGUID, "a port with its own GUID belongs to its device")
	require.Equal(t, 2, first.NumPorts)
	require.Equal(t, 2, second.NumPorts)

	sib, ok := g.Sibling(first, 2)
	require.True(t, ok, "Sibling finds the remote device's second port")
	require.Equal(t, second.PortGUID, sib.PortGUID)
	sib, ok = g.Sibling(second, 1)
	require.True(t, ok, "Sibling finds the remote device's first port")
	require.Equal(t, first.PortGUID, sib.PortGUID)
}

// TestGraph_RemoteNodeGUIDLegacy pins a legacy peer's node GUID: the legacy
// tree sets bit 0 of the node GUID for the port GUID, so the advertised node
// GUID and the one derived for a peer that sends none are the same.
func TestGraph_RemoteNodeGUIDLegacy(t *testing.T) {
	for name, peer := range map[string]registry.Peer{
		"advertised":     {LID: 0x301, CAName: "mlx5_0", NodeGUID: "A088:C203:00AB:3002", Port: 1},
		"not advertised": {LID: 0x301, CAName: "mlx5_0", Port: 1},
	} {
		t.Run(name, func(t *testing.T) {
			g := Build(nil, map[string]registry.Peer{"a088:c203:00ab:3003": peer})
			p, ok := g.ByLID(0x301)
			require.True(t, ok)
			require.Equal(t, "a088:c203:00ab:3002", p.NodeGUID)
			require.Equal(t, 1, p.NumPorts)
		})
	}
}

// A RoCE port has no LID: beside InfiniBand ports it is never the SM, while a
// graph of RoCE ports alone, as the legacy tree serves, still elects one.
func TestGraph_MasterSMSkipsRoCEBesideInfiniBand(t *testing.T) {
	local := []protocol.PortAdvert{
		{PortGUID: "a088:c203:00ab:0001", CAName: "mlx5_0"},
		{PortGUID: "a088:c203:00ab:0005", LID: 0x105, CAName: "mlx5_1"},
	}
	peers := map[string]registry.Peer{
		"a088:c203:00ab:0002": {CAName: "mlx5_0", PodIP: "10.0.0.2"},
		"a088:c203:00ab:0009": {LID: 0x109, CAName: "mlx5_1", PodIP: "10.0.0.3"},
	}
	sm, ok := Build(local, peers).MasterSM()
	require.True(t, ok)
	require.Equal(t, "a088:c203:00ab:0005", sm.PortGUID)

	roce := []protocol.PortAdvert{{PortGUID: "a088:c203:00ab:0003", CAName: "mlx5_0"}}
	sm, ok = Build(roce, map[string]registry.Peer{"a088:c203:00ab:0002": {CAName: "mlx5_0", PodIP: "10.0.0.2"}}).MasterSM()
	require.True(t, ok)
	require.Equal(t, "a088:c203:00ab:0002", sm.PortGUID)
}
