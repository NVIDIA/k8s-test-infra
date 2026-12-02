// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package syslayer is the layout of Mokka's sysfs layer: the directory the
// node agent keeps and the NRI plugin stacks over a selected container's
// hostPath /sys (MEP-0014, "ports" mode).
//
// The layer only adds entries to the node's sysfs; nothing of the node's is
// copied into it. Below the layer directory:
//
//	devices/                     the simulated PCI root complexes, over /sys/devices
//	devices/virtual/net/<port>/  one directory per live simulated port, holding
//	                             only its device link, over the kernel's veth entry
//	bus/pci/devices/             the simulated functions' lookup links, over /sys/bus/pci/devices
//	ready                        written once the kernel has accepted sysfs as an
//	                             overlay lower layer; the plugin emits no overlay without it
//
// An overlay keeps serving the old content of a lower entry that was deleted
// and created again, so the agent changes every entry in place and never
// removes devices/ or bus/pci/devices.
package syslayer

import "path/filepath"

// Paths below the node agent's host path, and below the layer.
const (
	// RelPath is the layer directory below the agent's host path.
	RelPath = "sys-layer"
	// ReadyName is the marker below the layer directory.
	ReadyName = "ready"
	// DevicesRelPath is stacked over /sys/devices.
	DevicesRelPath = "devices"
	// VirtualRelPath is the kernel's own virtual devices, bound back as they are.
	VirtualRelPath = "devices/virtual"
	// NetRelPath holds a directory per live simulated port.
	NetRelPath = "devices/virtual/net"
	// PCIDevicesRelPath is stacked over /sys/bus/pci/devices.
	PCIDevicesRelPath = "bus/pci/devices"
	// DeviceLinkName is the link a port's directory holds.
	DeviceLinkName = "device"
)

// Dir is the layer directory below root, the agent's host path.
func Dir(root string) string { return filepath.Join(root, RelPath) }

// ReadyPath is the readiness marker below root.
func ReadyPath(root string) string { return filepath.Join(Dir(root), ReadyName) }

// PortDir is the directory of a live port below root.
func PortDir(root, port string) string { return filepath.Join(Dir(root), NetRelPath, port) }

// ValidPortName reports whether name can be a port's directory: one path
// element, as an interface name always is.
func ValidPortName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name
}
