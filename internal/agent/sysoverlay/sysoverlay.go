// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package sysoverlay keeps the layer of the merged /sys: the directory the
// NRI plugin stacks, as an overlay, over the hostPath /sys of the node daemons
// it selects (MEP-0014, "ports" mode). The layer holds the simulated PCI tree
// beside the node's own devices, and a device link for each live simulated
// port, so a node daemon finds each simulated interface's PCI function while
// the node's own entries stay the kernel's live ones. It also holds the
// simulated RDMA devices' class links and their ports' ib_umad entries,
// which the plugin stacks over the node's /sys/class/infiniband,
// infiniband_verbs and infiniband_mad where the kernel has them, and each
// simulated port's class link into its NIC function's net/<port>, which it
// stacks over the node's /sys/class/net.
// A node whose kernel lacks a class gets the module that creates it loaded
// (ib_core, ib_uverbs, ib_umad), unless the node agent was told not to; a
// module is never unloaded. The feature, its
// /readyz component and its Events are named after the overlay (sys-overlay);
// the directory and the layout package (syslayer) after the layer it stacks.
// See package syslayer for the layout.
//
// Before the plugin may emit any overlay, the agent probes, in a child
// process with a private mount namespace, that the kernel accepts sysfs as an
// overlay lower layer; a refused probe is retried with a backoff from 10
// seconds to 15 minutes. A port is listed only while its interface exists on
// the node, because the plugin mounts over the kernel's entry for it.
//
// Every change to the layer is made in place: a running consumer's overlay
// keeps serving the old content of an entry that was deleted and created
// again, so files are rewritten through their inode (fsutil.WriteInPlace) and
// an entry is removed only when the rendered tree no longer has it, or, for a
// port's device link, when the port is no longer live.
//
// A missing character device fault (MEP-0020) is the one exception: it takes
// a device's umad, issm and uverbs entries out of the RDMA classes the node
// lacks, and puts them back when it clears. The plugin binds those classes
// from the layer rather than overlaying them, so a removed entry is gone by
// name as well and one put back reads at once. An entry comes back whole,
// built aside and moved in, never as a directory without its ibdev. Classes
// the node has stay overlaid and keep every entry; the fault applier reports
// the fault as not applied there.
//
// FinishStage copies the PCI tree for selected pods under the staging lock.
// Apply adds the network surfaces only on nodes with NIC slots and the
// NodeNetworkSurfaces gate on. Each has its own current-boot marker.
package sysoverlay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

const name = "sys-overlay"

// Event reasons the simulator records on the node agent's pod.
const (
	ReasonUnavailable = "SysOverlayUnavailable"
	ReasonAvailable   = "SysOverlayAvailable"
	ReasonUnlinked    = "SysOverlayPortUnlinked"
	ReasonIncomplete  = "SysOverlayIncomplete"
	ReasonRDMAClash   = "SysOverlayRDMANameClash"
)

// Options are the node agent's settings for the simulator; the probe is an
// option so tests can stand in for a kernel that refuses the overlay.
type Options struct {
	// PCIDiscovery prepares the PCI view before NRI admits selected pods.
	PCIDiscovery bool
	// Enabled is the NodeNetworkSurfaces gate.
	Enabled bool
	// Events records on the node agent's pod; nil records nothing.
	Events agent.Events
	// Board is where the sys-overlay component of /readyz goes. It is
	// required: a simulator without one would leave /readyz silently.
	Board *health.Board
	// Probe checks that the kernel accepts node, a sysfs directory, as an
	// overlay lower layer below layer. Nil probes with a real mount.
	Probe func(layer, node string) error
	// ProbeRetry is how long after a refused probe the simulator probes
	// again; each further refusal doubles it, up to maxProbeRetry. Zero uses
	// defaultProbeRetry.
	ProbeRetry time.Duration
	// StagingLockPath is the agent's staging lock, which a retry holds
	// shared while it updates the layer; empty takes none.
	StagingLockPath string
	// LoadModule loads a kernel module on the node, such as ib_core for a
	// kernel without /sys/class/infiniband. Nil loads none.
	LoadModule func(module string) error
	// MissingCharDevices are the RDMA devices whose character devices a NIC
	// fault takes away, from the agent's one NIC fault source. Nil takes
	// none.
	MissingCharDevices func() []string
}

// rdmaModules are the kernel modules that create each RDMA class directory,
// in the order they load: ib_uverbs needs ib_core.
var rdmaModules = []struct{ class, module string }{
	{syslayer.ClassInfinibandRelPath, "ib_core"},
	{syslayer.ClassInfinibandVerbsRelPath, "ib_uverbs"},
	{syslayer.ClassInfinibandMADRelPath, "ib_umad"},
}

// moduleLoadTimeout bounds one modprobe.
const moduleLoadTimeout = 30 * time.Second

// Retry delays for a node that cannot serve the layer. A kernel that refuses
// the overlay will keep refusing it, so the retries slow down to a few an
// hour; one that failed for a passing reason, such as the probe's timeout or
// a failed copy, is served soon.
const (
	defaultProbeRetry = 10 * time.Second
	maxProbeRetry     = 15 * time.Minute
)

// Simulator owns the layer between agent restarts as well: the layer
// outlives it, because running consumers keep it as a lower layer.
type Simulator struct {
	host *host.Host
	opts Options

	mu sync.Mutex
	// off says why the node serves no merged /sys, empty when it does.
	off string
	// unavailable says why the node cannot serve the layer: the kernel
	// refused the overlay, or the layer could not be written. Empty while
	// it serves. accepted says the kernel accepted the overlay once.
	unavailable string
	accepted    bool
	// incomplete says what the last pass failed to write beyond the root
	// complexes, which the layer serves without until a retry writes it.
	incomplete string
	// unlinked lists the live ports left without a device link, and why.
	unlinked []unlinkedPort
	// rdmaClashes names the node's own RDMA devices that simulated ones of
	// the same name hide in a selected container. noRDMAClass names the RDMA
	// classes with simulated entries that the node has no directory of to
	// stack them over, and noRDMAClassWhy why loading its module did not
	// make one.
	rdmaClashes    []string
	noRDMAClass    []string
	noRDMAClassWhy string
	// loaded holds each RDMA module the simulator tried to load and the
	// error, nil once loaded. A module is tried once per agent process.
	// Only a pass that holds work uses it.
	loaded map[string]error
	// hidden are the devices whose character devices the last pass took out
	// of the layer, sorted. Only a pass that holds work uses it.
	hidden []string
	// retry is the delay before the next retry of an unavailable layer; retrying
	// says one is scheduled, and stopped that the agent stopped. staged says
	// the latest Stage wave succeeded: the agent applies only after one, and
	// a failed one can leave the rendered tree half written.
	retry    time.Duration
	retrying bool
	stopped  bool
	staged   bool
	timer    *time.Timer

	// work serializes the passes that change the layer: Apply, a retry and
	// following the ports.
	work sync.Mutex

	// FinishStage also holds work when updating these PCI flags.
	pciWanted bool
	pciReady  bool
}

var (
	_ agent.Simulator         = (*Simulator)(nil)
	_ agent.Applier           = (*Simulator)(nil)
	_ agent.LivePortsFollower = (*Simulator)(nil)
	_ agent.NICFaultsFollower = (*Simulator)(nil)
)

// New returns the simulator for h. It fails without a Board.
func New(h *host.Host, opts Options) (*Simulator, error) {
	if opts.Board == nil {
		return nil, errors.New("sys-overlay: a health Board is required")
	}
	if opts.Events == nil {
		opts.Events = noEvents{}
	}
	if opts.Probe == nil {
		opts.Probe = probeOverlay
	}
	if opts.ProbeRetry <= 0 {
		opts.ProbeRetry = defaultProbeRetry
	}
	return &Simulator{host: h, opts: opts, off: "not staged yet", retry: opts.ProbeRetry, loaded: map[string]error{}}, nil
}

// Name is also the /readyz component, named after the overlay the plugin
// mounts rather than the layer directory (see the package comment).
func (s *Simulator) Name() string { return name }

// Ready implements agent.Simulator. The surface never fails the node; the
// sys-overlay component on the Board says how it degraded.
func (s *Simulator) Ready() bool { return true }

// publish sets the sys-overlay component of /readyz on the Board. It is up
// while the node serves the merged /sys, or serves none by design, with the
// reason; it is down, without failing /readyz, while the node cannot serve
// the layer or serves it without some entries. A node's own RDMA devices
// that simulated ones hide, and RDMA classes the node lacks, are notes: the
// component stays up and names them.
func (s *Simulator) publish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var degraded []string
	if s.incomplete != "" {
		degraded = append(degraded, incompleteReason(s.incomplete))
	}
	if len(s.unlinked) > 0 {
		degraded = append(degraded, unlinkedReason(s.unlinked))
	}
	var notes []string
	if len(s.rdmaClashes) > 0 {
		notes = append(notes, rdmaClashReason(s.rdmaClashes))
	}
	if len(s.noRDMAClass) > 0 {
		notes = append(notes, noRDMAClassReason(s.noRDMAClass, s.noRDMAClassWhy))
	}
	probe := health.OK()
	switch {
	case s.off != "":
		probe = health.Probe{OK: true, Reason: "off: " + s.off}
	case s.unavailable != "":
		probe = health.Probe{Reason: s.unavailable}
	case len(degraded) > 0:
		probe = health.Probe{Reason: strings.Join(append(degraded, notes...), "; ")}
	case len(notes) > 0:
		probe = health.Probe{OK: true, Reason: strings.Join(notes, "; ")}
	}
	s.opts.Board.Set(name, probe)
}

// Stage suspends retries until the agent applies a successful wave.
func (s *Simulator) Stage(context.Context, *agent.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.staged = false
	return nil
}

// Apply maintains the network view independently of PCI discovery. The
// health board reports failures so the node can still serve its GPUs.
func (s *Simulator) Apply(_ context.Context, state *agent.State) error {
	s.work.Lock()
	defer s.work.Unlock()
	s.mu.Lock()
	s.stopped = false
	s.staged = true
	s.mu.Unlock()
	switch {
	case !s.opts.Enabled:
		s.withdraw("the NodeNetworkSurfaces feature gate is off")
	case !state.NetworkSurfaces:
		s.withdraw("the profile declares no NIC slots")
	default:
		s.serve()
	}
	if s.retryPCI() {
		s.scheduleRetry(true)
	}
	s.publish()
	return nil
}

// FollowLivePorts serves the layer again, as Apply did, so the ports the
// live-ports file now lists get their links and those it no longer lists lose
// them. A node that doesn't serve the layer, or whose last Stage wave failed,
// keeps it as it is. The agent calls it between reconciles, so no Stage wave
// changes the rendered tree while it copies it.
func (s *Simulator) FollowLivePorts(context.Context) {
	s.work.Lock()
	defer s.work.Unlock()
	s.mu.Lock()
	serving := !s.stopped && s.staged && s.off == ""
	s.mu.Unlock()
	if !serving {
		return
	}
	s.serve()
	s.publish()
}

// FollowNICFaults serves the layer again, as FollowLivePorts does, when the
// devices whose character devices a fault takes away change. Other faults
// change no entry of the layer, and a growing counter signals every second.
func (s *Simulator) FollowNICFaults(context.Context) {
	s.work.Lock()
	defer s.work.Unlock()
	s.mu.Lock()
	serving := !s.stopped && s.staged && s.off == ""
	s.mu.Unlock()
	if !serving || slices.Equal(s.missingCharDevices(), s.hidden) {
		return
	}
	s.serve()
	s.publish()
}

// missingCharDevices are the devices a fault takes the character devices of,
// sorted.
func (s *Simulator) missingCharDevices() []string {
	if s.opts.MissingCharDevices == nil {
		return nil
	}
	devices := slices.Clone(s.opts.MissingCharDevices())
	slices.Sort(devices)
	return devices
}

// prepare creates the layer's top directories and clears the staging
// directory. Every pass holds work and leaves staging empty, so whatever is
// there was left by an agent that stopped in the middle of a pass.
func (s *Simulator) prepare(layer string) error {
	if err := makeTopDirs(layer); err != nil {
		return fmt.Errorf("create the layer: %w", err)
	}
	if err := os.RemoveAll(s.host.RootPath(syslayer.StagingRelPath)); err != nil {
		return fmt.Errorf("clear the staging directory: %w", err)
	}
	return nil
}

// serve keeps the layer and its marker. A node that cannot serve it loses
// the marker, so the plugin emits no overlay over a half-written layer, and
// tries again later. A node without a PCI bus in its /sys, such as some
// microVMs, has no lower layer or mount point for the bus/pci overlays, which
// would fail every selected container, so it serves none.
func (s *Simulator) serve() {
	for _, rel := range []string{syslayer.PCIDevicesRelPath, syslayer.PCIDriversRelPath} {
		_, err := os.Stat(s.host.SysPath(rel))
		if errors.Is(err, fs.ErrNotExist) {
			s.withdraw("the node has no /sys/" + rel)
			return
		}
		if err != nil {
			s.unserved(err)
			return
		}
	}
	s.setOff("")
	layer := syslayer.Dir(s.host.Root)
	if err := s.prepare(layer); err != nil {
		s.unserved(err)
		return
	}
	if err := s.probe(layer); err != nil {
		s.unserved(err)
		return
	}
	complete, err := s.render(layer)
	if !complete {
		s.unserved(err)
		return
	}
	if err := markReady(syslayer.ReadyPath(s.host.Root), s.host.ProcPath(syslayer.BootIDRelPath)); err != nil {
		s.unserved(fmt.Errorf("mark the layer ready: %w", err))
		return
	}
	s.setUnavailable(nil)
	// The root complexes are whole, so the layer serves without what else
	// failed, such as a lookup link, until a retry writes it. A listed port
	// left without its device link is retried too: its interface may come
	// back, as netdev re-creates a lost port outside any reconcile.
	s.setIncomplete(err)
	if err != nil || s.hasUnlinked() {
		s.scheduleRetry(true)
		return
	}
	s.mu.Lock()
	s.retry = s.opts.ProbeRetry
	s.mu.Unlock()
}

// probe probes the kernel until it accepts the overlay once.
func (s *Simulator) probe(layer string) error {
	s.mu.Lock()
	accepted := s.accepted
	s.mu.Unlock()
	if accepted {
		return nil
	}
	if err := s.opts.Probe(filepath.Join(layer, syslayer.DevicesRelPath), s.host.SysPath("devices")); err != nil {
		return err
	}
	s.mu.Lock()
	s.accepted = true
	s.mu.Unlock()
	return nil
}

// unserved removes the marker, so the plugin emits no overlay, reports why,
// and schedules a retry.
func (s *Simulator) unserved(err error) {
	if rerr := os.Remove(syslayer.ReadyPath(s.host.Root)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		zap.L().Warn("removing the sysfs layer marker", zap.Error(rerr))
	}
	s.setUnavailable(err)
	s.scheduleRetry(true)
}

// scheduleRetry serves the layer again after the current delay, which
// doubles after each failure; a busy staging gate is not a failure. Nothing
// else retries it: the agent applies again only on a profile change or a
// restart. The retry serves the layer itself rather than asking the agent to
// reconcile, because a reconcile restages every simulator and closes the
// staging gate to the containers created meanwhile.
func (s *Simulator) scheduleRetry(failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retrying || s.stopped {
		return
	}
	s.retrying = true
	delay := s.retry
	if failed {
		s.retry = min(2*s.retry, maxProbeRetry)
	}
	zap.L().Info("retrying the sysfs layer", zap.Duration("after", delay))
	s.timer = time.AfterFunc(delay, s.retryServe)
}

// retry serves the layer if the node still should, holding the shared
// side of the staging lock, so it never copies the rendered tree while the
// agent restages it. While the agent stages, it tries again later; after a
// Stage wave that failed, it leaves the layer to the next Apply.
func (s *Simulator) retryServe() {
	s.mu.Lock()
	s.retrying = false
	s.mu.Unlock()
	if s.opts.StagingLockPath != "" {
		lock, acquired, err := staginggate.Shared(s.opts.StagingLockPath)
		if err != nil || !acquired {
			if err != nil {
				zap.L().Warn("taking the staging lock to retry the sysfs layer", zap.Error(err))
			}
			s.scheduleRetry(false)
			return
		}
		// Closing the descriptor drops a shared flock; nothing to recover.
		defer func() { _ = lock.Close() }()
	}
	s.work.Lock()
	defer s.work.Unlock()
	if s.retryPending() {
		// A late netdev directory lives under a PCI root. Refresh the
		// shared tree even if the GPU lookup links were already complete.
		s.pciReady = false
		s.serve()
		s.publish()
	} else if s.retryPCI() {
		s.preparePCI()
	}
	if s.retryPCI() {
		s.scheduleRetry(true)
	}
}

// The PCI view can need a retry even when the network view is off.
func (s *Simulator) retryPCI() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.staged && !s.stopped && s.pciWanted && !s.pciReady
}

// retryPending says whether a retry has work left: the node still serves the
// layer after a successful Stage, and the last pass left it unavailable,
// incomplete or with a listed port unlinked.
func (s *Simulator) retryPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || !s.staged || s.off != "" {
		return false
	}
	return s.unavailable != "" || s.incomplete != "" || len(s.unlinked) > 0
}

// render copies the rendered PCI root complexes, lookup links, driver
// directories and RDMA and port class links into the layer, and gives each
// live port its device link. The links point into the root complexes, so
// they follow only once those are whole; complete says so.
func (s *Simulator) render(layer string) (complete bool, err error) {
	rendered := func(rel string) string { return filepath.Join(s.host.Root, rel) }
	complete, err = s.renderPCI(layer)
	if err != nil && s.pciWanted {
		s.pciFailure(err)
	}
	if !complete {
		return false, err
	}
	return true, errors.Join(err,
		syncTree(rendered(pcisysfs.PCIDriversRelPath), filepath.Join(layer, syslayer.PCIDriversRelPath), func(string) bool { return true }),
		s.linkRDMAClasses(layer),
		s.linkClassNets(layer),
		s.linkPorts(layer),
	)
}

// linkPorts gives each live port a directory holding its device link, and
// removes the directories of ports that are gone. It reads the ports file on
// every Apply and when it follows the live ports, so a port netdev adds to
// the file outside a reconcile gets its link. A port is linked only while its
// interface exists on the node: the plugin mounts over the kernel's entry for
// it, and a missing mount point fails the container. A listed port left without a link degrades the
// component and is retried.
func (s *Simulator) linkPorts(layer string) error {
	ports, err := liveports.Read(liveports.Path(s.host.Root))
	if err != nil {
		return fmt.Errorf("read the live ports: %w", err)
	}
	netDir := filepath.Join(layer, syslayer.NetRelPath)
	if err := os.MkdirAll(netDir, 0o755); err != nil {
		return err
	}
	keep := map[string]bool{}
	var unlinked []unlinkedPort
	var errs []error
	for _, p := range ports {
		if !syslayer.ValidPortName(p.Name) {
			continue
		}
		if _, err := os.Lstat(s.host.SysPath(syslayer.NetRelPath, p.Name)); err != nil {
			zap.L().Debug("live port has no interface on the node; not linking it yet", zap.String("port", p.Name), zap.Error(err))
			unlinked = append(unlinked, unlinkedPort{p.Name, "no interface on the node"})
			continue
		}
		if !syslayer.IsPort(s.host.SysPath(syslayer.NetRelPath, p.Name)) {
			zap.L().Warn("an interface with a simulated port's name is not Mokka's; not linking it", zap.String("port", p.Name))
			unlinked = append(unlinked, unlinkedPort{p.Name, "the interface on the node is not Mokka's"})
			continue
		}
		target, err := s.deviceLink(p.Function)
		if err != nil {
			zap.L().Warn("no device link for a simulated port", zap.String("port", p.Name), zap.Error(err))
			unlinked = append(unlinked, unlinkedPort{p.Name, "the rendered tree lacks its PCI function"})
			continue
		}
		dir := filepath.Join(netDir, p.Name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := ensureSymlink(target, filepath.Join(dir, syslayer.DeviceLinkName)); err != nil {
			errs = append(errs, err)
			continue
		}
		keep[p.Name] = true
	}
	s.setUnlinked(unlinked)
	errs = append(errs, fsutil.PruneDir(netDir, func(name string) bool { return keep[name] }))
	return errors.Join(errs...)
}

// linkClassNets copies the class link of each simulated port the NIC tree
// renders, sys/class/net/<port> -> ../../devices/<fn>/net/<port>, as the
// kernel links a physical NIC's netdev rather than a virtual link's
// devices/virtual/net/<port>, and removes the others. A port keeps its link
// while it is away, in a pod's network namespace or gone with a stopped
// agent: the link must be in place when the port's interface comes back, as
// a consumer's overlay keeps what it looked up, and a container that looked
// the port up as it returned would keep the kernel's link otherwise. A port
// whose name a link on the node holds that is not Mokka's gets none, so the
// node's link shows. A link is copied only once its target is in the layer,
// so it never leads to nothing.
func (s *Simulator) linkClassNets(layer string) error {
	class := syslayer.ClassNetRelPath
	src := filepath.Join(s.host.Root, "sys", class)
	dst := filepath.Join(layer, class)
	entries, err := os.ReadDir(src)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the rendered %s: %w", class, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keep := map[string]bool{}
	var errs []error
	for _, e := range entries {
		port := e.Name()
		if !s.linksClassNet(src, e) {
			continue
		}
		target, err := classTarget(layer, class, filepath.Join(src, port))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", class, port, err))
			continue
		}
		if err := ensureSymlink(target, filepath.Join(dst, port)); err != nil {
			errs = append(errs, err)
			continue
		}
		keep[port] = true
	}
	errs = append(errs, fsutil.PruneDir(dst, func(name string) bool { return keep[name] }))
	return errors.Join(errs...)
}

// linksClassNet says whether a rendered class/net entry gets a link in the
// layer: a simulated Ethernet port whose name no node link that isn't Mokka's
// holds. A class file, such as bonding_masters, stays the node's.
func (s *Simulator) linksClassNet(src string, e fs.DirEntry) bool {
	port := e.Name()
	return !e.Type().IsRegular() && syslayer.ValidPortName(port) &&
		!isIPoIB(filepath.Join(src, port)) && !s.nodeLinkNotAPort(port)
}

// nodeLinkNotAPort says whether a link on the node holds a simulated port's
// name and is not the port.
func (s *Simulator) nodeLinkNotAPort(port string) bool {
	if _, err := os.Lstat(s.host.SysPath(syslayer.ClassNetRelPath, port)); err != nil {
		return false
	}
	return syslayer.NotAPort(s.host.SysPath(syslayer.NetRelPath, port))
}

// isIPoIB says whether a rendered netdev is an InfiniBand port's IPoIB
// interface (type 32, ARPHRD_INFINIBAND). The node has no such interface, so
// class/net doesn't list it.
func isIPoIB(netdev string) bool {
	typ, err := os.ReadFile(filepath.Join(netdev, "type"))
	return err == nil && strings.TrimSpace(string(typ)) == arphrdInfiniBand
}

const arphrdInfiniBand = "32"

// linkRDMAClasses copies the class links of the simulated RDMA devices and
// their verbs devices that the NIC tree renders beside the PCI functions
// (sys/class/infiniband/<device>, sys/class/infiniband_verbs/<uverbsN>),
// each only once its target is in the layer's devices/, and ib_umad's class
// entries as ib renders them (sys/class/infiniband_mad/<umadN|issmN>),
// directories rather than links. The plugin stacks
// each class over the node's, where a simulated entry hides the node's own of
// the same name, as on a cloud VM whose own NIC is mlx5_0: that is noted,
// with a Warning Event, without degrading the component. A node without a
// class directory gets the module that creates it loaded first. A class file,
// such as infiniband_verbs/abi_version, is the kernel's and stays the node's;
// on a node still without the class, the plugin stacks the layer's whole
// class/ instead, and the layer carries the rendered class files too:
// libibverbs lists no device without abi_version. That is noted as well.
func (s *Simulator) linkRDMAClasses(layer string) error {
	var missing []string
	errs := make([]error, 0, len(syslayer.RDMAClasses))
	for _, class := range syslayer.RDMAClasses {
		simulated, err := s.renderedClass(class)
		errs = append(errs, err)
		if simulated && !s.nodeHasClass(class) {
			missing = append(missing, class)
		}
	}
	noClass, why := s.loadRDMAModules(missing)
	hidden := s.missingCharDevices()
	if !slices.Equal(hidden, s.hidden) {
		zap.L().Info("RDMA devices whose character devices a NIC fault takes away", zap.Strings("devices", hidden))
	}
	var clashes []string
	for _, class := range syslayer.RDMAClasses {
		classClashes, err := s.linkRDMAClass(layer, class, slices.Contains(noClass, class), hidden)
		errs = append(errs, err)
		clashes = append(clashes, classClashes...)
	}
	s.hidden = hidden
	s.setRDMAClass(clashes, noClass, why)
	return errors.Join(errs...)
}

// renderedClass says whether the NIC tree simulates a device in class, that
// is, renders an entry there other than a class file, such as
// infiniband_verbs/abi_version: the node loads a class's module only for a
// simulated device.
func (s *Simulator) renderedClass(class string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(s.host.Root, "sys", class))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("read the rendered %s: %w", class, err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}

func (s *Simulator) nodeHasClass(class string) bool {
	_, err := os.Stat(s.host.SysPath(class))
	return err == nil
}

// loadRDMAModules loads the module of each RDMA class the node lacks, as the
// kernel of a node without RDMA hardware does not load them. It returns the
// classes still missing and why. It stops at the first module that fails,
// whose error is the reason for every class after it: ib_uverbs needs
// ib_core, so on a kernel without RDMA support, such as Docker Desktop's,
// both fail for the one reason.
func (s *Simulator) loadRDMAModules(missing []string) (noClass []string, why string) {
	if len(missing) == 0 {
		return nil, ""
	}
	if s.opts.LoadModule == nil {
		return missing, "loading RDMA modules is off"
	}
	var failed error
	for _, m := range rdmaModules {
		if !slices.Contains(missing, m.class) {
			continue
		}
		if failed != nil {
			noClass = append(noClass, m.class)
			continue
		}
		err := s.loadOnce(m.module, m.class)
		if err == nil && s.nodeHasClass(m.class) {
			continue
		}
		noClass = append(noClass, m.class)
		if err == nil {
			err = fmt.Errorf("%s loaded without it", m.module)
		}
		failed = err
	}
	if failed == nil {
		return nil, ""
	}
	return noClass, failed.Error()
}

// loadOnce loads module the first time it is asked for, and returns that
// attempt's error every time.
func (s *Simulator) loadOnce(module, class string) error {
	if err, tried := s.loaded[module]; tried {
		return err
	}
	err := s.opts.LoadModule(module)
	s.loaded[module] = err
	if err != nil {
		zap.L().Warn("could not load an RDMA kernel module", zap.String("module", module), zap.Error(err))
	} else {
		zap.L().Info("loaded an RDMA kernel module on the node", zap.String("module", module), zap.String("class", class))
	}
	return err
}

// Modprobe loads a kernel module with the image's modprobe, from the node's
// /lib/modules mounted at the same path.
func Modprobe(module string) error {
	ctx, cancel := context.WithTimeout(context.Background(), moduleLoadTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "modprobe", module).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("modprobe %s: %w: %s", module, err, msg)
		}
		return fmt.Errorf("modprobe %s: %w", module, err)
	}
	return nil
}

// linkRDMAClass is linkRDMAClasses for one class. It returns the node's own
// entries that simulated ones hide. lacking says the node lacks the class,
// so the layer also carries the rendered class files, written in place, and
// the plugin binds the class from the layer: there, the character device
// entries of the hidden devices leave the layer until their fault clears.
func (s *Simulator) linkRDMAClass(layer, class string, lacking bool, hidden []string) (clashes []string, err error) {
	src := filepath.Join(s.host.Root, "sys", class)
	dst := filepath.Join(layer, class)
	entries, err := os.ReadDir(src)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the rendered %s: %w", class, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	var errs []error
	for _, e := range entries {
		entry := e.Name()
		if s.hideCharDevice(class, entry, filepath.Join(src, entry), filepath.Join(dst, entry), lacking, hidden) {
			continue // pruned below
		}
		kept, err := s.syncRDMAClassEntry(layer, class, e, filepath.Join(src, entry), filepath.Join(dst, entry), lacking)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", class, entry, err))
			continue
		}
		if !kept {
			continue
		}
		keep[entry] = true
		if _, err := os.Lstat(s.host.SysPath(class, entry)); !e.Type().IsRegular() && err == nil {
			clashes = append(clashes, entry)
		}
	}
	errs = append(errs, fsutil.PruneDir(dst, func(name string) bool { return keep[name] }))
	return clashes, errors.Join(errs...)
}

// hideCharDevice says whether the rendered entry src of class is a character
// device entry a fault takes out of the layer, and logs when an entry leaves
// the layer at dst or comes back to it.
func (s *Simulator) hideCharDevice(class, entry, src, dst string, lacking bool, hidden []string) bool {
	device, ok := s.charDevice(class, src, lacking, hidden)
	if !ok {
		return false
	}
	_, err := os.Lstat(dst)
	if slices.Contains(hidden, device) {
		if err == nil {
			zap.L().Info("NIC fault: character device removed", zap.String("entry", filepath.Join(class, entry)), zap.String("device", device))
		}
		return true
	}
	if errors.Is(err, fs.ErrNotExist) {
		zap.L().Info("NIC fault cleared: character device back", zap.String("entry", filepath.Join(class, entry)), zap.String("device", device))
	}
	return false
}

// charDevice is the device a character device entry of a class the node
// lacks names, where a fault takes or took that device's entries away.
func (s *Simulator) charDevice(class, entry string, lacking bool, hidden []string) (string, bool) {
	if !lacking || (len(hidden) == 0 && len(s.hidden) == 0) || !slices.Contains(nicsysfs.CharDeviceClasses, class) {
		return "", false
	}
	device, ok := nicsysfs.CharDeviceOf(entry)
	if !ok || !(slices.Contains(hidden, device) || slices.Contains(s.hidden, device)) {
		return "", false
	}
	return device, true
}

// syncRDMAClassEntry puts the rendered entry src of class into the layer at
// dst and says whether the layer keeps it: a class link or an ib_umad entry
// always, a class file only with classFiles.
func (s *Simulator) syncRDMAClassEntry(layer, class string, e fs.DirEntry, src, dst string, classFiles bool) (bool, error) {
	if e.Type().IsRegular() {
		if !classFiles {
			return false, nil
		}
		return true, syncEntry(src, dst)
	}
	if e.IsDir() {
		// ib_umad's entries, which have no PCI-side directory to link to.
		if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
			return true, s.addEntry(src, dst)
		}
		return true, syncEntry(src, dst)
	}
	target, err := classTarget(layer, class, src)
	if err != nil {
		return false, err
	}
	return true, ensureSymlink(target, dst)
}

// addEntry copies the rendered directory src, which the layer lacks, to dst
// in one rename: built in the staging directory, on the layer's filesystem,
// then moved in, so a reader that lists the class never finds it without its
// ibdev, as when a missing character device fault clears.
func (s *Simulator) addEntry(src, dst string) error {
	staging := s.host.RootPath(syslayer.StagingRelPath)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(staging, filepath.Base(dst))
	if err != nil {
		return err
	}
	err = os.Chmod(tmp, info.Mode().Perm())
	if err == nil {
		err = syncTree(src, tmp, func(string) bool { return true })
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(tmp))
	}
	return nil
}

// classTarget returns the target of a rendered class link in class, once it
// is a directory in the layer's devices/.
func classTarget(layer, class, link string) (string, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("the rendered class entry is not a link: %w", err)
	}
	resolved := filepath.Join(layer, class, target)
	rel, err := filepath.Rel(filepath.Join(layer, syslayer.DevicesRelPath), resolved)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("its class link points outside the simulated devices: %s", target)
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return "", fmt.Errorf("its class link target is not in the layer: %s", target)
	}
	return target, nil
}

// deviceLink returns a port's device link target, relative to its directory
// devices/virtual/net/<port>: the function's directory, wherever the rendered
// tree puts it, found through its lookup link bus/pci/devices/<bdf>.
func (s *Simulator) deviceLink(function string) (string, error) {
	bdf := strings.ToLower(function)
	if !agent.ValidBDF(bdf) {
		return "", fmt.Errorf("function %q is not a PCI address", function)
	}
	lookup := filepath.Join(s.host.Root, pcisysfs.PCIDevicesRelPath, bdf)
	target, err := os.Readlink(lookup)
	if err != nil {
		return "", fmt.Errorf("function %s is not in the rendered tree: %w", bdf, err)
	}
	devices := filepath.Join(s.host.Root, pcisysfs.SysDevicesRelPath)
	rel, err := filepath.Rel(devices, filepath.Join(filepath.Dir(lookup), target))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("function %s links outside the rendered devices: %s", bdf, target)
	}
	if _, err := os.Stat(filepath.Join(syslayer.Dir(s.host.Root), syslayer.DevicesRelPath, rel)); err != nil {
		return "", fmt.Errorf("function %s is not in the layer: %w", bdf, err)
	}
	// From devices/virtual/net/<port> back up to devices/.
	return filepath.Join("../../..", rel), nil
}

// withdraw removes the network marker and network entries. Keep PCI roots
// and links in place while selected containers use them as lower layers.
func (s *Simulator) withdraw(reason string) {
	if s.setOff(reason) {
		zap.L().Info("not serving the merged /sys to node daemons", zap.String("reason", reason))
	}
	if err := clearLayer(s.host.Root, s.pciWanted); err != nil {
		zap.L().Warn("withdrawing the sysfs layer", zap.Error(err))
	}
}

// Revoke implements agent.Applier. The layer stays across a restart; see
// Discard.
func (s *Simulator) Revoke(context.Context) error { return nil }

// Discard runs on every stop of the agent, which cannot tell an uninstall
// from a restart. It leaves the layer as it is: emptying it and filling it
// again would leave running consumers with the old content, and the plugin
// may be mounting a port's directory right now. The plugin checks each port's
// interface on the node, and the next start relinks or prunes the ports.
func (s *Simulator) Discard(_ context.Context) error {
	zap.L().Info("discarding simulator", zap.String("simulator", name))
	s.mu.Lock()
	s.stopped = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	// Wait out a retry already running.
	s.work.Lock()
	defer s.work.Unlock()
	return nil
}

// unlinkedPort is a listed port left without a device link, and why.
type unlinkedPort struct {
	name, why string
}

// setUnlinked records the listed ports left without a device link, with an
// Event when they change.
func (s *Simulator) setUnlinked(ports []unlinkedPort) {
	slices.SortFunc(ports, func(a, b unlinkedPort) int { return strings.Compare(a.name, b.name) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(ports) > 0 && !slices.Equal(ports, s.unlinked) {
		s.opts.Events.Warning(ReasonUnlinked, "selected containers see these ports without a device link: "+unlinkedReason(ports))
	}
	s.unlinked = ports
}

// setRDMAClass records the node's own RDMA entries that simulated ones hide,
// with an Event when they change, and the RDMA classes the node has no
// directory of to stack simulated entries over.
func (s *Simulator) setRDMAClass(clashes, noClass []string, why string) {
	slices.Sort(clashes)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(clashes) > 0 && !slices.Equal(clashes, s.rdmaClashes) {
		zap.L().Warn("simulated RDMA devices hide the node's own of the same name in selected containers", zap.Strings("devices", clashes))
		s.opts.Events.Warning(ReasonRDMAClash, rdmaClashReason(clashes))
	}
	s.rdmaClashes = clashes
	s.noRDMAClass = noClass
	s.noRDMAClassWhy = why
}

func (s *Simulator) hasUnlinked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unlinked) > 0
}

// setIncomplete records what the last pass failed to write beyond the root
// complexes, with an Event when that changes.
func (s *Simulator) setIncomplete(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.incomplete
	s.incomplete = ""
	if err != nil {
		s.incomplete = err.Error()
	}
	if s.incomplete != "" && s.incomplete != prev {
		zap.L().Warn("the sysfs layer is incomplete; retrying", zap.Error(err))
		s.opts.Events.Warning(ReasonIncomplete, "selected containers get the merged /sys without some entries: "+s.incomplete)
	}
}

func incompleteReason(detail string) string { return "incomplete: " + detail }

func rdmaClashReason(devices []string) string {
	return "selected containers see simulated RDMA devices in place of the node's own " + strings.Join(devices, ", ")
}

func noRDMAClassReason(classes []string, why string) string {
	paths := make([]string, 0, len(classes))
	for _, class := range classes {
		paths = append(paths, "/sys/"+class)
	}
	return "the node's kernel has no " + strings.Join(paths, " or ") + " (" + why + "); selected containers get the simulated classes through an overlay of /sys/class"
}

func unlinkedReason(ports []unlinkedPort) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, fmt.Sprintf("%s (%s)", p.name, p.why))
	}
	return "no device link for " + strings.Join(parts, ", ")
}

func makeTopDirs(layer string) error {
	for _, rel := range append([]string{syslayer.DevicesRelPath, syslayer.NetRelPath, syslayer.PCIDevicesRelPath, syslayer.PCIDriversRelPath, syslayer.ClassNetRelPath}, syslayer.RDMAClasses...) {
		if err := os.MkdirAll(filepath.Join(layer, rel), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// markReady writes the node's boot ID, read from bootIDPath, into the
// marker, so the plugin trusts it only in the boot whose kernel accepted the
// overlay. It rewrites a marker from another boot.
func markReady(marker, bootIDPath string) error {
	boot, err := syslayer.ReadBootID(bootIDPath)
	if err != nil {
		return fmt.Errorf("read the node's boot ID: %w", err)
	}
	if syslayer.CheckMarker(marker, boot) == nil {
		return nil
	}
	return fsutil.WriteInPlace(marker, syslayer.ReadyMarker(boot), 0o644)
}

func clearLayer(root string, keepPCI bool) error {
	layer := syslayer.Dir(root)
	errs := []error{}
	if err := os.Remove(syslayer.ReadyPath(root)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	none := func(string) bool { return false }
	keep := none
	if keepPCI {
		keep = isRootComplex
	} else {
		errs = append(errs, fsutil.PruneDir(filepath.Join(layer, syslayer.PCIDevicesRelPath), none))
	}
	errs = append(errs, fsutil.PruneDir(filepath.Join(layer, syslayer.DevicesRelPath), keep))
	for _, rel := range append([]string{syslayer.PCIDriversRelPath, syslayer.ClassNetRelPath}, syslayer.RDMAClasses...) {
		errs = append(errs, fsutil.PruneDir(filepath.Join(layer, rel), none))
	}
	return errors.Join(errs...)
}

// setOff records why the node serves no merged /sys and reports whether
// that changed.
func (s *Simulator) setOff(reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.off != reason
	s.off = reason
	if reason != "" {
		s.unlinked = nil
		s.incomplete = ""
		s.rdmaClashes = nil
		s.noRDMAClass = nil
		s.noRDMAClassWhy = ""
	}
	return changed
}

// setUnavailable records whether the node serves the layer, with an Event
// when that changes.
func (s *Simulator) setUnavailable(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.unavailable
	s.unavailable = ""
	if err != nil {
		s.unavailable = err.Error()
	}
	switch {
	case s.unavailable == prev:
	case s.unavailable != "":
		zap.L().Error("selected containers get the node's /sys, without the simulated PCI tree", zap.Error(err))
		s.opts.Events.Warning(ReasonUnavailable, "selected containers get the node's /sys, without the simulated PCI tree: "+s.unavailable)
	case prev != "":
		zap.L().Info("serving the merged /sys")
		s.opts.Events.Normal(ReasonAvailable, "selected containers get the merged /sys")
	}
}

type noEvents struct{}

func (noEvents) Warning(string, string) {}
func (noEvents) Normal(string, string)  {}
