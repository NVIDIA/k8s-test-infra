// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// Options is one rendering pass.
type Options struct {
	// Root is the overlay root; entries go below Root/sys.
	Root string
	// NICs is the resolved NIC state; nil or empty renders no entries.
	NICs *nicstate.NICs
	// Dirs is every PCI function's directory relative to Root, by lowercase
	// address, from pcisysfs.DeviceDirs; nil when the NIC tree failed open.
	Dirs map[string]string
	// NodeDesc is the host name rdma-ndd writes into each RDMA device's
	// node_desc, as "<host> <device>"; empty leaves node_desc empty, as on a
	// node that doesn't run it.
	NodeDesc string
}

// Render converges the NIC entries below Root on the state: each RDMA device
// and netdev in its function with its boot attributes, and its class link.
// What the state no longer holds leaves first, class link and directory
// together. A runtime file keeps its value unless its boot value changed
// (see mergeRuntime). An entry that can't be placed is left out and named in
// the error; the others render.
//
// Render owns sys/class/infiniband and sys/class/net of the overlay root
// outright: anything there that isn't one of its links is removed. The legacy
// ib tree never writes there; it has a directory of its own.
func Render(o Options) error {
	plan, planErr := Plan(o.NICs, o.Dirs)
	errs := make([]error, 0, len(plan)+4)
	errs = append(errs, planErr, Retract(o.Root, plan, o.Dirs))

	errs = append(errs, renderABIVersion(o.Root, plan))
	base, kept := loadSeeds(o.Root), loadKept(o.Root)
	next := seeds{}
	for _, e := range plan {
		errs = append(errs, renderEntry(o.Root, e, o.NodeDesc, base, kept, next))
	}
	// The records of an entry this render doesn't place wait for it: a render
	// before the PCI tree is back, or one with the InfiniBand tier off, which
	// places the Ethernet netdevs alone, would otherwise reset the RDMA
	// devices' values when they come back. Identity still decides whether a
	// record applies, so one whose device never returns does no harm.
	unplaced := func(rel string) bool {
		for _, e := range plan {
			if strings.HasPrefix(rel, e.Dir+"/") {
				return false
			}
		}
		return true
	}
	waiting := seeds{}
	for rel, record := range base {
		if unplaced(rel) {
			next[rel] = record
		}
	}
	for rel, v := range kept {
		if unplaced(rel) {
			waiting[rel] = v
		}
	}
	errs = append(errs, saveSeeds(o.Root, next), saveKept(o.Root, waiting))
	return errors.Join(errs...)
}

// Retract removes every entry plan doesn't hold: its class link, then its
// directory, so a consumer that enumerates the class never follows a link to
// nothing. Call it before the PCI functions are pruned, so a function that
// goes takes no linked entry with it. dirs are the functions whose entry
// directories are checked for ones without a class link. It first records,
// in KeptRelPath, each runtime value a writer changed in the entries it
// removes, so a later Render gives them back to the same devices, as after
// Clear: a restart after a crash with the InfiniBand tier off removes the RDMA
// devices here, not in Clear.
func Retract(root string, plan []Entry, dirs map[string]string) error {
	want := make(map[string]Entry, len(plan))
	byDir := make(map[string]bool, len(plan))
	for _, e := range plan {
		want[e.Class] = e
		byDir[e.Dir] = true
	}
	going := func(rel string) bool {
		for dir := range byDir {
			if strings.HasPrefix(rel, dir+"/") {
				return false
			}
		}
		return true
	}
	errs := make([]error, 0, len(kinds)+2)
	errs = append(errs, keep(root, loadSeeds(root), going))
	for _, k := range kinds {
		errs = append(errs, retractLinks(root, k, want, byDir, hasVerbs(plan)))
	}
	return errors.Join(append(errs, retractOrphans(root, dirs, byDir))...)
}

// hasVerbs reports whether plan holds a verbs device.
func hasVerbs(plan []Entry) bool {
	return slices.ContainsFunc(plan, func(e Entry) bool { return e.Kind == Verbs })
}

// renderABIVersion writes ClassVerbs' class-wide ABI version while plan
// holds a verbs device; Retract removes it once none is left.
func renderABIVersion(root string, plan []Entry) error {
	if !hasVerbs(plan) {
		return nil
	}
	return writeIfChanged(filepath.Join(root, ClassVerbs, ABIVersion), "6\n")
}

// retractLinks removes each class link of kind k that want doesn't hold, or
// holds with another target, then the entry directory it named. ClassVerbs'
// ABI version stays while verbs says the plan holds a verbs device.
func retractLinks(root string, k Kind, want map[string]Entry, byDir map[string]bool, verbs bool) error {
	class := filepath.Join(root, k.classDir())
	entries, err := os.ReadDir(class)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	errs := []error{os.MkdirAll(class, 0o755)}
	for _, de := range entries {
		if k == Verbs && verbs && de.Name() == ABIVersion && de.Type().IsRegular() {
			continue
		}
		errs = append(errs, retractLink(root, k, de, want, byDir))
	}
	return errors.Join(errs...)
}

// retractLink is retractLinks for one entry of a class directory.
func retractLink(root string, k Kind, de fs.DirEntry, want map[string]Entry, byDir map[string]bool) error {
	rel := filepath.Join(k.classDir(), de.Name())
	full := filepath.Join(root, rel)
	if de.Type()&fs.ModeSymlink == 0 {
		// Not a class link, so not an entry.
		return os.RemoveAll(full)
	}
	target, err := os.Readlink(full)
	if err != nil {
		return err
	}
	if e, ok := want[rel]; ok && target == e.ClassTarget() {
		return nil
	}
	// The directory the link named, if it is an entry directory.
	dir := filepath.Clean(filepath.Join(filepath.Dir(rel), target))
	if pcisysfs.InLinkedRoot(root, dir) {
		// A host device the tree shows through a link to the node's own
		// root complex (pcisysfs.HostLink): not the renderer's, and removing
		// below it would remove from the node's sysfs.
		return nil
	}
	if err := os.Remove(full); err != nil {
		return err
	}
	if strings.HasPrefix(dir, "sys/devices/") && filepath.Base(filepath.Dir(dir)) == k.subdir() && !byDir[dir] {
		err := os.RemoveAll(filepath.Join(root, dir))
		removeIfEmpty(filepath.Join(root, filepath.Dir(dir)))
		return err
	}
	return nil
}

// removeIfEmpty removes a function's infiniband or net directory once its
// last entry is gone: a function with no RDMA device or netdev has none.
func removeIfEmpty(dir string) {
	_ = os.Remove(dir) // fails, as it should, while the directory has entries
}

// retractOrphans removes the entry directories in dirs' functions that have
// no class link. A function below a linked root is the node's own, even
// where dirs still place a simulated one there: a render retracts before
// pcisysfs replaces a stale host link, and removing below one would remove
// from the node's sysfs.
func retractOrphans(root string, dirs map[string]string, byDir map[string]bool) error {
	var errs []error
	for _, fn := range dirs {
		if pcisysfs.InLinkedRoot(root, fn) {
			continue
		}
		for _, k := range kinds {
			sub := filepath.Join(fn, k.subdir())
			entries, err := os.ReadDir(filepath.Join(root, sub))
			if err != nil {
				continue
			}
			for _, de := range entries {
				if !byDir[filepath.Join(sub, de.Name())] {
					errs = append(errs, os.RemoveAll(filepath.Join(root, sub, de.Name())))
				}
			}
			removeIfEmpty(filepath.Join(root, sub))
		}
	}
	return errors.Join(errs...)
}

// renderEntry writes one entry: attributes, links back to its function, and
// its class link last, so the class never shows a half-written entry. Files
// in its directory that the entry no longer has are removed.
func renderEntry(root string, e Entry, nodeDesc string, base, kept, next seeds) error {
	var files []file
	switch e.Kind {
	case RDMA:
		files = rdmaFiles(e.rdma, nodeDesc)
	case Verbs:
		files = verbsFiles(e.verbs, e.rdma)
	default:
		files = netdevFiles(e.netdev)
	}
	keep := map[string]bool{}
	var errs []error
	for _, f := range files {
		rel := filepath.Join(e.Dir, f.rel)
		keep[f.rel] = true
		full := filepath.Join(root, rel)
		if RuntimeOwned(e.Kind, f.rel) {
			// The record pairs the seed with the device's identity, so a
			// device that is a different one under the same name and path
			// (an InfiniBand port turned RoCE) starts again from boot even
			// where the seed itself didn't change.
			last, known := base[rel]
			next[rel] = identity(e, f.rel) + "\x1f" + f.value
			errs = append(errs, mergeRuntime(full, last, known, next[rel], f.value, kept[rel]))
			continue
		}
		errs = append(errs, writeIfChanged(full, f.value+"\n"))
	}
	fn := "../../../" + filepath.Base(filepath.Dir(filepath.Dir(e.Dir)))
	keep["device"] = true
	errs = append(errs, linkIfChanged(filepath.Join(root, e.Dir, "device"), fn))
	if e.Kind == Netdev {
		up := strings.Repeat("../", strings.Count(strings.TrimPrefix(e.Dir, "sys/"), "/")+1)
		keep["subsystem"] = true
		errs = append(errs, linkIfChanged(filepath.Join(root, e.Dir, "subsystem"), up+"class/net"))
	}
	errs = append(errs, pruneFiles(filepath.Join(root, e.Dir), keep))
	errs = append(errs, linkIfChanged(filepath.Join(root, e.Class), e.ClassTarget()))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%s: %w", e.Name, err)
	}
	return nil
}

// pruneFiles removes what keep doesn't name below dir, and directories left
// empty.
func pruneFiles(dir string, keep map[string]bool) error {
	var doomed []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p) // p is below dir, so Rel can't fail
		if d.IsDir() {
			for k := range keep {
				if strings.HasPrefix(k, rel+"/") {
					return nil
				}
			}
			doomed = append(doomed, p)
			return filepath.SkipDir
		}
		if !keep[rel] {
			doomed = append(doomed, p)
		}
		return nil
	})
	errs := make([]error, 0, len(doomed)+1)
	errs = append(errs, err)
	for _, p := range doomed {
		errs = append(errs, os.RemoveAll(p))
	}
	return errors.Join(errs...)
}

// writeIfChanged leaves a file that already holds contents alone: a re-render
// that changes nothing disturbs no reader.
func writeIfChanged(full, contents string) error {
	if cur, err := os.ReadFile(full); err == nil && string(cur) == contents {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return writeInPlace(full, contents)
}

func linkIfChanged(full, target string) error {
	if cur, err := os.Readlink(full); err == nil && cur == target {
		return nil
	}
	return fsutil.Symlink(target, full)
}

// identity is what makes an entry the same device across renders: its GUID
// and port link layers, or a netdev's address and link layer. Anything else
// can change under a running device; these can't.
func identity(e Entry, rel string) string {
	if e.Kind == Netdev {
		return e.netdev.Address + ";" + e.netdev.LinkLayer
	}
	var id strings.Builder
	id.WriteString(e.rdma.NodeGUID)
	for _, p := range e.rdma.Ports {
		id.WriteString(";" + string(p.Technology))
	}
	// A file under ports/N belongs to the port numbered N, which a new
	// configuration can give to another port of the same device.
	if p, ok := portOf(e.rdma, rel); ok {
		id.WriteString("|" + p.ID + ";" + string(p.Technology) + ";" + p.GUID)
	}
	return id.String()
}

// portOf returns the port a path under ports/N of device d belongs to.
func portOf(d *nicstate.RDMADevice, rel string) (nicstate.Port, bool) {
	parts := strings.SplitN(rel, "/", 3)
	if len(parts) < 2 || parts[0] != "ports" {
		return nicstate.Port{}, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return nicstate.Port{}, false
	}
	for _, p := range d.Ports {
		if p.Number == n {
			return p, true
		}
	}
	return nicstate.Port{}, false
}

// Clear removes every entry, the class links and the directories they name,
// on a node whose RDMA devices no longer come from its NIC slots and when the
// agent stops. The functions the entries were on are pcisysfs's. It keeps the
// record of seeded values, and Retract records in KeptRelPath each runtime
// value a writer changed, so the next Render gives them back to the same
// devices.
func Clear(root string) error {
	var errs []error
	if rendered(root) {
		errs = append(errs, Retract(root, nil, nil))
	}
	for _, k := range kinds {
		// Retract keeps the class directories for a render to fill, and the
		// links to host devices (pcisysfs.HostLink); nothing will now. A
		// link goes by itself, never what it names.
		errs = append(errs, unlinkHostEntries(root, k))
		if err := os.Remove(filepath.Join(root, k.classDir())); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	// sys/class goes too once nothing else renders into it.
	if err := os.Remove(filepath.Join(root, filepath.Dir(ClassNet))); err != nil &&
		!os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// unlinkHostEntries removes the class links of kind k that name a host
// device through a linked root complex.
func unlinkHostEntries(root string, k Kind) error {
	entries, err := os.ReadDir(filepath.Join(root, k.classDir()))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, de := range entries {
		rel := filepath.Join(k.classDir(), de.Name())
		if de.Type()&fs.ModeSymlink != 0 && pcisysfs.LinksIntoHost(root, rel) {
			errs = append(errs, os.Remove(filepath.Join(root, rel)))
		}
	}
	return errors.Join(errs...)
}

// rendered reports whether any class directory exists under root.
func rendered(root string) bool {
	for _, k := range kinds {
		if _, err := os.Lstat(filepath.Join(root, k.classDir())); err == nil {
			return true
		}
	}
	return false
}
