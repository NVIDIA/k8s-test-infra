// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// On a node whose RDMA devices come from its NIC slots (State.RDMASource),
// pcibus renders every device, port and netdev in the overlay root, and this
// simulator keeps the rest of the RDMA stack there: the device classes, the
// tools and shims, the mock-ib daemon, and the subnet manager's LIDs. It
// writes the renderer's files only through nicsysfs.WriteRuntime. Every other
// node runs the legacy code in ib.go and stage.go, unchanged.

// compatLinks make the legacy root, ib/, show the overlay root's RDMA tree on
// a node on its NIC slots. The agent container's MOCK_IB_ROOT is fixed by the
// chart to the legacy root, so the tools exec'd there find the node's devices
// through them; the NRI plugin points other containers at the overlay root.
var compatLinks = map[string]string{
	"sys/class/infiniband":       "../../../sys/class/infiniband",
	"sys/class/infiniband_mad":   "../../../sys/class/infiniband_mad",
	"sys/class/infiniband_verbs": "../../../sys/class/infiniband_verbs",
	"sys/class/net":              "../../../sys/class/net",
	"dev/infiniband":             "../../dev/infiniband",
}

// stageNICSlots is Stage on a node on its NIC slots. It is separate from
// stageLegacy because it builds no tree of its own: pcibus renders the RDMA
// devices below their NICs' PCI functions, so this path only adds the
// infiniband classes that point at them, and the ib root links to the node's
// sysfs in place of the legacy tree.
func (s *Simulator) stageNICSlots(state *agent.State) error {
	root := s.host.Root
	s.ibRootPath.Store(&root)

	// The devices pcibus renders, so the classes, the shape and the sweep
	// never name one sys/class/infiniband lacks.
	placed, err := pcibus.PlacedRDMADevices(s.host, state)
	s.reportPlaced(err, len(placed), len(state.NICs.Devices))
	devices := classDevices(placed)
	simulating := s.opts.Mode != ModeOff && len(devices) > 0
	zap.L().Debug("resolved ib stage decision", zap.String("rdma_source", state.RDMASource),
		zap.String("mode", string(s.opts.Mode)), zap.Int("rdma_devices", len(devices)),
		zap.Bool("simulating", simulating))

	if !simulating {
		devices = nil
	}
	umad := umadOf(state.NICs.RDMA)
	if err := s.renderClasses(root, devices, umad); err != nil {
		return fmt.Errorf("render RDMA device classes: %w", err)
	}
	s.deviceFiles(root, devices, umad)
	// The legacy tree goes; its root shows this node's instead.
	if err := stageCompatLinks(s.host); err != nil {
		return err
	}

	s.recordShape(nicShape(placed))
	sweep := sweepPorts(state, placed, simulating)
	s.sweep.Store(&sweep)

	if err := writeRDMASource(s.host, state.RDMASource); err != nil {
		return err
	}
	if !simulating {
		if err := retractTools(s.host); err != nil {
			return err
		}
		s.ready.Store(true)
		zap.L().Info("simulator staged; not simulating", zap.String("simulator", name))
		return nil
	}
	for _, stage := range []func(*host.Host) error{stageIBTools, stageVerbsConfig, stageCheckFabric} {
		if err := stage(s.host); err != nil {
			return err
		}
	}
	s.ready.Store(true)
	zap.L().Info("simulator staged", zap.String("simulator", name), zap.String("rdma_source", state.RDMASource))
	return nil
}

// leaveNICSlots removes what stageNICSlots made, on a node on the legacy
// path, before the legacy tree renders: a compat link would otherwise take
// the legacy writes into the overlay root. It removes the recorded source,
// which reads as legacy when missing, so the overlay root is what a node that
// never left the legacy path has.
func (s *Simulator) leaveNICSlots() error {
	h := s.host
	s.sweep.Store(nil)
	s.reason.Store(nil)
	s.filesReason.Store(nil)
	errs := []error{
		s.clearDeviceFiles(),
		fsutil.Remove(h.RootPath(ibroot.File)),
	}
	for rel := range compatLinks {
		full := filepath.Join(ibRoot(h), rel)
		if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			errs = append(errs, os.Remove(full))
		}
	}
	return errors.Join(errs...)
}

// stageCompatLinks makes the legacy root hold compatLinks and nothing else.
// A root that already does is left alone, so a reader never finds it empty.
func stageCompatLinks(h *host.Host) error {
	legacy := ibRoot(h)
	if compatLinksStaged(legacy) {
		return nil
	}
	if err := removeTree(legacy); err != nil {
		return err
	}
	var errs []error
	for rel, target := range compatLinks {
		errs = append(errs, fsutil.Symlink(target, filepath.Join(legacy, rel)))
	}
	return errors.Join(errs...)
}

// compatLinksStaged reports whether legacy holds exactly compatLinks and the
// directories above them.
func compatLinksStaged(legacy string) bool {
	want := map[string]bool{"sys": true, "sys/class": true, "dev": true}
	for rel := range compatLinks {
		want[rel] = true
	}
	found := 0
	err := filepath.WalkDir(legacy, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(legacy, p) // p is below legacy, so Rel can't fail
		if rel == "." {
			return nil
		}
		if !want[rel] {
			return errors.New("unexpected " + rel)
		}
		found++
		if target, ok := compatLinks[rel]; ok {
			if cur, err := os.Readlink(p); err != nil || cur != target {
				return errors.New("stale " + rel)
			}
		}
		return nil
	})
	return err == nil && found == len(want)
}

// writeRDMASource records the node's RDMA source for the NRI plugin.
func writeRDMASource(h *host.Host, source string) error {
	return fsutil.Write(h.RootPath(ibroot.File), []byte(source+"\n"), 0o644)
}

// reportPlaced logs, and keeps for /readyz, why pcibus leaves some of the
// state's RDMA devices out, once per change.
func (s *Simulator) reportPlaced(err error, placed, total int) {
	reason := ""
	if err != nil {
		reason = fmt.Sprintf("%d of %d RDMA devices rendered; the classes name those only: %v", placed, total, err)
	}
	if prev := s.reason.Swap(&reason); prev == nil || *prev != reason {
		if reason != "" {
			zap.L().Error(reason)
		}
	}
}

// Reason says why the node shows fewer RDMA devices than its state declares,
// and why it lacks some of their device files, or nothing.
func (s *Simulator) Reason() string {
	var reasons []string
	for _, r := range []*string{s.reason.Load(), s.filesReason.Load()} {
		if r != nil && *r != "" {
			reasons = append(reasons, *r)
		}
	}
	return strings.Join(reasons, "; ")
}

// deviceFiles stages the RDMA device files of devices, or, on a node that
// simulates none, clears the reason it would give for lacking them.
func (s *Simulator) deviceFiles(root string, devices []sysfs.ClassDevice, umad sysfs.UMAD) {
	if len(devices) == 0 {
		s.reportDeviceFiles("")
		return
	}
	s.stageDeviceFiles(root, devices, umad)
}

// renderClasses renders the RDMA device classes of devices. No devices
// clears them, device files and placeholders included.
func (s *Simulator) renderClasses(root string, devices []sysfs.ClassDevice, umad sysfs.UMAD) error {
	if len(devices) == 0 {
		return s.clearDeviceFiles()
	}
	return sysfs.RenderNICClasses(root, devices, umad)
}

// clearDeviceFiles removes the RDMA device classes and device files, and
// forgets the placeholders, which went with them.
func (s *Simulator) clearDeviceFiles() error {
	s.placeholders.mu.Lock()
	defer s.placeholders.mu.Unlock()
	s.placeholders.names, s.placeholders.mknod = nil, nil
	return sysfs.ClearNICClasses(s.host.Root)
}

// stageDeviceFiles makes the RDMA device files of devices, which fail open:
// a node without them still simulates its RDMA devices, and a pod that
// requests one gets no device files. They take rdmadev.Major, so a kernel
// that already has a driver on it, or whose /proc/devices can't be read to
// tell, gets none, since a file could open that driver's device.
func (s *Simulator) stageDeviceFiles(root string, devices []sysfs.ClassDevice, umad sysfs.UMAD) {
	mknod := s.opts.Mknod
	if mknod == nil {
		mknod = rdmadev.Mknod
	}
	why := ""
	procDevices, err := os.ReadFile(s.host.ProcPath("devices"))
	switch {
	case err != nil:
		mknod, why = nil, fmt.Sprintf("no RDMA device files: cannot tell whether the kernel uses character major %d: %v", rdmadev.Major, err)
	case rdmadev.InUse(procDevices, rdmadev.Major):
		mknod, why = nil, fmt.Sprintf("no RDMA device files: the kernel has a character driver on major %d, which they would take", rdmadev.Major)
	}
	s.placeholders.mu.Lock()
	if mknod == nil {
		// The placeholders go with the device files.
		s.placeholders.names = nil
	}
	err = sysfs.StageDeviceFiles(root, devices, umad, mknod, slices.Sorted(maps.Keys(s.placeholders.names)))
	s.placeholders.root, s.placeholders.mknod = root, mknod
	s.placeholders.mu.Unlock()
	if err != nil {
		why = "some RDMA device files are missing: " + err.Error()
	}
	s.reportDeviceFiles(why)
}

// maxPlaceholders bounds the placeholders a node keeps: a node has a few
// RDMA device files per port, and each placeholder stands in for one.
const maxPlaceholders = 256

// MakeRDMAPlaceholders makes a placeholder under each of names that the
// node's RDMA device files lack, and keeps it on every later render until
// the device files are cleared. The NRI plugin asks for them while it
// decides a container's adjustment (see package internal/nri/inject); for a
// container picked by the host-sys label alone, such as dranet, it holds no
// staging lock then, so the placeholders' own lock alone orders a request
// against a render or a clear. It fails on a node that stages no device files, as one off its
// NIC slots or whose kernel uses rdmadev.Major, and past maxPlaceholders.
func (s *Simulator) MakeRDMAPlaceholders(names []string) error {
	p := &s.placeholders
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mknod == nil {
		return errors.New("this node stages no RDMA device files")
	}
	added := 0
	for _, name := range names {
		if !p.names[name] {
			added++
		}
	}
	if len(p.names)+added > maxPlaceholders {
		return fmt.Errorf("the node keeps %d RDMA placeholders already; %d more would pass the limit of %d", len(p.names), added, maxPlaceholders)
	}
	err := sysfs.MakePlaceholders(p.root, names, p.mknod)
	if p.names == nil {
		p.names = map[string]bool{}
	}
	// A request that fails part way still keeps the placeholders it made:
	// the plugin asks for no name the directory already has, so another
	// container may bind them before the next render would prune them.
	for _, name := range names {
		if err == nil || p.present(name) {
			p.names[name] = true
		}
	}
	if err != nil {
		return err
	}
	zap.L().Info("made RDMA placeholders", zap.Strings("names", names))
	return nil
}

// present says whether name is a valid placeholder name that the staged
// directory holds.
func (p *placeholders) present(name string) bool {
	if rdmadev.ValidPlaceholderName(name) != nil {
		return false
	}
	_, err := os.Lstat(filepath.Join(p.root, ibroot.DevRelPath, name))
	return err == nil
}

// reportDeviceFiles logs, and keeps for /readyz, why the node lacks some of
// its RDMA device files, once per change.
func (s *Simulator) reportDeviceFiles(why string) {
	if prev := s.filesReason.Swap(&why); (prev == nil || *prev != why) && why != "" {
		zap.L().Warn(why)
	}
}

// umadOf is what ib_umad shows under the node's RDMA software settings. A
// mode the declaration checked can't fail to parse; the kernel's 600 stands
// in if it does.
func umadOf(rdma nicstate.RDMA) sysfs.UMAD {
	mode, err := strconv.ParseUint(rdma.UMADMode, 8, 32)
	if err != nil {
		mode = 0o600
	}
	return sysfs.UMAD{Loaded: rdma.UMAD, Mode: os.FileMode(mode)}
}

func classDevices(devs []nicstate.RDMADevice) []sysfs.ClassDevice {
	out := make([]sysfs.ClassDevice, 0, len(devs))
	for _, d := range devs {
		cd := sysfs.ClassDevice{Name: d.Name}
		for _, p := range d.Ports {
			// ib_umad gives a port an issm only where the driver reports a
			// subnet-management interface: on InfiniBand without planes.
			cd.Ports = append(cd.Ports, sysfs.ClassPort{Number: p.Number, SMI: p.Technology == v1alpha1.NICTechnologyIB && p.Planes == 0})
		}
		out = append(out, cd)
	}
	return out
}

// nicShape is the shape of a node on its NIC slots, so a change restarts the
// daemon and daemonExpected sees the devices. Only identity counts: a
// device's name and GUID, and each port's link layer and the GUID and GID 0
// that Scan advertises.
func nicShape(devs []nicstate.RDMADevice) stagedShape {
	var b strings.Builder
	for _, d := range devs {
		b.WriteString(d.Name + "=" + d.NodeGUID)
		for _, p := range d.Ports {
			b.WriteString("," + strconv.Itoa(p.Number) + string(p.Technology) + "/" + p.GUID)
			for _, g := range p.GIDs {
				if g.Index == 0 {
					b.WriteString("/" + g.Address)
				}
			}
		}
		b.WriteString(";")
	}
	return stagedShape{slots: b.String()}
}

// sweepPort is one InfiniBand port the subnet manager gives a LID.
type sweepPort struct {
	device string
	port   int
	lid    uint16
}

// sweepPorts are the InfiniBand ports of the placed devices, each with its
// LID. A LID counts every port the state declares, so a device left out moves
// no other's. With the node not simulating, no subnet manager runs and there
// are none.
func sweepPorts(state *agent.State, placed []nicstate.RDMADevice, simulating bool) []sweepPort {
	if !simulating {
		return []sweepPort{}
	}
	in := map[string]bool{}
	for _, d := range placed {
		in[d.Name] = true
	}
	var all []sweepPort
	for _, d := range state.NICs.Devices {
		for _, p := range d.Ports {
			if p.Technology == v1alpha1.NICTechnologyIB {
				all = append(all, sweepPort{device: d.Name, port: p.Number})
			}
		}
	}
	ports := make([]sweepPort, 0, len(all))
	for i, p := range all {
		if in[p.device] {
			p.lid = sysfs.LID(state.Node.NodeName, i, len(all))
			ports = append(ports, p)
		}
	}
	return ports
}

// sweepLIDs is the mock subnet manager's sweep: every InfiniBand port the
// renderer shows without a LID gets its LID, and the SM's LID with it. A port
// that has one keeps it, and a port that needs one takes a LID of the node's
// bucket that no port holds, so a kept LID never repeats. Start and Reload
// sweep on the Stage barrier, while the renderer writes nothing and before
// the Apply wave publishes the tree.
func (s *Simulator) sweepLIDs() {
	ports, root := s.sweep.Load(), s.ibRootPath.Load()
	if ports == nil || root == nil {
		return
	}
	held := map[uint16]bool{}
	var need []sweepPort
	for _, p := range *ports {
		cur, err := nicsysfs.ReadRuntime(*root, nicsysfs.RDMA, p.device, lidFile(p.port))
		if err != nil {
			zap.L().Warn("no LID file to sweep", zap.String("device", p.device), zap.Error(err))
			continue
		}
		if v, err := strconv.ParseUint(strings.TrimPrefix(cur, "0x"), 16, 16); err == nil && v != 0 {
			held[uint16(v)] = true
			continue
		}
		need = append(need, p)
	}
	for _, p := range need {
		lid := freeLID(p.lid, *ports, held)
		held[lid] = true
		for rel, value := range map[string]string{
			lidFile(p.port):                        fmt.Sprintf("0x%04x", lid),
			fmt.Sprintf("ports/%d/sm_lid", p.port): smLID,
		} {
			if err := nicsysfs.WriteRuntime(*root, nicsysfs.RDMA, p.device, rel, value); err != nil {
				zap.L().Warn("LID not written", zap.String("device", p.device), zap.String("file", rel), zap.Error(err))
			}
		}
	}
}

func lidFile(port int) string { return fmt.Sprintf("ports/%d/lid", port) }

// freeLID is want, or the first LID of the node's bucket no port holds when a
// kept LID already took it. The bucket has a LID for every port, so one is
// free.
func freeLID(want uint16, bucket []sweepPort, held map[uint16]bool) uint16 {
	if !held[want] {
		return want
	}
	for _, q := range bucket {
		if !held[q.lid] {
			return q.lid
		}
	}
	return want
}

// smLID is the subnet manager's LID, as the legacy tree shows it.
const smLID = "0x0001"
