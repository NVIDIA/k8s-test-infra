// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package procdriver prepares the node for delivering the simulated GPUs'
// /proc/driver to the node daemons the NRI plugin selects (MEP-0014): it
// installs the procfs hook binary the plugin injects, mirrors the node's own
// /proc/driver entries beside the simulated nvidia/, and reports how the hook
// runs. gpudriver stages nvidia/ itself.
//
// The hook mounts the whole staged /proc/driver, because procfs has no mkdir
// and /proc/driver/nvidia cannot be created inside a container's procfs. The
// mirror keeps the node's own entries, such as rtc, visible under that mount.
//
// Everything here is on only for a node whose profile declares NIC slots,
// with the NodeNetworkSurfaces gate on. Elsewhere nothing is installed, so
// the plugin injects nothing.
package procdriver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

const name = "procfs-hook"

// Event reasons the simulator records on the node agent's pod.
const (
	ReasonUnavailable = "ProcfsHookUnavailable"
	ReasonAvailable   = "ProcfsHookAvailable"
	ReasonTimedOut    = "ProcfsHookTimedOut"
	ReasonSkipped     = "ProcfsHookSkipped"
)

// Defaults for Options.
const (
	// DefaultHookSource is the hook binary in the node agent's image.
	DefaultHookSource = "/usr/local/bin/" + procfshook.BinaryName
	// defaultProcDriver is the agent's own /proc/driver. procfs shows every
	// namespace the same /proc/driver, so it is the node's.
	defaultProcDriver = "/proc/driver"
	defaultPoll       = 5 * time.Second
)

// manifestName lists the node entries the simulator mirrored, beside the
// binary.
const manifestName = "mirrored"

// Mirror limits. /proc/driver holds a handful of small text files; the
// limits keep an unexpected entry from turning each pass into a large copy.
const (
	maxMirrorDepth = 4
	maxMirrorFile  = 1 << 20
)

// Options configure the simulator.
type Options struct {
	// Enabled is the NodeNetworkSurfaces gate.
	Enabled bool
	// HookSource is the hook binary to install; empty takes DefaultHookSource
	// under the host's payload root.
	HookSource string
	// PluginLockPath is the NRI plugin's lifetime lock; empty when the node
	// runs no plugin. See staginggate.WhilePluginStopped.
	PluginLockPath string
	// Events records on the node agent's pod; nil records nothing.
	Events agent.Events
	// Board is where the procfs-hook component of /readyz goes. It is
	// required: a simulator without one would leave /readyz silently.
	Board *health.Board
	// ProcDriver is the node's /proc/driver.
	ProcDriver string
	// Poll is how often the hook's run report is read.
	Poll time.Duration
}

// Simulator installs the procfs hook and mirrors the node's /proc/driver.
type Simulator struct {
	host *host.Host
	opts Options

	mu sync.Mutex
	// off says why the node serves no /proc/driver, empty when it does.
	off string
	// unavailable says why the hook could not be installed, empty when it is.
	unavailable string
	// started is when this agent started: a report of a run before it was
	// handled by the agent before. newest is the time of the newest run
	// recorded, and failed says why that run left its container with the
	// node's own /proc/driver, empty when it did not.
	started time.Time
	newest  time.Time
	failed  string
}

var (
	_ agent.Simulator = (*Simulator)(nil)
	_ agent.Daemon    = (*Simulator)(nil)
)

// New returns the simulator for h. It fails without a Board.
func New(h *host.Host, opts Options) (*Simulator, error) {
	if opts.Board == nil {
		return nil, errors.New("procfs-hook: a health Board is required")
	}
	if opts.HookSource == "" {
		opts.HookSource = h.PayloadPath(DefaultHookSource)
	}
	if opts.ProcDriver == "" {
		opts.ProcDriver = defaultProcDriver
	}
	if opts.Poll == 0 {
		opts.Poll = defaultPoll
	}
	if opts.Events == nil {
		opts.Events = noEvents{}
	}
	return &Simulator{host: h, opts: opts, off: "not staged yet", started: time.Now()}, nil
}

// Name implements agent.Simulator.
func (s *Simulator) Name() string { return name }

// Ready implements agent.Simulator. The surface never fails the node; the
// procfs-hook component on the Board says how it degraded.
func (s *Simulator) Ready() bool { return true }

// publish sets the procfs-hook component of /readyz on the Board. It is up
// while the node serves /proc/driver to selected containers, or serves none
// by design, with the reason; it is down, without failing /readyz, while the
// hook is not installed or last left a container with the node's own
// /proc/driver. Callers hold mu.
func (s *Simulator) publish() {
	probe := health.OK()
	switch {
	case s.off != "":
		probe = health.Probe{OK: true, Reason: "off: " + s.off}
	case s.unavailable != "":
		probe = health.Probe{Reason: "hook not installed: " + s.unavailable}
	case s.failed != "":
		probe = health.Probe{Reason: s.failed}
	}
	s.opts.Board.Set(name, probe)
}

// Stage installs the hook and mirrors the node's entries on a node that
// serves /proc/driver, and withdraws both on one that doesn't. It never
// fails: a node without the hook still serves its GPUs, and the Board says so.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	switch {
	case !s.opts.Enabled:
		s.withdraw("the NodeNetworkSurfaces feature gate is off")
	case !state.NetworkSurfaces:
		s.withdraw("the profile declares no NIC slots")
	default:
		s.serve()
	}
	return nil
}

func (s *Simulator) serve() {
	s.setOff("")
	if err := mirror(s.opts.ProcDriver, procfshook.SourcePath(s.host.Root), s.manifest()); err != nil {
		// The hook still serves the GPUs; only the node's own entries are
		// missing from selected containers.
		zap.L().Warn("mirroring the node's /proc/driver entries failed; selected containers see only the simulated GPUs there",
			zap.String("source", s.opts.ProcDriver), zap.Error(err))
	}
	binary := procfshook.BinaryPath(s.host.Root)
	err := fsutil.Copy(s.opts.HookSource, binary, 0o755)
	if err == nil {
		// The plugin injects the hook only while this marker is there, and
		// only while the binary still has the size it records.
		var serving procfshook.Serving
		if serving, err = procfshook.DescribeBinary(binary); err == nil {
			err = procfshook.WriteServing(procfshook.ServingPath(s.host.Root), serving)
		}
	}
	if err != nil {
		// A binary from an earlier install may still be there; without the
		// marker the plugin stops injecting it, as the report says.
		if rerr := removeIfPresent(procfshook.ServingPath(s.host.Root)); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	s.setUnavailable(err)
}

func (s *Simulator) manifest() string {
	return filepath.Join(s.host.Root, procfshook.DirRelPath, manifestName)
}

// withdraw stops serving: without the marker the plugin injects nothing
// from now on. The binary stays; see removeHook.
func (s *Simulator) withdraw(reason string) {
	if s.setOff(reason) {
		zap.L().Info("not serving /proc/driver to node daemons", zap.String("reason", reason))
	}
	err := errors.Join(removeIfPresent(procfshook.ServingPath(s.host.Root)), s.clear())
	if err != nil {
		zap.L().Warn("withdrawing the procfs hook", zap.Error(err))
	}
}

// Discard removes what Stage installed. The staged /proc/driver directory
// itself stays: running containers have it bound, and a new one would not
// reach them.
func (s *Simulator) Discard(_ context.Context) error {
	zap.L().Info("discarding simulator", zap.String("simulator", name))
	return s.clear()
}

func (s *Simulator) clear() error {
	return errors.Join(
		pruneMirror(procfshook.SourcePath(s.host.Root), s.manifest(), nil),
		removeIfPresent(s.manifest()),
		os.RemoveAll(procfshook.ReportsPath(s.host.Root)),
		s.removeHook(),
	)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeHook removes the marker once no NRI plugin runs beside this agent,
// so no new container gets the hook. While the plugin runs, the marker
// stays: across an agent restart the node keeps serving, and the hook waits
// for the agent to stage the GPUs again. On a pod that stops, the plugin
// stops first and the agent then removes the marker. The removal holds the
// plugin lock, so a plugin that starts meanwhile decides only once the
// marker is gone.
//
// The binary always stays. A container the plugin adjusted just before it
// stopped may not have run its hook yet, and a hook the runtime cannot
// execute fails the container. Without the marker the plugin never injects
// it, and the next Stage replaces it atomically.
func (s *Simulator) removeHook() error {
	if !exists(procfshook.ServingPath(s.host.Root)) {
		return nil // not serving, as on a GPU-only node
	}
	remove := func() error {
		if err := removeIfPresent(procfshook.ServingPath(s.host.Root)); err != nil {
			return fmt.Errorf("remove the procfs hook marker: %w", err)
		}
		return nil
	}
	if s.opts.PluginLockPath == "" {
		return remove()
	}
	removed, err := staginggate.WhilePluginStopped(s.opts.PluginLockPath, remove)
	if err != nil {
		return err
	}
	if !removed {
		zap.L().Info("NRI plugin still running; keeping the procfs hook served")
	}
	return nil
}

// Run implements agent.Daemon: it reads the hook's run reports, so a hook
// that timed out on a container is reported rather than only logged on the
// node.
func (s *Simulator) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.opts.Poll)
	defer ticker.Stop()
	for {
		s.readReports()
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Reload implements agent.Daemon; the report directory does not depend on State.
func (s *Simulator) Reload(context.Context, *agent.State) error { return nil }

// readReports records every report the hook runs left, oldest first, and
// removes each once recorded, so every run that left its container without
// the simulated GPUs gets its Event, however many finish between two reads.
func (s *Simulator) readReports() {
	stored, err := procfshook.ReadReports(procfshook.ReportsPath(s.host.Root))
	if err != nil {
		zap.L().Warn("reading the procfs hook reports", zap.Error(err))
		return
	}
	if len(stored) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.publish()
	for _, r := range stored {
		switch {
		case r.Err != nil:
			zap.L().Warn("dropping an unreadable procfs hook report", zap.Error(r.Err))
		case r.Time.After(s.started):
			s.record(r.Report)
		}
		if err := removeIfPresent(r.Path); err != nil {
			zap.L().Warn("removing a recorded procfs hook report", zap.Error(err))
		}
	}
}

// record takes one hook run into the Events and, unless a newer run is
// recorded already, into the component; s.mu is held. A run's report can land
// after a newer run's, as hooks run side by side.
func (s *Simulator) record(r procfshook.Report) {
	// Every skip has a cause that recurs, such as a kernel without openat2
	// or the mount API, so a skip degrades the surface just as a timeout
	// does, until a later run mounts.
	failed := ""
	switch r.Outcome {
	case procfshook.OutcomeTimedOut:
		failed = fmt.Sprintf("timed out on container %s at %s: %s", r.Container, r.Time.Format(time.RFC3339), r.Detail)
		zap.L().Warn("procfs hook timed out; the container keeps its own /proc/driver",
			zap.String("container", r.Container), zap.String("detail", r.Detail))
		s.opts.Events.Warning(ReasonTimedOut, "the procfs hook "+failed)
	case procfshook.OutcomeSkipped:
		failed = fmt.Sprintf("skipped container %s at %s: %s", r.Container, r.Time.Format(time.RFC3339), r.Detail)
		zap.L().Warn("procfs hook skipped a container; it keeps its own /proc/driver",
			zap.String("container", r.Container), zap.String("detail", r.Detail))
		s.opts.Events.Warning(ReasonSkipped, "the procfs hook "+failed)
	default:
		zap.L().Debug("procfs hook served a container", zap.String("container", r.Container), zap.String("detail", r.Detail))
	}
	if r.Time.After(s.newest) {
		s.newest, s.failed = r.Time, failed
	}
}

// setOff records why the node serves no /proc/driver and reports whether
// that changed.
func (s *Simulator) setOff(reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.off != reason
	s.off = reason
	s.publish()
	return changed
}

// setUnavailable records the outcome of an install, with an Event when it
// changes.
func (s *Simulator) setUnavailable(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.unavailable
	s.unavailable = ""
	if err != nil {
		s.unavailable = err.Error()
	}
	s.publish()
	switch {
	case s.unavailable == prev:
	case s.unavailable != "":
		zap.L().Error("installing the procfs hook failed; selected containers get no /proc/driver", zap.Error(err))
		s.opts.Events.Warning(ReasonUnavailable, "the procfs hook is not installed, so selected containers get no /proc/driver: "+s.unavailable)
	default:
		zap.L().Info("procfs hook installed")
		s.opts.Events.Normal(ReasonAvailable, "the procfs hook is installed")
	}
}

type noEvents struct{}

func (noEvents) Warning(string, string) {}
func (noEvents) Normal(string, string)  {}
