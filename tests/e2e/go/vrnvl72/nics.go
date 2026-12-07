// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package vrnvl72

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
)

// NICKind is the NIC a PCI function belongs to.
type NICKind string

const (
	// NICConnectX9 is one of the eight single-port ConnectX-9 NICs that serve
	// the GPUs (device 0x1025).
	NICConnectX9 NICKind = "ConnectX-9"
	// NICBlueField4 is a function of the BlueField-4, the tray's front-end
	// NIC: two host links of two functions each (device 0xa2df).
	NICBlueField4 NICKind = "BlueField-4"
)

// NICFunction is what the capture shows on one NIC function.
type NICFunction struct {
	Kind NICKind
	// RDMA is the RDMA device on the function (rdma-sysfs.txt, its devpath).
	RDMA string
	// Netdev is the function's network interface (net-sysfs.txt, its
	// device), port 1 of RDMA (rdma-link.txt).
	Netdev string
}

// NICs is every NIC function of the tray, by its PCI address in the domain
// the tray declares.
var NICs = map[string]NICFunction{
	"0001:03:00.0": {NICConnectX9, "mlx5_0", "enP1p3s0np0"},
	"0003:01:00.0": {NICConnectX9, "mlx5_1", "enP3p1s0np0"},
	"0004:03:00.0": {NICConnectX9, "mlx5_2", "enP4p3s0np0"},
	"0005:41:00.0": {NICBlueField4, "mlx5_3", "enP5p65s0f0np0"},
	"0005:41:00.1": {NICBlueField4, "mlx5_4", "enP5p65s0f1np1"},
	"0006:01:00.0": {NICConnectX9, "mlx5_5", "enP6p1s0np0"},
	"0009:03:00.0": {NICConnectX9, "mlx5_6", "enP9p3s0np0"},
	"000b:01:00.0": {NICConnectX9, "mlx5_7", "enP11p1s0np0"},
	"000c:03:00.0": {NICConnectX9, "mlx5_8", "enP12p3s0np0"},
	"000d:41:00.0": {NICBlueField4, "mlx5_9", "enP13p65s0f0np0"},
	"000d:41:00.1": {NICBlueField4, "mlx5_10", "enP13p65s0f1np1"},
	"000e:01:00.0": {NICConnectX9, "mlx5_11", "enP14p1s0np0"},
}

// NICHearsSwitch says whether a port of kind hears an LLDP neighbor. The
// capture predates LLDP, so this is Mokka's design rather than the tray's:
// only the NICs that serve GPUs are cabled to a stand-in switch, as on GB300,
// which keeps the front-end NIC out of topology tools that treat every NIC
// with a neighbor as a GPU's.
func NICHearsSwitch(kind NICKind) bool { return kind == NICConnectX9 }

// NICRDMADevices is the tray's RDMA devices in PCI address order, the order
// the kernel probes and names them in.
func NICRDMADevices() []string {
	names := make([]string, 0, len(NICs))
	for _, addr := range slices.Sorted(maps.Keys(NICs)) {
		names = append(names, NICs[addr].RDMA)
	}
	return names
}

// NICNode is the tray's NICs, keyed by the addresses one node renders them at.
type NICNode map[string]NICFunction

// NewNICNode returns NICs at the addresses a node renders them at, given
// moves, the node agent's record of the PCI domains it moved. A netdev on a
// moved function is renamed for its new domain, as the kernel names it.
func NewNICNode(moves map[string]string) NICNode {
	n := make(NICNode, len(NICs))
	for addr, f := range NICs {
		moved := gb300.MoveDomain(addr, moves)
		f.Netdev = nicNetdevOn(f.Netdev, moved)
		n[moved] = f
	}
	return n
}

// nicDomainPrefix matches the start of a path-based interface name: "en",
// then "P" and the PCI domain in decimal (left out for domain 0), then "p".
var nicDomainPrefix = regexp.MustCompile(`^en(P\d+)?p`)

// nicNetdevOn returns netdev renamed for the function at addr, with addr's
// PCI domain in it. It doesn't call the node agent's pcidomain.IfName on
// purpose: the expected name must not come from the code under test.
func nicNetdevOn(netdev, addr string) string {
	loc := nicDomainPrefix.FindStringIndex(netdev)
	dom, _, ok := strings.Cut(addr, ":")
	if loc == nil || !ok {
		return netdev
	}
	d, err := strconv.ParseUint(dom, 16, 16)
	if err != nil {
		return netdev
	}
	prefix := "en"
	if d != 0 {
		prefix += "P" + strconv.FormatUint(d, 10)
	}
	return prefix + "p" + netdev[loc[1]:]
}

// NICRendered is what a node renders of its NICs.
type NICRendered struct {
	// RDMA and Netdevs are the entries below each PCI function of the node's
	// tree, <function>/infiniband/<name> and <function>/net/<name>, by the
	// function's address.
	RDMA, Netdevs map[string][]string
	// Links are the network interfaces in the node's network namespace.
	Links []string
	// Neighbors are the switches lldpd hears on each of the node's ports, by
	// port name.
	Neighbors map[string][]string
}

// NICProblems says how got differs from n, one line per problem, in address
// order; none when it matches. Each function must carry exactly its RDMA
// device and netdev, the netdev must be a link in the node's namespace, and
// its port must hear a switch when NICHearsSwitch says so and none otherwise.
// An RDMA device or netdev on a function with no NIC is a problem too, so one
// that moves shows at both ends.
func NICProblems(n NICNode, got NICRendered) []string {
	rdma, netdevs := nicNormalized(got.RDMA), nicNormalized(got.Netdevs)
	var problems []string
	for _, addr := range slices.Sorted(maps.Keys(n)) {
		problems = append(problems, nicFunctionProblems(addr, n[addr], rdma[addr], netdevs[addr], got)...)
	}
	others := map[string]bool{}
	for addr := range rdma {
		others[addr] = true
	}
	for addr := range netdevs {
		others[addr] = true
	}
	for _, addr := range slices.Sorted(maps.Keys(others)) {
		if _, nic := n[addr]; !nic {
			problems = append(problems, fmt.Sprintf("%s: RDMA devices %v and netdevs %v on a function the tray has no NIC at",
				addr, rdma[addr], netdevs[addr]))
		}
	}
	return problems
}

// nicFunctionProblems says how the function f at addr, with the RDMA devices
// and netdevs got shows below it, differs from the table.
func nicFunctionProblems(addr string, f NICFunction, rdma, netdevs []string, got NICRendered) []string {
	at := fmt.Sprintf("%s %s", f.Kind, addr)
	var problems []string
	if !slices.Equal(rdma, []string{f.RDMA}) {
		problems = append(problems, fmt.Sprintf("%s: RDMA devices %v, want [%s]", at, rdma, f.RDMA))
	}
	if !slices.Equal(netdevs, []string{f.Netdev}) {
		problems = append(problems, fmt.Sprintf("%s: netdevs %v, want [%s]", at, netdevs, f.Netdev))
	}
	if !slices.Contains(got.Links, f.Netdev) {
		problems = append(problems, fmt.Sprintf("%s: %s is not a link in the node's network namespace", at, f.Netdev))
	}
	switch heard := got.Neighbors[f.Netdev]; {
	case NICHearsSwitch(f.Kind) && len(heard) == 0:
		problems = append(problems, fmt.Sprintf("%s: %s hears no LLDP neighbor", at, f.Netdev))
	case !NICHearsSwitch(f.Kind) && len(heard) > 0:
		problems = append(problems, fmt.Sprintf("%s: %s hears LLDP neighbors %v, want none", at, f.Netdev, heard))
	}
	return problems
}

// nicNormalized is entries with each address normalized and each list
// sorted, leaving out functions with none.
func nicNormalized(entries map[string][]string) map[string][]string {
	out := make(map[string][]string, len(entries))
	for addr, names := range entries {
		if len(names) == 0 {
			continue
		}
		addr = gb300.NormalizeBusID(addr)
		out[addr] = slices.Sorted(slices.Values(append(out[addr], names...)))
	}
	return out
}

// NICParseEntries reads lines of "<class> <function> <name>", class
// infiniband or net, into the RDMA devices and netdevs below each function.
// Blank lines are skipped.
func NICParseEntries(out []byte) (rdma, netdevs map[string][]string, err error) {
	rdma, netdevs = map[string][]string{}, map[string][]string{}
	s := bufio.NewScanner(bytes.NewReader(out))
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return nil, nil, fmt.Errorf("entry %q: want <class> <function> <name>", s.Text())
		}
		switch class, addr, name := fields[0], fields[1], fields[2]; class {
		case "infiniband":
			rdma[addr] = append(rdma[addr], name)
		case "net":
			netdevs[addr] = append(netdevs[addr], name)
		default:
			return nil, nil, fmt.Errorf("entry %q: class %q is neither infiniband nor net", s.Text(), class)
		}
	}
	return rdma, netdevs, s.Err()
}

// NICParseNetDev reads /proc/net/dev into the names of its interfaces.
func NICParseNetDev(out []byte) []string {
	var links []string
	for line := range strings.Lines(string(out)) {
		// Only interface lines have a colon; the two header lines don't.
		if name, _, ok := strings.Cut(line, ":"); ok {
			links = append(links, strings.TrimSpace(name))
		}
	}
	return links
}

// nicNeighborsJSON is what `lldpcli -f json0 show neighbors` prints: json0
// keeps every value in a list, so the shape doesn't change with the count.
// It copies the node agent's parser in internal/agent/netdev, so this package
// reads lldpcli without depending on node-agent code.
type nicNeighborsJSON struct {
	LLDP []struct {
		Interface []struct {
			Name    string `json:"name"`
			Chassis []struct {
				Name []struct {
					Value string `json:"value"`
				} `json:"name"`
			} `json:"chassis"`
		} `json:"interface"`
	} `json:"lldp"`
}

// NICParseNeighbors reads `lldpcli -f json0 show neighbors` into the
// switches each port hears, by port name. A neighbor without a system name
// counts, as an empty name.
func NICParseNeighbors(out []byte) (map[string][]string, error) {
	var doc nicNeighborsJSON
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("parse lldpcli neighbors: %w", err)
	}
	heard := map[string][]string{}
	for _, l := range doc.LLDP {
		for _, i := range l.Interface {
			var name string
			if len(i.Chassis) > 0 && len(i.Chassis[0].Name) > 0 {
				name = i.Chassis[0].Name[0].Value
			}
			heard[i.Name] = append(heard[i.Name], name)
		}
	}
	return heard, nil
}
