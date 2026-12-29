// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package faults is the NIC fault document (MEP-0020): the faults in force on
// one node, which nvml-mock-ctl writes and the node agent applies to the
// node's simulated NICs.
//
// The document lives in the agent's state folder, apart from the GPU
// runtime override document, which the agent wipes on every start and every
// consumer's mock library parses: a NIC fault outlives an agent restart and
// an upgrade, and no NVML reader has to know it. It is versioned. A reader
// meets a newer version by refusing it by name and leaving the node as it
// is, and nvml-mock-ctl removes the document without parsing it, so a
// rollback never leaves a fault nobody can clear.
//
// A fault names a port by its RDMA device and port number, or an interface
// by its name, as the node's sysfs shows them. Version 1 holds port and
// interface faults; counter and character-device faults are new lists in
// the same document.
package faults

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// RelPath is the document below the node agent's host path,
// /var/lib/nvml-mock.
const RelPath = "state/nic-faults.yaml"

// Version is the document version this package reads and writes.
const Version = 1

// ErrNewerVersion is returned for a document of a version this package
// doesn't know, as one a newer Mokka wrote before a rollback.
var ErrNewerVersion = errors.New("newer than this Mokka reads")

// Doc is every NIC fault in force on a node. Its lists are kept sorted and
// hold one entry per port or interface.
type Doc struct {
	Version int `json:"version"`
	// Ports are port faults: each changes the port's RDMA state and its
	// interface's link together.
	Ports []PortFault `json:"ports,omitempty"`
	// Netdevs are interface faults: each changes the interface's link and
	// leaves its RDMA port as it is.
	Netdevs []NetdevFault `json:"netdevs,omitempty"`
}

// PortState is the state a port fault holds a port in.
type PortState string

// PortDown is a port that is down: disabled, without a link.
const PortDown PortState = "down"

// OperState is the operational state an interface fault holds an interface
// in.
type OperState string

// OperDown is an interface without a link.
const OperDown OperState = "down"

// PortFault holds one RDMA port in State.
type PortFault struct {
	// Device is the RDMA device, such as mlx5_0.
	Device string `json:"device"`
	// Port is the port number, from 1.
	Port  int       `json:"port"`
	State PortState `json:"state"`
}

// NetdevFault holds one interface in OperState.
type NetdevFault struct {
	// Name is the interface, such as enp3s0f0np0.
	Name      string    `json:"name"`
	OperState OperState `json:"operstate"`
}

// String names the port as nvml-mock-ctl's flags do.
func (p PortFault) String() string { return fmt.Sprintf("%s port %d", p.Device, p.Port) }

// String names the interface.
func (n NetdevFault) String() string { return "interface " + n.Name }

// New returns a document with no faults.
func New() *Doc { return &Doc{Version: Version} }

// Parse reads a document. Empty data is a document with no faults. A
// document of another version fails before its fields are read, with
// ErrNewerVersion for a newer one, so the error names the version rather
// than a field this package doesn't know. Fields this version doesn't know
// fail too, as do values that can't be applied: a typo never reads as no
// fault.
func Parse(data []byte) (*Doc, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return New(), nil
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := yaml.Unmarshal(data, &head); err != nil {
		return nil, err
	}
	switch {
	case head.Version > Version:
		return nil, fmt.Errorf("version %d is %w (%d)", head.Version, ErrNewerVersion, Version)
	case head.Version < 1:
		return nil, fmt.Errorf("version %d: the document needs version %d", head.Version, Version)
	}
	d := &Doc{}
	if err := yaml.UnmarshalStrict(data, d); err != nil {
		return nil, err
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	d.sort()
	return d, nil
}

// Load reads the document at path; a missing one has no faults.
func Load(path string) (*Doc, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return New(), nil
	}
	if err != nil {
		return nil, err
	}
	d, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// Save writes the document to path in one rename, so a reader sees the old
// document or the new one. A document without faults removes the file.
func (d *Doc) Save(path string) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if d.Empty() {
		return Remove(path)
	}
	d.sort()
	data, err := yaml.Marshal(d)
	if err != nil {
		return err
	}
	return fsutil.Write(path, data, 0o644)
}

// Remove removes the document at path without reading it, which clears
// every fault whatever version wrote it.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Validate reports the first entry that can't be applied: an empty or
// impossible name, a port number below 1, a state this version doesn't
// know, or a second entry for the same port or interface.
func (d *Doc) Validate() error {
	if d.Version != Version {
		return fmt.Errorf("version %d: this Mokka writes version %d", d.Version, Version)
	}
	if err := validatePorts(d.Ports); err != nil {
		return err
	}
	return validateNetdevs(d.Netdevs)
}

// validatePorts reports the first port fault that can't be applied.
func validatePorts(faults []PortFault) error {
	ports := map[PortFault]bool{}
	for _, p := range faults {
		switch {
		case !validName(p.Device, maxDeviceName):
			return fmt.Errorf("ports: device %q is not an RDMA device name", p.Device)
		case p.Port < 1:
			return fmt.Errorf("ports: %s: port numbers start at 1", p)
		case p.State != PortDown:
			return fmt.Errorf("ports: %s: state %q is not %q", p, p.State, PortDown)
		}
		key := PortFault{Device: p.Device, Port: p.Port}
		if ports[key] {
			return fmt.Errorf("ports: %s is listed twice", p)
		}
		ports[key] = true
	}
	return nil
}

// validateNetdevs reports the first interface fault that can't be applied.
func validateNetdevs(faults []NetdevFault) error {
	netdevs := map[string]bool{}
	for _, n := range faults {
		switch {
		case !validName(n.Name, maxNetdevName):
			return fmt.Errorf("netdevs: %q is not an interface name", n.Name)
		case n.OperState != OperDown:
			return fmt.Errorf("netdevs: %s: operstate %q is not %q", n, n.OperState, OperDown)
		case netdevs[n.Name]:
			return fmt.Errorf("netdevs: %s is listed twice", n)
		}
		netdevs[n.Name] = true
	}
	return nil
}

// Name limits, as the kernel sets them: IB_DEVICE_NAME_MAX and IFNAMSIZ,
// each less its terminating NUL.
const (
	maxDeviceName = 63
	maxNetdevName = 15
)

// validName reports whether name can be a sysfs entry of a class: not empty,
// not . or .., at most max bytes, without a slash or whitespace.
func validName(name string, maxLen int) bool {
	if name == "" || name == "." || name == ".." || len(name) > maxLen {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return r == '/' || r == ':' || r == ' ' || (r >= '\t' && r <= '\r')
	})
}

// Empty reports whether no fault is in force.
func (d *Doc) Empty() bool { return len(d.Ports) == 0 && len(d.Netdevs) == 0 }

// Port returns the fault on a port, if there is one.
func (d *Doc) Port(device string, port int) (PortFault, bool) {
	i := slices.IndexFunc(d.Ports, func(p PortFault) bool { return p.Device == device && p.Port == port })
	if i < 0 {
		return PortFault{}, false
	}
	return d.Ports[i], true
}

// Netdev returns the fault on an interface, if there is one.
func (d *Doc) Netdev(name string) (NetdevFault, bool) {
	i := slices.IndexFunc(d.Netdevs, func(n NetdevFault) bool { return n.Name == name })
	if i < 0 {
		return NetdevFault{}, false
	}
	return d.Netdevs[i], true
}

// SetPort records a port fault, replacing the port's earlier one.
func (d *Doc) SetPort(f PortFault) {
	d.ClearPort(f.Device, f.Port)
	d.Ports = append(d.Ports, f)
	d.sort()
}

// ClearPort removes the fault on a port and reports whether there was one.
func (d *Doc) ClearPort(device string, port int) bool {
	n := len(d.Ports)
	d.Ports = slices.DeleteFunc(d.Ports, func(p PortFault) bool { return p.Device == device && p.Port == port })
	return len(d.Ports) != n
}

// SetNetdev records an interface fault, replacing the interface's earlier
// one.
func (d *Doc) SetNetdev(f NetdevFault) {
	d.ClearNetdev(f.Name)
	d.Netdevs = append(d.Netdevs, f)
	d.sort()
}

// ClearNetdev removes the fault on an interface and reports whether there
// was one.
func (d *Doc) ClearNetdev(name string) bool {
	n := len(d.Netdevs)
	d.Netdevs = slices.DeleteFunc(d.Netdevs, func(f NetdevFault) bool { return f.Name == name })
	return len(d.Netdevs) != n
}

func (d *Doc) sort() {
	slices.SortFunc(d.Ports, func(a, b PortFault) int {
		return cmp.Or(cmp.Compare(a.Device, b.Device), cmp.Compare(a.Port, b.Port))
	})
	slices.SortFunc(d.Netdevs, func(a, b NetdevFault) int { return cmp.Compare(a.Name, b.Name) })
}
