// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// NICClassDirs are the RDMA stack's device-class directories, below the
// overlay root, on a node whose RDMA devices come from its NIC slots. The
// devices themselves, sys/class/infiniband and sys/class/infiniband_verbs are
// the NIC renderer's (nicsysfs), which places each verbs device on its NIC's
// PCI function as the kernel does.
var NICClassDirs = []string{madClassDir, "dev/infiniband"}

// madClassDir is ib_umad's class directory.
const madClassDir = "sys/class/infiniband_mad"

// ClassDevice is one RDMA device as the device classes name it.
type ClassDevice struct {
	Name  string
	Ports []ClassPort
}

// ClassPort is one port of a ClassDevice.
type ClassPort struct {
	Number     int
	InfiniBand bool
}

// UMAD is what ib_umad shows of the RDMA devices.
type UMAD struct {
	// Loaded says whether ib_umad loads: without it there is no
	// infiniband_mad class and no umad or issm device files.
	Loaded bool
	// Mode is the file mode udev gives the umad and issm device files.
	Mode os.FileMode
}

// RenderNICClasses brings the device-class files under root onto devices:
//
//	sys/class/infiniband_mad/    abi_version, umadN/{ibdev,port} per port, issmN per InfiniBand port
//	dev/infiniband/              umadN issmN uverbsN, empty placeholders
//
// uverbsN is the verbs device the NIC renderer numbers N: devices are in the
// same order.
//
// The infiniband_mad class and the umad and issm files exist only when
// umad.Loaded, the files with umad.Mode. Anything else in NICClassDirs is
// removed. No devices clears them.
func RenderNICClasses(root string, devices []ClassDevice, umad UMAD) error {
	if len(devices) == 0 {
		return ClearNICClasses(root)
	}
	want, modes := classFiles(devices, umad)
	var errs []error
	for rel, value := range want {
		mode, ok := modes[rel]
		if !ok {
			mode = 0o644
		}
		errs = append(errs, writeIfDifferent(filepath.Join(root, rel), value, mode))
	}
	for _, dir := range NICClassDirs {
		errs = append(errs, pruneUnwanted(root, dir, want))
	}
	if !umad.Loaded {
		// The class itself goes with the module.
		errs = append(errs, os.RemoveAll(filepath.Join(root, madClassDir)))
	}
	return errors.Join(errs...)
}

// classFiles are the class files of devices, with each file's value, and the
// mode of those that don't take 0644.
func classFiles(devices []ClassDevice, umad UMAD) (map[string]string, map[string]os.FileMode) {
	want := map[string]string{}
	if umad.Loaded {
		want["sys/class/infiniband_mad/abi_version"] = "5\n"
	}
	modes := map[string]os.FileMode{}
	nUMAD, nISSM := 0, 0
	for i, d := range devices {
		want["dev/infiniband/uverbs"+strconv.Itoa(i)] = ""
		if !umad.Loaded {
			continue
		}
		for _, p := range d.Ports {
			madPort(want, modes, "umad", nUMAD, d.Name, p.Number, umad.Mode)
			nUMAD++
			if p.InfiniBand {
				madPort(want, modes, "issm", nISSM, d.Name, p.Number, umad.Mode)
				nISSM++
			}
		}
	}
	return want, modes
}

// madPort adds the ib_umad files of one port: kind is umad or issm, n its
// index.
func madPort(want map[string]string, modes map[string]os.FileMode, kind string, n int, dev string, port int, mode os.FileMode) {
	class := fmt.Sprintf("%s/%s%d", madClassDir, kind, n)
	want[class+"/ibdev"] = dev + "\n"
	want[class+"/port"] = strconv.Itoa(port) + "\n"
	node := fmt.Sprintf("dev/infiniband/%s%d", kind, n)
	want[node] = ""
	modes[node] = mode
}

// ClearNICClasses removes NICClassDirs from root, and dev too once nothing
// else is in it, so root holds no dev a node that never rendered them lacks.
func ClearNICClasses(root string) error {
	var errs []error
	for _, dir := range NICClassDirs {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(filepath.Join(root, "dev")); err != nil &&
		!os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// writeIfDifferent writes value to full in place with mode, leaving a file
// that already holds both alone.
func writeIfDifferent(full, value string, mode os.FileMode) error {
	if cur, err := os.ReadFile(full); err == nil && string(cur) == value {
		return chmodIfDifferent(full, mode)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(full, []byte(value), mode); err != nil {
		return err
	}
	// WriteFile's mode is masked by the umask and kept on an existing file.
	return chmodIfDifferent(full, mode)
}

func chmodIfDifferent(full string, mode os.FileMode) error {
	if fi, err := os.Stat(full); err == nil && fi.Mode().Perm() == mode.Perm() {
		return nil
	}
	return os.Chmod(full, mode)
}

// pruneUnwanted removes every entry below root/dir that want doesn't name, or
// lead to.
func pruneUnwanted(root, dir string, want map[string]string) error {
	var doomed []string
	err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == dir {
			return nil
		}
		if _, ok := want[rel]; ok {
			return nil
		}
		if d.IsDir() {
			for w := range want {
				if strings.HasPrefix(w, rel+"/") {
					return nil
				}
			}
			doomed = append(doomed, p)
			return filepath.SkipDir
		}
		doomed = append(doomed, p)
		return nil
	})
	errs := make([]error, 0, len(doomed)+1)
	errs = append(errs, err)
	for _, p := range doomed {
		errs = append(errs, os.RemoveAll(p))
	}
	return errors.Join(errs...)
}

// LID is the LID the mock subnet manager gives InfiniBand port idx of count
// on the node: the same one the legacy tree renders for its HCA idx.
func LID(nodeName string, idx, count int) uint16 {
	return uint16(hcaLID(nodeID(nodeName), idx, count)) //nolint:gosec // hcaLID stays inside the unicast range
}
