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
)

// NICClassDirs are the RDMA stack's device-class directories, below the
// overlay root, on a node whose RDMA devices come from its NIC slots. The
// devices themselves, and sys/class/infiniband, are the NIC renderer's.
var NICClassDirs = []string{"sys/class/infiniband_mad", "sys/class/infiniband_verbs", "dev/infiniband"}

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

// RenderNICClasses brings the device-class files under root onto devices:
//
//	sys/class/infiniband_mad/    abi_version, umadN/{ibdev,port} per port, issmN per InfiniBand port
//	sys/class/infiniband_verbs/  abi_version, uverbsN/{ibdev,abi_version,dev} per device
//	dev/infiniband/              umadN issmN uverbsN, empty placeholders
//
// Anything else in NICClassDirs is removed. No devices clears them.
func RenderNICClasses(root string, devices []ClassDevice) error {
	if len(devices) == 0 {
		return ClearNICClasses(root)
	}
	want := map[string]string{
		"sys/class/infiniband_mad/abi_version":   "5\n",
		"sys/class/infiniband_verbs/abi_version": "6\n",
	}
	umad, issm := 0, 0
	for i, d := range devices {
		verbs := "sys/class/infiniband_verbs/uverbs" + strconv.Itoa(i)
		want[verbs+"/ibdev"] = d.Name + "\n"
		want[verbs+"/abi_version"] = "1\n"
		// libibverbs reads major:minor from dev.
		want[verbs+"/dev"] = fmt.Sprintf("231:%d\n", 192+i)
		want["dev/infiniband/uverbs"+strconv.Itoa(i)] = ""
		for _, p := range d.Ports {
			mad := fmt.Sprintf("sys/class/infiniband_mad/umad%d", umad)
			want[mad+"/ibdev"] = d.Name + "\n"
			want[mad+"/port"] = strconv.Itoa(p.Number) + "\n"
			want[fmt.Sprintf("dev/infiniband/umad%d", umad)] = ""
			umad++
			if p.InfiniBand {
				sm := fmt.Sprintf("sys/class/infiniband_mad/issm%d", issm)
				want[sm+"/ibdev"] = d.Name + "\n"
				want[sm+"/port"] = strconv.Itoa(p.Number) + "\n"
				want[fmt.Sprintf("dev/infiniband/issm%d", issm)] = ""
				issm++
			}
		}
	}
	var errs []error
	for rel, value := range want {
		errs = append(errs, writeIfDifferent(filepath.Join(root, rel), value))
	}
	for _, dir := range NICClassDirs {
		errs = append(errs, pruneUnwanted(root, dir, want))
	}
	return errors.Join(errs...)
}

// ClearNICClasses removes NICClassDirs from root.
func ClearNICClasses(root string) error {
	var errs []error
	for _, dir := range NICClassDirs {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// writeIfDifferent writes value to full in place, leaving a file that
// already holds it alone.
func writeIfDifferent(full, value string) error {
	if cur, err := os.ReadFile(full); err == nil && string(cur) == value {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(value), 0o644)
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
