// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package topograph

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
)

// switchPrefix names the stand-in switches the GB300 scale-out ports are
// cabled to: function K of each NIC carries port pK, which goes to plane K's
// leaf.
const switchPrefix = "leaf-plane"

// GB300Switch is the stand-in switch the port of the scale-out PF at addr is
// cabled to: leaf-plane<K> for function K. Only Topograph reports a switch,
// so the shared GB300 tables don't carry it.
func GB300Switch(addr string) string {
	_, fn, _ := strings.Cut(addr, ".")
	return switchPrefix + fn
}

// MappingDataDirect is the mapping mode of a NIC paired with a GPU through a
// Data Direct function that shares its VPD V3 key.
const MappingDataDirect = "data-direct"

// Port is one line of the node agent's live-ports file: a simulated Ethernet
// port whose link exists on the node, with its PCI function after any domain
// move and the switch it is cabled to.
type Port struct {
	Interface  string
	MAC        string
	Function   string
	Switch     string
	SwitchPort string
}

// ParsePorts parses the live-ports file: one port per line,
// "<ifname> <mac> <function> <switch> <switch-port>", "-" for a port without a
// neighbor; blank lines and lines starting with # are skipped.
func ParsePorts(data string) ([]Port, error) {
	var ports []Port
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 5 {
			return nil, fmt.Errorf("line %d: want 5 fields, got %d: %q", i+1, len(f), line)
		}
		ports = append(ports, Port{
			Interface: f[0], MAC: strings.ToLower(f[1]), Function: strings.ToLower(f[2]),
			Switch: f[3], SwitchPort: f[4],
		})
	}
	return ports, nil
}

// NodeNICTopology is the part of a published NodeNICTopology the e2e checks.
type NodeNICTopology struct {
	Metadata struct {
		Name            string           `json:"name"`
		OwnerReferences []OwnerReference `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		NodeRef struct {
			Name string `json:"name"`
			UID  string `json:"uid"`
		} `json:"nodeRef"`
	} `json:"spec"`
	Status struct {
		// NICs are keyed by the NIC's PCI address.
		NICs map[string]NIC `json:"nics"`
	} `json:"status"`
}

// OwnerReference is checked by UID as well as kind: an entry left by a
// deleted node of the same name must not pass for the current one.
type OwnerReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// NIC holds the fields of a published NIC the mapping is judged by; the
// others, such as bestPath, describe how Topograph got there.
type NIC struct {
	Interface   string `json:"interface"`
	SwitchName  string `json:"switchName"`
	MappingMode string `json:"mappingMode"`
	BestGPUs    []GPU  `json:"bestGpus"`
}

// GPU is matched by its address alone: gb300.GPUs, which gives each GPU the
// index the pairing table names, has no UUIDs.
type GPU struct {
	PCIAddress string `json:"pciAddress"`
}

// Node is what the e2e knows about a node without asking Topograph or
// Mokka's NIC declaration: its live ports, and the GB300 tables at the
// addresses the node renders. Every scale-out PF in the tables must be a live
// port.
type Node struct {
	gb300.Node
	Name string
	UID  string
	// Ports are the node agent's live ports.
	Ports []Port
}

// NewGB300Node is the GB300 node name, with uid and its live ports, that
// renders the domains in moves as others: the GB300 tables with each address
// moved as the node agent recorded.
func NewGB300Node(name, uid string, ports []Port, moves map[string]string) Node {
	return Node{Node: gb300.NewNode(moves), Name: name, UID: uid, Ports: ports}
}

// ScaleOut reports whether p is the port of a GB300 scale-out PF.
func (n Node) ScaleOut(p Port) bool {
	_, ok := n.PFs[p.Function]
	return ok
}

// Problems lists every way t differs from what the node should publish: the
// port of each GB300 scale-out PF not in down, keyed by its function, with
// its interface, the switch GB300Switch gives it and the one GPU pairs
// gives its slot, through Data Direct; no other port, no port in down, and
// nothing else.
func (n Node) Problems(t NodeNICTopology, pairs map[string]int, down map[string]bool) []string {
	out := n.ownerProblems(t)
	published := make(map[string]NIC, len(t.Status.NICs))
	for addr, nic := range t.Status.NICs {
		published[strings.ToLower(addr)] = nic
	}
	covered := map[string]bool{}
	live := make(map[string]bool, len(n.Ports))
	for _, p := range n.Ports {
		live[p.Function] = true
		got, ok := published[p.Function]
		delete(published, p.Function)
		out = append(out, n.livePortProblems(p, got, ok, pairs, down, covered)...)
	}
	for _, addr := range slices.Sorted(maps.Keys(published)) {
		out = append(out, fmt.Sprintf("%s (%s) is published but is not a live port", addr, published[addr].Interface))
	}
	out = append(out, n.missingPorts(live)...)
	return append(out, uncoveredSlots(pairs, covered, down)...)
}

// missingPorts lists the GB300 scale-out PFs that aren't live ports, so a
// node that creates only some of a slot's ports, or puts them at other
// addresses, fails even when Topograph publishes what it finds.
func (n Node) missingPorts(live map[string]bool) []string {
	var out []string
	for _, addr := range slices.Sorted(maps.Keys(n.PFs)) {
		if !live[addr] {
			out = append(out, fmt.Sprintf("scale-out PF %s of slot %s is not a live port", addr, n.PFs[addr]))
		}
	}
	return out
}

// livePortProblems checks the live port p against what Topograph publishes
// at its function (got, when ok), and marks p's slot in covered.
func (n Node) livePortProblems(p Port, got NIC, ok bool, pairs map[string]int, down, covered map[string]bool) []string {
	slot, scaleOut := n.PFs[p.Function]
	switch {
	case !scaleOut:
		if ok {
			return []string{fmt.Sprintf("port %s (%s) is published but is not a GB300 scale-out PF", p.Interface, p.Function)}
		}
	case down[p.Interface]:
		if ok {
			return []string{fmt.Sprintf("port %s (%s) is down but still published", p.Interface, p.Function)}
		}
	case !ok:
		return []string{fmt.Sprintf("port %s (%s) is not published", p.Interface, p.Function)}
	default:
		covered[slot] = true
		return n.portProblems(p, slot, got, pairs)
	}
	return nil
}

// uncoveredSlots lists the slots in pairs no published port belongs to. With
// a port down, its slot is expected to be missing.
func uncoveredSlots(pairs map[string]int, covered, down map[string]bool) []string {
	if len(down) > 0 {
		return nil
	}
	var out []string
	for _, slot := range slices.Sorted(maps.Keys(pairs)) {
		if !covered[slot] {
			out = append(out, "no published port of slot "+slot)
		}
	}
	return out
}

// ownerProblems checks that t is about this node and owned by it.
func (n Node) ownerProblems(t NodeNICTopology) []string {
	var out []string
	if ref := t.Spec.NodeRef; ref.Name != n.Name || ref.UID != n.UID {
		out = append(out, fmt.Sprintf("spec.nodeRef is %s/%s, want %s/%s", ref.Name, ref.UID, n.Name, n.UID))
	}
	if !slices.ContainsFunc(t.Metadata.OwnerReferences, func(o OwnerReference) bool {
		return o.Kind == "Node" && o.UID == n.UID
	}) {
		out = append(out, fmt.Sprintf("%s is not owned by Node %s", t.Metadata.Name, n.Name))
	}
	return out
}

// portProblems checks what Topograph publishes for p, the live port of a
// scale-out PF of slot.
func (n Node) portProblems(p Port, slot string, got NIC, pairs map[string]int) []string {
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("%s (%s): ", p.Function, p.Interface)+fmt.Sprintf(format, args...))
	}
	if got.Interface != p.Interface {
		add("interface %q, want %q", got.Interface, p.Interface)
	}
	if want := GB300Switch(p.Function); got.SwitchName != want {
		add("switch %q, want %q", got.SwitchName, want)
	}
	if got.MappingMode != MappingDataDirect {
		add("mapping mode %q, want %q", got.MappingMode, MappingDataDirect)
	}
	index, paired := pairs[slot]
	if !paired {
		add("slot %s has no GPU in the pairing table", slot)
		return out
	}
	if len(got.BestGPUs) != 1 {
		add("slot %s: best GPUs %v, want GPU %d alone", slot, got.BestGPUs, index)
		return out
	}
	if p := n.GPUProblem(slot, got.BestGPUs[0].PCIAddress, index); p != "" {
		add("%s", p)
	}
	return out
}
