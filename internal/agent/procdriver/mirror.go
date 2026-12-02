// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procdriver

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
)

// mirror copies the node's /proc/driver entries into dst, beside the
// simulated nvidia/, which it never touches: on a node with a real NVIDIA
// driver the simulated GPUs still win. Entries the node no longer has are
// pruned. A copy is a snapshot taken on each pass, the pattern kmod.Render
// uses for /sys/module; the entries it covers, such as rtc, are small text.
func mirror(src, dst string) error {
	entries, err := os.ReadDir(src)
	if errors.Is(err, os.ErrNotExist) {
		entries = nil
	} else if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keep := make(map[string]bool, len(entries))
	var errs []error
	for _, e := range entries {
		if e.Name() == procfshook.StagedEntry {
			continue
		}
		keep[e.Name()] = true
		if err := copyEntry(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), 1); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, pruneMirror(dst, keep))
	return errors.Join(errs...)
}

// pruneMirror removes every mirrored entry of dst that keep rejects; nil
// keeps none. nvidia/ is gpudriver's and always stays.
func pruneMirror(dst string, keep map[string]bool) error {
	return fsutil.PruneDir(dst, func(name string) bool {
		return name == procfshook.StagedEntry || keep[name]
	})
}

func copyEntry(src, dst string, depth int) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.IsDir():
		if depth > maxMirrorDepth {
			return nil
		}
		return copyDir(src, dst, info.Mode().Perm(), depth)
	case info.Mode().IsRegular():
		// procfs reports size 0, so read up to the limit rather than stat.
		data, err := readLimited(src)
		if err != nil {
			return err
		}
		// A file in place of an earlier pass's directory, or the reverse,
		// is replaced whole.
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		return fsutil.Write(dst, data, info.Mode().Perm())
	default:
		// Links and special files: /proc/driver has none on the kernels
		// Mokka runs on, and a link could point anywhere on the node.
		return nil
	}
}

func copyDir(src, dst string, perm os.FileMode, depth int) error {
	if info, err := os.Lstat(dst); err == nil && !info.IsDir() {
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dst, perm); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	keep := make(map[string]bool, len(entries))
	var errs []error
	for _, e := range entries {
		keep[e.Name()] = true
		if err := copyEntry(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), depth+1); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, fsutil.PruneDir(dst, func(name string) bool { return keep[name] }))
	return errors.Join(errs...)
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only; a close error loses nothing
	data, err := io.ReadAll(io.LimitReader(f, maxMirrorFile))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}
