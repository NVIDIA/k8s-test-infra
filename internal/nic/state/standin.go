// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package state

import (
	"slices"
	"strconv"
	"strings"
)

// StandInPeers cables the node's scale-out Ethernet netdevs to stand-in
// switches, until a generated fabric (#1448) gives each port its real peer
// through the same field. A scale-out NIC is one that serves GPUs. Its netdev
// with physical port name pK goes to plane K's leaf, leaf-plane<K>, at switch
// port swp<n>, where n is the position of the netdev's slot among slots, the
// node's NIC slots in declaration order, from 1. Every node gets the same
// names, as if one rack shared its leaves. Front-end NICs, which serve no GPU,
// and IPoIB netdevs get no peer.
func StandInPeers(n *NICs, slots []string) {
	scaleOut := map[string]bool{}
	for _, in := range n.Instances {
		scaleOut[in.Slot] = len(in.GPUs) > 0
	}
	for i := range n.Netdevs {
		nd := &n.Netdevs[i]
		nd.Peer = Peer{}
		position := slices.Index(slots, nd.Slot)
		plane, ok := strings.CutPrefix(nd.PhysPortName, "p")
		if nd.LinkLayer != LinkLayerEthernet || !scaleOut[nd.Slot] || position < 0 || !ok || plane == "" {
			continue
		}
		nd.Peer = Peer{Switch: "leaf-plane" + plane, Port: "swp" + strconv.Itoa(position+1)}
	}
}
