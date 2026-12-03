// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package pcisysfs defines the schema for the PCI sysfs tree and renders it
// as a fake /sys/bus/pci/devices + /sys/devices/pciDDDD:BB tree under a
// configurable root directory.
package pcisysfs

// PCI is the per-device identity block. bus_id is the topology join key;
// device_id / subsystem_id are the NVML packed identity words the renderer
// unpacks into lspci-visible attribute files.
type PCI struct {
	BusID       string `json:"bus_id" yaml:"bus_id"`
	DeviceID    uint32 `json:"device_id,omitempty"    yaml:"device_id,omitempty"`
	SubsystemID uint32 `json:"subsystem_id,omitempty" yaml:"subsystem_id,omitempty"`
	// Class is the sysfs `class` word. It is what tells a GPU apart from an
	// NVSwitch for every consumer that reads the tree instead of NVML: lspci
	// prints the class name, and GPU Feature Discovery derives
	// nvidia.com/gpu.mode from it. Zero means PCIClass3DController.
	Class uint32 `json:"class,omitempty" yaml:"class,omitempty"`
	// VGPUHostDriver, when set, makes the function a vGPU guest: config space
	// carries the vendor capability holding the host driver, which is how GPU
	// Feature Discovery detects a vGPU. It comes from the virtualization
	// block, not the PCI identity, so it is never read from YAML.
	VGPUHostDriver *VGPUHostDriver `json:"-" yaml:"-"`

	// The fields below place and describe functions in a PCIe hierarchy.
	// Parent applies to any function, GPUs included; Bridge and VPD describe
	// root ports, NIC switch ports and NIC functions. None is read from YAML.

	// Parent is the address of the bridge the function sits below, in the
	// same root complex; empty puts it on the root complex's root bus.
	Parent string `json:"-" yaml:"-"`
	// Bridge gives the function a type 1 (PCI-to-PCI bridge) config header,
	// whose bus numbers the renderer derives from the functions below it.
	Bridge bool `json:"-" yaml:"-"`
	// VPD is the function's vital product data in PCI VPD format, served in
	// a vpd file only root can read, as the kernel does; nil for none. See
	// EncodeVPD.
	VPD []byte `json:"-" yaml:"-"`

	// Revision is the PCI revision ID.
	Revision uint8 `json:"-" yaml:"-"`
	// Driver is the kernel driver bound to the function. Empty binds a GPU
	// (class 0 or PCIClass3DController) to nvidia and anything else to none.
	Driver string `json:"-" yaml:"-"`
	// NUMANode, when set, replaces the root complex's NUMA node: a NIC
	// declared without proximity information (-1) shows -1 even in a root
	// complex whose GPU knows its node.
	NUMANode *int `json:"-" yaml:"-"`
	// Declared renders the IDs and class as given, zeros included. Without
	// it a zero takes a GPU's default (NVIDIA, the vendor as subsystem
	// vendor, a 3D controller); a NIC function declares all of them, and an
	// undeclared subsystem is 0000:0000 on real hardware too.
	Declared bool `json:"-" yaml:"-"`
}

// VGPUHostDriver is the host driver a vGPU guest's config space advertises.
type VGPUHostDriver struct {
	Version string
	Branch  string
}

// PCIeTopology describes the root-complex layout the renderer materializes
// into sysfs. Each entry under root_complexes lists the devices attached to
// that root.
type PCIeTopology struct {
	RootComplexes []RootComplex `json:"root_complexes" yaml:"root_complexes"`
}

// RootComplex represents a single PCI host bridge (pciDDDD:BB in Linux sysfs)
// along with its NUMA node and the BDFs of every device underneath.
type RootComplex struct {
	ID       string   `json:"id"        yaml:"id"`
	NUMANode int      `json:"numa_node" yaml:"numa_node"`
	Devices  []string `json:"devices"   yaml:"devices"`
	// CPUList is the kernel cpulist ("0-63", "0-35,72-107") of the CPUs local
	// to this root, served as each device's local_cpulist. Empty omits the
	// file rather than asserting an affinity nothing declared.
	CPUList string `json:"cpu_list,omitempty" yaml:"cpu_list,omitempty"`
}
