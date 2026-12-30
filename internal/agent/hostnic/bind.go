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
//     in a GPU's domain, stay, and take the host NIC's V3 when it has one, so
//     a consumer pairs the host NIC with the GPU below the same switch.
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
	filled := map[string]bool{} // device address
	for _, d := range n.Devices {
		filled[deviceOf(d.Function)] = true
	}
	for _, d := range n.Netdevs {
		filled[deviceOf(d.Function)] = true
	}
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
