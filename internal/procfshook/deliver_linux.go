// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package procfshook

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// procfsMagic is procfs's f_type: the target must be the container's own
// /proc/driver, never a directory an image put on another filesystem.
const procfsMagic = 0x9fa0

// targetRelPath is /proc/driver, relative to the container's rootfs.
const targetRelPath = "proc/driver"

// openat2 is the resolver. Tests replace it to prove that a kernel without
// openat2 skips the mount rather than resolving unsafely.
var openat2 = unix.Openat2

// deliver binds the staged /proc/driver over the container's own, read-only.
//
// The rootfs comes from an image, and the hook runs as root before
// pivot_root with the node's filesystem still visible, so a path walk that
// followed the image's symlinks could mount over a node path. The target is
// therefore resolved with openat2 under RESOLVE_IN_ROOT, which keeps every
// symlink and ".." inside the rootfs, and mounted through /proc/self/fd, so
// the mount names the inode already resolved and no second walk can race it.
// Fail open on delivery, fail closed on safety: whatever cannot be delivered
// safely is skipped, never delivered another way.
func deliver(st ociState, opts Options, waitUntil time.Time) (Outcome, string) {
	src, err := unix.Open(opts.Source, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("no staged %s: %v", opts.Source, err)
	}
	defer closeFD(src)

	staged := waitStaged(opts.Source, waitUntil)

	root, err := unix.Open(filepath.Join(st.Bundle, "rootfs"), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("open rootfs: %v", err)
	}
	defer closeFD(root)

	target, err := resolveProcDriver(root)
	if err != nil {
		return OutcomeSkipped, err.Error()
	}
	defer closeFD(target)

	if err := unix.Mount(fdPath(src), fdPath(target), "", unix.MS_BIND, ""); err != nil {
		return OutcomeSkipped, fmt.Sprintf("bind %s: %v", opts.Source, err)
	}
	if err := remountReadOnly(root, src); err != nil {
		// The target fd still names the directory under the new mount, so
		// detaching through it removes what this run added.
		if uerr := unix.Unmount(fdPath(target), unix.MNT_DETACH); uerr != nil {
			err = errors.Join(err, fmt.Errorf("undo bind: %w", uerr))
		}
		return OutcomeSkipped, err.Error()
	}
	if !staged {
		return OutcomeMounted, "GPUs not staged yet; they appear once the node agent stages them"
	}
	return OutcomeMounted, ""
}

// resolveProcDriver opens /proc/driver inside root without leaving it, and
// requires it to be on procfs.
func resolveProcDriver(root int) (int, error) {
	fd, err := openInRoot(root)
	if err != nil {
		return -1, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		closeFD(fd)
		return -1, fmt.Errorf("statfs /%s: %w", targetRelPath, err)
	}
	if fs.Type != procfsMagic {
		closeFD(fd)
		return -1, fmt.Errorf("refusing /%s: it resolves off procfs (type %#x)", targetRelPath, fs.Type)
	}
	return fd, nil
}

// remountReadOnly makes the new mount read-only, nosuid, nodev and noexec.
// A bind ignores those flags, so they take a remount, and the remount must
// land on the new mount: /proc/driver is resolved again, now crossing into
// it, and must be the source itself.
func remountReadOnly(root, src int) error {
	mounted, err := openInRoot(root)
	if err != nil {
		return err
	}
	defer closeFD(mounted)
	var got, want unix.Stat_t
	if err := unix.Fstat(mounted, &got); err != nil {
		return fmt.Errorf("stat mounted /%s: %w", targetRelPath, err)
	}
	if err := unix.Fstat(src, &want); err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	if got.Dev != want.Dev || got.Ino != want.Ino {
		return fmt.Errorf("/%s is not the bound source after the bind", targetRelPath)
	}
	flags := uintptr(unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	if err := unix.Mount("", fdPath(mounted), "", flags, ""); err != nil {
		return fmt.Errorf("remount /%s read-only: %w", targetRelPath, err)
	}
	// The container's mount namespace is its own; keep this mount out of
	// any peer group its root may belong to.
	if err := unix.Mount("", fdPath(mounted), "", unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make /%s private: %w", targetRelPath, err)
	}
	return nil
}

func openInRoot(root int) (int, error) {
	fd, err := openat2(root, targetRelPath, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if errors.Is(err, unix.ENOSYS) {
		return -1, errors.New("openat2 is unavailable on this kernel; not resolving unsafely")
	}
	if err != nil {
		return -1, fmt.Errorf("resolve /%s in the rootfs: %w", targetRelPath, err)
	}
	return fd, nil
}

func fdPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// closeFD closes an O_PATH descriptor. Closing one cannot lose data, so the
// error only matters for a leak, and the hook exits within seconds.
func closeFD(fd int) { _ = unix.Close(fd) }
