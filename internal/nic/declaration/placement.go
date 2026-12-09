// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package declaration

import (
	"maps"
	"slices"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// nodePlacement checks where things sit on a Node: that no two claim one PCI
// address, and that GPUs, NIC devices and NIC switch ports form one PCIe tree
// below the Node's root ports.
type nodePlacement struct {
	pr          *problems
	owners      map[string]string // PCI address -> what claims it
	devices     map[string]string // PCI device, DDDD:BB:DD -> what places it
	rootPorts   map[string]string // address -> root complex
	switchPorts map[string]switchPort
	parents     []parentRef
	numa        map[string]numaRef // root complex -> the NUMA node its first device names
}

// numaRef is the NUMA node a device in a root complex names, and the device.
type numaRef struct {
	node int32
	who  string
}

type switchPort struct{ rootComplex, parent string }

// parentRef is a parent something at address child names, checked once the
// whole Node is known: a GPU may sit below a switch port of any slot.
type parentRef struct{ who, parent, rootComplex, child string }

func newNodePlacement(pr *problems) *nodePlacement {
	return &nodePlacement{pr: pr, owners: map[string]string{}, devices: map[string]string{}, rootPorts: map[string]string{},
		switchPorts: map[string]switchPort{}, numa: map[string]numaRef{}}
}

// numaNode records the NUMA node who names for its root complex rc. A root
// complex sits on one NUMA node, so every device in it that knows its node
// names the same one, or the node's numa_node and local_cpulist files would
// disagree. -1, no proximity information, as a VM's devices often have,
// conflicts with nothing.
func (n *nodePlacement) numaNode(rc string, node int32, who string) {
	if node < 0 {
		return
	}
	prev, seen := n.numa[rc]
	if !seen {
		n.numa[rc] = numaRef{node: node, who: who}
		return
	}
	n.pr.check(prev.node == node, "%s: numaNode %d differs from %s's %d in %s", who, node, prev.who, prev.node, rc)
}

func (n *nodePlacement) claim(addr, owner string) {
	prev, taken := n.owners[addr]
	n.pr.check(!taken, "PCI address %s is used by %s and %s", addr, prev, owner)
	n.owners[addr] = owner
}

// claimDevice claims a whole PCI device, DDDD:BB:DD, for one GPU or one PCI
// device of a NIC: its functions belong to one owner. Two owners sharing a
// device would each count it as single-function and name its netdevs alike.
func (n *nodePlacement) claimDevice(device, owner string) {
	prev, taken := n.devices[device]
	n.pr.check(!taken, "PCI device %s is placed by %s and %s", device, prev, owner)
	n.devices[device] = owner
}

// addRootPorts checks the Node's root ports, each declared once.
func (n *nodePlacement) addRootPorts(ports []v1alpha1.RootPort) {
	for _, rp := range ports {
		where := "root port " + rp.Address
		n.pr.check(rootComplex.MatchString(rp.RootComplex), "%s: rootComplex %q is not pciDDDD:BB", where, rp.RootComplex)
		n.pr.check(inDomain(bdf, rp.Address, domainOf(rp.RootComplex)), "%s: not a PCI address in %s", where, rp.RootComplex)
		n.pr.check(onRootBus(rp.Address, rp.RootComplex), "%s: not on %s's root bus", where, rp.RootComplex)
		if rp.ID != nil {
			checkPCIID(n.pr, where+": id", *rp.ID)
		}
		n.claim(rp.Address, where)
		n.rootPorts[rp.Address] = rp.RootComplex
	}
}

func (n *nodePlacement) addSwitchPort(b v1alpha1.PCIBridge, rootComplex, who string) {
	n.switchPorts[b.Address] = switchPort{rootComplex: rootComplex, parent: b.Parent}
	n.addParent(who+": bridge "+b.Address, b.Parent, rootComplex, b.Address)
}

func (n *nodePlacement) addParent(who, parent, rootComplex, child string) {
	n.parents = append(n.parents, parentRef{who: who, parent: parent, rootComplex: rootComplex, child: child})
}

// checkTree checks every parent named on the Node: each is a root port or a
// switch port in the same root complex, and switch ports form no cycle.
func (n *nodePlacement) checkTree() {
	for _, r := range n.parents {
		rc, ok := n.rootComplexOf(r.parent)
		n.pr.check(ok, "%s: parent %q is not a root port or a switch port of the node", r.who, r.parent)
		n.pr.check(!ok || rc == r.rootComplex, "%s: parent %s is in %s, not %s", r.who, r.parent, rc, r.rootComplex)
	}
	for _, addr := range slices.Sorted(maps.Keys(n.switchPorts)) {
		n.pr.check(!n.inCycle(addr), "switch port %s: its parents form a cycle", addr)
	}
	n.checkDownstreamBuses()
}

// checkDownstreamBuses checks that a switch port's children sit on its
// downstream bus: one bus, not its own, that no other port's children use.
// A root port's children are exempt while platform bridges aren't modeled,
// as a cloud VM's capture doesn't record them.
func (n *nodePlacement) checkDownstreamBuses() {
	downstream := map[string]string{} // switch port -> its children's bus
	above := map[string]string{}      // bus -> the switch port above it
	for _, r := range n.parents {
		bus := busOf(r.child)
		if _, ok := n.switchPorts[r.parent]; !ok || bus == "" {
			continue // a root port's children, or an address reported on its own
		}
		n.pr.check(bus != busOf(r.parent), "%s: on the bus of its parent %s, not below it", r.who, r.parent)
		if prev, ok := downstream[r.parent]; ok {
			n.pr.check(prev == bus, "%s: on bus %s, but %s's other children are on bus %s", r.who, bus, r.parent, prev)
			continue
		}
		downstream[r.parent] = bus
		prev, taken := above[bus]
		n.pr.check(!taken, "%s: bus %s is below both %s and %s", r.who, bus, prev, r.parent)
		above[bus] = r.parent
	}
}

// busOf is the DDDD:BB of a PCI address, device address or root complex.
func busOf(addr string) string {
	addr = strings.TrimPrefix(addr, "pci")
	if len(addr) < 7 {
		return ""
	}
	return addr[:7]
}

// onRootBus reports whether a PCI address sits on its root complex's bus.
func onRootBus(addr, rc string) bool {
	return rootComplex.MatchString(rc) && busOf(addr) == busOf(rc)
}

func (n *nodePlacement) rootComplexOf(addr string) (string, bool) {
	if rc, ok := n.rootPorts[addr]; ok {
		return rc, true
	}
	sp, ok := n.switchPorts[addr]
	return sp.rootComplex, ok
}

// inCycle reports whether walking up from a switch port comes back to a port
// it already passed instead of reaching a root port. A parent that is missing
// ends the walk; checkTree reports it on its own.
func (n *nodePlacement) inCycle(addr string) bool {
	seen := map[string]bool{}
	for a := addr; ; {
		sp, ok := n.switchPorts[a]
		if !ok {
			return false
		}
		if seen[a] {
			return true
		}
		seen[a] = true
		a = sp.parent
	}
}
