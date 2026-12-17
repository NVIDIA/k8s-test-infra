// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package syslayer is the layout of Mokka's sysfs layer: the directory the
// node agent keeps and the NRI plugin stacks over a selected container's
// hostPath /sys or its own /sys.
//
// The layer only adds entries to the node's sysfs; nothing of the node's is
// copied into it. A simulated RDMA device named like one of the node's own
// hides the node's in a selected container, and the agent reports it. Below the layer directory:
//
//	devices/                     the simulated PCI root complexes, over /sys/devices
//	devices/virtual/net/<port>/  one directory per live simulated port, holding
//	                             only its device link, over the kernel's tap entry
//	bus/pci/devices/             the simulated functions' lookup links, over /sys/bus/pci/devices
//	bus/pci/drivers/<driver>/    the simulated functions bound to each driver, where
//	                             their driver links point, over /sys/bus/pci/drivers
//	class/infiniband/<device>    the simulated RDMA devices' class links, into devices/,
//	                             over /sys/class/infiniband where the node has one
//	class/infiniband_verbs/<uverbsN>  their verbs devices' class links, likewise, over
//	                             /sys/class/infiniband_verbs where the node has one,
//	                             and its abi_version where it has none
//	class/infiniband_mad/<umadN|issmN>  ib_umad's class entries, as ib renders them,
//	                             over /sys/class/infiniband_mad where the node has one
//	class/                       over /sys/class itself where the node lacks an RDMA
//	                             class the layer has entries in, with each of the
//	                             node's own classes bound back
//	class/net/<port>             each simulated port's class link into its NIC
//	                             function's net/<port>, over /sys/class/net
//	pci-ready                    the boot ID for PCI discovery independently of network mounts
//	ready                        the node's boot ID, written once the kernel has accepted
//	                             sysfs as an overlay lower layer; the plugin emits no
//	                             overlay without a marker from the node's current boot
//
// An overlay keeps serving the old content of a lower entry that was deleted
// and created again, so the agent changes every entry in place and never
// removes devices/, bus/pci/devices, bus/pci/drivers or the class directories.
package syslayer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Paths below the node agent's host path, and below the layer.
const (
	// RelPath is the layer directory below the agent's host path.
	RelPath = "sys-layer"
	// ReadyName is the marker below the layer directory.
	ReadyName = "ready"
	// DevicesRelPath is stacked over /sys/devices.
	DevicesRelPath = "devices"
	// VirtualRelPath is the kernel's own virtual devices, bound back as they
	// are, like every other entry of the node's /sys/devices the layer does
	// not have.
	VirtualRelPath = "devices/virtual"
	// NetRelPath holds a directory per live simulated port.
	NetRelPath = "devices/virtual/net"
	// PCIDevicesRelPath is stacked over /sys/bus/pci/devices.
	PCIDevicesRelPath = "bus/pci/devices"
	// PCIDriversRelPath is stacked over /sys/bus/pci/drivers, where each
	// function's driver link points.
	PCIDriversRelPath = "bus/pci/drivers"
	// ClassRelPath holds the class directories. It is stacked over
	// /sys/class as a whole only where the node lacks an RDMA class the
	// layer has entries in, which then has no mount point of its own.
	ClassRelPath = "class"
	// ClassInfinibandRelPath holds the simulated RDMA devices' class links.
	// It is stacked over /sys/class/infiniband only where the node has that
	// directory: the kernel creates it when ib_core loads, sysfs takes no
	// mkdir, and an overlay without a mount point fails the container.
	ClassInfinibandRelPath = "class/infiniband"
	// ClassInfinibandVerbsRelPath holds the class links of their verbs
	// devices. ib_uverbs creates the node's, so it is stacked only where
	// the node has that directory too.
	ClassInfinibandVerbsRelPath = "class/infiniband_verbs"
	// ClassInfinibandMADRelPath holds ib_umad's class entries of the
	// simulated devices' ports, umadN and issmN, which dranet reads to find
	// their device files. ib_umad creates the node's.
	ClassInfinibandMADRelPath = "class/infiniband_mad"
	// ClassNetRelPath holds a class link per simulated port into its NIC
	// function's net/<port>, as the kernel links a physical NIC's netdev, so
	// a consumer that reads the PCI function from the link's target, such as
	// dranet, finds it. The node always has /sys/class/net.
	ClassNetRelPath = "class/net"
	// DeviceLinkName is the link a port's directory holds.
	DeviceLinkName = "device"
	// BootIDRelPath is the node's boot ID below /proc. The kernel does not
	// namespace it, so every container reads the node's.
	BootIDRelPath = "sys/kernel/random/boot_id"
	// PortAlias is the interface alias of each simulated port's tap.
	// netdev sets it and touches no link without it, so a link that took a
	// port's name while the agent was down is not taken for the port.
	PortAlias = "nvml-mock: simulated Ethernet port"
	// AliasName is the file in an interface's sysfs directory that holds its
	// alias.
	AliasName = "ifalias"
)

// RDMAClasses are the RDMA class directories the layer adds to, each stacked
// over the node's where the node has it.
var RDMAClasses = []string{ClassInfinibandRelPath, ClassInfinibandVerbsRelPath, ClassInfinibandMADRelPath}

// maxPortName is the longest interface name the kernel takes: IFNAMSIZ less
// the terminating NUL.
const maxPortName = 15

// PCIReadyPath marks complete PCI lookup links and roots for PCI discovery.
// The network marker may exist even when a link still needs a retry.
func PCIReadyPath(root string) string { return filepath.Join(Dir(root), "pci-ready") }

// FunctionOverridesRelPath holds, per PCI function, the attribute files a
// merged /sys and a PCI discovery view show for it in place of the kernel's
// (OverrideFiles), in <bdf>/<file>, and in <bdf>/OverrideRecordName the
// function's directory below /sys and the files to bind. The functions are
// those of host NICs that fill NIC slots: numa_node holds their slot's NUMA
// node, vpd their own VPD with their slot's V3. It sits beside the layer,
// not in it: the layer holds nothing of the node's, so the plugin binds each
// file over the function's own instead of stacking a directory. The agent
// records the directory because it reads the node's /sys through a
// hostPath, as the containers with a merged /sys do, while the plugin's own
// /sys can differ from it.
const FunctionOverridesRelPath = "sys-overrides"

// NUMANodeName is a PCI function's NUMA node attribute.
const NUMANodeName = "numa_node"

// VPDName is a PCI function's vital product data attribute.
const VPDName = "vpd"

// OverrideFiles are the attributes of a PCI function an override may
// replace.
var OverrideFiles = []string{NUMANodeName, VPDName}

// OverrideRecordName holds a function override's record: its directory
// below /sys, such as devices/pci0000:00/0000:00:1c.0/0000:05:00.0, on the
// first line, then each file of OverrideFiles to bind, one a line.
const OverrideRecordName = "bind"

// FunctionOverridesDir is the directory of function overrides below root.
func FunctionOverridesDir(root string) string { return filepath.Join(root, FunctionOverridesRelPath) }

// Dir is the layer directory below root, the agent's host path.
func Dir(root string) string { return filepath.Join(root, RelPath) }

// ReadyPath is the readiness marker below root.
func ReadyPath(root string) string { return filepath.Join(Dir(root), ReadyName) }

// PortDir is the directory of a live port below root.
func PortDir(root, port string) string { return filepath.Join(Dir(root), NetRelPath, port) }

// ValidPortName reports whether name is an interface name the kernel takes
// (dev_valid_name: 1 to 15 bytes, not . or .., no /, : or whitespace) and
// that has no comma either. The name ends up in an overlay's lowerdir=
// option, where a colon splits it into two lower layers and a comma starts
// the next option; the kernel allows the comma.
func ValidPortName(name string) bool {
	if name == "" || len(name) > maxPortName || name == "." || name == ".." {
		return false
	}
	for _, c := range []byte(name) {
		switch c {
		// The kernel's isspace: \t to \r, space and Latin-1's no-break space.
		case '/', ':', ',', ' ', '\t', '\n', '\v', '\f', '\r', 0xa0:
			return false
		}
	}
	return true
}

// ReadBootID reads a boot ID file, such as the node's /proc/sys/kernel/random/boot_id.
func ReadBootID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return id, nil
}

// ErrStaleMarker says the layer's ready marker is from another boot, or from
// an agent that wrote none, so the kernel may no longer accept the overlay.
var ErrStaleMarker = errors.New("the sysfs layer was marked ready in another boot")

// ReadyMarker is the content of a marker written in the boot bootID.
func ReadyMarker(bootID string) []byte { return []byte(bootID + "\n") }

// CheckReady says whether the layer below root is marked ready in the boot
// bootID: nil if so, the read error or ErrStaleMarker if not.
func CheckReady(root, bootID string) error {
	return CheckMarker(ReadyPath(root), bootID)
}

// CheckMarker checks a PCI or network marker against the current boot.
func CheckMarker(path, bootID string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != bootID {
		return ErrStaleMarker
	}
	return nil
}

// IsPort reports whether dir, an interface's directory under
// devices/virtual/net, is a simulated port's: it carries PortAlias.
func IsPort(dir string) bool {
	alias, err := os.ReadFile(filepath.Join(dir, AliasName))
	return err == nil && strings.TrimSuffix(string(alias), "\n") == PortAlias
}

// NotAPort reports whether dir, an interface's directory under
// devices/virtual/net that has a simulated port's name, belongs to something
// other than Mokka: it is not a tap, or its alias names something else. A
// tap without an alias is a port netdev is still setting up, so it counts as
// Mokka's.
func NotAPort(dir string) bool {
	if IsPort(dir) {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, tunFlagsName)); err != nil {
		return true
	}
	alias, err := os.ReadFile(filepath.Join(dir, AliasName))
	return err == nil && strings.TrimSpace(string(alias)) != ""
}

// tunFlagsName is the attribute only a tun or tap interface has.
const tunFlagsName = "tun_flags"
