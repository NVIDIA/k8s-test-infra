// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package rdmadev numbers the RDMA device files the node agent stages for
// the simulated RDMA devices, /dev/infiniband/uverbsN, umadN, issmN and
// rdma_cm, and makes them.
//
// The kernel numbers them on major 231 (uverbsN 231:192+N, umadN 231:N,
// issmN 231:64+N) and rdma_cm on the misc major 10 with a dynamic minor. A
// node with its own RDMA device, such as a cloud VM with a Mellanox VF, has
// those numbers in use, so a simulated device file with the same number
// would open the node's device in a pod that requested a simulated one.
// The files take Major instead, from the range Linux reserves for local and
// experimental use, which no in-tree driver registers and the kernel never
// hands out dynamically. A file whose number no driver owns fails open with
// ENXIO. The minors keep the kernel's layout, so a file's number still says
// what it is, and rdma_cm takes a minor that layout leaves free.
package rdmadev

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Major is the character major of every simulated RDMA device file: the
// first of 120-127, which Documentation/admin-guide/devices.txt reserves
// for local and experimental use. The kernel allocates dynamic majors from
// 234-254 and 384-511 only, so it never hands this one out; a node whose
// kernel lists it in /proc/devices gets no device files (see InUse).
const Major = 120

// The kernel's minor bases on major 231, kept on Major.
const (
	umadBase  = 0
	issmBase  = 64
	verbsBase = 192
	// MaxMADPorts is how many umad and issm files the layout has room for:
	// 64 each, as the kernel's fixed minors.
	MaxMADPorts = 64
	// rdmaCMMinor sits between issm and uverbs, which the layout leaves free.
	rdmaCMMinor = 128
	// placeholderMinor is the next free minor after rdma_cm.
	placeholderMinor = 129
)

// Number is a character device's major and minor.
type Number struct {
	Major, Minor uint32
}

// String is the number as sysfs' dev files and ls -l write it, "major:minor".
func (n Number) String() string { return fmt.Sprintf("%d:%d", n.Major, n.Minor) }

// Verbs is the number of uverbsN.
func Verbs(n int) Number { return Number{Major, verbsBase + uint32(n)} } //nolint:gosec // n is a device index

// UMAD is the number of umadN, false for an n the layout has no room for.
func UMAD(n int) (Number, bool) { return mad(umadBase, n) }

// ISSM is the number of issmN, false for an n the layout has no room for.
func ISSM(n int) (Number, bool) { return mad(issmBase, n) }

func mad(base uint32, n int) (Number, bool) {
	if n < 0 || n >= MaxMADPorts {
		return Number{}, false
	}
	return Number{Major, base + uint32(n)}, true
}

// RDMACM is the number of rdma_cm.
var RDMACM = Number{Major, rdmaCMMinor}

// Placeholder is the number of every placeholder: a file that stands in
// for one of the node's own RDMA device files the simulation lacks, so a
// privileged container's runtime finds the name taken (see package
// internal/nri/inject). No simulated file uses it and no class entry names
// it, and, like the others, opening it gives ENXIO (EACCES on a nodev
// mount).
var Placeholder = Number{Major, placeholderMinor}

// PlaceholderMode is a placeholder's mode.
const PlaceholderMode os.FileMode = 0o600

// InUse reports whether the kernel whose /proc/devices is procDevices has a
// character driver on major: then a simulated device file could open it.
func InUse(procDevices []byte, major uint32) bool {
	inChar := false
	sc := bufio.NewScanner(bytes.NewReader(procDevices))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "Character devices:":
			inChar = true
		case line == "" || strings.HasSuffix(line, ":"):
			inChar = false
		case inChar:
			field, _, _ := strings.Cut(line, " ")
			if m, err := strconv.ParseUint(field, 10, 32); err == nil && uint32(m) == major {
				return true
			}
		}
	}
	return false
}

// Mknod makes path a character device with number n and mode's permission
// bits, which the umask doesn't touch.
func Mknod(path string, n Number, mode os.FileMode) error {
	if err := unix.Mknod(path, unix.S_IFCHR|uint32(mode.Perm()), int(unix.Mkdev(n.Major, n.Minor))); err != nil { //nolint:gosec // a device number fits an int
		return &os.PathError{Op: "mknod", Path: path, Err: err}
	}
	return os.Chmod(path, mode.Perm())
}

// IsNode reports whether path is a character device with number n and
// mode's permission bits.
func IsNode(path string, n Number, mode os.FileMode) bool {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false
	}
	dev := uint64(st.Rdev) //nolint:gosec,unconvert // Rdev is int32 on darwin
	return st.Mode&unix.S_IFMT == unix.S_IFCHR &&
		os.FileMode(st.Mode).Perm() == mode.Perm() &&
		unix.Major(dev) == n.Major && unix.Minor(dev) == n.Minor
}
