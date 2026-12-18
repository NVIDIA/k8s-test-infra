// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package mountview resolves paths as a container sees them through its bind
// mounts, following symlinks the way the kernel does in that container. A
// test uses it to check what a tree served at the kernel paths reads like
// from inside a container, where an absolute link resolves against the
// container's mounts rather than the node's directories.
package mountview

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// maxLinks is the kernel's limit on symlinks followed in one lookup.
const maxLinks = 40

// ErrLoop is ELOOP: the lookup followed more than maxLinks symlinks.
var ErrLoop = errors.New("too many levels of symbolic links")

// Mount binds Host, a directory on this machine, at Container, an absolute
// path in the view.
type Mount struct {
	Container string
	Host      string
}

// View is a container's mounts. A path no mount covers doesn't exist,
// except the directories above a mount point.
type View []Mount

// ReadFile reads the file at p, an absolute path in the view.
func (v View) ReadFile(p string) ([]byte, error) {
	host, err := v.Resolve(p)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(host)
}

// Resolve returns the path on this machine that p, an absolute path in the
// view, names once every symlink on the way is followed.
func (v View) Resolve(p string) (string, error) {
	cur, rest, links := "/", split(p), 0
	for len(rest) > 0 {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			cur = path.Dir(cur)
			continue
		}
		next := path.Join(cur, c)
		target, err := v.link(next)
		if err != nil {
			return "", err
		}
		if target == "" {
			cur = next
			continue
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "resolve", Path: p, Err: ErrLoop}
		}
		if path.IsAbs(target) {
			cur = "/"
		}
		rest = append(split(target), rest...)
	}
	host, ok := v.host(cur)
	if !ok {
		return "", &fs.PathError{Op: "resolve", Path: cur, Err: fs.ErrNotExist}
	}
	return host, nil
}

// link returns the target of p when it is a symlink, or "" when p is
// something else that exists.
func (v View) link(p string) (string, error) {
	host, ok := v.host(p)
	if !ok {
		if v.aboveMount(p) {
			return "", nil
		}
		return "", &fs.PathError{Op: "resolve", Path: p, Err: fs.ErrNotExist}
	}
	fi, err := os.Lstat(host)
	if err != nil {
		return "", &fs.PathError{Op: "resolve", Path: p, Err: err}
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return "", nil
	}
	return os.Readlink(host)
}

// host maps p to this machine through the deepest mount covering it.
func (v View) host(p string) (string, bool) {
	best := -1
	for i, m := range v {
		if (p == m.Container || strings.HasPrefix(p, m.Container+"/")) && (best < 0 || len(m.Container) > len(v[best].Container)) {
			best = i
		}
	}
	if best < 0 {
		return "", false
	}
	m := v[best]
	return filepath.Join(m.Host, filepath.FromSlash(strings.TrimPrefix(p, m.Container))), true
}

// aboveMount reports whether p is a directory a mount point sits below,
// such as /sys for a mount at /sys/devices.
func (v View) aboveMount(p string) bool {
	if p == "/" {
		return true
	}
	for _, m := range v {
		if strings.HasPrefix(m.Container, p+"/") {
			return true
		}
	}
	return false
}

func split(p string) []string {
	return strings.Split(filepath.ToSlash(p), "/")
}
