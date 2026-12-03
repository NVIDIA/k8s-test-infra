// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package topograph

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// GB300EthernetPairs is the GPU each GB300 ConnectX-8 NIC slot serves through
// its Data Direct function, by NIC slot and GPU index, as the GB300 Ethernet
// tray capture pairs them: crosswise, so nic0 serves GPU 1. Each NIC shares
// its VPD V3 key with one Data Direct function, and that function shares a
// PCIe switch with one GPU (tests/hardware-captures/gb300-roce/node-a,
// pci-vpd-fields.txt and pci-all-functions.txt). It is written down here
// rather than read from Mokka's NIC declaration, so a declaration that pairs
// them wrongly fails the e2e.
var GB300EthernetPairs = map[string]int{"nic0": 1, "nic1": 0, "nic2": 3, "nic3": 2}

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

// noPeer marks a port without an LLDP neighbor, such as a front-end port.
const noPeer = "-"

// ScaleOut reports whether the port has a switch, which only scale-out ports
// have.
func (p Port) ScaleOut() bool { return p.Switch != noPeer }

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

// GPU is matched by its address alone: the node's resolved NIC state, which
// gives each GPU the index the pairing table names, has no UUIDs.
type GPU struct {
	PCIAddress string `json:"pciAddress"`
}

// Node is what the e2e knows about a node without asking Topograph: its live
// ports, the NIC slot each port belongs to, and its GPUs by index.
type Node struct {
	Name string
	UID  string
	// Ports are the node agent's live ports.
	Ports []Port
	// Slots maps a port's MAC to its NIC slot, from Mokka's resolved NIC
	// state. MACs don't change when the node agent moves a PCI domain.
	Slots map[string]string
	// GPUs maps each GPU's normalized PCI address to its index in the node's
	// resolved NIC state.
	GPUs map[string]int
}

// Problems lists every way t differs from what the node should publish:
// each scale-out port not in down, keyed by its function, with its interface,
// its switch and the one GPU pairs gives its slot, through Data Direct; no
// front-end port, no port in down, and nothing else.
func (n Node) Problems(t NodeNICTopology, pairs map[string]int, down map[string]bool) []string {
	out := n.ownerProblems(t)
	published := make(map[string]NIC, len(t.Status.NICs))
	for addr, nic := range t.Status.NICs {
		published[strings.ToLower(addr)] = nic
	}
	covered := map[string]bool{}
	for _, p := range n.Ports {
		got, ok := published[p.Function]
		delete(published, p.Function)
		out = append(out, n.livePortProblems(p, got, ok, pairs, down, covered)...)
	}
	for _, addr := range slices.Sorted(maps.Keys(published)) {
		out = append(out, fmt.Sprintf("%s (%s) is published but is not a live port", addr, published[addr].Interface))
	}
	return append(out, uncoveredSlots(pairs, covered, down)...)
}

// livePortProblems checks the live port p against what Topograph publishes
// at its function (got, when ok), and marks p's slot in covered.
func (n Node) livePortProblems(p Port, got NIC, ok bool, pairs map[string]int, down, covered map[string]bool) []string {
	switch {
	case !p.ScaleOut():
		if ok {
			return []string{fmt.Sprintf("front-end port %s (%s) is published; a port without a switch must not be", p.Interface, p.Function)}
		}
	case down[p.Interface]:
		if ok {
			return []string{fmt.Sprintf("port %s (%s) is down but still published", p.Interface, p.Function)}
		}
	case !ok:
		return []string{fmt.Sprintf("port %s (%s) is not published", p.Interface, p.Function)}
	default:
		if slot, known := n.Slots[p.MAC]; known {
			covered[slot] = true
		}
		return n.portProblems(p, got, pairs)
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

// portProblems checks what Topograph publishes for the live scale-out port p.
func (n Node) portProblems(p Port, got NIC, pairs map[string]int) []string {
	slot, known := n.Slots[p.MAC]
	if !known {
		return []string{fmt.Sprintf("port %s (MAC %s) belongs to no NIC slot in Mokka's NIC state", p.Interface, p.MAC)}
	}
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("%s (%s): ", p.Function, p.Interface)+fmt.Sprintf(format, args...))
	}
	if got.Interface != p.Interface {
		add("interface %q, want %q", got.Interface, p.Interface)
	}
	if got.SwitchName != p.Switch {
		add("switch %q, want %q", got.SwitchName, p.Switch)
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

// GPUProblem says how the GPU at addr differs from GPU want, the one the
// pairing table gives slot, if it does. The GPU's index comes from the node's
// resolved NIC state, never from the consumer under test.
func (n Node) GPUProblem(slot, addr string, want int) string {
	got, ok := n.GPUs[NormalizeBusID(addr)]
	switch {
	case !ok:
		return fmt.Sprintf("slot %s: GPU at %s is not a GPU of the node's resolved NIC state", slot, addr)
	case got != want:
		return fmt.Sprintf("slot %s: GPU %d at %s, want GPU %d", slot, got, NormalizeBusID(addr), want)
	}
	return ""
}

// NormalizeBusID turns a PCI address into the DDDD:BB:DD.F form, lowercase:
// nvidia-smi prints an eight-digit domain, Topograph and sysfs four.
func NormalizeBusID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if dom, rest, ok := strings.Cut(id, ":"); ok && len(dom) > 4 {
		id = dom[len(dom)-4:] + ":" + rest
	}
	return id
}
