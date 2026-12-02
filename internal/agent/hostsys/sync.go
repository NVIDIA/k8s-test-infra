// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostsys

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// syncTree makes dst match src, changing what already exists in place. A
// running consumer's overlay keeps serving the old content of a lower entry
// that was deleted and created again, so a file is rewritten through its
// existing inode with a single write, never replaced by rename; an entry is
// removed only when src no longer has it, or has it as another kind. keep
// filters src's top-level entries; dst's top-level entries it rejects are
// left alone.
func syncTree(src, dst string, keep func(name string) bool) error {
	entries, err := os.ReadDir(src)
	if errors.Is(err, fs.ErrNotExist) {
		entries = nil
	} else if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	want := make(map[string]bool, len(entries))
	var errs []error
	for _, e := range entries {
		if !keep(e.Name()) {
			continue
		}
		want[e.Name()] = true
		if err := syncEntry(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, prune(dst, func(name string) bool { return want[name] || !keep(name) }))
	return errors.Join(errs...)
}

func syncEntry(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	exists, err := sameKind(dst, info.Mode().Type())
	if err != nil {
		return err
	}

	switch {
	case info.IsDir():
		if !exists {
			if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
				return err
			}
		}
		return syncTree(src, dst, func(string) bool { return true })
	case info.Mode()&fs.ModeSymlink != 0:
		return syncLink(src, dst)
	case info.Mode().IsRegular():
		return syncFile(src, dst, info.Mode().Perm())
	default:
		return nil // the renderer writes no special files
	}
}

func syncLink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	return ensureSymlink(target, dst)
}

func syncFile(src, dst string, perm os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeInPlace(dst, data, perm)
}

// sameKind reports whether path exists as an entry of kind, removing it
// first when it exists as another kind.
func sameKind(path string, kind fs.FileMode) (bool, error) {
	current, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case current.Mode().Type() == kind:
		return true, nil
	default:
		return false, os.RemoveAll(path)
	}
}

// writeInPlace changes path's content through its existing inode with a
// single write, and does nothing when the content is already right. The
// write goes over the old bytes, and only then is a longer old file cut to
// the new length, so a reader never finds the file empty: a value of the same
// length, such as a PCI attribute, changes in one step.
func writeInPlace(path string, data []byte, perm os.FileMode) error {
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, data) {
		return chmod(path, perm)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil && len(old) > len(data) {
		werr = f.Truncate(int64(len(data)))
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return chmod(path, perm)
}

func chmod(path string, perm os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() == perm {
		return err
	}
	return os.Chmod(path, perm)
}

// ensureSymlink points path at target. A link cannot change in place, so a
// link with another target is removed and created again; running consumers
// may keep the old target until they restart.
func ensureSymlink(target, path string) error {
	if old, err := os.Readlink(path); err == nil {
		if old == target {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return os.Symlink(target, path)
}

// prune removes every entry of dir that keep rejects.
func prune(dir string, keep func(name string) bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	var errs []error
	for _, e := range entries {
		if keep(e.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
