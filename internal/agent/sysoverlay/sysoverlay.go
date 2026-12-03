// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package sysoverlay keeps the layer of the merged /sys: the directory the
// NRI plugin stacks, as an overlay, over the hostPath /sys of the node daemons
// it selects (MEP-0014, "ports" mode). The layer holds the simulated PCI tree
// beside the node's own devices, and a device link for each live simulated
// port, so a node daemon finds each simulated interface's PCI function while
// the node's own entries stay the kernel's live ones. The feature, its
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
// an entry is removed only when the rendered tree no longer has it.
//
// Everything here is on only for a node whose profile declares NIC slots,
// with the NodeNetworkSurfaces gate on. It works in Apply, after the Stage
// barrier, because it copies the PCI tree pcibus renders and reads the ports
// the netdev simulator creates, both during Stage.
package sysoverlay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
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
)

// Options are the node agent's settings for the simulator; the probe is an
// option so tests can stand in for a kernel that refuses the overlay.
type Options struct {
	// Enabled is the NodeNetworkSurfaces gate.
	Enabled bool
	// Events records on the node agent's pod; nil records nothing.
	Events agent.Events
	// Board is where the sys-overlay component of /readyz goes; nil keeps
	// it to the simulator.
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
}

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
	// unlinked lists the live ports whose PCI function the rendered tree lacks.
	unlinked []string
	// retry is the delay before the next retry of an unavailable layer; retrying
	// says one is scheduled, and stopped that the agent stopped. staged says
	// the latest Stage wave succeeded: the agent applies only after one, and
	// a failed one can leave the rendered tree half written.
	retry    time.Duration
	retrying bool
	stopped  bool
	staged   bool
	timer    *time.Timer

	// work serializes the passes that change the layer: Apply and a retry.
	work sync.Mutex
}

var (
	_ agent.Simulator = (*Simulator)(nil)
	_ agent.Applier   = (*Simulator)(nil)
)

// New returns the simulator for h.
func New(h *host.Host, opts Options) *Simulator {
	if opts.Events == nil {
		opts.Events = noEvents{}
	}
	if opts.Board == nil {
		opts.Board = health.NewBoard()
	}
	if opts.Probe == nil {
		opts.Probe = probeOverlay
	}
	if opts.ProbeRetry <= 0 {
		opts.ProbeRetry = defaultProbeRetry
	}
	return &Simulator{host: h, opts: opts, off: "not staged yet", retry: opts.ProbeRetry}
}

// Name implements agent.Simulator.
func (s *Simulator) Name() string { return name }

// Ready implements agent.Simulator. The surface never fails the node; the
// sys-overlay component on the Board says how it degraded.
func (s *Simulator) Ready() bool { return true }

// publish sets the sys-overlay component of /readyz on the Board. It is up
// while the node serves the merged /sys, or serves none by design, with the
// reason; it is down, without failing /readyz, while the node cannot serve
// the layer.
func (s *Simulator) publish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	probe := health.OK()
	switch {
	case s.off != "":
		probe = health.Probe{OK: true, Reason: "off: " + s.off}
	case s.unavailable != "":
		probe = health.Probe{Reason: s.unavailable}
	case s.incomplete != "":
		probe = health.Probe{Reason: incompleteReason(s.incomplete)}
	case len(s.unlinked) > 0:
		probe = health.Probe{Reason: unlinkedReason(s.unlinked)}
	}
	s.opts.Board.Set(name, probe)
}

// Stage implements agent.Simulator. The layer copies what other simulators
// stage, in parallel with this one, so Apply keeps it, after the barrier.
// Until then, a retry leaves the layer alone.
func (s *Simulator) Stage(context.Context, *agent.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.staged = false
	return nil
}

// Apply keeps the layer on a node that serves the merged /sys, and empties
// it on one that doesn't. It never fails: a node without the layer still
// serves its GPUs, and the Board says so. The NRI plugin decides on the layer
// without the staging lock, which is why every change is made in place.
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
	case !state.DeclaresNICSlots():
		s.withdraw("the profile declares no NIC slots")
	default:
		s.serve()
	}
	s.publish()
	return nil
}

// serve keeps the layer and its marker. A node that cannot serve it loses
// the marker, so the plugin emits no overlay over a half-written layer, and
// tries again later.
func (s *Simulator) serve() {
	s.setOff("")
	layer := syslayer.Dir(s.host.Root)
	if err := makeTopDirs(layer); err != nil {
		s.unserved(fmt.Errorf("create the layer: %w", err))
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
	if err := markReady(s.host.Root); err != nil {
		s.unserved(fmt.Errorf("mark the layer ready: %w", err))
		return
	}
	s.setUnavailable(nil)
	// The root complexes are whole, so the layer serves without what else
	// failed, such as a lookup link, until a retry writes it.
	s.setIncomplete(err)
	if err != nil {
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
	s.mu.Lock()
	skip := s.stopped || !s.staged || s.off != "" || (s.unavailable == "" && s.incomplete == "")
	s.mu.Unlock()
	if skip {
		return
	}
	s.serve()
	s.publish()
}

// render copies the rendered PCI root complexes and lookup links into the
// layer, and gives each live port its device link. The links point into the
// root complexes, so they follow only once those are whole; complete says
// so.
func (s *Simulator) render(layer string) (complete bool, err error) {
	rendered := func(rel string) string { return filepath.Join(s.host.Root, rel) }
	isRootComplex := func(name string) bool { return strings.HasPrefix(name, "pci") }
	if err := syncTree(rendered(pcisysfs.SysDevicesRelPath), filepath.Join(layer, syslayer.DevicesRelPath), isRootComplex); err != nil {
		return false, fmt.Errorf("copy the root complexes: %w", err)
	}
	return true, errors.Join(
		syncTree(rendered(pcisysfs.PCIDevicesRelPath), filepath.Join(layer, syslayer.PCIDevicesRelPath), func(string) bool { return true }),
		s.linkPorts(layer),
	)
}

// linkPorts gives each live port a directory holding its device link, and
// removes the directories of ports that are gone. A port is listed only
// while its interface exists on the node: the plugin mounts over the
// kernel's entry for it, and a missing mount point fails the container.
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
	var unlinked []string
	var errs []error
	for _, p := range ports {
		if !syslayer.ValidPortName(p.Name) {
			continue
		}
		if _, err := os.Lstat(s.host.SysPath(syslayer.NetRelPath, p.Name)); err != nil {
			zap.L().Debug("live port has no interface on the node; not listing it", zap.String("port", p.Name), zap.Error(err))
			continue
		}
		target, err := s.deviceLink(p.Function)
		if err != nil {
			zap.L().Warn("no device link for a simulated port", zap.String("port", p.Name), zap.Error(err))
			unlinked = append(unlinked, p.Name)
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

// withdraw stops serving: it removes the marker, so the plugin emits no
// overlay, and empties the layer, keeping its top-level directories, which
// running consumers have as lower layers.
func (s *Simulator) withdraw(reason string) {
	if s.setOff(reason) {
		zap.L().Info("not serving the merged /sys to node daemons", zap.String("reason", reason))
	}
	if err := clearLayer(s.host.Root); err != nil {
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

// setUnlinked records the live ports left without a device link, with an
// Event when they change.
func (s *Simulator) setUnlinked(ports []string) {
	sort.Strings(ports)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(ports) > 0 && !slices.Equal(ports, s.unlinked) {
		s.opts.Events.Warning(ReasonUnlinked, "selected containers see these ports without a device link: "+unlinkedReason(ports))
	}
	s.unlinked = ports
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

func unlinkedReason(ports []string) string {
	return fmt.Sprintf("no device link for %s: the rendered tree lacks the PCI function", strings.Join(ports, ", "))
}

func makeTopDirs(layer string) error {
	for _, rel := range []string{syslayer.DevicesRelPath, syslayer.NetRelPath, syslayer.PCIDevicesRelPath} {
		if err := os.MkdirAll(filepath.Join(layer, rel), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func markReady(root string) error {
	path := syslayer.ReadyPath(root)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return fsutil.WriteInPlace(path, []byte("sysfs accepted as an overlay lower layer\n"), 0o644)
}

func clearLayer(root string) error {
	layer := syslayer.Dir(root)
	errs := []error{}
	if err := os.Remove(syslayer.ReadyPath(root)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	none := func(string) bool { return false }
	errs = append(errs,
		fsutil.PruneDir(filepath.Join(layer, syslayer.DevicesRelPath), none),
		fsutil.PruneDir(filepath.Join(layer, syslayer.PCIDevicesRelPath), none),
	)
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
