// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostnic

import (
	"maps"
	"slices"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// Bind rewrites n for a node whose host NICs fill the slots of bound.
//
//   - A bound slot loses the PCI device the host NIC fills: its devices
//     whose functions carry an RDMA device or a netdev, with those RDMA
//     devices and netdevs. Its other devices, such as Data Direct functions
//     in a GPU's domain, stay, and take the V3 the slot pairs by
//     (agent.HostNIC.V3) when it has one, so a consumer pairs the host NIC
//     with the GPU below the same switch.
//   - A slot no binding names loses every function: on a node that binds
//     any, the host decides which NICs exist.
//   - Switch ports and root ports stay only while a kept function or a GPU
//     sits below them, so a domain only the filled devices used is no longer
//     declared, and the pcidomain enricher doesn't move it.
//
// It never writes to n's slices in place: the source may hand the same
// NICs to a later pass, which must start from every declared slot.
func Bind(n *nicstate.NICs, bound []agent.HostNIC) {
	n.Functions, n.Devices, n.Netdevs = slices.Clone(n.Functions), slices.Clone(n.Devices), slices.Clone(n.Netdevs)
	n.Instances, n.Bridges, n.RootPorts = slices.Clone(n.Instances), slices.Clone(n.Bridges), slices.Clone(n.RootPorts)
	v3 := make(map[string]string, len(bound)) // by slot
	for _, hn := range bound {
		v3[hn.Slot] = hn.V3
	}
	filled := filledDevices(n)
	dropped := map[string]bool{} // function address
	n.Functions = slices.DeleteFunc(n.Functions, func(f nicstate.Function) bool {
		_, isBound := v3[f.Slot]
		drop := !isBound || filled[deviceOf(f.Address)]
		if drop {
			dropped[f.Address] = true
		}
		return drop
	})
	for i := range n.Functions {
		f := &n.Functions[i]
		if v := v3[f.Slot]; v != "" && f.VPD != nil {
			f.VPD = maps.Clone(f.VPD)
			f.VPD["V3"] = v
		}
	}
	n.Devices = slices.DeleteFunc(n.Devices, func(d nicstate.RDMADevice) bool { return dropped[d.Function] })
	n.Netdevs = slices.DeleteFunc(n.Netdevs, func(d nicstate.Netdev) bool { return dropped[d.Function] })
	n.Instances = slices.DeleteFunc(n.Instances, func(in nicstate.Instance) bool {
		_, isBound := v3[in.Slot]
		return !isBound
	})
	pruneTree(n)
}

// filledDevices are the addresses, DDDD:BB:DD, of the devices a host NIC
// takes the place of: those whose functions carry an RDMA device or a
// netdev.
func filledDevices(n *nicstate.NICs) map[string]bool {
	filled := map[string]bool{}
	for _, d := range n.Devices {
		filled[deviceOf(d.Function)] = true
	}
	for _, d := range n.Netdevs {
		filled[deviceOf(d.Function)] = true
	}
	return filled
}

// SlotNUMANodes is, by slot, the NUMA node the profile declares for the
// device a host NIC takes the place of (filledDevices), which the host NIC's
// functions then show in Mokka's /sys view. A slot is missing when it
// declares no NUMA node there (-1), or when its filled devices disagree. Call
// it before Bind, which drops those devices.
func SlotNUMANodes(n *nicstate.NICs) map[string]int32 {
	filled := filledDevices(n)
	out := map[string]int32{}
	conflict := map[string]bool{}
	for _, f := range n.Functions {
		if !filled[deviceOf(f.Address)] || f.NUMANode < 0 || conflict[f.Slot] {
			continue
		}
		if node, ok := out[f.Slot]; ok && node != f.NUMANode {
			delete(out, f.Slot)
			conflict[f.Slot] = true
			continue
		}
		out[f.Slot] = f.NUMANode
	}
	return out
}

// SlotV3s is, by slot, the VPD V3 a simulated NIC in the slot has: that of
// the device a host NIC takes the place of (filledDevices). A slot whose
// filled device has none is missing. Call it before Bind, which drops those
// devices.
func SlotV3s(n *nicstate.NICs) map[string]string {
	filled := filledDevices(n)
	out := map[string]string{}
	for _, f := range n.Functions {
		if v := f.VPD["V3"]; v != "" && filled[deviceOf(f.Address)] && out[f.Slot] == "" {
			out[f.Slot] = v
		}
	}
	return out
}

// V3Slots are the slots that pair a NIC with a GPU by VPD V3: those with a
// function a host NIC doesn't take the place of (filledDevices), such as a
// Data Direct function in a GPU's domain, which keeps the slot's V3 after
// Bind. A slot whose devices a host NIC fills entirely, such as one
// ConnectX-9 network function with no Data Direct device, pairs by nothing
// that needs a V3.
func V3Slots(n *nicstate.NICs) map[string]bool {
	filled := filledDevices(n)
	out := map[string]bool{}
	for _, f := range n.Functions {
		if !filled[deviceOf(f.Address)] {
			out[f.Slot] = true
		}
	}
	return out
}

// pruneTree drops the switch ports and root ports nothing kept sits below.
func pruneTree(n *nicstate.NICs) {
	parent := make(map[string]string, len(n.Bridges))
	for _, b := range n.Bridges {
		parent[b.Address] = b.Parent
	}
	needed := map[string]bool{}
	up := func(a string) {
		for a != "" && !needed[a] {
			needed[a] = true
			a = parent[a]
		}
	}
	for _, f := range n.Functions {
		up(f.Parent)
		up(f.RootPort)
	}
	for _, g := range n.GPUs {
		up(g.Parent)
	}
	n.Bridges = slices.DeleteFunc(n.Bridges, func(b nicstate.Bridge) bool { return !needed[b.Address] })
	n.RootPorts = slices.DeleteFunc(n.RootPorts, func(rp nicstate.RootPort) bool {
		if needed[rp.Address] {
			return false
		}
		// A GPU straight on its root complex's bus keeps its root port.
		return !slices.ContainsFunc(n.GPUs, func(g nicstate.GPU) bool { return g.RootComplex == rp.RootComplex })
	})
}

// deviceOf is the device address, DDDD:BB:DD, of a function address.
func deviceOf(fn string) string {
	if i := strings.LastIndexByte(fn, '.'); i >= 0 {
		return fn[:i]
	}
	return fn
}
