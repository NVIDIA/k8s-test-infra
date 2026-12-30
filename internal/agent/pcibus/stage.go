// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcibus

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/cpulist"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/cpulocality"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

const (
	// kernelDMIRelPath is the kernel's DMI directory relative to /sys;
	// /sys/class/dmi/id is a symlink to it.
	kernelDMIRelPath = "devices/virtual/dmi/id"
	// mockDMIRelPath is the same directory inside the rendered tree.
	mockDMIRelPath = pcisysfs.SysDevicesRelPath + "/virtual/dmi/id"
	// driverRootRelPath is the driver root. It mirrors a node root, so the PCI
	// tree is rendered a second time under it, at driver/sys, for consumers
	// that see the node only through the driver root.
	driverRootRelPath = "driver"
)

// dmiMountTargets are the DMI attributes a container reads through
// /sys/class/dmi/id. product_uuid identifies the node and the kernel shows it
// to root alone, so it is staged empty — a target to mount over, not a value.
var dmiMountTargets = []struct {
	name     string
	byValue  bool
	fileMode os.FileMode
}{
	{name: "product_name", byValue: true, fileMode: 0o444},
	{name: "product_uuid", byValue: false, fileMode: 0o400},
}

// stageDMI reproduces the node's DMI attributes inside the rendered tree.
// Serving the tree at /sys/devices replaces the directory /sys/class/dmi/id
// resolves into, so on any cluster a served container would otherwise read
// ENOENT where the node has values.
//
// Under kind it is worse than a missing value: the node image bind-mounts its
// own product files into every container, mount(8) cannot create a target on a
// read-only sysfs, and every served pod dies on "mount point does not exist".
//
// Deliberately not a machine-type mock — that is writeMachineType's job (#681).
func stageDMI(h *host.Host) error {
	kernelDir := h.SysPath(kernelDMIRelPath)
	if _, err := os.Stat(kernelDir); err != nil {
		// No kernel DMI means no hook to satisfy either: both test the host.
		return nil
	}

	mockDir := h.RootPath(mockDMIRelPath)
	if err := os.MkdirAll(mockDir, 0o755); err != nil {
		return err
	}

	for _, attr := range dmiMountTargets {
		var value []byte
		if attr.byValue {
			// Unreadable is not fatal: a mount target need not carry a value.
			value, _ = os.ReadFile(filepath.Join(kernelDir, attr.name))
		}
		if err := fsutil.Write(filepath.Join(mockDir, attr.name), value, attr.fileMode); err != nil {
			return fmt.Errorf("stage dmi %s: %w", attr.name, err)
		}
	}

	return nil
}

// stageSysfs renders the PCI sysfs tree under h.Root, plus the DMI mount
// targets a container served that tree needs. On a node whose RDMA devices
// come from its NIC slots, the tree also holds the NIC functions next to the
// GPUs, and each RDMA device and netdev in its function with its class link.
// With kernel set, every function also gets the files the kernel adds. A
// state with no PCI topology empties the tree and stages no DMI, since
// nothing is served. log, when set, reports NIC functions that don't fit.
func stageSysfs(h *host.Host, state *agent.State, kernel bool, log *nicLog) error {
	p := place(state, cpulocality.Online(h))
	log.report(p.fitErr)
	topo, ids, entries, dirs := p.topo, p.ids, p.entries, p.dirs
	slotted := state.RDMASource == agent.RDMASourceNICSlots

	// One list for both sides: each entry's directory in its function and
	// its class link come from one plan, and entries the state dropped leave
	// before their functions do.
	if slotted {
		// Render below reports the entries Plan leaves out.
		plan, _ := nicsysfs.Plan(entries, dirs)
		if err := nicsysfs.Retract(h.Root, plan, dirs); err != nil {
			zap.L().Error("NIC entries the state dropped not all removed", zap.Error(err))
		}
	} else if err := nicsysfs.Clear(h.Root); err != nil {
		return fmt.Errorf("clear NIC entries: %w", err)
	}

	// The CRI spec serves the tree under h.Root over /sys/devices, so its
	// host links point at the node's /sys/devices where the spec mounts it
	// beside. The DRA driver reads the driver root's copy from a mount of its
	// own and keeps the node's /sys, so that copy's links point there.
	for _, r := range []struct{ root, hostSys string }{
		{h.Root, pcisysfs.HostSysMountPath},
		{h.RootPath(driverRootRelPath), ""},
	} {
		if err := pcisysfs.Render(pcisysfs.Options{
			Topology:    topo,
			Identities:  ids,
			OverlayRoot: r.root,
			KernelFiles: kernel,
			HostLinks:   hostLinks(state),
			HostSys:     r.hostSys,
		}); err != nil {
			return fmt.Errorf("render under %s: %w", r.root, err)
		}
	}

	if slotted {
		// Fail open: an entry that can't be placed is left out, and the
		// others render.
		if err := nicsysfs.Render(nicsysfs.Options{
			Root: h.Root, NICs: entries, Dirs: dirs, NodeDesc: nodeDesc(state),
		}); err != nil {
			zap.L().Error("NIC RDMA devices and netdevs not all rendered", zap.Error(err))
		}
		if err := linkHostRDMA(h.Root, state); err != nil {
			zap.L().Error("host RDMA devices not all linked", zap.Error(err))
		}
	}

	if !state.HasPCITopology() {
		return nil
	}

	return stageDMI(h)
}

// nodeDesc is the host name rdma-ndd puts in node_desc. The captures show it
// where ib_umad loads, as on gb300, and leave node_desc empty where it
// doesn't, as on vrnvl72.
func nodeDesc(state *agent.State) string {
	if !state.NICs.RDMA.UMAD {
		return ""
	}
	return state.Node.NodeName
}

// placement is the PCI tree a state renders and, on a node on its NIC slots,
// the RDMA devices and netdevs to place in it.
type placement struct {
	topo    *pcisysfs.PCIeTopology
	ids     map[string]pcisysfs.PCI
	entries *nicstate.NICs
	dirs    map[string]string
	// fitErr says why the NIC functions don't render beside the GPUs.
	fitErr error
}

// place decides where everything of state renders, without writing it.
func place(state *agent.State, online []int) placement {
	p := placement{topo: buildTopology(state, online), ids: buildIdentities(state)}
	if state.RDMASource != agent.RDMASourceNICSlots {
		return p
	}
	// Fail open: the source resolved and checked this tree with the GPUs, so
	// a NIC tree that doesn't fit here is a bug, and the GPUs render as they
	// would without NICs rather than not at all. This covers withNICs only: a
	// tree that fits here but fails in pcisysfs.Render still fails the whole
	// stage, GPUs included.
	t, i, err := withNICs(p.topo, p.ids, &state.NICs, func(rc agent.RootComplex) string {
		return localCPUList(state, declaredOr(state, rc), online)
	})
	p.fitErr = err
	var nics *nicstate.NICs
	if err == nil {
		p.topo, p.ids, nics = t, i, &state.NICs
	}
	p.entries = entriesOf(nics, state.RDMAOff)
	p.dirs = entryDirs(p.topo, p.ids, nics)
	return p
}

// PlacedRDMADevices is the RDMA devices of a node on its NIC slots that
// pcibus renders, in the state's order, so the device classes ib renders name
// the same ones; the error says why any are left out. It renders nothing.
func PlacedRDMADevices(h *host.Host, state *agent.State) ([]nicstate.RDMADevice, error) {
	if state.RDMASource != agent.RDMASourceNICSlots {
		return nil, nil
	}
	p := place(state, cpulocality.Online(h))
	plan, err := nicsysfs.Plan(p.entries, p.dirs)
	if p.fitErr != nil {
		err = fmt.Errorf("NIC PCI functions not rendered: %w", p.fitErr)
	}
	placed := map[string]bool{}
	for _, e := range plan {
		if e.Kind == nicsysfs.RDMA {
			placed[e.Name] = true
		}
	}
	var out []nicstate.RDMADevice
	for _, d := range state.NICs.Devices {
		if placed[d.Name] {
			out = append(out, d)
		}
	}
	if len(out) == len(state.NICs.Devices) || state.RDMAOff {
		err = nil
	}
	return out, err
}

// entriesOf is what nicsysfs renders of nics: with the InfiniBand mock tier
// off (rdmaOff), the RDMA devices go, as on the legacy path, and so do the
// IPoIB netdevs, which the InfiniBand driver makes; the Ethernet netdevs
// stay.
func entriesOf(nics *nicstate.NICs, rdmaOff bool) *nicstate.NICs {
	if nics == nil || !rdmaOff {
		return nics
	}
	out := &nicstate.NICs{}
	for _, n := range nics.Netdevs {
		if n.LinkLayer != nicstate.LinkLayerInfiniBand {
			out.Netdevs = append(out.Netdevs, n)
		}
	}
	return out
}

// entryDirs is the directory of every PCI function the tree renders; nil
// when there are no NICs to place in them.
func entryDirs(topo *pcisysfs.PCIeTopology, ids map[string]pcisysfs.PCI, nics *nicstate.NICs) map[string]string {
	if nics == nil || topo == nil {
		return nil
	}
	dirs, err := pcisysfs.DeviceDirs(topo, ids)
	if err != nil {
		zap.L().Error("NIC RDMA devices and netdevs not rendered", zap.Error(err))
		return nil
	}
	return dirs
}

// shimGlob locates the shim in the container image. A package var so tests can
// exercise both branches without depending on what the host has installed.
var shimGlob = "/usr/local/lib/libmockfs.so*"

// stagePCIShim copies libmockfs.so* from /usr/local/lib into the driver
// lib directory so lspci inside a workload can be LD_PRELOAD-ed by the NRI
// plugin. Non-fatal when the shim is not built into the container image.
func stagePCIShim(h *host.Host) error {
	matches, _ := filepath.Glob(shimGlob)

	if len(matches) == 0 {
		zap.L().Debug("no libmockfs shim in image; skipping PCI shim staging")
		return nil
	}

	libDir := h.RootPath("driver/usr/local/lib")

	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return err
	}

	for _, src := range matches {
		dst := filepath.Join(libDir, filepath.Base(src))
		if err := fsutil.Copy(src, dst, 0o755); err != nil {
			return fmt.Errorf("stage %s: %w", filepath.Base(src), err)
		}
	}

	return nil
}

// buildTopology maps the state's reconciled layout onto the renderer's type.
// Returns nil when there is nothing to render, which Render treats as a no-op.
// online is the host's online CPUs, or nil when unknown; see hostLocal.
func buildTopology(state *agent.State, online []int) *pcisysfs.PCIeTopology {
	rcs := state.PCITopology()
	if len(rcs) == 0 {
		return nil
	}

	topo := &pcisysfs.PCIeTopology{RootComplexes: make([]pcisysfs.RootComplex, 0, len(rcs))}
	for _, rc := range rcs {
		topo.RootComplexes = append(topo.RootComplexes, pcisysfs.RootComplex{
			ID:       rc.ID,
			NUMANode: rc.NUMANode,
			Devices:  rc.DeviceBDFs,
			CPUList:  localCPUList(state, rc, online),
		})
	}

	return topo
}

// declaredOr is the root complex the profile declares with rc's ID, which
// carries its CPU affinity, or rc when the profile declares none.
func declaredOr(state *agent.State, rc agent.RootComplex) agent.RootComplex {
	for _, d := range state.NodeShape.Topology.RootComplexes {
		if d.ID == rc.ID {
			return d
		}
	}
	return rc
}

// nicLog logs NIC functions that don't fit the GPUs' tree once per error,
// rather than on every reconcile, and logs when they fit again.
type nicLog struct {
	mu   sync.Mutex
	last string
}

func (l *nicLog) report(err error) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case err != nil && err.Error() != l.last:
		zap.L().Error("NIC PCI functions not rendered; the GPUs render without them", zap.Error(err))
		l.last = err.Error()
	case err == nil && l.last != "":
		zap.L().Info("NIC PCI functions rendered again")
		l.last = ""
	}
}

// reason is what /readyz shows while the NIC functions don't render.
func (l *nicLog) reason() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == "" {
		return ""
	}
	return "NIC PCI functions not rendered; the GPUs render without them: " + l.last
}

// localCPUList is the CPU list local to rc, or empty when the profile
// declares no root complexes to place CPUs by.
func localCPUList(state *agent.State, rc agent.RootComplex, online []int) string {
	if len(state.NodeShape.Topology.RootComplexes) == 0 {
		return ""
	}
	return cpulist.Format(cpulocality.Local(rc, state.NodeShape.Topology.CoresPerNUMA, online, state.NodeShape.NUMA))
}

// buildIdentities maps each PCI function's lowercased BDF to its identity for
// the renderer's attribute files (vendor, device, class, config space).
//
// This is the one place that knows which kind of hardware a BDF names, so it is
// where the class is decided: a GPU enumerates as a 3D controller, an NVSwitch
// as a bridge. Getting that wrong is not cosmetic — GPU Feature Discovery reads
// the class out of this tree to derive nvidia.com/gpu.mode.
func buildIdentities(state *agent.State) map[string]pcisysfs.PCI {
	ids := make(map[string]pcisysfs.PCI, len(state.Devices)+len(state.Switches))

	for _, d := range state.Devices {
		if d.PCIBusID == "" {
			continue
		}

		id := pcisysfs.PCI{
			BusID:       d.PCIBusID,
			DeviceID:    d.PCIDeviceID,
			SubsystemID: d.PCISubsystemID,
			Class:       pcisysfs.PCIClass3DController,
		}
		if g := d.VGPUGuest; g != nil {
			id.VGPUHostDriver = &pcisysfs.VGPUHostDriver{Version: g.HostDriverVersion, Branch: g.HostDriverBranch}
		}
		ids[strings.ToLower(d.PCIBusID)] = id
	}

	for _, sw := range state.Switches {
		if sw.PCIBusID == "" {
			continue
		}

		ids[strings.ToLower(sw.PCIBusID)] = pcisysfs.PCI{
			BusID:       sw.PCIBusID,
			DeviceID:    sw.PCIDeviceID,
			SubsystemID: sw.PCISubsystemID,
			Class:       pcisysfs.PCIClassBridge,
		}
	}

	return ids
}

// hostLinks are the functions of the host NICs that fill NIC slots, which
// the tree shows as the node's kernel has them, so a GPU container, whose
// /sys/bus/pci is the tree, finds them beside the simulated GPUs.
func hostLinks(state *agent.State) []pcisysfs.HostLink {
	if state.RDMASource != agent.RDMASourceNICSlots {
		return nil
	}
	var out []pcisysfs.HostLink
	for _, hn := range state.HostNICs {
		for _, f := range hn.Functions {
			if f.Link != "" {
				out = append(out, pcisysfs.HostLink{Address: f.Address, Target: f.Link})
			}
		}
	}
	return out
}

// linkHostRDMA links each RDMA device of a host NIC that fills a NIC slot
// into the tree's class/infiniband, through its function's host link, as the
// kernel links it, so a reader of the tree's class, such as nvidia-smi topo
// in a GPU container, lists it as a NIC. A link to a host device no slot
// holds any more goes; one whose root complex the tree no longer links is
// nicsysfs.Retract's.
func linkHostRDMA(root string, state *agent.State) error {
	want := hostRDMATargets(root, state)
	errs := []error{unlinkHostRDMA(root, want)}
	if len(want) == 0 {
		return errors.Join(errs...)
	}
	class := filepath.Join(root, nicsysfs.ClassInfiniband)
	if err := os.MkdirAll(class, 0o755); err != nil {
		return err
	}
	for name, target := range want {
		errs = append(errs, linkHostRDMADevice(root, name, target))
	}
	return errors.Join(errs...)
}

// hostRDMATargets are the class links linkHostRDMA makes, by RDMA device
// name: those of the host functions the tree links (hostLinks).
func hostRDMATargets(root string, state *agent.State) map[string]string {
	want := map[string]string{}
	if state.RDMASource != agent.RDMASourceNICSlots {
		return want
	}
	for _, hn := range state.HostNICs {
		for _, f := range hn.Functions {
			fn := strings.TrimPrefix(filepath.Clean(f.Link), "../../../") // devices/<root>/.../<bdf>
			if f.Link == "" || !pcisysfs.InLinkedRoot(root, filepath.Join("sys", fn)) {
				continue // the topology renders this root complex itself
			}
			for _, name := range f.RDMA {
				want[name] = filepath.Join("../..", fn, "infiniband", name)
			}
		}
	}
	return want
}

// unlinkHostRDMA removes the class links into a linked root that want
// doesn't hold.
func unlinkHostRDMA(root string, want map[string]string) error {
	entries, err := os.ReadDir(filepath.Join(root, nicsysfs.ClassInfiniband))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		rel := filepath.Join(nicsysfs.ClassInfiniband, e.Name())
		if _, ok := want[e.Name()]; !ok && pcisysfs.LinksIntoHost(root, rel) {
			errs = append(errs, os.Remove(filepath.Join(root, rel)))
		}
	}
	return errors.Join(errs...)
}

// linkHostRDMADevice links the host RDMA device name to target, unless a
// simulated device has the name.
func linkHostRDMADevice(root, name, target string) error {
	rel := filepath.Join(nicsysfs.ClassInfiniband, name)
	path := filepath.Join(root, rel)
	if old, err := os.Readlink(path); err == nil && old == target {
		return nil
	}
	if _, err := os.Lstat(path); err == nil && !pcisysfs.LinksIntoHost(root, rel) {
		return fmt.Errorf("%s: a simulated RDMA device has the host's name", name)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, path)
}
