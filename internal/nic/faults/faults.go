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
// by its name, as the node's sysfs shows them; a missing character device
// fault names an RDMA device.
//
// Each kind of fault a Mokka release adds is a new list, and the version
// that adds it: version 1 holds port and interface faults, version 2 adds
// counter faults, version 3 missing character devices. A writer stamps the lowest version that holds every list
// the document has, so an older reader applies every document it can apply
// in full, and refuses by its version one that holds a fault it doesn't
// know, rather than read it as no fault. A reader parses each version
// strictly: a list newer than the document's version is an error.
package faults

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// RelPath is the document below the node agent's host path,
// /var/lib/nvml-mock.
const RelPath = "state/nic-faults.yaml"

// Version is the newest document version this package reads and writes.
// Save stamps the lowest version that holds the document's faults.
const Version = 3

// The version each list first appears in.
const (
	versionPortsNetdevs = 1
	versionCounters     = 2
	versionCharDevices  = 3
)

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
	// Counters are counter faults: each sets one counter of a port or an
	// interface, and grows it at a rate. Version 2.
	Counters []CounterFault `json:"counters,omitempty"`
	// MissingCharDevices are RDMA devices whose character devices are gone:
	// their umad, issm and uverbs class entries, as on a node where ib_umad
	// or ib_uverbs didn't register the device, while the device and its
	// ports stay up. Version 3.
	MissingCharDevices []CharDeviceFault `json:"missingCharDevices,omitempty"`
}

// CharDeviceFault takes one RDMA device's character devices away.
type CharDeviceFault struct {
	// Device is the RDMA device, such as mlx5_0.
	Device string `json:"device"`
}

// String names the device's character devices.
func (c CharDeviceFault) String() string { return c.Device + " character devices" }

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

// CounterFault holds one counter, of an RDMA port or of an interface, at
// Value from Since, growing by RatePerSecond: At is its value at any time.
// A counter fault names its counter by the file's name; which folder holds
// it is the renderer's to say.
type CounterFault struct {
	// Device and Port name an RDMA port's counter, in its counters/ or
	// hw_counters/ folder.
	Device string `json:"device,omitempty"`
	Port   int    `json:"port,omitempty"`
	// Netdev names an interface's counter, such as its carrier_changes,
	// instead.
	Netdev string `json:"netdev,omitempty"`
	// Name is the counter, such as symbol_error.
	Name string `json:"name"`
	// Value is the counter's value at Since.
	Value uint64 `json:"value"`
	// RatePerSecond is how much the counter grows each second from Since;
	// zero holds it at Value.
	RatePerSecond float64 `json:"ratePerSecond,omitempty"`
	// Since is when the counter showed Value. A rate counts from it, so an
	// agent restart neither restarts nor skips its growth.
	Since time.Time `json:"since,omitzero"`
}

// At is the counter's value at now: Value, and the whole counts the rate
// has added since Since, up to maxValue, the largest value the counter's
// file shows. A counter stops at its maximum, as the hardware's do, rather
// than wrap. A now before Since adds nothing.
func (c CounterFault) At(now time.Time, maxValue uint64) uint64 {
	if c.Value >= maxValue {
		return maxValue
	}
	elapsed := now.Sub(c.Since).Seconds()
	if c.RatePerSecond <= 0 || elapsed <= 0 {
		return c.Value
	}
	grown := math.Floor(c.RatePerSecond * elapsed)
	if grown >= float64(maxValue-c.Value) {
		return maxValue
	}
	return c.Value + uint64(grown)
}

// Growing reports whether the counter grows.
func (c CounterFault) Growing() bool { return c.RatePerSecond > 0 }

// String names the counter as nvml-mock-ctl's flags do.
func (c CounterFault) String() string {
	if c.Netdev != "" {
		return fmt.Sprintf("interface %s counter %s", c.Netdev, c.Name)
	}
	return fmt.Sprintf("%s port %d counter %s", c.Device, c.Port, c.Name)
}

// key is the counter a fault holds, without its value.
func (c CounterFault) key() CounterFault {
	return CounterFault{Device: c.Device, Port: c.Port, Netdev: c.Netdev, Name: c.Name}
}

// String names the port as nvml-mock-ctl's flags do.
func (p PortFault) String() string { return fmt.Sprintf("%s port %d", p.Device, p.Port) }

// String names the interface.
func (n NetdevFault) String() string { return "interface " + n.Name }

// New returns a document with no faults.
func New() *Doc { return &Doc{Version: versionPortsNetdevs} }

// needVersion is the lowest version that holds every list d has.
func (d *Doc) needVersion() int {
	switch {
	case len(d.MissingCharDevices) > 0:
		return versionCharDevices
	case len(d.Counters) > 0:
		return versionCounters
	}
	return versionPortsNetdevs
}

// newestList names the newest kind of fault d holds, for an error about
// the version it needs.
func (d *Doc) newestList() string {
	if len(d.MissingCharDevices) > 0 {
		return "missing character device faults"
	}
	return "counter faults"
}

// Parse reads a document. Empty data is a document with no faults. A
// document of another version fails before its fields are read, with
// ErrNewerVersion for a newer one, so the error names the version rather
// than a field this package doesn't know. Fields this version doesn't know
// fail too, as do a list newer than the document's version and values that
// can't be applied: a typo never reads as no fault.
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
	case head.Version < versionPortsNetdevs:
		return nil, fmt.Errorf("version %d: the document needs a version from %d to %d", head.Version, versionPortsNetdevs, Version)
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
// document or the new one, stamped with the lowest version that holds its
// faults. A document without faults removes the file.
func (d *Doc) Save(path string) error {
	d.Version = d.needVersion()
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
// know, a rate that isn't a number of counts per second, a list the
// document's version doesn't hold, or a second entry for the same port,
// interface or counter.
func (d *Doc) Validate() error {
	if err := d.validateVersion(); err != nil {
		return err
	}
	if err := validatePorts(d.Ports); err != nil {
		return err
	}
	if err := validateNetdevs(d.Netdevs); err != nil {
		return err
	}
	if err := d.validateCounters(); err != nil {
		return err
	}
	return d.validateCharDevices()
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

// validateVersion checks that the document's version is one this package
// writes and holds every list the document has.
func (d *Doc) validateVersion() error {
	switch need := d.needVersion(); {
	case d.Version < versionPortsNetdevs || d.Version > Version:
		return fmt.Errorf("version %d: this Mokka writes versions %d to %d", d.Version, versionPortsNetdevs, Version)
	case d.Version < need:
		return fmt.Errorf("version %d: %s need version %d", d.Version, d.newestList(), need)
	}
	return nil
}

// validateCounters reports the first counter fault that can't be applied,
// or a counter listed twice.
func (d *Doc) validateCounters() error {
	counters := map[CounterFault]bool{}
	for _, c := range d.Counters {
		if err := c.validate(); err != nil {
			return fmt.Errorf("counters: %w", err)
		}
		if counters[c.key()] {
			return fmt.Errorf("counters: %s is listed twice", c)
		}
		counters[c.key()] = true
	}
	return nil
}

// validateCharDevices reports the first missing character device entry with
// an impossible device name or a device listed twice.
func (d *Doc) validateCharDevices() error {
	chardevs := map[string]bool{}
	for _, c := range d.MissingCharDevices {
		switch {
		case !validName(c.Device, maxDeviceName):
			return fmt.Errorf("missingCharDevices: device %q is not an RDMA device name", c.Device)
		case chardevs[c.Device]:
			return fmt.Errorf("missingCharDevices: %s is listed twice", c.Device)
		}
		chardevs[c.Device] = true
	}
	return nil
}

func (c CounterFault) validate() error {
	if err := c.validateTarget(); err != nil {
		return err
	}
	return c.validateGrowth()
}

// validateTarget checks the port or interface and the counter's name.
func (c CounterFault) validateTarget() error {
	var err error
	if c.Netdev != "" {
		err = c.validateNetdev()
	} else {
		err = c.validatePort()
	}
	if err != nil {
		return err
	}
	if !validName(c.Name, maxCounterName) {
		return fmt.Errorf("%q is not a counter name", c.Name)
	}
	return nil
}

// validateNetdev checks an interface's counter: an interface name, and no
// RDMA port.
func (c CounterFault) validateNetdev() error {
	switch {
	case c.Device != "" || c.Port != 0:
		return fmt.Errorf("%s: names an interface and an RDMA port; a counter has one", c)
	case !validName(c.Netdev, maxNetdevName):
		return fmt.Errorf("%q is not an interface name", c.Netdev)
	}
	return nil
}

// validatePort checks an RDMA port's counter: a device name and a port
// number.
func (c CounterFault) validatePort() error {
	switch {
	case !validName(c.Device, maxDeviceName):
		return fmt.Errorf("device %q is not an RDMA device name", c.Device)
	case c.Port < 1:
		return fmt.Errorf("%s: port numbers start at 1", c)
	}
	return nil
}

// validateGrowth checks the rate and the time it counts from.
func (c CounterFault) validateGrowth() error {
	switch {
	case math.IsNaN(c.RatePerSecond) || math.IsInf(c.RatePerSecond, 0) || c.RatePerSecond < 0:
		return fmt.Errorf("%s: ratePerSecond %v is not a number of counts per second from 0", c, c.RatePerSecond)
	case c.Growing() && c.Since.IsZero():
		return fmt.Errorf("%s: a growing counter needs the time it grows from (since)", c)
	}
	return nil
}

// Name limits, as the kernel sets them: IB_DEVICE_NAME_MAX and IFNAMSIZ,
// each less its terminating NUL, and NAME_MAX for a counter's file.
const (
	maxDeviceName  = 63
	maxNetdevName  = 15
	maxCounterName = 255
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
func (d *Doc) Empty() bool {
	return len(d.Ports) == 0 && len(d.Netdevs) == 0 && len(d.Counters) == 0 && len(d.MissingCharDevices) == 0
}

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

// Counter returns the fault on a counter, named as in c without its value,
// if there is one.
func (d *Doc) Counter(c CounterFault) (CounterFault, bool) {
	i := slices.IndexFunc(d.Counters, func(f CounterFault) bool { return f.key() == c.key() })
	if i < 0 {
		return CounterFault{}, false
	}
	return d.Counters[i], true
}

// SetCounter records a counter fault, replacing the counter's earlier one.
func (d *Doc) SetCounter(c CounterFault) {
	d.ClearCounter(c)
	d.Counters = append(d.Counters, c)
	d.sort()
}

// ClearCounter removes the fault on a counter, named as in c, and reports
// whether there was one.
func (d *Doc) ClearCounter(c CounterFault) bool {
	n := len(d.Counters)
	d.Counters = slices.DeleteFunc(d.Counters, func(f CounterFault) bool { return f.key() == c.key() })
	return len(d.Counters) != n
}

// CharDevicesMissing reports whether a fault takes device's character
// devices away.
func (d *Doc) CharDevicesMissing(device string) bool {
	return slices.ContainsFunc(d.MissingCharDevices, func(c CharDeviceFault) bool { return c.Device == device })
}

// MissingCharDeviceNames are the RDMA devices whose character devices a
// fault takes away, sorted.
func (d *Doc) MissingCharDeviceNames() []string {
	names := make([]string, 0, len(d.MissingCharDevices))
	for _, c := range d.MissingCharDevices {
		names = append(names, c.Device)
	}
	return names
}

// SetCharDevicesMissing records that device's character devices are gone.
func (d *Doc) SetCharDevicesMissing(device string) {
	d.ClearCharDevicesMissing(device)
	d.MissingCharDevices = append(d.MissingCharDevices, CharDeviceFault{Device: device})
	d.sort()
}

// ClearCharDevicesMissing gives device its character devices back and
// reports whether a fault had taken them.
func (d *Doc) ClearCharDevicesMissing(device string) bool {
	n := len(d.MissingCharDevices)
	d.MissingCharDevices = slices.DeleteFunc(d.MissingCharDevices, func(c CharDeviceFault) bool { return c.Device == device })
	return len(d.MissingCharDevices) != n
}

func (d *Doc) sort() {
	slices.SortFunc(d.Ports, func(a, b PortFault) int {
		return cmp.Or(cmp.Compare(a.Device, b.Device), cmp.Compare(a.Port, b.Port))
	})
	slices.SortFunc(d.Netdevs, func(a, b NetdevFault) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(d.Counters, func(a, b CounterFault) int {
		return cmp.Or(cmp.Compare(a.Netdev, b.Netdev), cmp.Compare(a.Device, b.Device),
			cmp.Compare(a.Port, b.Port), cmp.Compare(a.Name, b.Name))
	})
	slices.SortFunc(d.MissingCharDevices, func(a, b CharDeviceFault) int { return cmp.Compare(a.Device, b.Device) })
}
