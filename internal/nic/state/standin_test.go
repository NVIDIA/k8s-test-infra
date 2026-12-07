// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// TestStandInPeers checks the stand-in cabling of a GB300 Node with its
// ConnectX-8s on Ethernet: each scale-out port goes to its plane's leaf at
// the switch port of its slot, and the BlueField-3 front-end ports, which
// serve no GPU, get no peer.
func TestStandInPeers(t *testing.T) {
	t.Parallel()
	in := input(t, "gb300", FileNode("node-a"))
	in.Configurations = []v1alpha1.NICConfigurationChoice{{Slots: []string{"nic0", "nic1", "nic2", "nic3"}, Configuration: "eth-multiplane"}}
	n := resolve(t, in)
	slots := make([]string, 0, len(in.Topology.NICs))
	for _, s := range in.Topology.NICs {
		slots = append(slots, s.Slot)
	}
	StandInPeers(n, slots)

	peers := map[string]Peer{}
	for _, nd := range n.Netdevs {
		peers[nd.Name] = nd.Peer
	}
	require.Equal(t, Peer{Switch: "leaf-plane0", Port: "swp1"}, peers["enp3s0f0np0"])
	require.Equal(t, Peer{Switch: "leaf-plane3", Port: "swp1"}, peers["enp3s0f3np3"])
	require.Equal(t, Peer{Switch: "leaf-plane2", Port: "swp4"}, peers["enP18p3s0f2np2"])

	withPeer := 0
	for _, nd := range n.Netdevs {
		if !nd.Peer.None() {
			withPeer++
			continue
		}
		require.Empty(t, instance(t, n, nd.Slot).GPUs, "%s has no peer, so its NIC serves no GPU", nd.Name)
	}
	require.Equal(t, 16, withPeer, "four planes on four ConnectX-8s")
}

// TestStandInPeersFollowDeclarationOrder checks that the switch port follows
// a slot's place in the declaration, not its name's sort order.
func TestStandInPeersFollowDeclarationOrder(t *testing.T) {
	t.Parallel()
	in := input(t, "gb300", FileNode("node-a"))
	in.Configurations = []v1alpha1.NICConfigurationChoice{{Slots: []string{"nic0"}, Configuration: "eth-multiplane"}}
	n := resolve(t, in)
	StandInPeers(n, []string{"frontend0", "nic3", "nic0"})

	for _, nd := range n.Netdevs {
		if nd.Slot == "nic0" {
			require.Equal(t, "swp3", nd.Peer.Port, nd.Name)
		}
	}
}

// TestStandInPeersOnDefaultProfiles pins what the shipped profiles get with
// no NIC configuration chosen: gb300's ConnectX-8s run InfiniBand, so only its
// two front-end ports are Ethernet, with no peer; vrnvl72's eight
// single-port ConnectX-9s are Ethernet on plane 0, one switch port per slot,
// and its four front-end ports get no peer.
func TestStandInPeersOnDefaultProfiles(t *testing.T) {
	t.Parallel()
	peers := func(profile string) map[string]Peer {
		in := input(t, profile, FileNode("node-a"))
		n := resolve(t, in)
		slots := make([]string, 0, len(in.Topology.NICs))
		for _, s := range in.Topology.NICs {
			slots = append(slots, s.Slot)
		}
		StandInPeers(n, slots)
		out := map[string]Peer{}
		for _, nd := range n.Netdevs {
			if nd.LinkLayer == LinkLayerEthernet {
				out[nd.Name] = nd.Peer
			}
		}
		return out
	}

	require.Equal(t, map[string]Peer{"enP22p1s0f0np0": {}, "enP22p1s0f1np1": {}}, peers("gb300"))

	vr := peers("vrnvl72")
	require.Len(t, vr, 12)
	require.Equal(t, Peer{Switch: "leaf-plane0", Port: "swp1"}, vr["enP1p3s0np0"])
	require.Equal(t, Peer{Switch: "leaf-plane0", Port: "swp8"}, vr["enP14p1s0np0"])
	require.True(t, vr["enP5p65s0f0np0"].None(), "a front-end port has no peer")
	withPeer := 0
	for _, p := range vr {
		if !p.None() {
			withPeer++
		}
	}
	require.Equal(t, 8, withPeer)
}
