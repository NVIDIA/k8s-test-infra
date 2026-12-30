// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package fakehost writes a node /sys with ConnectX NICs of its own, for
// tests of host NICs that fill NIC slots. The tree has what Mokka and its
// consumers read: the lookup links in bus/pci/devices, each function's IDs,
// class and NUMA node, a binary VPD with a V3 keyword, an RDMA device, a
// verbs device and a netdev per function, and their class links. Every ID is
// synthetic.
package fakehost

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// NIC is one host NIC: a PCI device with its physical functions.
type NIC struct {
	// Address is the device, DDDD:BB:DD.
	Address string
	// RootPort is the bridge above it on the root bus, such as 0000:00:1c.0.
	RootPort string
	// Functions is how many physical functions it has.
	Functions int
	// V3 is the ASIC UUID its VPD holds; empty writes no V3.
	V3 string
	// Vendor and Class override 15b3 and 0x020000.
	Vendor, Class string
}

// FourNICs is a host with four ConnectX NICs, two functions each, at
// 0000:05:00 to 0000:08:00, each below a root port of its own, as a VM with
// emulated ConnectX NICs has them.
func FourNICs() []NIC {
	out := make([]NIC, 0, 4)
	for i := range 4 {
		out = append(out, NIC{
			Address:   fmt.Sprintf("0000:%02x:00", 5+i),
			RootPort:  fmt.Sprintf("0000:00:1c.%d", i),
			Functions: 2,
			V3:        fmt.Sprintf("feedc0de%024x", i),
		})
	}
	return out
}

// Write writes the tree for nics below sys, as if sys were /sys, with the
// root complex at devices/pciDDDD:00. RDMA devices are mlx5_<n>, verbs
// devices uverbs<n> and netdevs eth<n>, numbered over every function in
// order.
func Write(sys string, nics []NIC) error {
	n := 0
	for _, nic := range nics {
		rc := "pci" + nic.Address[:4] + ":00"
		for f := range nic.Functions {
			bdf := fmt.Sprintf("%s.%d", nic.Address, f)
			rel := filepath.Join("devices", rc, nic.RootPort, bdf)
			if err := writeFunction(sys, rel, nic, n); err != nil {
				return fmt.Errorf("%s: %w", bdf, err)
			}
			rdma, verbs, netdev := fmt.Sprintf("mlx5_%d", n), fmt.Sprintf("uverbs%d", n), fmt.Sprintf("eth%d", n)
			links := map[string]string{
				filepath.Join("bus/pci/devices", bdf):            filepath.Join("../../..", rel),
				filepath.Join("class/infiniband", rdma):          filepath.Join("../..", rel, "infiniband", rdma),
				filepath.Join("class/infiniband_verbs", verbs):   filepath.Join("../..", rel, "infiniband_verbs", verbs),
				filepath.Join("class/net", netdev):               filepath.Join("../..", rel, "net", netdev),
				filepath.Join(rel, "infiniband", rdma, "device"): "../../../" + bdf,
				filepath.Join(rel, "net", netdev, "device"):      "../../../" + bdf,
			}
			for path, target := range links {
				if err := link(filepath.Join(sys, path), target); err != nil {
					return err
				}
			}
			n++
		}
	}
	return nil
}

// writeFunction writes the attributes of function n at rel below sys.
func writeFunction(sys, rel string, nic NIC, n int) error {
	fn := filepath.Join(sys, rel)
	rdma, verbs, netdev := fmt.Sprintf("mlx5_%d", n), fmt.Sprintf("uverbs%d", n), fmt.Sprintf("eth%d", n)
	files := map[string]string{
		"vendor":                            "0x" + or(nic.Vendor, "15b3"),
		"device":                            "0x1023",
		"class":                             or(nic.Class, "0x020000"),
		"numa_node":                         "-1",
		"infiniband/" + rdma + "/node_guid": fmt.Sprintf("0000:0000:0000:%04x", n+1),
		"infiniband/" + rdma + "/ports/1/link_layer": "Ethernet",
		"infiniband_verbs/" + verbs + "/ibdev":       rdma,
		"infiniband_verbs/" + verbs + "/dev":         fmt.Sprintf("231:%d", 192+n),
		"net/" + netdev + "/address":                 fmt.Sprintf("02:00:00:00:00:%02x", n+1),
	}
	for name, content := range files {
		if err := write(filepath.Join(fn, name), content+"\n"); err != nil {
			return err
		}
	}
	kw := map[string]string{pcisysfs.VPDNameKeyword: "Mock ConnectX NIC", "PN": "MOCK-PN-0001", "SN": fmt.Sprintf("MOCK%04d", n/2)}
	if nic.V3 != "" {
		kw["V3"] = nic.V3
	}
	vpd, err := pcisysfs.EncodeVPD(kw)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(fn, "vpd"), vpd, 0o600)
}

func or(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func write(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func link(path, target string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, path)
}
