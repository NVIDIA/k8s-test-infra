// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// TopoMatrixLevel is a cell of `nvidia-smi topo -m`, in the encoding of the
// internal NVML call nvidia-smi fills the matrix with: one call per ordered
// pair of the GPUs and the NICs it found. It is not nvmlGpuTopologyLevel_t:
// forcing each value through the call is how the encoding was read off
// nvidia-smi, and a value past TopoMatrixNVLink prints "Unknown".
type TopoMatrixLevel uint32

// The levels in the call's encoding, nearest first; nvidia-smi's legend lists
// them the other way round.
const (
	TopoMatrixPIX    TopoMatrixLevel = iota // at most one PCIe bridge or switch between the two
	TopoMatrixPXB                           // several PCIe switches, below one host bridge
	TopoMatrixPHB                           // the host bridge of one root complex
	TopoMatrixNODE                          // host bridges of one NUMA node
	TopoMatrixSYS                           // the interconnect between NUMA nodes
	TopoMatrixNVLink                        // NV#: nvidia-smi counts the links itself
)

// PCIPlace is where a PCI function sits in the PCI tree: the components of
// its /sys/devices path from the root complex ("pci0002:00") down to the
// function itself, and its NUMA node, -1 when the kernel reports none.
type PCIPlace struct {
	Path     []string
	NUMANode int
}

// ParsePCIPlace reads a function's place from the target of its
// /sys/bus/pci/devices/<bdf> link, such as
// "../../../devices/pci0002:00/0002:00:00.0/0002:01:00.0", and the value of its
// numa_node file. The root complex is the first component named pci*, so a
// host bridge below a platform bus still counts as the root.
func ParsePCIPlace(link string, numaNode int) (PCIPlace, error) {
	parts := strings.Split(link, "/")
	root := slices.IndexFunc(parts, func(p string) bool { return strings.HasPrefix(p, "pci") })
	if root < 0 || len(parts)-root < 2 {
		return PCIPlace{}, fmt.Errorf("%q is not a PCI function's place under a root complex", link)
	}
	return PCIPlace{Path: parts[root:], NUMANode: numaNode}, nil
}

// PCILevel is the topology level between two PCI functions from their places,
// by NVML's definitions: functions under different root complexes meet at
// NODE when the kernel puts both on one NUMA node and at SYS otherwise; under
// one root complex they meet at PHB when only the host bridge joins them, PIX
// when one bridge or one PCIe switch does, and PXB when more switches lie
// between them. A switch is an upstream port with its downstream ports below,
// so two functions each one downstream port below a common upstream port
// cross one switch.
func PCILevel(a, b PCIPlace) TopoMatrixLevel {
	if a.Path[0] != b.Path[0] {
		// An unknown NUMA node is no evidence the two share one.
		if a.NUMANode >= 0 && a.NUMANode == b.NUMANode {
			return TopoMatrixNODE
		}
		return TopoMatrixSYS
	}
	common := commonPrefixLen(a.Path, b.Path)
	if common == 1 {
		return TopoMatrixPHB
	}
	// Bridges below the deepest common one, not counting the functions.
	belowA, belowB := len(a.Path)-1-common, len(b.Path)-1-common
	// Path[1] is the root port; a common bridge deeper than that is a
	// switch's upstream port.
	behindSwitch := common > 2 && belowA <= 1 && belowB <= 1
	if belowA == 0 && belowB == 0 || behindSwitch {
		return TopoMatrixPIX
	}
	return TopoMatrixPXB
}

func commonPrefixLen(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// GPUPairTopoMatrixLevel is the `nvidia-smi topo -m` cell between two of the
// mock's GPUs, given by their bus IDs in any width NVML accepts: NV# when
// NVLink connects them, otherwise the level nvmlDeviceGetTopologyCommonAncestor
// reports for the pair, so the matrix and that call agree. ok is false unless
// both bus IDs name visible GPUs of the mock.
func (e *Engine) GPUPairTopoMatrixLevel(busA, busB string) (level TopoMatrixLevel, ok bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.initCount == 0 || e.server == nil {
		return 0, false
	}
	a, b := e.server.visibleDeviceByBusID(busA), e.server.visibleDeviceByBusID(busB)
	if a == nil || b == nil || a == b {
		return 0, false
	}
	if a.fabric != nil && a.fabric.NVLinkCount(a.index, b.index) > 0 {
		return TopoMatrixNVLink, true
	}
	pcie, ret := a.GetTopologyCommonAncestor(b)
	if ret != nvml.SUCCESS {
		return 0, false
	}
	return topoMatrixLevelOf(pcie)
}

// visibleDeviceByBusID is the visible GPU at busID, or nil. Unlike
// DeviceGetHandleByPciBusId it logs nothing: nvidia-smi asks once per pair of
// its devices.
func (s *MockServer) visibleDeviceByBusID(busID string) *ConfigurableDevice {
	want := canonicalPCIBusID(busID)
	for i, dev := range s.configurableDevices {
		if dev != nil && s.isDeviceVisible(i) && canonicalPCIBusID(dev.PciBusID) == want {
			return dev
		}
	}
	return nil
}

func topoMatrixLevelOf(level nvml.GpuTopologyLevel) (TopoMatrixLevel, bool) {
	switch level {
	case nvml.TOPOLOGY_SINGLE:
		return TopoMatrixPIX, true
	case nvml.TOPOLOGY_MULTIPLE:
		return TopoMatrixPXB, true
	case nvml.TOPOLOGY_HOSTBRIDGE:
		return TopoMatrixPHB, true
	case nvml.TOPOLOGY_NODE:
		return TopoMatrixNODE, true
	case nvml.TOPOLOGY_SYSTEM:
		return TopoMatrixSYS, true
	default:
		return 0, false
	}
}

// SysfsPCIAddress is busID as /sys/bus/pci/devices names the function, four
// lowercase hex digits of domain: NVML spells a GPU's bus ID with eight
// uppercase ones.
func SysfsPCIAddress(busID string) (string, error) {
	domain, bus, device, function, err := ParsePCIBusID(busID)
	if err != nil {
		return "", err
	}
	return strings.ToLower(formatPCIBusIDLegacy(domain, bus, device, function)), nil
}
