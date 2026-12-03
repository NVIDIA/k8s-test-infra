// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"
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
	// on every render, and the range still spans every child. A bridge with
	// nothing below it, such as an empty switch port, gets a bus of its own
	// above every bus its root complex uses, as the kernel gives one.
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
	chains := map[string][]string{}
	for bdf, rc := range rcOf {
		chain, err := parentChain(bdf, rc, rcOf, ids)
		if err != nil {
			return nil, err
		}
		chains[bdf] = chain
		l.dir[bdf] = filepath.Join(append([]string{SysDevicesRelPath, rc}, chain...)...)

		if err := l.bridgeBuses(bdf, chain); err != nil {
			return nil, err
		}
		functions[device(bdf)]++
	}
	for bdf := range rcOf {
		l.multiFunction[bdf] = functions[device(bdf)] > 1
	}
	l.childlessBridges(rcOf, chains, ids)
	return l, nil
}

// bridgeBuses widens the bus numbers of the bridges in bdf's chain to bdf's
// bus. A function on its root bus widens nothing, so its address isn't read:
// a topology without bridges renders whatever its device names look like.
func (l *layout) bridgeBuses(bdf string, chain []string) error {
	if len(chain) < 2 {
		return nil
	}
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

// childlessBridges gives each bridge with nothing below it, in address
// order, a bus no other function or bridge range holds, so its range nests in
// its parent's and overlaps no sibling's, as a consumer that builds the tree
// from bus numbers expects. That is a free bus inside its parent's range, or
// else the bus after the highest its root complex uses, when every bridge
// above it already ends at that highest bus and can widen to it. A bridge
// with neither keeps bus 00.
func (l *layout) childlessBridges(rcOf map[string]string, chains map[string][]string, ids map[string]PCI) {
	top := map[string]int{}
	for bdf, rc := range rcOf {
		if bus, err := busOf(bdf); err == nil {
			top[rc] = max(top[rc], int(bus), int(l.subordinate[bdf]))
		} // an address without a bus number holds no bus to stay above
	}
	for _, bdf := range slices.Sorted(maps.Keys(rcOf)) {
		if _, ok := l.secondary[bdf]; ok || !ids[bdf].Bridge {
			continue
		}
		rc, above := rcOf[bdf], chains[bdf][:len(chains[bdf])-1]
		bus, ok := l.freeBusBelow(above, rc, rcOf)
		if !ok {
			if bus, ok = l.busAfter(above, top[rc]); !ok {
				// A known gap: secondary and subordinate 00 below a higher
				// primary is no valid type 1 header. No shipped profile has a
				// port this tight.
				zap.L().Warn("empty PCIe port has no free bus; it keeps bus 00", zap.String("bdf", bdf))
				continue
			}
			top[rc] = int(bus)
		}
		l.secondary[bdf], l.subordinate[bdf] = bus, bus
		for _, bridge := range above {
			l.subordinate[bridge] = max(l.subordinate[bridge], bus)
		}
	}
}

// freeBusBelow is the lowest bus inside the range of the bridge directly
// above a childless bridge that no function of rc sits on and no other
// bridge's range holds.
func (l *layout) freeBusBelow(above []string, rc string, rcOf map[string]string) (uint8, bool) {
	if len(above) == 0 {
		return 0, false
	}
	parent := above[len(above)-1]
	for b := int(l.secondary[parent]) + 1; b <= int(l.subordinate[parent]); b++ {
		if l.busFree(uint8(b), rc, rcOf, above) {
			return uint8(b), true
		}
	}
	return 0, false
}

// busFree reports whether no function of rc sits on bus b and no bridge but
// those above holds it in its range.
func (l *layout) busFree(b uint8, rc string, rcOf map[string]string, above []string) bool {
	for bdf, r := range rcOf {
		if r != rc {
			continue
		}
		if bus, err := busOf(bdf); err == nil && bus == b {
			return false
		}
		if sec, ok := l.secondary[bdf]; ok && sec <= b && b <= l.subordinate[bdf] && !slices.Contains(above, bdf) {
			return false
		}
	}
	return true
}

// busAfter is the bus after top, the highest rc uses, when every bridge
// above a childless bridge ends at top: widening them to it then overlaps
// nothing. Past bus ff there is none.
func (l *layout) busAfter(above []string, top int) (uint8, bool) {
	if top >= 0xff {
		return 0, false
	}
	for _, bridge := range above {
		if int(l.subordinate[bridge]) != top {
			return 0, false
		}
	}
	return uint8(top + 1), true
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
