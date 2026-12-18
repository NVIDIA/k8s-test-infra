// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/installid"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// runtimeOwned are the attributes that change at run time, as path patterns
// relative to an entry's directory. The renderer seeds each with its boot
// value and from then on leaves it to the run-time writer: the subnet manager
// (mock-ib) for LIDs, an address assignment for GIDs, and the NIC fault
// applier for a port's state and its interface's link. This table is the
// whole contract; adding a run-time value is adding a row.
var runtimeOwned = map[Kind][]string{
	RDMA: {
		"ports/*/state", "ports/*/phys_state",
		"ports/*/lid", "ports/*/sm_lid", "ports/*/sm_sl", "ports/*/lid_mask_count",
		"ports/*/gids/*", "ports/*/gid_attrs/types/*", "ports/*/gid_attrs/ndevs/*",
		"ports/*/counters/*", "ports/*/hw_counters/*",
	},
	Netdev: {
		"operstate", "carrier", "carrier_changes", "statistics/*",
	},
}

// fixedSize are the run-time values a reader parses as a number, as the
// kernel's "<n>: <NAME>" port state, or as an interface's operstate word:
// written in place, a value of another length needs a write and a truncate,
// and a reader between the two reads a mix of both values, such as
// "7\n345\n" between "12345\n" and "7\n". Each of these files is kept at
// FixedSize bytes instead, the value padded with spaces after its newline,
// so every change is one write of the same length and a reader sees the old
// value or the new one. Readers of these files trim whitespace (sysfs
// parsers do, as do rdma-core, which cuts at the last newline, and
// NVSentinel's NIC monitor). Values that name things, such as a GID's
// netdev, are left exact: rdma-core strips only a trailing newline there.
var fixedSize = map[Kind][]string{
	RDMA:   {"ports/*/state", "ports/*/phys_state", "ports/*/counters/*", "ports/*/hw_counters/*"},
	Netdev: {"operstate", "carrier", "carrier_changes", "statistics/*"},
}

// FixedSize is the size of a file fixedSize names. The longest value, a
// 64-bit counter, is 21 bytes with its newline.
const FixedSize = 32

func matches(patterns []string, rel string) bool {
	for _, p := range patterns {
		if ok, _ := filepath.Match(p, rel); ok {
			return true
		}
	}
	return false
}

// isFixedSize reports whether fixedSize names rel, relative to an entry of
// kind k.
func isFixedSize(k Kind, rel string) bool {
	return matches(fixedSize[k], rel)
}

// runtimeContents is the file contents of a run-time value, padded to
// FixedSize where fixedSize names the file.
func runtimeContents(k Kind, rel, value string) string {
	return pad(isFixedSize(k, rel), strings.TrimSuffix(value, "\n")+"\n")
}

// pad pads contents, a value and its newline, to FixedSize when fixed and
// the value fits; otherwise contents are returned as they are.
func pad(fixed bool, contents string) string {
	if !fixed || len(contents) >= FixedSize {
		return contents
	}
	return contents + strings.Repeat(" ", FixedSize-len(contents))
}

// repad is contents an earlier writer left, padded to FixedSize when fixed:
// an agent before fixed-size files wrote values unpadded.
func repad(fixed bool, contents string) string {
	if !fixed {
		return contents
	}
	return pad(true, runtimeValue(contents)+"\n")
}

// runtimeValue is the value a run-time file's contents hold.
func runtimeValue(contents string) string {
	return strings.TrimRight(contents, " \n")
}

// RuntimeOwned reports whether rel, relative to an entry of kind k, is a
// run-time value.
func RuntimeOwned(k Kind, rel string) bool {
	return matches(runtimeOwned[k], rel)
}

// SeedsRelPath records the boot value the renderer last seeded into each
// runtime file, with the identity of its device, by its path relative to the
// overlay root. It is outside sys/, so nothing serves it, and on the host
// mount, so it outlives the agent.
const SeedsRelPath = "state/nicsysfs-seeds.json"

// KeptRelPath holds, by path relative to the overlay root, each runtime
// file's value when Retract or Clear took its entry, where a writer had
// changed it from its seed: the next Render gives it back to a device that is still the same,
// so an agent restart keeps runtime values as a re-render does. Render drops
// each value once it has placed the value's entry.
const KeptRelPath = "state/nicsysfs-kept.json"

// seeds is the boot value last seeded into each runtime file.
type seeds map[string]string

func loadSeeds(root string) seeds {
	b, err := os.ReadFile(filepath.Join(root, SeedsRelPath))
	if err != nil {
		return seeds{}
	}
	var s seeds
	if json.Unmarshal(b, &s) != nil || s == nil {
		// Unreadable: every runtime file starts again from its boot value,
		// which is what a node that never rendered would show.
		return seeds{}
	}
	return s
}

// keep records in KeptRelPath every runtime file of base in an entry about to
// go (going) whose value differs from its seed, before Retract removes the
// entry. A value kept earlier for a file that isn't rendered now, or that
// isn't going, stays kept.
func keep(root string, base seeds, going func(rel string) bool) error {
	prev, kept := loadKept(root), seeds{}
	for rel, record := range base {
		if !going(rel) {
			if v := prev[rel]; v != "" {
				kept[rel] = v
			}
			continue
		}
		_, seed, _ := strings.Cut(record, "\x1f")
		cur, err := os.ReadFile(filepath.Join(root, rel))
		switch {
		case err == nil && runtimeValue(string(cur)) != seed:
			kept[rel] = string(cur)
		case err != nil && prev[rel] != "":
			kept[rel] = prev[rel]
		}
	}
	if maps.Equal(prev, kept) {
		return nil
	}
	return saveKept(root, kept)
}

// saveKept writes the kept values, or removes the record when there are none.
// It leaves the record alone once the node belongs to another install: an
// agent shutting down after an uninstall would otherwise bring back the
// values the next install's agent dropped (installid.Foreign).
func saveKept(root string, kept seeds) error {
	path := filepath.Join(root, KeptRelPath)
	if other, ok := installid.Foreign(root); ok {
		zap.L().Info("kept run-time values not written: the node belongs to another install",
			zap.String("install", other), zap.String("own", installid.Own()), zap.String("path", path))
		return nil
	}
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return fsutil.Write(path, b, 0o644)
}

// loadKept is the record keep wrote; empty when there is none.
func loadKept(root string) seeds {
	b, err := os.ReadFile(filepath.Join(root, KeptRelPath))
	if err != nil {
		return seeds{}
	}
	var k seeds
	if json.Unmarshal(b, &k) != nil || k == nil {
		return seeds{}
	}
	return k
}

func saveSeeds(root string, s seeds) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return fsutil.Write(filepath.Join(root, SeedsRelPath), b, 0o644)
}

// mergeRuntime is a three-way merge of one runtime file: base is the record
// last seeded (known says there is one), record the one now, seed the file
// contents of the boot value it holds, fixed whether fixedSize names the
// file, and the file holds whatever a run-time writer made of it. An
// unchanged record keeps the file; a changed one, or a file that doesn't exist
// yet, takes the new boot value, because the declaration changed what the
// device boots with. A file Clear took comes back with its kept value, if it
// has one, while the record is unchanged.
func mergeRuntime(full, base string, known bool, record, seed, kept string, fixed bool) error {
	same := known && base == record
	cur, err := os.ReadFile(full)
	switch {
	case err == nil && same:
		return repadInPlace(full, string(cur), fixed)
	case err == nil && string(cur) == seed:
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if err != nil && same && kept != "" {
		return writeInPlace(full, repad(fixed, kept))
	}
	return writeInPlace(full, seed)
}

// repadInPlace pads full, which holds cur, once, so its next change is a
// write of the same size; it writes nothing when cur is already padded.
func repadInPlace(full, cur string, fixed bool) error {
	if padded := repad(fixed, cur); padded != cur {
		return writeInPlace(full, padded)
	}
	return nil
}

// ErrNotRendered is returned by WriteRuntime for a device, netdev or file the
// renderer hasn't rendered.
var ErrNotRendered = errors.New("not rendered")

// WriteRuntime replaces a run-time value of a rendered RDMA device or netdev,
// such as a port's LID: name is the entry's class name, rel the file relative
// to its directory, one RuntimeOwned names. The file must exist: a writer
// never creates entries, so it can't bring back one the renderer pruned.
//
// The file is rewritten in place with a single write, never swapped in by
// rename: the tree is served to running consumers through an overlay that
// keeps the inodes it looked up, and a rename would leave them reading the
// old file. A file fixedSize names keeps its size, so a reader never sees
// part of one value and part of another; a value that doesn't fit, FixedSize
// bytes or more, is an error.
func WriteRuntime(root string, k Kind, name, rel, value string) error {
	_, full, err := runtimeFile(root, k, name, rel)
	if err != nil {
		return err
	}
	if v := strings.TrimSuffix(value, "\n"); isFixedSize(k, rel) && len(v) >= FixedSize {
		return fmt.Errorf("%s/%s: %q and its newline don't fit the file's %d bytes", name, rel, v, FixedSize)
	}
	return writeInPlace(full, runtimeContents(k, rel, value))
}

// WriteServed is WriteRuntime for a value running consumers must see now,
// such as a port that went down. Consumers of the merged /sys read the copy
// of the tree in Mokka's sysfs layer (package syslayer), which the agent
// otherwise refreshes only when it applies a reconcile, so WriteServed makes
// the same in-place write there. A file the layer doesn't hold yet gets the
// value with the agent's next copy. Each file is written only when it holds
// another value, so an unchanged value never touches a reader's file.
func WriteServed(root string, k Kind, name, rel, value string) error {
	rendered, full, err := runtimeFile(root, k, name, rel)
	if err != nil {
		return err
	}
	contents := runtimeContents(k, rel, value)
	if err := writeIfChanged(full, contents); err != nil {
		return err
	}
	served, ok := syslayer.ServedPath(root, rendered)
	if !ok {
		return nil
	}
	if fi, err := os.Lstat(served); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	return writeIfChanged(served, contents)
}

// runtimeFile is a rendered run-time file of an entry, relative to root and
// in full.
func runtimeFile(root string, k Kind, name, rel string) (rendered, full string, err error) {
	if !RuntimeOwned(k, rel) {
		return "", "", fmt.Errorf("%s/%s: not a run-time value", name, rel)
	}
	dir, err := entryDir(root, k, name)
	if err != nil {
		return "", "", err
	}
	rendered = filepath.Join(dir, rel)
	full = filepath.Join(root, rendered)
	if fi, err := os.Lstat(full); err != nil || !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s/%s: %w", name, rel, ErrNotRendered)
	}
	return rendered, full, nil
}

// entryDir is the directory of the rendered entry of kind k named name,
// relative to root: where its class link points, or the class entry itself
// where it is a directory.
func entryDir(root string, k Kind, name string) (string, error) {
	if name == "" || name != filepath.Base(name) || name == ".." {
		return "", fmt.Errorf("%q: %w", name, ErrNotRendered)
	}
	link := filepath.Join(k.classDir(), name)
	fi, err := os.Lstat(filepath.Join(root, link))
	switch {
	case err != nil:
		return "", fmt.Errorf("%s: %w", name, ErrNotRendered)
	case fi.IsDir():
		return link, nil
	}
	target, err := os.Readlink(filepath.Join(root, link))
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, ErrNotRendered)
	}
	dir := filepath.Clean(filepath.Join(filepath.Dir(link), target))
	if filepath.IsAbs(dir) || dir == ".." || strings.HasPrefix(dir, "../") {
		return "", fmt.Errorf("%s: class link to %s, outside the tree: %w", name, target, ErrNotRendered)
	}
	return dir, nil
}

// BootValues are the boot values the renderer last seeded into the run-time
// files: what a run-time writer restores once the value it set no longer
// holds, such as a port whose fault cleared.
type BootValues struct {
	root  string
	seeds seeds
}

// LoadBootValues reads the renderer's record of seeded values below root. A
// record that can't be read has no values.
func LoadBootValues(root string) BootValues {
	return BootValues{root: root, seeds: loadSeeds(root)}
}

// Value is the boot value of a rendered run-time file of an entry, without
// its newline or padding; ok is false for a file the renderer hasn't seeded.
func (b BootValues) Value(k Kind, name, rel string) (value string, ok bool) {
	dir, err := entryDir(b.root, k, name)
	if err != nil {
		return "", false
	}
	record, ok := b.seeds[filepath.Join(dir, rel)]
	if !ok {
		return "", false
	}
	_, seed, ok := strings.Cut(record, "\x1f")
	return seed, ok
}

// ReadRuntime reads a rendered file of an RDMA device or netdev, relative to
// its directory, without its trailing newline and padding.
func ReadRuntime(root string, k Kind, name, rel string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, k.classDir(), name, rel))
	if err != nil {
		return "", err
	}
	return runtimeValue(string(b)), nil
}

// writeInPlace replaces full's contents with one write to the existing
// inode, creating it when it doesn't exist. It writes before it shortens the
// file, so a reader never finds it empty.
func writeInPlace(full, contents string) error {
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteAt([]byte(contents), 0)
	if err == nil {
		err = f.Truncate(int64(len(contents)))
	}
	return errors.Join(err, f.Close())
}
