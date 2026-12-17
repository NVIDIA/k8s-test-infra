// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostnic

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

const (
	vendorMellanox = "0x15b3"
	// classNetwork is the class prefix of Ethernet (0x0200) and InfiniBand
	// (0x0207) controllers. A Data Direct function is 0x0801 and fills no
	// slot.
	classNetwork = "0x02"
)

// Function is a PCI function of the host, as its sysfs shows it.
type Function struct {
	Address string
	Vendor  string
	Class   string
	// Link is the target of bus/pci/devices/<Address>.
	Link string
	// RDMA are the RDMA devices on the function, such as mlx5_0.
	RDMA []string
	// VPD holds the function's VPD keywords; nil without a readable VPD.
	VPD map[string]string
	// RawVPD is the function's vpd file as read; nil without one.
	RawVPD []byte
}

// Device is the functions of one host PCI device, DDDD:BB:DD, in address
// order.
type Device struct {
	Address   string
	Functions []Function
}

// Network reports whether the device is a Mellanox network controller, as
// its first function says.
func (d Device) Network() bool {
	if len(d.Functions) == 0 {
		return false
	}
	f := d.Functions[0]
	return f.Vendor == vendorMellanox && strings.HasPrefix(f.Class, classNetwork)
}

// V3 is the ASIC UUID the device's VPD holds, from its first function that
// has one; empty when none does.
func (d Device) V3() string {
	for _, f := range d.Functions {
		if v := f.VPD["V3"]; v != "" {
			return v
		}
	}
	return ""
}

// ReadDevice reads the host device addr, DDDD:BB:DD, from sys, the host's
// /sys: every function bus/pci/devices lists for it. A device with no
// function there is fs.ErrNotExist.
func ReadDevice(sys, addr string) (Device, error) {
	dir := filepath.Join(sys, "bus/pci/devices")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Device{}, fmt.Errorf("read the host's PCI devices: %w", err)
	}
	d := Device{Address: addr}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), addr+".") {
			d.Functions = append(d.Functions, readFunction(dir, e.Name()))
		}
	}
	if len(d.Functions) == 0 {
		return d, fs.ErrNotExist
	}
	slices.SortFunc(d.Functions, func(a, b Function) int { return strings.Compare(a.Address, b.Address) })
	return d, nil
}

// HostV3s is, by VPD V3, the host's Mellanox network devices, DDDD:BB:DD,
// that hold it, bound to a slot or not, read from sys, the host's /sys. The
// functions of one device count as one device. Consumers see every one of
// them in the merged /sys, so a V3 two devices hold pairs ambiguously
// whether or not both are bound.
func HostV3s(sys string) (map[string][]string, error) {
	dir := filepath.Join(sys, "bus/pci/devices")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the host's PCI devices: %w", err)
	}
	out := map[string][]string{}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if readAttr(p, "vendor") != vendorMellanox || !strings.HasPrefix(readAttr(p, "class"), classNetwork) {
			continue
		}
		v3, _, _ := readVPD(p)
		if dev := deviceOf(e.Name()); v3["V3"] != "" && !slices.Contains(out[v3["V3"]], dev) {
			out[v3["V3"]] = append(out[v3["V3"]], dev)
		}
	}
	return out, nil
}

// readAttr reads attribute attr of the function at p. One that can't be
// read reads empty, which the binding check reports as a wrong vendor or
// class.
func readAttr(p, attr string) string {
	b, _ := os.ReadFile(filepath.Join(p, attr))
	return strings.TrimSpace(string(b))
}

// readVPD reads and decodes the vpd file of the function at p: its keywords
// and its bytes. Reading vpd needs root and a device that answers; without
// it the function has no V3.
func readVPD(p string) (map[string]string, []byte, bool) {
	b, err := os.ReadFile(filepath.Join(p, "vpd"))
	if err != nil {
		return nil, nil, false
	}
	kw, err := pcisysfs.DecodeVPD(b)
	if err != nil {
		return nil, nil, false
	}
	return kw, b, true
}

func readFunction(dir, name string) Function {
	p := filepath.Join(dir, name)
	read := func(attr string) string { return readAttr(p, attr) }
	f := Function{Address: name, Vendor: read("vendor"), Class: read("class")}
	// A lookup entry that isn't a link shows nothing through the tree; the
	// function still binds, and pcibus skips the empty link.
	f.Link, _ = os.Readlink(p)
	if ib, err := os.ReadDir(filepath.Join(p, "infiniband")); err == nil {
		for _, e := range ib {
			f.RDMA = append(f.RDMA, e.Name())
		}
	}
	// Without a readable vpd the function has no V3, which the binding
	// check reports.
	if kw, b, ok := readVPD(p); ok {
		f.VPD, f.RawVPD = kw, b
	}
	return f
}
