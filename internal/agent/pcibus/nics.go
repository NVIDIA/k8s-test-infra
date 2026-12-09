// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcibus

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// The class and driver of every PCIe root port and NIC switch port.
const (
	pciClassPCIBridge = 0x060400
	bridgeDriver      = "pcieport"
)

// withNICs adds the node's NIC tree, from its resolved NIC state, to the GPU
// topology and identities: the root ports, the NICs' switch ports and
// functions, Data Direct functions included, and each GPU below the port the
// state names. GPUs, switch ports and NIC functions then form one tree, as
// lspci -t draws it on the real node. A root complex no GPU is in is created;
// localCPUs gives its CPU list.
//
// A node with no GPU tree renders no NICs: the tree is served only with its
// GPUs. The inputs are not modified. An error means the NIC tree doesn't fit
// the GPUs' tree, and the caller renders the GPUs alone.
func withNICs(topo *pcisysfs.PCIeTopology, ids map[string]pcisysfs.PCI, nics *nicstate.NICs,
	localCPUs func(agent.RootComplex) string) (*pcisysfs.PCIeTopology, map[string]pcisysfs.PCI, error) {
	if len(nics.Functions) == 0 && len(nics.RootPorts) == 0 && len(nics.Bridges) == 0 {
		return topo, ids, nil
	}
	if topo == nil || len(topo.RootComplexes) == 0 {
		return topo, ids, nil
	}

	out, outIDs, taken := cloneTree(topo, ids)
	t := nicTree{topo: out, ids: outIDs, taken: taken, numa: rootComplexNUMA(nics), localCPUs: localCPUs}
	if err := t.addNICs(nics); err != nil {
		return nil, nil, err
	}
	if err := placeGPUs(t.topo, t.ids, nics.GPUs); err != nil {
		return nil, nil, err
	}
	if _, err := pcisysfs.DeviceDirs(t.topo, t.ids); err != nil {
		return nil, nil, err
	}
	return t.topo, t.ids, nil
}

// nicTree starts from copies of the GPUs' topology and identities, so a NIC
// address that a GPU already claims is caught, and the caller's inputs stay
// untouched when the NIC tree doesn't fit.
type nicTree struct {
	topo *pcisysfs.PCIeTopology
	ids  map[string]pcisysfs.PCI
	// taken is every address the tree holds, with an identity or without one.
	taken     map[string]bool
	numa      map[string]int
	localCPUs func(agent.RootComplex) string
}

func (t *nicTree) addNICs(nics *nicstate.NICs) error {
	for _, rp := range nics.RootPorts {
		id, err := bridgeIdentity(rp.Address, "", rp.ID)
		if err != nil {
			return fmt.Errorf("root port %s: %w", rp.Address, err)
		}
		if err := t.add(rp.RootComplex, rp.Address, id); err != nil {
			return err
		}
	}
	for _, b := range nics.Bridges {
		id, err := bridgeIdentity(b.Address, b.Parent, &b.ID)
		if err != nil {
			return fmt.Errorf("switch port %s: %w", b.Address, err)
		}
		if err := t.add(b.RootComplex, b.Address, id); err != nil {
			return err
		}
	}
	for i := range nics.Functions {
		f := &nics.Functions[i]
		id, err := functionIdentity(f)
		if err != nil {
			return fmt.Errorf("NIC function %s: %w", f.Address, err)
		}
		if err := t.add(f.RootComplex, f.Address, id); err != nil {
			return err
		}
	}
	return nil
}

func (t *nicTree) add(rcID, bdf string, id pcisysfs.PCI) error {
	bdf = strings.ToLower(bdf)
	if _, dup := t.ids[bdf]; dup || t.taken[bdf] {
		return fmt.Errorf("PCI address %s is claimed twice", bdf)
	}
	t.taken[bdf] = true
	t.ids[bdf] = id
	addToRootComplex(t.topo, rcID, t.numa[rcID], bdf, t.localCPUs)
	return nil
}

// placeGPUs puts each GPU the topology renders below the port the NIC state
// names for it.
func placeGPUs(topo *pcisysfs.PCIeTopology, ids map[string]pcisysfs.PCI, gpus []nicstate.GPU) error {
	for _, g := range gpus {
		bdf := strings.ToLower(g.Address)
		id, ok := ids[bdf]
		if !ok {
			continue // a GPU GPU_COUNT left out
		}
		if !inRootComplex(topo, g.RootComplex, bdf) {
			return fmt.Errorf("GPU %d at %s is not in %s", g.Index, bdf, g.RootComplex)
		}
		id.Parent = g.Parent
		ids[bdf] = id
	}
	return nil
}

// cloneTree copies topo and ids, and lists every address topo holds, with an
// identity or without one.
func cloneTree(topo *pcisysfs.PCIeTopology, ids map[string]pcisysfs.PCI) (*pcisysfs.PCIeTopology, map[string]pcisysfs.PCI, map[string]bool) {
	out := &pcisysfs.PCIeTopology{}
	taken := map[string]bool{}
	for _, rc := range topo.RootComplexes {
		rc.Devices = slices.Clone(rc.Devices)
		out.RootComplexes = append(out.RootComplexes, rc)
		for _, bdf := range rc.Devices {
			taken[strings.ToLower(bdf)] = true
		}
	}
	outIDs := maps.Clone(ids)
	if outIDs == nil {
		outIDs = map[string]pcisysfs.PCI{}
	}
	return out, outIDs, taken
}

// addToRootComplex puts bdf in the root complex rcID, creating it, on numa,
// when the topology doesn't have it yet.
func addToRootComplex(topo *pcisysfs.PCIeTopology, rcID string, numa int, bdf string,
	localCPUs func(agent.RootComplex) string) {
	for i := range topo.RootComplexes {
		if topo.RootComplexes[i].ID == rcID {
			topo.RootComplexes[i].Devices = append(topo.RootComplexes[i].Devices, bdf)
			return
		}
	}
	rc := agent.RootComplex{ID: rcID, NUMANode: numa}
	topo.RootComplexes = append(topo.RootComplexes, pcisysfs.RootComplex{
		ID: rcID, NUMANode: numa, Devices: []string{bdf}, CPUList: localCPUs(rc),
	})
}

func inRootComplex(topo *pcisysfs.PCIeTopology, rcID, bdf string) bool {
	for _, rc := range topo.RootComplexes {
		if rc.ID == rcID {
			return slices.ContainsFunc(rc.Devices, func(d string) bool { return strings.EqualFold(d, bdf) })
		}
	}
	return false
}

// rootComplexNUMA is the NUMA node of each root complex the NIC tree uses:
// that of the first GPU in it, else of the first function in it whose node is
// known, else unknown (-1). A function declared on no node (-1) doesn't decide
// the node of the functions beside it.
func rootComplexNUMA(nics *nicstate.NICs) map[string]int {
	out := map[string]int{}
	for _, g := range nics.GPUs {
		if _, ok := out[g.RootComplex]; !ok {
			out[g.RootComplex] = int(g.NUMANode)
		}
	}
	for _, f := range nics.Functions {
		if _, ok := out[f.RootComplex]; !ok && f.NUMANode >= 0 {
			out[f.RootComplex] = int(f.NUMANode)
		}
	}
	for _, f := range nics.Functions {
		if _, ok := out[f.RootComplex]; !ok {
			out[f.RootComplex] = -1
		}
	}
	for _, rp := range nics.RootPorts {
		if _, ok := out[rp.RootComplex]; !ok {
			out[rp.RootComplex] = -1
		}
	}
	return out
}

// bridgeIdentity is a root port or NIC switch port as the renderer takes it:
// a PCI-to-PCI bridge bound to pcieport. A root port without declared IDs
// gets the renderer's defaults.
func bridgeIdentity(address, parent string, pciID *nicstate.PCIID) (pcisysfs.PCI, error) {
	id := pcisysfs.PCI{
		BusID: address, Class: pciClassPCIBridge, Bridge: true, Driver: bridgeDriver, Parent: parent,
	}
	if pciID != nil {
		device, err := packID(*pciID)
		if err != nil {
			return pcisysfs.PCI{}, fmt.Errorf("PCI ID: %w", err)
		}
		id.DeviceID, id.Declared = device, true
	}
	return id, nil
}

// functionIdentity is a NIC function as the renderer takes it.
func functionIdentity(f *nicstate.Function) (pcisysfs.PCI, error) {
	class, err := parseHex(f.Class, 24)
	if err != nil {
		return pcisysfs.PCI{}, fmt.Errorf("class: %w", err)
	}
	var revision uint64
	if f.Revision != "" {
		if revision, err = parseHex(f.Revision, 8); err != nil {
			return pcisysfs.PCI{}, fmt.Errorf("revision: %w", err)
		}
	}
	device, err := packID(f.PCI)
	if err != nil {
		return pcisysfs.PCI{}, fmt.Errorf("PCI ID: %w", err)
	}
	subsystem, err := packID(f.Subsystem)
	if err != nil {
		return pcisysfs.PCI{}, fmt.Errorf("subsystem ID: %w", err)
	}
	var vpd []byte
	if f.VPD != nil {
		if vpd, err = pcisysfs.EncodeVPD(f.VPD); err != nil {
			return pcisysfs.PCI{}, err
		}
	}
	numa := int(f.NUMANode)
	return pcisysfs.PCI{
		BusID:       f.Address,
		DeviceID:    device,
		SubsystemID: subsystem,
		Class:       uint32(class),
		Revision:    uint8(revision),
		Driver:      f.Driver,
		NUMANode:    &numa,
		Declared:    true,
		Parent:      f.Parent,
		VPD:         vpd,
	}, nil
}

// packID is a PCI ID as NVML packs it: device << 16 | vendor. An undeclared
// ID (empty) packs to 0.
func packID(id nicstate.PCIID) (uint32, error) {
	if id.VendorID == "" && id.DeviceID == "" {
		return 0, nil
	}
	v, err := parseHex(id.VendorID, 16)
	if err != nil {
		return 0, err
	}
	d, err := parseHex(id.DeviceID, 16)
	if err != nil {
		return 0, err
	}
	return uint32(d)<<16 | uint32(v), nil
}

// parseHex parses a hex value, with or without 0x, of at most bits bits.
func parseHex(s string, bits int) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, bits)
	if err != nil {
		return 0, fmt.Errorf("%q is not a %d-bit hex value", s, bits)
	}
	return v, nil
}
