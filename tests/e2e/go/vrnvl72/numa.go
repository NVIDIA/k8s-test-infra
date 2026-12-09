// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package vrnvl72

import "github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"

// NUMAGroup is what one NUMA node of the tray holds, by PCI address in the
// domain the tray declares. No NIC on the tray shares a PCIe switch with a GPU
// and the tray has no Data Direct functions, so a GPU's nearest NICs are all
// those on its NUMA node (NODE in `nvidia-smi topo -m`), not one NIC per GPU.
type NUMAGroup struct {
	// GPUs are the node's GPUs.
	GPUs []string
	// ConnectX9 are the node's ConnectX-9 functions (15b3:1025).
	ConnectX9 []string
	// BlueField4 are the node's BlueField-4 host functions (15b3:a2df).
	BlueField4 []string
}

// NUMAGroups is the tray's NUMA nodes and what each holds. The GPUs, the NIC
// functions, their device IDs and NUMA nodes are the capture's
// pci-all-functions.txt; rdma-sysfs.txt places each RDMA device's function on
// the same NUMA node.
var NUMAGroups = map[int]NUMAGroup{
	0: {
		GPUs:       []string{"0002:81:00.0", "0002:c1:00.0"},
		ConnectX9:  []string{"0001:03:00.0", "0003:01:00.0", "0004:03:00.0", "0006:01:00.0"},
		BlueField4: []string{"0005:41:00.0", "0005:41:00.1"},
	},
	1: {
		GPUs:       []string{"000a:81:00.0", "000a:e1:00.0"},
		ConnectX9:  []string{"0009:03:00.0", "000b:01:00.0", "000c:03:00.0", "000e:01:00.0"},
		BlueField4: []string{"000d:41:00.0", "000d:41:00.1"},
	},
}

// NUMANode is NUMAGroups at the addresses one node renders.
type NUMANode struct {
	// Groups maps each NUMA node to what it holds, at the node's addresses.
	Groups map[int]NUMAGroup
}

// NewNUMANode returns NUMAGroups at the addresses one node renders. moves is
// the node agent's record of domain moves: it maps each captured PCI domain
// that the node renders under another number to that number.
func NewNUMANode(moves map[string]string) NUMANode {
	n := NUMANode{Groups: make(map[int]NUMAGroup, len(NUMAGroups))}
	for node, g := range NUMAGroups {
		n.Groups[node] = NUMAGroup{
			GPUs:       numaMoved(g.GPUs, moves),
			ConnectX9:  numaMoved(g.ConnectX9, moves),
			BlueField4: numaMoved(g.BlueField4, moves),
		}
	}
	return n
}

// numaMoved is a copy of addrs with each address moved, so a node's tables
// never share an array with NUMAGroups.
func numaMoved(addrs []string, moves map[string]string) []string {
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, gb300.MoveDomain(addr, moves))
	}
	return out
}
