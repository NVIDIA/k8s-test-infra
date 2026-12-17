// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	"github.com/NVIDIA/k8s-test-infra/internal/migcaps"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// State is the compiled desired simulation state the agent reconciles toward.
// It maps 1:1 to what MEP-0001's Control Plane will emit, except for the
// fields an Enricher fills from this node.
type State struct {
	Generation int64
	Node       NodeMeta
	Software   SoftwareVersions
	NodeShape  NodeShape
	Devices    []DeviceSpec
	Switches   []SwitchSpec
	Fabric     FabricState
	IMEX       IMEXState
	MIG        MIGState
	// NICs is the node's resolved NIC state (MEP-0016): empty for a profile
	// without NIC slots. With the NodeNetworkSurfaces feature gate on, pcibus
	// renders its PCI functions, with its RDMA devices and netdevs, in place of
	// the ones NodeShape.Network declares. When
	// the NIC declaration is invalid, it is the state last accepted, if that
	// still fits the node's GPUs, or no NICs, with the GPUs and root ports.
	NICs nicstate.NICs
	// NICError says why the NIC declaration was ignored; empty when it
	// resolved. A bad NIC declaration never stops the GPUs from rendering.
	NICError string
	// NICsKept is set when NICs is the state last resolved, kept in place of
	// the declaration NICError names.
	NICsKept bool
	// NICsDeclared is set when the profile declares NIC slots, whether or not
	// the declaration resolves.
	NICsDeclared bool
	// HostNICBindings are the host NICs the config document binds to NIC
	// slots (nics.hostNICs); empty on a node that simulates every slot.
	HostNICBindings []HostNICBinding
	// HostNICBindingError says why the config document's bindings were
	// ignored; empty when they parsed.
	HostNICBindingError string
	// HostNICs are the host NICs that fill NIC slots, as the hostnic
	// enricher found them. NICs no longer holds the functions they fill.
	HostNICs []HostNIC
	// NetworkSurfaces says whether this node shows its network surfaces: the
	// NIC functions and their kernel files, the domain move, and RDMA devices
	// on the NICs. It is set once, by the pcidomain enricher, to the
	// NodeNetworkSurfaces gate and NICsDeclared || NICsKept, and every part
	// reads it in place of either. A rejected declaration with nothing kept
	// leaves the surfaces on but empty; the nics component says why. A
	// GPU-only node never shows them, so the gate changes nothing there.
	NetworkSurfaces bool
	// PCIDomains says which declared PCI domains this node renders as others
	// because the host uses them, as the pcidomain enricher decided. That
	// enricher has already rewritten every address and derived name in this
	// State, so the rest of the agent reads rendered addresses only.
	PCIDomains PCIDomainState
	// RDMASource says where the node's RDMA devices come from, as the
	// rdmasource enricher decided: RDMASourceNICSlots or RDMASourceLegacy.
	// pcibus, ib and the kernel modules (RDMAFabric) branch on it alone.
	RDMASource string
	// RDMAOff is set when the InfiniBand mock tier is off: the node renders
	// no RDMA devices from either source. On the NIC slots its netdevs and
	// PCI functions still render.
	RDMAOff bool
	// ConfigRaw holds the raw YAML profile bytes so gpudriver can write the
	// engine config without re-deriving it from the narrower State fields.
	// TODO(https://github.com/NVIDIA/k8s-test-infra/issues/717): replace with Profile/Runtime *config.YAMLConfig split — Profile carries
	// the static hardware model, Runtime carries operational overrides (GPU_COUNT,
	// faults, fabric) written by GPU_COUNT env, MEP-0001 CP, and nvml-mock-ctl.
	ConfigRaw []byte
	// TopologyRaw holds the cluster ComputeDomain topology document verbatim.
	// It stays raw because the document describes every node and the mock NVML
	// engine picks this node's entry by NODE_NAME at load time, so there is no
	// per-node view for the agent to compile.
	TopologyRaw []byte
	// MIGProfilesRaw holds the board's MIG partition table verbatim, empty on
	// a board that has none. It is carried so gpudriver can stage it beside
	// every config it writes: a consumer process resolves the table relative
	// to the config it was given, and the device plugin is handed no
	// environment that could name it anywhere else.
	MIGProfilesRaw []byte
}

// Where a node's RDMA devices come from (State.RDMASource); see ibroot.
const (
	// RDMASourceNICSlots: the RDMA devices and netdevs State.NICs resolves,
	// each on its NIC's PCI function, rendered by pcibus in the overlay root.
	// The profile's infiniband block is ignored.
	RDMASourceNICSlots = ibroot.NICSlots
	// RDMASourceLegacy: the ib simulator's standalone tree, from the
	// profile's infiniband block.
	RDMASourceLegacy = ibroot.Legacy
)

// DefaultRootComplexID is the host bridge a synthesized layout hangs every
// device off, matching what a single-socket profile declares explicitly.
const DefaultRootComplexID = "pci0000:00"

// PCITopology returns the root complexes to render, reconciled against the
// devices that exist at runtime rather than taken from the profile as written.
// Devices are the authority because they are what NVML reports, and a served
// tree that disagrees with NVML is worse than no tree: a consumer resolves a
// GPU in one and not the other.
//
// The GPUs are not the whole tree. An HGX baseboard's NVSwitches sit on the
// node's PCIe bus alongside them, so Switches are rendered too and a consumer
// enumerating the bus finds the fabric silicon real hardware would show it.
//
// The profile's pcie_topology outlives its device list — GPU_COUNT truncates
// Devices and leaves the layout whole — so declared BDFs nothing claims are
// dropped, along with any root that empties out. A device no root claims is
// rendered under a root its own address implies, never folded into a declared
// one: locality is what a consumer reads this tree for, so a GPU carrying the
// NUMA node of a root the profile never put it in is worse than one carrying
// none. See adopt.
//
// Returns nil when no device carries a BDF, which is the signal to render
// nothing.
func (s *State) PCITopology() []RootComplex {
	active := s.activeBDFs()
	if len(active) == 0 {
		return nil
	}

	declared := s.NodeShape.Topology.RootComplexes
	if len(declared) == 0 {
		return []RootComplex{{ID: DefaultRootComplexID, DeviceBDFs: active}}
	}

	roots, placed := placeDeclared(declared, active)

	var orphans []string
	for _, bdf := range active {
		if !placed[bdf] {
			orphans = append(orphans, bdf)
		}
	}
	if len(orphans) == 0 {
		return roots
	}

	return adopt(roots, orphans)
}

// numaNodeUnknown is what Linux writes to numa_node for a device it has no
// proximity information for. Rendering it says "unknown" in the encoding every
// consumer already handles, rather than asserting a node we do not know.
const numaNodeUnknown = -1

// adopt renders the functions no declared root claims — a profile whose
// pcie_topology omits a BDF its device or switch list carries.
//
// Each lands under the root its own address implies (pciDDDD:BB), joining a
// declared root only when that root is the one the address names, where
// membership is the profile's own arithmetic rather than our guess. Anything
// else gets a root of its own with an unknown NUMA node: the alternative,
// appending to whichever declared root came first, hands a topology-aware
// consumer a specific and wrong answer for something it cannot re-derive.
//
// Rendering them at all is deliberate. A GPU missing from the tree is one no
// consumer can resolve from the BDF NVML hands it, which is the failure this
// whole path exists to fix.
func adopt(roots []RootComplex, orphans []string) []RootComplex {
	index := make(map[string]int, len(roots)+len(orphans))
	for i, rc := range roots {
		index[rc.ID] = i
	}

	for _, bdf := range orphans {
		id := rootIDForBDF(bdf)
		if i, ok := index[id]; ok {
			roots[i].DeviceBDFs = append(roots[i].DeviceBDFs, bdf)
			continue
		}

		index[id] = len(roots)
		roots = append(roots, RootComplex{
			ID:         id,
			NUMANode:   numaNodeUnknown,
			DeviceBDFs: []string{bdf},
		})
	}

	return roots
}

// rootIDForBDF names the root complex a device's address implies, in the
// kernel's pciDDDD:BB form. Requires a BDF validBDF accepted, which is why it
// needs no fallback: guessing the default root here would hand the device that
// root's NUMA node, which every shipped profile declares.
func rootIDForBDF(bdf string) string {
	domain, rest, _ := strings.Cut(bdf, ":")
	bus, _, _ := strings.Cut(rest, ":")

	return "pci" + domain + ":" + bus
}

// ValidBDF reports whether s is a PCI address in the form the kernel names
// sysfs entries with, DDDD:BB:DD.F, lowercase hex.
//
// The check is a boundary, not a nicety: gpu.customConfig authors bus_id by
// hand, and the value becomes both a path component under the rendered tree and
// the basis for a root-complex ID. Anything else is dropped rather than placed
// somewhere it does not belong — a string that is not an address is one no
// consumer can look up either. The 8-digit domain NVML reports through
// nvmlPciInfo_t.busId is not this form; the profile field carries the 4-digit
// one, as busIdLegacy does.
//
// Exported for the simulators that put a device's address somewhere a
// hand-authored string must not reach on trust. The kernel log is the sharpest
// of those: it is node-wide, unnamespaced, and read by health agents, so an
// address carrying a newline would let whoever can edit the profile write
// kernel lines of their own.
func ValidBDF(s string) bool {
	const form = "dddd:bb:dd.f"
	if len(s) != len(form) {
		return false
	}

	for i, want := range form {
		got := s[i]
		switch want {
		case ':', '.':
			if got != byte(want) {
				return false
			}
		default:
			if !isLowerHex(got) {
				return false
			}
		}
	}

	return true
}

func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// activeBDFs returns the BDFs of every PCI function to render — the GPUs that
// exist at runtime followed by the NVSwitches on this node's own PCIe bus —
// lowercased to match the paths the renderer writes, in declaration order and
// deduplicated. A function whose bus_id is absent or not an address is left out
// entirely.
//
// No GPU means nothing at all, switches included. The tree exists so that a
// consumer can resolve what NVML reports from the BDF it was handed, and a
// baseboard's switches on their own are not something any of them looks up.
func (s *State) activeBDFs() []string {
	seen := make(map[string]bool, len(s.Devices)+len(s.Switches))
	out := make([]string, 0, len(s.Devices)+len(s.Switches))

	for _, d := range s.Devices {
		out = appendBDF(out, seen, d.PCIBusID)
	}
	if len(out) == 0 {
		return nil
	}

	for _, sw := range s.Switches {
		out = appendBDF(out, seen, sw.PCIBusID)
	}

	return out
}

// appendBDF appends bdf lowercased, unless it is not an address the renderer
// can use as a path component or a previous entry already claimed it.
func appendBDF(out []string, seen map[string]bool, bdf string) []string {
	lower := strings.ToLower(bdf)
	if !ValidBDF(lower) || seen[lower] {
		return out
	}
	seen[lower] = true

	return append(out, lower)
}

// placeDeclared keeps the BDFs of each declared root that an active device
// claims, dropping any root left with none. It reports which BDFs it placed so
// the caller can find the devices no root accounts for.
func placeDeclared(declared []RootComplex, active []string) ([]RootComplex, map[string]bool) {
	wanted := make(map[string]bool, len(active))
	for _, bdf := range active {
		wanted[bdf] = true
	}

	placed := make(map[string]bool, len(active))
	out := make([]RootComplex, 0, len(declared))

	for _, rc := range declared {
		kept := make([]string, 0, len(rc.DeviceBDFs))
		for _, bdf := range rc.DeviceBDFs {
			bdf = strings.ToLower(bdf)
			if wanted[bdf] && !placed[bdf] {
				placed[bdf] = true
				kept = append(kept, bdf)
			}
		}
		if len(kept) == 0 {
			continue
		}
		rc.DeviceBDFs = kept
		out = append(out, rc)
	}

	return out, placed
}

// HasPCITopology reports whether a PCI sysfs tree will be rendered for this
// state. Whoever serves that tree gates on this, so it answers from the same
// reconciliation the renderer reads rather than from a filesystem probe: a bind
// mount whose source is missing fails container creation for the whole pod.
func (s *State) HasPCITopology() bool {
	return len(s.PCITopology()) > 0
}

// NodeMeta carries node identity fields.
type NodeMeta struct {
	NodeName string
	Hostname string
	HostRoot string
}

// SoftwareVersions holds driver / NVML / CUDA version strings.
type SoftwareVersions struct {
	DriverVersion string
	NVMLVersion   string
	CUDAVersion   string
}

// NodeShape describes the simulated node's topology.
type NodeShape struct {
	// ProductName is the profile's system.product_name, empty when unset.
	ProductName string
	NumGPUs     int
	Topology    PCIeTopology
	Network     NetworkShape
	// NUMA is set by the NUMA enricher, never by a source. It is nil when
	// NUMA simulation is disabled or the layout could not be resolved.
	NUMA *NUMATopology
}

// NUMATopology is the shared host-resolved layout. Simulators must treat it as
// read-only; CPU IDs and memory amounts come from the node, not invented capacity.
type NUMATopology struct {
	Zones []NUMAZone `json:"zones"`
	GPUs  []NUMAGPU  `json:"gpus,omitempty"`
}

// NUMAGPU records the locality published for an active GPU's PCI function.
// A NUMANode of -1 preserves the PCI renderer's unknown locality.
type NUMAGPU struct {
	PCIBusID string `json:"pciBusID"`
	NUMANode int    `json:"numaNode"`
}

// NUMAZone describes one simulated zone using real online CPU IDs.
type NUMAZone struct {
	ID       int    `json:"id"`
	CPUs     []int  `json:"cpus"`
	MemoryKB uint64 `json:"memoryKB"`
}

// NetworkShape describes the simulated InfiniBand HCAs attached to the node.
// Every field is resolved at compile time so simulators never re-derive
// defaults. All fields are comparable, so == detects a real IB change.
type NetworkShape struct {
	IBEnabled bool
	// HCACount is already resolved from hca_count or hcas_per_gpu * NumGPUs.
	HCACount         int
	HCAType          string
	FWVersion        string
	HWRev            string
	BoardID          string
	NodeDescTemplate string
	LinkLayer        string
	RateGbps         int
	PortState        string
	PhysState        string
	GUIDPrefix       string
}

// PCIeTopology describes the PCIe root-complex / NUMA layout.
type PCIeTopology struct {
	RootComplexes []RootComplex
	CoresPerNUMA  int
}

// RootComplex is one PCI host bridge with its attached GPU BDFs and NUMA node.
type RootComplex struct {
	ID          string
	NUMANode    int
	DeviceBDFs  []string
	CPUAffinity string
}

// DeviceSpec carries per-GPU identity and static hardware properties.
type DeviceSpec struct {
	Index            int
	UUID             string
	MinorNumber      int
	Serial           string
	PCIBusID         string
	Name             string
	Architecture     string
	ComputeCapMajor  int
	ComputeCapMinor  int
	MemoryTotalBytes uint64
	PCIDeviceID      uint32
	PCISubsystemID   uint32
	// VGPUGuest is set when the GPU is a vGPU as a VM sees it, and carries the
	// host driver the hypervisor writes into the vGPU's PCI config space.
	VGPUGuest *VGPUGuestSpec
}

// VGPUGuestSpec is the host driver a vGPU guest reads from PCI config space.
type VGPUGuestSpec struct {
	HostDriverVersion string
	HostDriverBranch  string
}

// SwitchSpec is one NVSwitch that sits on this node's own PCIe bus, as an HGX
// baseboard's do. It carries only a PCI identity because that is the whole of
// what the mock can simulate: NVML models an NVSwitch as the far end of a GPU's
// NVLink and offers no per-switch API, and the nvmlUnit* chassis calls stay
// stubbed the way they are on real DGX/HGX nodes.
//
// A rack-scale platform has NVSwitches that are not on the node's bus at all —
// on GB200/GB300 NVL they live in their own switch trays, reachable over NVLink
// and invisible to the compute tray's lspci. Those profiles declare the switches
// for NVLink topology and no PCI identity, so nothing is compiled here for them.
type SwitchSpec struct {
	PCIBusID       string
	UUID           string
	PCIDeviceID    uint32
	PCISubsystemID uint32
}

// FabricState describes the NVLink / NVSwitch fabric configuration.
type FabricState struct {
	// Profile declares NVLink; does not imply fabricmanager runs.
	Enabled bool
	// Fabricmanager readiness marker directory; empty when the daemon is off.
	ManagerStateDir      string
	ClusterUUID          string
	CliqueID             uint32
	LinksPerGPU          int
	BandwidthPerLinkMbps int
}

// IMEXState describes the IMEX capability surface for the DRA compute-domain plugin.
type IMEXState struct {
	// Enabled stages what the NVIDIA kernel module registers on every node it
	// loads on: the IMEX device numbers in /proc/devices and the
	// fabric-imex-mgmt capability.
	Enabled bool
	// MultiNode also stages channel0 and the IMEX node software, which only a
	// board whose NVLink domain spans nodes uses.
	MultiNode bool
	IMEXMajor int
	CapsMajor int
}

// MIGState describes the MIG capability surface: which GPUs boot partitioned
// and how, so the agent can stage the cap device nodes and the mig-minors
// table a consumer needs to reach a MIG device it found through NVML.
//
// The instance IDs are compiled from the same profile the mock NVML library
// loads, via engine.DeclaredMIGLayout, so the two cannot name a partition
// differently.
type MIGState struct {
	// CapsMajor is the char-device major for /dev/nvidia-caps.
	CapsMajor int
	GPUs      []MIGGPU
}

// MIGGPU is one partitioned GPU. Minor is its device-node minor, which is how
// the capability names identify it.
type MIGGPU struct {
	Minor        int
	GPUInstances []MIGGPUInstance
}

// MIGGPUInstance is one GPU instance and the compute instances inside it.
type MIGGPUInstance struct {
	ID               uint32
	ComputeInstances []MIGComputeInstance
}

// MIGComputeInstance is one compute instance, which is one MIG device as a
// consumer sees it. UUID is what NVML reports for the partition, and the
// container runtime resolves an allocated partition by that name, so it is
// carried alongside the ID the capability names are keyed by.
type MIGComputeInstance struct {
	ID   uint32
	UUID string
}

// Partitioned reports whether any GPU boots with MIG partitions, which is what
// decides whether the MIG capability surface exists on this node at all.
func (m MIGState) Partitioned() bool {
	for _, gpu := range m.GPUs {
		if len(gpu.GPUInstances) > 0 {
			return true
		}
	}
	return false
}

// Caps allocates the node's MIG capability table.
//
// It lives on the state because two simulators consume it and they must agree
// exactly: one stages the chardevs and the mig-minors table, the other names
// those same chardevs in the CDI spec that delivers a partition into a
// container. Allocating twice from the same input would work until the two
// walked it in different orders, at which point a container would receive the
// node guarding a different partition than the one it was allocated.
func (m MIGState) Caps() []migcaps.Cap {
	gpus := make([]migcaps.GPU, 0, len(m.GPUs))
	for _, gpu := range m.GPUs {
		instances := make([]migcaps.GPUInstance, 0, len(gpu.GPUInstances))
		for _, gi := range gpu.GPUInstances {
			ids := make([]uint32, 0, len(gi.ComputeInstances))
			for _, ci := range gi.ComputeInstances {
				ids = append(ids, ci.ID)
			}
			instances = append(instances, migcaps.GPUInstance{ID: gi.ID, ComputeInstanceIDs: ids})
		}
		gpus = append(gpus, migcaps.GPU{Minor: gpu.Minor, GPUInstances: instances})
	}
	return migcaps.Caps(gpus)
}

// StateSource emits State observations.
// Watch sends the current State immediately on subscribe and pushes on change.
// A closed channel means the source is terminally done; the agent stops.
type StateSource interface {
	Watch(ctx context.Context) <-chan Update
	Close() error
}

// Update is one observation from a StateSource.
// Exactly one of State or Err is set.
// Err leaves the last good State in force; the agent does not reconcile.
type Update struct {
	State *State
	Err   error
	At    time.Time
}

// NICStatus says what the node does about an ignored NIC declaration, for
// the log, the node agent's Event and /readyz; empty when the declaration
// resolved.
func (s *State) NICStatus() string {
	switch {
	case s.NICError == "":
		return ""
	case s.NICsKept:
		return "NIC declaration ignored, keeping the NICs last resolved: " + s.NICError
	default:
		return "NIC declaration ignored, the node has no NICs until it resolves: " + s.NICError
	}
}

// PCIDomainState is what a node did about the PCI domains its profile
// declares and its host uses.
type PCIDomainState struct {
	// Off says why the node renders every domain as declared without looking
	// at the host; empty when it looked.
	Off string `json:"off,omitempty"`
	// Remaps are the declared domains the node renders as others, by
	// declared domain.
	Remaps []PCIDomainRemap `json:"remaps,omitempty"`
	// Problems are what the node renders although a consumer of a merged
	// /sys sees host functions beside or under the simulated ones.
	Problems []PCIDomainProblem `json:"problems,omitempty"`
}

// PCIDomainRemap is one declared PCI domain rendered as another.
type PCIDomainRemap struct {
	// From is the declared domain and To the rendered one, four lowercase
	// hex digits.
	From string `json:"from"`
	To   string `json:"to"`
	// Reason says which host functions use From.
	Reason string `json:"reason"`
}

// PCIDomainProblem is a clash the node renders anyway (fail open).
type PCIDomainProblem struct {
	// Reason is the Event reason: ReasonPCIDomainClash or
	// ReasonHostNICVisible.
	Reason  string `json:"reason"`
	Message string `json:"message"`
	// Subject is what the problem is about, such as a declared domain or a
	// host function's address. Two problems with one Reason and Subject are
	// the same problem, whatever counts their messages give.
	Subject string `json:"-"`
}

// same reports whether p and q are the same problem.
func (p PCIDomainProblem) same(q PCIDomainProblem) bool {
	if p.Subject == "" || q.Subject == "" {
		return p == q
	}
	return p.Reason == q.Reason && p.Subject == q.Subject
}

// Status is the pci-domains component of /readyz: degraded while a clash
// stands, never failing the probe. A host NIC in a declared domain is a note:
// after the move it sits in a domain apart from the simulated devices, which
// it never pairs with, so a merged /sys shows it as the extra real NIC it is.
func (p PCIDomainState) Status() health.Probe {
	if p.Off != "" {
		return health.Probe{OK: true, Reason: "off: " + p.Off}
	}
	var parts []string
	for _, r := range p.Remaps {
		parts = append(parts, r.Message())
	}
	for _, pr := range p.Problems {
		parts = append(parts, pr.Message)
	}
	if len(parts) == 0 {
		return health.Probe{OK: true, Reason: "every declared PCI domain renders as declared"}
	}
	clash := slices.ContainsFunc(p.Problems, func(pr PCIDomainProblem) bool { return pr.Reason != ReasonHostNICVisible })
	return health.Probe{OK: !clash, Reason: strings.Join(parts, "; ")}
}

// Message describes the remap for a log line, an Event and /readyz.
func (r PCIDomainRemap) Message() string {
	return "PCI domain " + r.From + " renders as " + r.To + ": " + r.Reason
}

// RDMAFabric reports whether the node shows RDMA devices, so the kernel
// modules that need a fabric load: on its NIC slots, whether they render any
// device, InfiniBand or RoCE; otherwise, whether the infiniband block is on.
func (s *State) RDMAFabric() bool {
	if s.RDMASource == RDMASourceNICSlots {
		return !s.RDMAOff && len(s.NICs.Devices) > 0
	}
	return s.NodeShape.Network.IBEnabled
}

// HostNICBinding binds one NIC slot to a host PCI device.
type HostNICBinding struct {
	Slot string `json:"slot"`
	// Address is the device, DDDD:BB:DD; the binding takes every function.
	Address string `json:"address"`
}

// HostNICFunctions are the addresses of every function the host NICs that
// fill NIC slots have.
func (s *State) HostNICFunctions() map[string]bool {
	out := map[string]bool{}
	for _, hn := range s.HostNICs {
		for _, f := range hn.Functions {
			out[f.Address] = true
		}
	}
	return out
}

// HostNICNUMANodes are, by function address, the NUMA nodes Mokka's /sys
// view shows for the functions of the host NICs that fill NIC slots, in
// place of the kernel's numa_node: the slot's, where it declares one. A VM
// with one NUMA node reports -1, which DRA drivers publish as no NUMA node
// at all, so a claim that aligns a GPU and a NIC on NUMA could never match.
func (s *State) HostNICNUMANodes() map[string]int {
	out := map[string]int{}
	for _, hn := range s.HostNICs {
		if hn.NUMANode < 0 {
			continue
		}
		for _, f := range hn.Functions {
			out[f.Address] = int(hn.NUMANode)
		}
	}
	return out
}

// LinksHostFunctions reports whether the rendered PCI tree shows functions
// of the node's own through links to its root complexes, which a container
// served the tree reads through the node's /sys/devices mounted at
// pcisysfs.HostSysMountPath.
func (s *State) LinksHostFunctions() bool {
	if s.RDMASource != RDMASourceNICSlots {
		return false
	}
	for _, hn := range s.HostNICs {
		for _, f := range hn.Functions {
			if f.Link != "" {
				return true
			}
		}
	}
	return false
}

// HostNIC is a host NIC that fills a NIC slot.
type HostNIC struct {
	Slot string
	// Address is the PCI device, DDDD:BB:DD.
	Address string
	// V3 is the ASIC UUID the slot pairs by, which the slot's other
	// functions, such as Data Direct ones, take so consumers pair them: the
	// device's own, or Mokka's when MokkaV3 is set. Empty when neither has
	// one, and the slot pairs with nothing.
	V3 string
	// HostV3 is the V3 the device's own VPD holds; empty without one.
	HostV3 string
	// MokkaV3 is set when the host's V3 is missing or shared with another
	// Mellanox NIC of the host, bound or not, so pairing by it would be
	// ambiguous: V3 is then the one a simulated NIC in the slot has, and
	// Mokka's /sys view shows it in the device's vpd (HostFunction.VPD).
	MokkaV3 bool
	// NUMANode is the NUMA node the slot declares for the device the host
	// NIC takes the place of, which Mokka's /sys view shows as each of its
	// functions' numa_node; -1 leaves the kernel's.
	NUMANode  int32
	Functions []HostFunction
}

// HostFunction is a PCI function of a host NIC, as the host's sysfs shows it.
type HostFunction struct {
	// Address is the DDDD:BB:DD.F address.
	Address string
	// Link is the target of the host's bus/pci/devices/<Address> link, such
	// as ../../../devices/pci0000:00/0000:00:1c.0/0000:05:00.0.
	Link string
	// RDMA are the RDMA devices on the function, such as mlx5_0.
	RDMA []string
	// VPD is the vpd file Mokka's /sys view shows in place of the host's:
	// the host's own bytes with Mokka's V3 (HostNIC.MokkaV3). Nil leaves the
	// host's.
	VPD []byte
}
