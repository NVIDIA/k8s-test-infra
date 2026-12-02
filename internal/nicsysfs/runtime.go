// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// runtimeOwned are the attributes that change at run time, as path patterns
// relative to an entry's directory. The renderer seeds each with its boot
// value and from then on leaves it to the run-time writer: the subnet manager
// (mock-ib) for LIDs, an address assignment for GIDs, later port state (M4,
// #1457) and counters (M6, #1465). This table is the whole contract; adding a
// run-time value is adding a row.
var runtimeOwned = map[Kind][]string{
	RDMA: {
		"ports/*/lid", "ports/*/sm_lid", "ports/*/sm_sl", "ports/*/lid_mask_count",
		"ports/*/gids/*", "ports/*/gid_attrs/types/*", "ports/*/gid_attrs/ndevs/*",
		"ports/*/counters/*", "ports/*/hw_counters/*",
	},
	Netdev: {
		"carrier_changes", "statistics/*",
	},
}

// RuntimeOwned reports whether rel, relative to an entry of kind k, is a
// run-time value.
func RuntimeOwned(k Kind, rel string) bool {
	for _, p := range runtimeOwned[k] {
		if ok, _ := filepath.Match(p, rel); ok {
			return true
		}
	}
	return false
}

// SeedsRelPath records the boot value the renderer last seeded into each
// runtime file, with the identity of its device, by its path relative to the
// overlay root. It is outside sys/, so nothing serves it, and on the host
// mount, so it outlives the agent.
const SeedsRelPath = "state/nicsysfs-seeds.json"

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

func saveSeeds(root string, s seeds) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return fsutil.Write(filepath.Join(root, SeedsRelPath), b, 0o644)
}

// mergeRuntime is a three-way merge of one runtime file: base is the record
// last seeded (known says there is one), record the one now, seed the boot
// value it holds, and the file holds whatever a run-time writer made of it. An
// unchanged record keeps the file; a changed one, or a file that doesn't exist
// yet, takes the new boot value, because the declaration changed what the
// device boots with.
func mergeRuntime(full, base string, known bool, record, seed string) error {
	cur, err := os.ReadFile(full)
	switch {
	case err == nil && known && base == record:
		return nil
	case err == nil && string(cur) == seed+"\n":
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return writeInPlace(full, seed+"\n")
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
// rename: the tree is served to running consumers through mounts that hold
// its inodes, and a rename would leave them reading the old file.
func WriteRuntime(root string, k Kind, name, rel, value string) error {
	if !RuntimeOwned(k, rel) {
		return fmt.Errorf("%s/%s: not a run-time value", name, rel)
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(root, k.classDir(), name))
	if err != nil {
		return fmt.Errorf("%s: %w", name, ErrNotRendered)
	}
	full := filepath.Join(dir, rel)
	if fi, err := os.Lstat(full); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s/%s: %w", name, rel, ErrNotRendered)
	}
	return writeInPlace(full, strings.TrimSuffix(value, "\n")+"\n")
}

// ReadRuntime reads a rendered file of an RDMA device or netdev, relative to
// its directory, without its trailing newline.
func ReadRuntime(root string, k Kind, name, rel string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, k.classDir(), name, rel))
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// writeInPlace replaces full's contents with one write to the existing
// inode, creating it when it doesn't exist.
func writeInPlace(full, contents string) error {
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(contents)
	return errors.Join(err, f.Close())
}
