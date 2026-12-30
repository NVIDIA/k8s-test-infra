// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package pcidomain moves the PCI domains a profile declares off the ones the
// host already uses. A profile declares the PCI addresses of the hardware it
// was captured from, and most hosts use domain 0000 too. A node serving a merged
// /sys shows its simulated functions to workloads alongside the
// host's, where two pci0000:00 roots would merge and a simulated function
// would hide a host function on the same address. Such a node renders each
// declared domain the host uses as a free one instead, keeping bus, device
// and function numbers.
//
// The move rewrites the node's State before any simulator reads it, so every
// surface shows the same addresses: the PCI tree, mock NVML's PCI info, the
// root complex DRA reads as pcieRoot, and the interface names derived from an
// address.
package pcidomain

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// maxIfName is the longest interface name the kernel takes (IFNAMSIZ - 1).
const maxIfName = 15

// Mellanox NIC functions on the host are reported: a consumer of a merged
// /sys sees them beside the simulated NICs.
const (
	vendorMellanox = "0x15b3"
	classNetwork   = "0x02" // class prefix of Ethernet and InfiniBand controllers
)

// Function is one PCI function the host's kernel enumerates.
type Function struct {
	Address string
	Vendor  string // 0x15b3
	Class   string // 0x020000
}

// Host is the host's PCI functions by domain.
type Host map[uint16][]Function

// Scan reads the host's PCI functions from sysRoot/bus/pci/devices. A host
// without that directory has no PCI functions. Domains of more than four hex
// digits, such as Intel VMD's, can't clash with a declared one and are
// skipped.
func Scan(sysRoot string) (Host, error) {
	dir := filepath.Join(sysRoot, "bus/pci/devices")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return Host{}, nil
	}
	if err != nil {
		return nil, err
	}
	h := Host{}
	for _, e := range entries {
		d, ok := Domain(e.Name())
		if !ok {
			continue
		}
		read := func(attr string) string {
			// An attribute that can't be read reads empty: it only says, in a
			// report, what kind of host function uses the domain.
			b, _ := os.ReadFile(filepath.Join(dir, e.Name(), attr))
			return strings.TrimSpace(string(b))
		}
		h[d] = append(h[d], Function{Address: e.Name(), Vendor: read("vendor"), Class: read("class")})
	}
	return h, nil
}

// Map is the rendered domain of each declared domain that moves.
type Map map[uint16]uint16

// Input is what Choose decides from.
type Input struct {
	// Declared is every domain the node's addresses use.
	Declared []uint16
	// Host is the host's PCI functions.
	Host Host
	// Running is set on a node that already renders: the domain each
	// declared domain renders as, itself when it didn't move. A running node
	// never renumbers a domain it renders; a clash that comes later is
	// reported instead.
	Running Map
	// OffBus are declared domains that render in no /sys; see OffBus.
	OffBus map[uint16]bool
	// Bound are the host functions that fill NIC slots (State.HostNICs):
	// host NICs the node shows as they are, so none is reported.
	Bound map[string]bool
	// Recorded is the map the node recorded when it last ran. A restart
	// keeps each of its moves while the host still uses the declared domain
	// and not the rendered one.
	Recorded Map
	// Fits reports whether every interface name derived from an address on
	// domain from stays within IFNAMSIZ on domain to.
	Fits func(from, to uint16) bool
}

// Choose decides which declared domains move and where.
//
// A declared domain moves when the host uses it at all, whether or not an
// address clashes: two root complexes with one domain and bus merge into one
// pciDDDD:BB directory in a merged /sys, and a consumer grouping by domain or
// pcieRoot would put host and simulated functions together. A domain only
// off-bus NVLink addresses use (Input.OffBus) never moves: nothing of it
// renders in /sys.
//
// It moves to the lowest domain that neither the host nor the profile uses
// and that keeps every derived interface name within IFNAMSIZ, so identical
// hosts choose identically. A domain with no candidate stays as declared and
// is reported (fail open), as is a host Mellanox NIC in a declared domain.
func Choose(in Input) (Map, agent.PCIDomainState) {
	c := &chooser{in: in, declared: map[uint16]bool{}, taken: map[uint16]bool{}, m: Map{}}
	for _, d := range in.Declared {
		c.declared[d], c.taken[d] = true, true
	}
	for d := range in.Host {
		c.taken[d] = true
	}
	running := c.running()
	var moving []uint16
	for _, d := range slices.Sorted(maps.Keys(c.declared)) {
		if to, ok := running[d]; ok {
			c.keep(d, to)
		} else if len(in.Host[d]) > 0 && !in.OffBus[d] {
			moving = append(moving, d)
		}
	}
	// Recorded moves first, so a new move never takes the domain a recorded
	// one still holds.
	moving = slices.DeleteFunc(moving, c.moveRecorded)
	for _, d := range moving {
		c.move(d)
	}
	c.reportRemaps()
	c.reportHostNICs()
	return c.m, c.st
}

// chooser holds one Choose call's working state.
type chooser struct {
	in       Input
	declared map[uint16]bool
	taken    map[uint16]bool // by the host, the profile or a choice made
	m        Map
	st       agent.PCIDomainState
}

// running is what a running node keeps rendering: each declared domain's
// rendered one, unless the profile now declares the domain it moved to.
func (c *chooser) running() Map {
	out := Map{}
	for d, to := range c.in.Running {
		if c.declared[d] && (to == d || !c.declared[to]) {
			out[d], c.taken[to] = to, true
		}
	}
	return out
}

// keep renders d as to, as the running node does, and reports a host that
// now uses to, unless d is off the bus and renders as declared.
func (c *chooser) keep(d, to uint16) {
	if to != d {
		c.m[d] = to
	}
	if len(c.in.Host[to]) > 0 && (to != d || !c.in.OffBus[d]) {
		c.clash(fmt.Sprintf("%04x", to), "the host now uses PCI domain %04x, which the node renders for declared domain %04x (%s); "+
			"the node keeps its addresses until it restarts", to, d, summary(c.in.Host[to]))
	}
}

// free reports whether d can render as to.
func (c *chooser) free(d, to uint16) bool { return !c.taken[to] && c.in.Fits(d, to) }

// moveRecorded renders d, which the host uses, as the domain the node
// recorded for it, and reports whether that still holds.
func (c *chooser) moveRecorded(d uint16) bool {
	to, ok := c.in.Recorded[d]
	if !ok || !c.free(d, to) {
		return false
	}
	c.m[d], c.taken[to] = to, true
	return true
}

// move renders d, which the host uses, as the lowest free domain, else as
// declared with a clash.
func (c *chooser) move(d uint16) {
	for n := 0; n <= 0xffff; n++ {
		if to := uint16(n); c.free(d, to) {
			c.m[d], c.taken[to] = to, true
			return
		}
	}
	c.clash(fmt.Sprintf("%04x", d), "PCI domain %04x renders as declared although the host uses it (%s): no free domain keeps "+
		"every interface name within %d characters", d, summary(c.in.Host[d]), maxIfName)
}

// clash reports a clash about subject, a domain.
func (c *chooser) clash(subject, format string, args ...any) {
	c.st.Problems = append(c.st.Problems, agent.PCIDomainProblem{
		Reason: agent.ReasonPCIDomainClash, Message: fmt.Sprintf(format, args...), Subject: subject})
}

func (c *chooser) reportRemaps() {
	for _, d := range slices.Sorted(maps.Keys(c.m)) {
		reason := "the host used it when the node started"
		if len(c.in.Host[d]) > 0 {
			reason = "the host uses it (" + summary(c.in.Host[d]) + ")"
		}
		c.st.Remaps = append(c.st.Remaps, agent.PCIDomainRemap{
			From: fmt.Sprintf("%04x", d), To: fmt.Sprintf("%04x", c.m[d]), Reason: reason})
	}
}

// reportHostNICs reports each host Mellanox NIC in a declared domain, unless
// it fills a NIC slot: it stays in a merged /sys whether or not its domain
// moved.
func (c *chooser) reportHostNICs() {
	for _, d := range slices.Sorted(maps.Keys(c.declared)) {
		if c.in.OffBus[d] {
			continue // no simulated NIC renders beside it
		}
		for _, f := range c.in.Host[d] {
			if f.Vendor == vendorMellanox && strings.HasPrefix(f.Class, classNetwork) && !c.in.Bound[f.Address] {
				c.st.Problems = append(c.st.Problems, agent.PCIDomainProblem{
					Reason:  agent.ReasonHostNICVisible,
					Subject: f.Address,
					Message: fmt.Sprintf("host function %s in declared PCI domain %04x is a Mellanox NIC (class %s); "+
						"a consumer of a merged /sys sees it beside the simulated NICs", f.Address, d, f.Class),
				})
			}
		}
	}
}

func summary(fs []Function) string {
	if len(fs) == 1 {
		return "1 function, " + fs[0].Address
	}
	return fmt.Sprintf("%d functions, first %s", len(fs), fs[0].Address)
}

// Domain is the domain of a PCI address, root complex ID (pciDDDD:BB) or
// DDDD:BB prefix; false unless it starts with four hex digits and a colon, or
// eight that fit a domain, as NVML writes a bus ID (00000000:05:00.0).
func Domain(s string) (uint16, bool) {
	s = strings.TrimPrefix(strings.ToLower(s), "pci")
	n := domainDigits(s)
	if n == 0 {
		return 0, false
	}
	v, err := strconv.ParseUint(s[:n], 16, 16)
	if err != nil {
		return 0, false
	}
	return uint16(v), true
}

// domainDigits is the number of digits of the domain s starts with: four or
// eight before a colon, else 0.
func domainDigits(s string) int {
	for _, n := range []int{4, 8} {
		if len(s) > n && s[n] == ':' {
			return n
		}
	}
	return 0
}

// Addr rewrites the domain of an address, root complex ID (pciDDDD:BB) or
// DDDD:BB prefix, keeping the rest, its case and the domain's width; anything
// else is returned unchanged.
func (m Map) Addr(s string) string {
	d, ok := Domain(s)
	if !ok {
		return s
	}
	to, ok := m[d]
	if !ok {
		return s
	}
	rest := strings.TrimPrefix(strings.ToLower(s), "pci")
	i, n := len(s)-len(rest), domainDigits(rest)
	verb := "x"
	if s == strings.ToUpper(s) && s != strings.ToLower(s) {
		verb = "X"
	}
	return s[:i] + fmt.Sprintf("%0*"+verb, n, to) + s[i+n:]
}

// ifNamePath matches systemd's path-based PCI interface names: a prefix, then
// P<domain> unless the domain is 0, then p<bus>.
var ifNamePath = regexp.MustCompile(`^(en|ib|wl|ww)(P(\d+))?p(\d+)`)

// IfName rewrites an interface name the kernel derives from an address on
// domain from to the one it derives on domain to. Other names are unchanged.
func IfName(name string, from, to uint16) string {
	sm := ifNamePath.FindStringSubmatchIndex(name)
	if sm == nil {
		return name
	}
	dom := uint64(0)
	if sm[6] >= 0 {
		var err error
		if dom, err = strconv.ParseUint(name[sm[6]:sm[7]], 10, 16); err != nil {
			return name // a P<domain> past 65535 names no domain
		}
	}
	if uint16(dom) != from {
		return name
	}
	var b strings.Builder
	b.WriteString(name[sm[2]:sm[3]])
	if to != 0 {
		fmt.Fprintf(&b, "P%d", to)
	}
	b.WriteString(name[sm[8]-1:])
	return b.String()
}

// Declared is every PCI domain the State's addresses use: GPUs, NVSwitches,
// root complexes, the NIC tree and every address in the engine config, such
// as NVLink switch BDFs, which Apply rewrites too.
func Declared(s *agent.State) []uint16 {
	return domains(slices.Concat(busAddrs(s), engineAddrs(s.ConfigRaw, nvlinkPaths)))
}

// OffBus are the declared domains only NVLink addresses use, such as a
// rack-scale tray's NVSwitches, which sit in switch trays and render in no
// /sys. The host using such a domain never moves it: nothing simulated
// renders beside the host's functions there. It stays taken, so no other
// domain moves onto it.
func OffBus(s *agent.State) map[uint16]bool {
	onBus := map[uint16]bool{}
	for _, d := range domains(busAddrs(s)) {
		onBus[d] = true
	}
	out := map[uint16]bool{}
	for _, d := range Declared(s) {
		if !onBus[d] {
			out[d] = true
		}
	}
	return out
}

// busAddrs are the State's addresses on the node's PCIe bus: GPUs and
// NVSwitches, root complexes, the NIC tree and the engine config's bus
// addresses.
func busAddrs(s *agent.State) []string {
	out := activeBDFs(s, nil)
	for _, rc := range s.NodeShape.Topology.RootComplexes {
		out = append(out, rc.ID)
		out = append(out, rc.DeviceBDFs...)
	}
	if defaultRoot(s) {
		out = append(out, agent.DefaultRootComplexID)
	}
	out = append(out, nicAddrs(&s.NICs)...)
	return append(out, engineAddrs(s.ConfigRaw, busPaths)...)
}

// domains are the sorted, distinct domains of addrs; an entry that names none
// is skipped.
func domains(addrs []string) []uint16 {
	seen := map[uint16]bool{}
	for _, a := range addrs {
		if d, ok := Domain(a); ok {
			seen[d] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// nicAddrs are the addresses and root complexes of the NIC tree.
func nicAddrs(n *nicstate.NICs) []string {
	var out []string
	add := func(a string) { out = append(out, a) }
	for _, rp := range n.RootPorts {
		add(rp.Address)
		add(rp.RootComplex)
	}
	for _, g := range n.GPUs {
		add(g.Address)
	}
	for _, b := range n.Bridges {
		add(b.Address)
	}
	for _, f := range n.Functions {
		add(f.Address)
		add(f.RootComplex)
	}
	return out
}

// Fits reports whether every interface name the State derives from an
// address on domain from stays within IFNAMSIZ on domain to.
func Fits(s *agent.State) func(from, to uint16) bool {
	return func(from, to uint16) bool {
		for _, n := range s.NICs.Netdevs {
			if d, ok := Domain(n.Function); ok && d == from && len(IfName(n.Name, from, to)) > maxIfName {
				return false
			}
		}
		return true
	}
}

// Apply rewrites every address and derived name in s by m: GPUs, NVSwitches,
// root complexes, the NIC tree, netdev names and the references to them, and
// the engine config mock NVML loads. Lists keep their order, so names the
// resolver gave in address order, such as mlx5_<n>, stay as they were.
func Apply(s *agent.State, m Map) error {
	if len(m) == 0 {
		return nil
	}
	if len(s.ConfigRaw) > 0 {
		raw, err := applyEngine(s.ConfigRaw, m)
		if err != nil {
			return err
		}
		s.ConfigRaw = raw
	}
	s.Devices = slices.Clone(s.Devices)
	for i := range s.Devices {
		s.Devices[i].PCIBusID = m.Addr(s.Devices[i].PCIBusID)
	}
	s.Switches = slices.Clone(s.Switches)
	for i := range s.Switches {
		s.Switches[i].PCIBusID = m.Addr(s.Switches[i].PCIBusID)
	}
	rcs := slices.Clone(s.NodeShape.Topology.RootComplexes)
	for i := range rcs {
		rcs[i].ID = m.Addr(rcs[i].ID)
		rcs[i].DeviceBDFs = mapAll(m, rcs[i].DeviceBDFs)
	}
	if defaultRoot(s) {
		// PCITopology hangs every device off the default root when the
		// profile declares none; the root has to move with them.
		if root := m.Addr(agent.DefaultRootComplexID); root != agent.DefaultRootComplexID {
			rcs = []agent.RootComplex{{ID: root, DeviceBDFs: activeBDFs(s, m)}}
		}
	}
	s.NodeShape.Topology.RootComplexes = rcs
	applyNICs(&s.NICs, m)
	return nil
}

// defaultRoot reports whether s's PCI tree hangs off agent.DefaultRootComplexID:
// it has devices and declares no root complex.
func defaultRoot(s *agent.State) bool {
	return len(s.NodeShape.Topology.RootComplexes) == 0 && len(s.Devices) > 0
}

// activeBDFs is every GPU and NVSwitch address of s, moved by m, as the
// default root holds them.
func activeBDFs(s *agent.State, m Map) []string {
	out := make([]string, 0, len(s.Devices)+len(s.Switches))
	for _, d := range s.Devices {
		out = append(out, strings.ToLower(m.Addr(d.PCIBusID)))
	}
	for _, sw := range s.Switches {
		out = append(out, strings.ToLower(m.Addr(sw.PCIBusID)))
	}
	return slices.Compact(out)
}

// applyNICs rewrites the NIC tree's addresses and the interface names derived
// from them, with every reference to a renamed interface.
func applyNICs(n *nicstate.NICs, m Map) {
	n.RootPorts = slices.Clone(n.RootPorts)
	for i := range n.RootPorts {
		rp := &n.RootPorts[i]
		rp.Address, rp.RootComplex = m.Addr(rp.Address), m.Addr(rp.RootComplex)
	}
	n.GPUs = slices.Clone(n.GPUs)
	for i := range n.GPUs {
		g := &n.GPUs[i]
		g.Address, g.RootComplex, g.Parent = m.Addr(g.Address), m.Addr(g.RootComplex), m.Addr(g.Parent)
	}
	n.Bridges = slices.Clone(n.Bridges)
	for i := range n.Bridges {
		b := &n.Bridges[i]
		b.Address, b.Parent, b.RootComplex = m.Addr(b.Address), m.Addr(b.Parent), m.Addr(b.RootComplex)
	}
	n.Functions = slices.Clone(n.Functions)
	for i := range n.Functions {
		f := &n.Functions[i]
		f.Address, f.RootComplex = m.Addr(f.Address), m.Addr(f.RootComplex)
		f.RootPort, f.Parent = m.Addr(f.RootPort), m.Addr(f.Parent)
	}
	applyRDMA(n, m)
}

// applyRDMA renames the netdevs on a moved domain as the kernel would name
// them there, and points the RDMA devices at their moved functions and
// renamed netdevs.
func applyRDMA(n *nicstate.NICs, m Map) {
	names := map[string]string{}
	n.Netdevs = slices.Clone(n.Netdevs)
	for i := range n.Netdevs {
		nd := &n.Netdevs[i]
		if d, ok := Domain(nd.Function); ok {
			if to, moved := m[d]; moved {
				renamed := IfName(nd.Name, d, to)
				names[nd.Name], nd.Name = renamed, renamed
			}
		}
		nd.Function = m.Addr(nd.Function)
	}
	rename := func(s string) string {
		if r, ok := names[s]; ok {
			return r
		}
		return s
	}
	n.Devices = slices.Clone(n.Devices)
	for i := range n.Devices {
		d := &n.Devices[i]
		d.Function = m.Addr(d.Function)
		d.Ports = slices.Clone(d.Ports)
		for j := range d.Ports {
			p := &d.Ports[j]
			p.Netdev = rename(p.Netdev)
			p.GIDs = slices.Clone(p.GIDs)
			for k := range p.GIDs {
				p.GIDs[k].Netdev = rename(p.GIDs[k].Netdev)
			}
		}
	}
}

func mapAll(m Map, in []string) []string {
	out := make([]string, len(in))
	for i, a := range in {
		out[i] = m.Addr(a)
	}
	return out
}
