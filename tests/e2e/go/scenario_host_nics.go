//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// hostNICBinding is one entry of nics.hostNICs.
type hostNICBinding = agent.HostNICBinding

// hostNICsCase is what the scenario binds on a profile.
type hostNICsCase struct {
	// Host are the fake host NICs it lays over the node's /sys and binds to
	// slots nic0, nic1 and on, in order.
	Host []fakehost.NIC
	// DataDirect: the profile's slots have Data Direct functions, through
	// whose VPD V3 a consumer pairs a host NIC with its slot's GPU, so host
	// NICs that share a V3 pair by their slots'. Without them, nothing pairs
	// by V3 and a shared V3 changes nothing.
	DataDirect bool
}

// hostNICsCases are the profiles the scenario runs on.
var hostNICsCases = map[string]hostNICsCase{
	// Four ConnectX NICs, by default at 0000:05:00 to 0000:08:00
	// (freeHostNICs moves them off addresses the node uses), with two
	// functions each, mlx5_0 to mlx5_7, synthetic V3s and numa_node -1, as
	// a VM with one NUMA node shows them, in nic0 to nic3. frontend0 stays
	// unbound.
	"gb300": {Host: fakehost.FourNICs(), DataDirect: true},
	// Eight ConnectX-9 NICs, by default at 0000:05:00 to 0000:0c:00, with
	// one function each, mlx5_0 to mlx5_7, in nic0 to nic7. frontend0 stays
	// unbound.
	"vrnvl72": {Host: fakehost.EightConnectX9NICs()},
}

// hostNICsCaseFor is the case for profile; false when the scenario doesn't
// run on it.
func hostNICsCaseFor(profile string) (hostNICsCase, bool) {
	c, ok := hostNICsCases[profile]
	c.Host = slices.Clone(c.Host)
	return c, ok
}

// sharedV3HostNICs are host with one V3 for all, as emulated ConnectX NICs
// whose VPD is one fixed image have it.
func sharedV3HostNICs(host []fakehost.NIC) []fakehost.NIC {
	nics := slices.Clone(host)
	for i := range nics {
		nics[i].V3 = nics[0].V3
	}
	return nics
}

// sharedV3 reports whether nic's V3 is missing or another of host has it,
// so the node pairs nic by its slot's V3 instead.
func sharedV3(host []fakehost.NIC, nic fakehost.NIC) bool {
	n := 0
	for _, other := range host {
		if other.V3 == nic.V3 {
			n++
		}
	}
	return nic.V3 == "" || n > 1
}

// freeHostNICs moves nics off the PCI addresses the node uses (used, its
// /sys/bus/pci/devices entries), so a fake name never hides one of the
// node's own root ports or devices: each NIC takes the first free root port
// 0000:00:1c.0 to 0000:00:1f.7 and the first bus from 05 on which the node
// has no function. missing is a further free device, one the fake host
// doesn't have either.
func freeHostNICs(nics []fakehost.NIC, used []string) (out []fakehost.NIC, missing string, err error) {
	taken := map[string]bool{}
	for _, addr := range used {
		taken[addr] = true
		if len(addr) >= len("0000:00") {
			taken[addr[:len("0000:00")]] = true // its bus
		}
	}
	ports := freeRootPorts(taken)
	if len(ports) < len(nics) {
		return nil, "", fmt.Errorf("%d free root ports for %d fake NICs", len(ports), len(nics))
	}
	buses := freeBuses(taken, len(nics)+1)
	if len(buses) <= len(nics) {
		return nil, "", fmt.Errorf("%d free buses in domain 0000 for %d fake NICs and a missing one", len(buses), len(nics))
	}
	out = make([]fakehost.NIC, 0, len(nics))
	for i, nic := range nics {
		nic.Address, nic.RootPort = buses[i]+":00", ports[i]
		out = append(out, nic)
	}
	return out, buses[len(nics)] + ":00", nil
}

// freeRootPorts are the root ports 0000:00:1c.0 to 0000:00:1f.7 not taken.
func freeRootPorts(taken map[string]bool) []string {
	var out []string
	for dev := 0x1c; dev <= 0x1f; dev++ {
		for fn := range 8 {
			if p := fmt.Sprintf("0000:00:%02x.%d", dev, fn); !taken[p] {
				out = append(out, p)
			}
		}
	}
	return out
}

// freeBuses are up to n buses of domain 0000, from 05 on, not taken.
func freeBuses(taken map[string]bool, n int) []string {
	out := make([]string, 0, n)
	for bus := 0x05; bus <= 0xff && len(out) < n; bus++ {
		if b := fmt.Sprintf("0000:%02x", bus); !taken[b] {
			out = append(out, b)
		}
	}
	return out
}

// hostNICBindings binds the fake host NICs to the slots nic0, nic1 and on,
// in order.
func hostNICBindings(nics []fakehost.NIC) []hostNICBinding {
	out := make([]hostNICBinding, 0, len(nics))
	for i, nic := range nics {
		out = append(out, hostNICBinding{Slot: fmt.Sprintf("nic%d", i), Address: nic.Address})
	}
	return out
}

// hostNICFunctions are the function addresses of nic, DDDD:BB:DD.F.
func hostNICFunctions(nic fakehost.NIC) []string {
	out := make([]string, 0, nic.Functions)
	for f := range nic.Functions {
		out = append(out, fmt.Sprintf("%s.%d", nic.Address, f))
	}
	return out
}

// hostNICValuesFor are the nvml-mock release's values with nics.hostNICs set
// to bindings over orig, its user values as the scenario found them; nil
// bindings give orig back.
func hostNICValuesFor(orig []byte, bindings []hostNICBinding) ([]byte, error) {
	values := map[string]any{}
	if err := yaml.Unmarshal(orig, &values); err != nil {
		return nil, fmt.Errorf("read the release's values: %w", err)
	}
	if values == nil {
		values = map[string]any{}
	}
	if bindings != nil {
		nics, err := nicsValue(values)
		if err != nil {
			return nil, err
		}
		nics["hostNICs"] = bindings
		values["nics"] = nics
	}
	return json.Marshal(values)
}

// pciDumpScript prints, for each entry of <sys>/bus/pci/devices, its
// address, vendor, device, class, the real path of its directory and its VPD
// in base64 ("-" for none), one line each; then, after a "--" line, each
// RDMA device with the real path of its PCI function.
func pciDumpScript(sys string) string {
	return `cd ` + sys + ` && for d in bus/pci/devices/*; do ` +
		`v=$(base64 -w0 "$d/vpd" 2>/dev/null); ` +
		`echo "${d##*/} $(cat "$d/vendor") $(cat "$d/device") $(cat "$d/class") $(readlink -f "$d") ${v:--}"; ` +
		`done; echo --; for i in class/infiniband/*; do [ -e "$i" ] && echo "${i##*/} $(readlink -f "$i/device")"; done; true`
}

// sysPCIFunction is one PCI function as a reader of /sys finds it.
type sysPCIFunction struct {
	Address, Vendor, Device, Class string
	// Path is the real path of its directory.
	Path string
	// V3 is its VPD's V3; empty without one.
	V3 string
}

// sysPCIDump is what pciDumpScript prints.
type sysPCIDump struct {
	Functions []sysPCIFunction
	// RDMA is the real path of each RDMA device's function, by name.
	RDMA map[string]string
}

// parsePCIDump reads pciDumpScript's output.
func parsePCIDump(out string) (sysPCIDump, error) {
	d := sysPCIDump{RDMA: map[string]string{}}
	pci, rdma, found := strings.Cut(out, "--\n")
	if !found {
		pci, rdma, found = strings.Cut(out, "--")
	}
	if !found {
		return d, fmt.Errorf("no -- line in %q", out)
	}
	for line := range strings.Lines(pci) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fn, err := parsePCILine(line)
		if err != nil {
			return d, err
		}
		d.Functions = append(d.Functions, fn)
	}
	for line := range strings.Lines(rdma) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 {
			return d, fmt.Errorf("RDMA line %q: want 2 fields", strings.TrimSpace(line))
		}
		d.RDMA[f[0]] = f[1]
	}
	return d, nil
}

// parsePCILine reads one PCI function line of pciDumpScript's output.
func parsePCILine(line string) (sysPCIFunction, error) {
	f := strings.Fields(line)
	if len(f) != 6 {
		return sysPCIFunction{}, fmt.Errorf("PCI line %q: want 6 fields", strings.TrimSpace(line))
	}
	fn := sysPCIFunction{Address: f[0], Vendor: f[1], Device: f[2], Class: f[3], Path: f[4]}
	if f[5] == "-" {
		return fn, nil
	}
	raw, err := base64.StdEncoding.DecodeString(f[5])
	if err != nil {
		return fn, fmt.Errorf("%s: VPD: %w", fn.Address, err)
	}
	kw, err := pcisysfs.DecodeVPD(raw)
	if err != nil {
		return fn, fmt.Errorf("%s: VPD: %w", fn.Address, err)
	}
	fn.V3 = kw["V3"]
	return fn, nil
}

// nicPair is an RDMA device paired with a GPU the way Topograph's NIC addon
// pairs them on a tray with Data Direct: the VPD V3 of the device's function
// names a Data Direct function with the same V3, and the GPU below the same
// PCIe switch as that function is the NIC's.
type nicPair struct {
	RDMA, Function, V3, DataDirect, GPU string
}

func (p nicPair) String() string {
	return fmt.Sprintf("%s pf=%s V3=%s dataDirect=%s gpu=%s", p.RDMA, p.Function, p.V3, orNone(p.DataDirect), orNone(p.GPU))
}

func orNone(v string) string {
	if v == "" {
		return "none"
	}
	return v
}

// Data Direct functions and GPUs, by their PCI IDs.
const (
	dataDirectVendor, dataDirectDevice = "0x15b3", "0x2100"
	gpuVendor, gpuClassPrefix          = "0x10de", "0x0302"
)

// pairNICs pairs each RDMA device of d with a GPU, sorted by RDMA device.
func pairNICs(d sysPCIDump) []nicPair {
	byPath, dataDirect, gpus := indexPCIFunctions(d.Functions)
	out := make([]nicPair, 0, len(d.RDMA))
	for _, name := range slices.Sorted(maps.Keys(d.RDMA)) {
		path := d.RDMA[name]
		pf := byPath[path]
		p := nicPair{RDMA: name, Function: pf.Address, V3: pf.V3}
		if p.Function == "" {
			p.Function = filepath.Base(path)
		}
		switch dd := dataDirect[pf.V3]; {
		case pf.V3 == "" || len(dd) == 0:
		case len(dd) > 1:
			// Every Data Direct function with the V3 matches: a consumer
			// can't tell which GPU is the NIC's.
			p.DataDirect = fmt.Sprintf("ambiguous(%d)", len(dd))
		default:
			p.DataDirect = dd[0].Address
			p.GPU = gpuBelowSwitchOf(dd[0], gpus)
		}
		out = append(out, p)
	}
	return out
}

// indexPCIFunctions indexes functions by path, Data Direct functions by
// their VPD V3, and lists the GPUs.
func indexPCIFunctions(fns []sysPCIFunction) (byPath map[string]sysPCIFunction, dataDirect map[string][]sysPCIFunction, gpus []sysPCIFunction) {
	byPath = map[string]sysPCIFunction{}
	dataDirect = map[string][]sysPCIFunction{}
	for _, f := range fns {
		byPath[f.Path] = f
		switch {
		case f.Vendor == dataDirectVendor && f.Device == dataDirectDevice && f.V3 != "":
			dataDirect[f.V3] = append(dataDirect[f.V3], f)
		case f.Vendor == gpuVendor && strings.HasPrefix(f.Class, gpuClassPrefix):
			gpus = append(gpus, f)
		}
	}
	return byPath, dataDirect, gpus
}

// gpuBelowSwitchOf is the address of the GPU below the same PCIe switch as
// the Data Direct function dd: its downstream port's parent, the switch's
// upstream port. It is empty when no GPU is there.
func gpuBelowSwitchOf(dd sysPCIFunction, gpus []sysPCIFunction) string {
	sw := filepath.Dir(filepath.Dir(dd.Path))
	gpu := ""
	for _, g := range gpus {
		if strings.HasPrefix(g.Path, sw+"/") {
			gpu = g.Address
		}
	}
	return gpu
}

// wantNICPairs is how the scenario's RDMA devices pair on a node whose host
// NICs fill the slots of bindings, on a profile with Data Direct functions:
// each function of a slot's host NIC with the slot's Data Direct function
// and the GPU the slot serves, as the profile declares them in nics. They
// pair by the host NIC's V3, or by the slot's declared one where host NICs
// share a V3. RDMA devices are numbered over the host functions in order, as
// fakehost names them.
func wantNICPairs(nics nicstate.NICs, host []fakehost.NIC, bindings []hostNICBinding) ([]nicPair, error) {
	slotOf := map[string]string{}
	for _, b := range bindings {
		slotOf[b.Address] = b.Slot
	}
	gpuAt := map[int32]string{}
	for _, g := range nics.GPUs {
		gpuAt[g.Index] = g.Address
	}
	var out []nicPair
	n := 0
	for _, nic := range host {
		slot := slotOf[nic.Address]
		i := slices.IndexFunc(nics.Instances, func(in nicstate.Instance) bool { return in.Slot == slot })
		if i < 0 || len(nics.Instances[i].GPUs) != 1 {
			return nil, fmt.Errorf("slot %s of %s: want one GPU", slot, nic.Address)
		}
		j := slices.IndexFunc(nics.Functions, func(f nicstate.Function) bool { return f.Slot == slot && f.Type == "dataDirect" })
		if j < 0 {
			return nil, fmt.Errorf("slot %s has no Data Direct function", slot)
		}
		v3 := nic.V3
		if sharedV3(host, nic) {
			v3 = nics.Functions[j].VPD["V3"]
		}
		for _, fn := range hostNICFunctions(nic) {
			out = append(out, nicPair{
				RDMA: fmt.Sprintf("mlx5_%d", n), Function: fn, V3: v3,
				DataDirect: nics.Functions[j].Address, GPU: gpuAt[nics.Instances[i].GPUs[0]],
			})
			n++
		}
	}
	slices.SortFunc(out, func(a, b nicPair) int { return strings.Compare(a.RDMA, b.RDMA) })
	return out, nil
}

// slotNUMANodes is the NUMA node each slot declares for its network device,
// which a host NIC filling the slot shows in Mokka's /sys view.
func slotNUMANodes(nics nicstate.NICs) map[string]int32 {
	out := map[string]int32{}
	for _, f := range nics.Functions {
		if f.Type == "network" {
			out[f.Slot] = f.NUMANode
		}
	}
	return out
}

// hostNICComponentWants are the parts of the host-nics /readyz component that
// say each binding holds, with its RDMA devices and NUMA node.
func hostNICComponentWants(host []fakehost.NIC, bindings []hostNICBinding, numa map[string]int32) []string {
	out := make([]string, 0, len(host))
	n := 0
	for i, nic := range host {
		rdma := make([]string, 0, nic.Functions)
		for range nic.Functions {
			rdma = append(rdma, fmt.Sprintf("mlx5_%d", n))
			n++
		}
		b := bindings[i]
		out = append(out, fmt.Sprintf("%s=%s (%s) numa_node %d", b.Slot, b.Address, strings.Join(rdma, ","), numa[b.Slot]))
	}
	return out
}

// mokkaV3Want is the part of the host-nics /readyz component that names the
// slots of bindings whose host NICs share a V3, so the node gives them their
// slots'; empty when none does, or when the slots have no Data Direct
// function (dataDirect) and so pair by no V3.
func mokkaV3Want(host []fakehost.NIC, bindings []hostNICBinding, dataDirect bool) string {
	var slots []string
	for i, nic := range host {
		if dataDirect && nic.V3 != "" && sharedV3(host, nic) {
			slots = append(slots, bindings[i].Slot)
		}
	}
	if len(slots) == 0 {
		return ""
	}
	return "Mokka V3 on " + strings.Join(slots, ", ") + " (host V3 shared)"
}

// hostNICRDMANames are the RDMA and verbs class entries of host, as
// fakehost numbers them over every function in order: infiniband/mlx5_<n>,
// then infiniband_verbs/uverbs<n>.
func hostNICRDMANames(host []fakehost.NIC) []string {
	n := hostFunctionCount(host)
	out := make([]string, 0, 2*n)
	for i := range n {
		out = append(out, fmt.Sprintf("infiniband/mlx5_%d", i))
	}
	for i := range n {
		out = append(out, fmt.Sprintf("infiniband_verbs/uverbs%d", i))
	}
	return out
}

// hostFunctionCount is how many PCI functions host has.
func hostFunctionCount(host []fakehost.NIC) int {
	n := 0
	for _, nic := range host {
		n += nic.Functions
	}
	return n
}

// goneSimulatedFunctions are the declared functions a node whose host NICs
// fill the slots of bindings no longer simulates: every function of a slot
// no binding names, such as a frontend slot, and the network functions of a
// bound slot, whose host NIC takes their place. Only a bound slot's Data
// Direct functions stay. An address a host function has is left out.
func goneSimulatedFunctions(nics nicstate.NICs, host []fakehost.NIC, bindings []hostNICBinding) []string {
	bound := map[string]bool{}
	for _, b := range bindings {
		bound[b.Slot] = true
	}
	hostFn := map[string]bool{}
	for _, nic := range host {
		for _, fn := range hostNICFunctions(nic) {
			hostFn[fn] = true
		}
	}
	var out []string
	for _, f := range nics.Functions {
		if (bound[f.Slot] && f.Type == "dataDirect") || hostFn[f.Address] {
			continue
		}
		out = append(out, f.Address)
	}
	return out
}

// gpuNICs is, by GPU, the host NICs (DDDD:BB:DD) whose ports pair with it.
func gpuNICs(pairs []nicPair) map[string][]string {
	out := map[string][]string{}
	for _, p := range pairs {
		if p.GPU == "" {
			continue
		}
		nic := p.Function[:strings.LastIndexByte(p.Function, '.')]
		if !slices.Contains(out[p.GPU], nic) {
			out[p.GPU] = append(out[p.GPU], nic)
		}
	}
	return out
}
