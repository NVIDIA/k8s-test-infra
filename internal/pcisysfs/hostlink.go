// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcisysfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// HostLink is a PCI function of the node's own that the tree shows as the
// node's kernel has it, such as a host NIC that fills a profile's NIC slot.
// The tree links the function's lookup entry with the host's target, and the
// top-level /sys/devices entry that target passes through, its root complex,
// to the node's own /sys/devices/<entry>. A reader of the tree then reads the
// function live from the kernel, and the renderer never writes below it.
type HostLink struct {
	// Address is the function's DDDD:BB:DD.F address.
	Address string
	// Target is the host's bus/pci/devices/<Address> link target, such as
	// ../../../devices/pci0000:00/0000:00:1c.0/0000:05:00.0.
	Target string
}

// Root is the top-level /sys/devices entry the link's target passes
// through: its root complex, such as pci0000:00, or the platform device it
// sits on, such as platform on an arm64 VM; empty when the target names none.
func (h HostLink) Root() string {
	parts := strings.Split(filepath.ToSlash(h.Target), "/")
	for i, part := range parts {
		if part == "devices" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// hostRoots are the roots of links that the tree links to the node's own,
// less the root complexes topo renders, whose functions the tree simulates.
func hostRoots(links []HostLink, topo *PCIeTopology) map[string]bool {
	out := map[string]bool{}
	for _, h := range links {
		if r := h.Root(); safeName(r) {
			out[r] = true
		}
	}
	if topo != nil {
		for _, rc := range topo.RootComplexes {
			delete(out, rc.ID)
		}
	}
	return out
}

// hostRootTarget is where the tree's link for root points: the same entry
// of sys, the node's own /sys as a reader of the tree sees it.
func hostRootTarget(sys, root string) string {
	if sys == "" {
		sys = "/sys"
	}
	return filepath.Join(sys, "devices", root)
}

// isHostRootLink reports whether target, the target of the tree's
// sys/devices/<name>, is a link renderHostLinks made.
func isHostRootLink(name, target string) bool {
	return filepath.IsAbs(target) && filepath.Base(target) == name && filepath.Base(filepath.Dir(target)) == "devices"
}

// renderHostLinks links each root of roots to the node's own, then each
// link's lookup entry. A link whose root isn't in roots is left out: its
// target would land in the simulated tree.
func renderHostLinks(root, sys string, links []HostLink, roots map[string]bool) error {
	var errs []error
	for r := range roots {
		path, target := filepath.Join(root, SysDevicesRelPath, r), hostRootTarget(sys, r)
		if old, err := os.Readlink(path); err == nil && old == target {
			continue
		}
		// Whatever is there is a stale simulated root complex: the topology
		// renders none by this name.
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, fmt.Errorf("clear %s: %w", path, err))
			continue
		}
		if err := os.Symlink(target, path); err != nil {
			errs = append(errs, fmt.Errorf("link %s: %w", path, err))
		}
	}
	for _, h := range links {
		addr := strings.ToLower(h.Address)
		if !roots[h.Root()] || !safeName(addr) {
			continue
		}
		errs = append(errs, replaceSymlink(filepath.Join(root, PCIDevicesRelPath, addr), h.Target))
	}
	return errors.Join(errs...)
}

// mkdirRootComplex creates the tree's directory for the root complex id,
// first removing the link a host link left there, now that the topology
// renders that root complex itself.
func mkdirRootComplex(root, id string) error {
	path := filepath.Join(root, SysDevicesRelPath, id)
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("unlink %s: %w", path, err)
		}
	}
	return mkdirAll(root, filepath.Join(SysDevicesRelPath, id))
}

// hostAddrs are the lowercase addresses of the links the tree shows.
func hostAddrs(links []HostLink, roots map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, h := range links {
		if roots[h.Root()] {
			out[strings.ToLower(h.Address)] = true
		}
	}
	return out
}

// LinkedRoots are the entries of the tree's sys/devices, below root, that
// link to the node's own (HostLink). Nothing below them belongs to Mokka: a
// renderer or overlay that walks, copies or removes below one would act on
// the node's kernel sysfs.
func LinkedRoots(root string) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(root, SysDevicesRelPath))
	if err != nil {
		// No tree, no linked roots: callers then treat every entry as
		// rendered, as they did before host links existed.
		return out
	}
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 {
			out[e.Name()] = true
		}
	}
	return out
}

// InLinkedRoot reports whether rel, a path below root such as
// sys/devices/pci0000:00/0000:00:1c.0/0000:05:00.0, passes through a linked
// root.
func InLinkedRoot(root, rel string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	if len(parts) < 3 || parts[0] != "sys" || parts[1] != "devices" {
		return false
	}
	fi, err := os.Lstat(filepath.Join(root, SysDevicesRelPath, parts[2]))
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// LinksIntoHost reports whether the entry rel, a symlink below root such as
// sys/bus/pci/devices/0000:05:00.0 or sys/class/infiniband/mlx5_0, points
// into a linked root: the node's own function, which the tree only shows.
func LinksIntoHost(root, rel string) bool {
	target, err := os.Readlink(filepath.Join(root, rel))
	if err != nil || filepath.IsAbs(target) {
		return false
	}
	return InLinkedRoot(root, filepath.Join(filepath.Dir(rel), target))
}
