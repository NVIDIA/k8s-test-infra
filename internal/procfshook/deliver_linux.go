// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package procfshook

import (
	"errors"
	"fmt"
	"os"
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

// deliver mounts the staged /proc/driver over the container's own,
// read-only.
//
// The rootfs comes from an image, and the hook runs as root before
// pivot_root with the node's filesystem still visible, so a path walk that
// followed the image's symlinks could mount over a node path. The target is
// therefore resolved with openat2 under RESOLVE_IN_ROOT, which keeps every
// symlink and ".." inside the rootfs, and the mount is attached to that
// descriptor, so the mount lands on the inode already resolved and no second
// walk can race it.
//
// The mount is prepared detached, already read-only, and attached in one
// step, so no deadline can leave a writable bind in the container. That takes
// the mount API of Linux 5.12 (mount_setattr); an older kernel gets a skip.
// Fail open on delivery, fail closed on safety: whatever cannot be delivered
// safely is skipped, never delivered another way.
//
// gate settles the run against the watchdog: once the deadline has passed,
// the mount is no longer attached.
func deliver(st ociState, opts Options, waitUntil time.Time, gate *settle) (Outcome, string) {
	src, err := unix.Open(opts.Source, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("no staged %s: %v", opts.Source, err)
	}
	defer closeFD(src)

	staged := waitStaged(opts.Source, waitUntil)

	rootfs, err := rootfsPath(st.Bundle)
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("open rootfs: %v", err)
	}
	root, err := unix.Open(rootfs, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("open rootfs: %v", err)
	}
	defer closeFD(root)

	target, err := resolveProcDriver(root)
	if err != nil {
		return OutcomeSkipped, err.Error()
	}
	defer closeFD(target)

	tree, err := readOnlyTree(src)
	if err != nil {
		return OutcomeSkipped, err.Error()
	}
	defer closeFD(tree)
	attached, err := gate.attach(func() error {
		return moveMount(tree, "", target, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
	})
	if !attached {
		return OutcomeTimedOut, "gave up before attaching the mount"
	}
	if err != nil {
		return OutcomeSkipped, fmt.Sprintf("attach the read-only mount at /%s: %v", targetRelPath, err)
	}
	if !staged {
		return OutcomeMounted, "GPUs not staged yet; they appear once the node agent stages them"
	}
	return OutcomeMounted, ""
}

// Mount API seams. Tests replace mountSetattr to prove that a kernel without
// it skips the container rather than mounting writable.
var (
	openTree     = unix.OpenTree
	mountSetattr = unix.MountSetattr
	moveMount    = unix.MoveMount
)

// readOnlyTree returns a detached copy of src's mount at src, read-only,
// nosuid, nodev, noexec and private, ready to attach.
func readOnlyTree(src int) (int, error) {
	tree, err := openTree(src, "", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_EMPTY_PATH)
	if err != nil {
		return -1, mountAPIError("clone the staged tree", err)
	}
	attr := &unix.MountAttr{
		Attr_set:    unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC,
		Propagation: unix.MS_PRIVATE,
	}
	if err := mountSetattr(tree, "", unix.AT_EMPTY_PATH, attr); err != nil {
		closeFD(tree)
		return -1, mountAPIError("make the staged tree read-only", err)
	}
	return tree, nil
}

func mountAPIError(step string, err error) error {
	if errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("%s: the mount API of Linux 5.12 is unavailable on this kernel; not mounting writable", step)
	}
	return fmt.Errorf("%s: %w", step, err)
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

// attach runs fn, which attaches the mount, unless the run timed out first,
// and reports whether it ran. It holds the lock through fn, so the watchdog
// cannot report a timeout for a container that then gets the mount: a run
// reported as timed out has attached nothing.
func (s *settle) attach(fn func() error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled {
		return false, nil
	}
	s.settled = true
	return true, fn()
}

// waitStaged waits until the agent has staged the GPUs below source, or
// until. A container created while the agent restages them would otherwise
// start without; binding the directory anyway still shows them once staged.
func waitStaged(source string, until time.Time) bool {
	for {
		if _, err := os.Stat(filepath.Join(source, StagedEntry)); err == nil {
			return true
		}
		if !time.Now().Before(until) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}
