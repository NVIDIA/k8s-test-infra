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

// withNICs adds the node's NIC functions, from its resolved NIC state, to the
// GPU topology and identities, so GPUs and NICs form one PCI tree. Each
// function joins the root complex the state names, creating it when no GPU
// is in it; localCPUs gives the CPU list of such a root complex.
//
// A node with no GPU tree renders no NICs: the tree is served only with its
// GPUs. The inputs are not modified. An error means the NIC functions don't
// fit the GPUs' tree, and the caller renders the GPUs alone.
func withNICs(topo *pcisysfs.PCIeTopology, ids map[string]pcisysfs.PCI, nics *nicstate.NICs,
	localCPUs func(agent.RootComplex) string) (*pcisysfs.PCIeTopology, map[string]pcisysfs.PCI, error) {
	if len(nics.Functions) == 0 || topo == nil || len(topo.RootComplexes) == 0 {
		return topo, ids, nil
	}

	out, outIDs, taken := cloneTree(topo, ids)

	for i := range nics.Functions {
		f := &nics.Functions[i]
		id, err := functionIdentity(f)
		if err != nil {
			return nil, nil, fmt.Errorf("NIC function %s: %w", f.Address, err)
		}
		bdf := strings.ToLower(f.Address)
		if _, dup := outIDs[bdf]; dup || taken[bdf] {
			return nil, nil, fmt.Errorf("PCI address %s is claimed twice", bdf)
		}
		taken[bdf] = true
		outIDs[bdf] = id
		addToRootComplex(out, f.RootComplex, int(f.NUMANode), bdf, localCPUs)
	}
	return out, outIDs, nil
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
