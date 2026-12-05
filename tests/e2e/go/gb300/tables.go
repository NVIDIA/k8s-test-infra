// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package gb300 holds what the e2e knows about a GB300 tray without asking
// Mokka: the addresses of its scale-out NIC functions, Data Direct functions
// and GPUs, and which GPU each NIC serves, all taken from a GB300 capture
// (tests/hardware-captures/gb300-roce/node-a). A consumer's output is joined
// to these tables by PCI address, after the node's domain moves, rather than
// to Mokka's NIC declaration, so a declaration that puts a NIC at another
// slot's address fails the e2e. It has no build tag, so its tests run with
// `go test ./...`.
package gb300

import (
	"fmt"
	"strings"
)

// Pairs is the GPU each scale-out ConnectX-8 NIC slot serves through its Data
// Direct function, by NIC slot and GPU index: crosswise, so nic0 serves GPU 1.
// Each NIC shares its VPD V3 key with one Data Direct function, and that
// function shares a PCIe switch with one GPU (pci-vpd-fields.txt and
// pci-all-functions.txt).
var Pairs = map[string]int{"nic0": 1, "nic1": 0, "nic2": 3, "nic3": 2}

// GPUs is each GPU's index by its PCI address on the tray, in bus order as
// the capture lists them.
var GPUs = map[string]int{"0008:06:00.0": 0, "0009:06:00.0": 1, "0018:06:00.0": 2, "0019:06:00.0": 3}

// PFs is the NIC slot of every physical function of the scale-out NICs, by
// its PCI address in the domain the tray declares, as the capture lists them
// (device 0x1023). The Ethernet configuration has all four functions of each
// NIC; the InfiniBand one has function 0 alone.
var PFs = map[string]string{
	"0000:03:00.0": "nic0", "0000:03:00.1": "nic0", "0000:03:00.2": "nic0", "0000:03:00.3": "nic0",
	"0002:03:00.0": "nic1", "0002:03:00.1": "nic1", "0002:03:00.2": "nic1", "0002:03:00.3": "nic1",
	"0010:03:00.0": "nic2", "0010:03:00.1": "nic2", "0010:03:00.2": "nic2", "0010:03:00.3": "nic2",
	"0012:03:00.0": "nic3", "0012:03:00.1": "nic3", "0012:03:00.2": "nic3", "0012:03:00.3": "nic3",
}

// DataDirect is the Data Direct function each scale-out NIC slot pairs with,
// by its PCI address on the tray: the function that shares the NIC's VPD V3
// key, in the domain of the GPU the slot serves (device 0x2100).
var DataDirect = map[string]string{"nic0": "0009:03:00.0", "nic1": "0008:03:00.0", "nic2": "0019:03:00.0", "nic3": "0018:03:00.0"}

// Node is the tables at the addresses a node renders.
type Node struct {
	// PFs maps each scale-out PF's address, as the node renders it, to its
	// slot.
	PFs map[string]string
	// GPUs maps each GPU's address, as the node renders it, to its index.
	GPUs map[string]int
	// DataDirect maps each slot to the address the node renders its Data
	// Direct function at.
	DataDirect map[string]string
}

// NewNode is the tables with each address moved as moves, the node agent's
// record of the domains it renders as others, says.
func NewNode(moves map[string]string) Node {
	n := Node{PFs: make(map[string]string, len(PFs)), GPUs: make(map[string]int, len(GPUs)),
		DataDirect: make(map[string]string, len(DataDirect))}
	for addr, slot := range PFs {
		n.PFs[MoveDomain(addr, moves)] = slot
	}
	for addr, index := range GPUs {
		n.GPUs[MoveDomain(addr, moves)] = index
	}
	for slot, addr := range DataDirect {
		n.DataDirect[slot] = MoveDomain(addr, moves)
	}
	return n
}

// GPUProblem says how the GPU at addr differs from GPU want, the one Pairs
// gives slot, if it does. The GPU's index comes from GPUs, never from the
// consumer under test or the declaration.
func (n Node) GPUProblem(slot, addr string, want int) string {
	got, ok := n.GPUs[NormalizeBusID(addr)]
	switch {
	case !ok:
		return fmt.Sprintf("slot %s: GPU at %s is not one of the node's GB300 GPUs", slot, addr)
	case got != want:
		return fmt.Sprintf("slot %s: GPU %d at %s, want GPU %d", slot, got, NormalizeBusID(addr), want)
	}
	return ""
}

// NormalizeBusID turns a PCI address into the DDDD:BB:DD.F form, lowercase:
// nvidia-smi prints an eight-digit domain, sysfs four.
func NormalizeBusID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if dom, rest, ok := strings.Cut(id, ":"); ok && len(dom) > 4 {
		id = dom[len(dom)-4:] + ":" + rest
	}
	return id
}
