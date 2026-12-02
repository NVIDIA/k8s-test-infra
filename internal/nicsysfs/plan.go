// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package nicsysfs renders the static sysfs entries of a node's NICs that hang
// off their PCI functions: each RDMA device and netdev of the resolved NIC
// state as a directory in its function (<function>/infiniband/<name>,
// <function>/net/<name>) with its boot-state attributes, and the class links
// to them (sys/class/infiniband/<name>, sys/class/net/<name>).
//
// The PCI functions themselves are pcisysfs's; this package takes their
// directories from pcisysfs.DeviceDirs. The device-class files of the RDMA
// stack (infiniband_mad, infiniband_verbs, /dev/infiniband) and every runtime
// value are the ib simulator's: it writes runtime values into files rendered
// here, through WriteRuntime, and Render keeps them across re-renders.
package nicsysfs

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// Class directories of the overlay root, as a merged /sys would serve them.
const (
	ClassInfiniband = "sys/class/infiniband"
	ClassNet        = "sys/class/net"
)

// Kind says which class an entry belongs to.
type Kind int

const (
	// RDMA is an RDMA device, under <function>/infiniband.
	RDMA Kind = iota
	// Netdev is a netdev, under <function>/net.
	Netdev
)

// Entry is one RDMA device or netdev and the two places it appears. Both come
// from this one value, so the PCI-side directory and the class link can't
// name different devices.
type Entry struct {
	Kind Kind
	Name string
	// Function is the address of the PCI function the entry is on.
	Function string
	// Dir is the entry's directory below its function, relative to the
	// overlay root.
	Dir string
	// Class is the class link, relative to the overlay root.
	Class string

	rdma   *nicstate.RDMADevice
	netdev *nicstate.Netdev
}

// classDir is the class directory of a kind, and subdir the directory below a
// function that holds entries of that kind.
func (k Kind) classDir() string {
	if k == RDMA {
		return ClassInfiniband
	}
	return ClassNet
}

func (k Kind) subdir() string {
	if k == RDMA {
		return "infiniband"
	}
	return "net"
}

// ClassTarget is the target of the entry's class link, relative to it.
func (e Entry) ClassTarget() string {
	return "../../" + strings.TrimPrefix(e.Dir, "sys/")
}

// Plan pairs every RDMA device and netdev of nics with the directory of its
// function, in the state's order. An entry whose function isn't in dirs is
// left out and named in the error; the rest still render. nil nics or dirs
// plan nothing.
func Plan(nics *nicstate.NICs, dirs map[string]string) ([]Entry, error) {
	if nics == nil {
		return nil, nil
	}
	var (
		out  []Entry
		errs []error
		seen = map[string]string{}
	)
	add := func(k Kind, name, function string, e Entry) {
		fn := dirs[strings.ToLower(function)]
		if fn == "" {
			errs = append(errs, fmt.Errorf("%s %s: function %s is not in the PCI tree", k.subdir(), name, function))
			return
		}
		class := filepath.Join(k.classDir(), name)
		if prev, dup := seen[class]; dup {
			errs = append(errs, fmt.Errorf("%s %s is on %s and %s", k.subdir(), name, prev, function))
			return
		}
		seen[class] = function
		e.Kind, e.Name, e.Function = k, name, strings.ToLower(function)
		e.Dir = filepath.Join(fn, k.subdir(), name)
		e.Class = class
		out = append(out, e)
	}
	for i := range nics.Devices {
		d := &nics.Devices[i]
		add(RDMA, d.Name, d.Function, Entry{rdma: d})
	}
	for i := range nics.Netdevs {
		n := &nics.Netdevs[i]
		add(Netdev, n.Name, n.Function, Entry{netdev: n})
	}
	return out, errors.Join(errs...)
}
