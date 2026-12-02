// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// bdfPattern matches a PCI function's sysfs name. Inside a device directory it
// tells a child function apart from an attribute.
var bdfPattern = regexp.MustCompile(`^[0-9a-f]{4,8}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// layout is where each function of a topology sits in the hierarchy, and what
// that decides about its config space.
type layout struct {
	// dir is each function's directory relative to the overlay root:
	// sys/devices/<root complex>/<bridges from the root bus down>/<bdf>.
	dir map[string]string
	// secondary and subordinate are each bridge's bus numbers: the lowest bus
	// of the functions directly below it, and the highest bus below it. A
	// root port's children may sit on several buses, as the platform bridges
	// between them aren't modeled; taking the lowest keeps the header the same
	// on every render, and the range still spans every child.
	secondary, subordinate map[string]uint8
	// multiFunction marks the functions of a device with more than one.
	multiFunction map[string]bool
}

// newLayout places every function of topo below the bridge its identity
// names as Parent, or on its root complex's root bus without one. A parent
// outside the function's root complex, or parents that form a cycle, are an
// error.
func newLayout(topo *PCIeTopology, ids map[string]PCI) (*layout, error) {
	l := &layout{
		dir:           map[string]string{},
		secondary:     map[string]uint8{},
		subordinate:   map[string]uint8{},
		multiFunction: map[string]bool{},
	}
	if topo == nil {
		return l, nil
	}

	rcOf := map[string]string{}
	for _, rc := range topo.RootComplexes {
		for _, bdf := range rc.Devices {
			rcOf[strings.ToLower(bdf)] = rc.ID
		}
	}

	functions := map[string]int{}
	for bdf, rc := range rcOf {
		chain, err := parentChain(bdf, rc, rcOf, ids)
		if err != nil {
			return nil, err
		}
		l.dir[bdf] = filepath.Join(append([]string{SysDevicesRelPath, rc}, chain...)...)

		if err := l.bridgeBuses(bdf, chain); err != nil {
			return nil, err
		}
		functions[device(bdf)]++
	}
	for bdf := range rcOf {
		l.multiFunction[bdf] = functions[device(bdf)] > 1
	}
	return l, nil
}

// bridgeBuses widens the bus numbers of the bridges in bdf's chain to bdf's
// bus.
func (l *layout) bridgeBuses(bdf string, chain []string) error {
	bus, err := busOf(bdf)
	if err != nil {
		return err
	}
	for i, bridge := range chain[:len(chain)-1] {
		if cur, ok := l.secondary[bridge]; i == len(chain)-2 && (!ok || bus < cur) {
			l.secondary[bridge] = bus
		}
		l.subordinate[bridge] = max(l.subordinate[bridge], bus)
	}
	return nil
}

// parentChain is bdf's bridges from the root bus down, then bdf itself.
func parentChain(bdf, rc string, rcOf map[string]string, ids map[string]PCI) ([]string, error) {
	chain := []string{bdf}
	seen := map[string]bool{bdf: true}
	for p := strings.ToLower(ids[bdf].Parent); p != ""; p = strings.ToLower(ids[p].Parent) {
		if rcOf[p] != rc {
			return nil, fmt.Errorf("%s: parent %s is not a function of %s", bdf, p, rc)
		}
		if seen[p] {
			return nil, fmt.Errorf("%s: parents form a cycle through %s", bdf, p)
		}
		seen[p] = true
		chain = append([]string{p}, chain...)
	}
	return chain, nil
}

// device is the DDDD:BB:DD part of a function's address.
func device(bdf string) string {
	if i := strings.LastIndexByte(bdf, '.'); i >= 0 {
		return bdf[:i]
	}
	return bdf
}

// busOf is the bus number of a DDDD:BB:DD.F address.
func busOf(bdf string) (uint8, error) {
	parts := strings.Split(bdf, ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("%q is not a PCI address", bdf)
	}
	b, err := strconv.ParseUint(parts[1], 16, 8)
	if err != nil {
		return 0, fmt.Errorf("%q is not a PCI address", bdf)
	}
	return uint8(b), nil
}

// DeviceDirs is each function's directory relative to an overlay root
// rendered from topo and ids, by lowercase address, such as
// sys/devices/pci0000:00/0000:00:00.0/0000:03:00.0. It fails where Render
// would: a parent outside the function's root complex, or a cycle.
func DeviceDirs(topo *PCIeTopology, ids map[string]PCI) (map[string]string, error) {
	l, err := newLayout(topo, ids)
	if err != nil {
		return nil, err
	}
	return l.dir, nil
}
