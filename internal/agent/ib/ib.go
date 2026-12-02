// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package ib implements the InfiniBand HCA simulator: a fake
// /sys/class/infiniband tree, the LD_PRELOAD shims and IB CLI tools that read
// it, and the mock-ib daemon serving UMAD and verbs over a Unix socket.
package ib

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/daemon"
)

const (
	name = "ib"
	// socketName matches the chart's MOCK_IB_PING_SOCKET basename, which the
	// LD_PRELOAD shims in workload pods dial.
	socketName = "mock-ib.sock"
)

// Mode selects how much of the IB stack is simulated.
type Mode string

const (
	// ModeOff mocks nothing. The shims stay LD_PRELOAD'd and no-op.
	ModeOff Mode = "off"
	// ModeSysfs renders the sysfs tree only: ibstat and ibstatus work, and any
	// real host IB stays masked. No daemon, so no UMAD or verbs traffic.
	ModeSysfs Mode = "sysfs"
	// ModeFull adds the mock-ib daemon backing UMAD, verbs and ibping.
	ModeFull Mode = "full"
)

// ParseMode validates a MOCK_IB tier, case-insensitively. An unknown value is
// an error rather than a silent fallback: a typo must not disable IB quietly.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(s))); m {
	case ModeOff, ModeSysfs, ModeFull:
		return m, nil
	case "":
		return ModeOff, nil
	default:
		return "", fmt.Errorf("invalid IB mode %q: expected off, sysfs or full", s)
	}
}

// Options configures the simulator.
type Options struct {
	Mode Mode
	// SocketPath overrides the derived socket location. Production leaves it
	// empty: the path must land on the host mount, which only Stage knows.
	SocketPath string
	TCPPort    int
	Fabric     bool
}

var (
	_ agent.Simulator = (*Simulator)(nil)
	_ agent.Daemon    = (*Simulator)(nil)
)

// Simulator fakes the InfiniBand HCAs (Host Channel Adapters) absent on
// CPU-only nodes. Consumers reach it through the LD_PRELOAD shims: sysfs reads
// via libibmocksys, verbs and UMAD via libibmockverbs and the daemon.
type Simulator struct {
	host *host.Host
	opts Options

	ready   atomic.Bool
	serving atomic.Pointer[agent.NetworkShape] // shape of the listening generation

	// Captured by Stage because Run is called without a Host. Both must resolve
	// under the host mount so workloads and the agent address the same files.
	ibRootPath atomic.Pointer[string]
	socketPath atomic.Pointer[string]

	// A shape pointer identifies a generation, not just its value: A -> B -> A
	// must not acknowledge the original A listener. Restaging the same shape
	// keeps its identity. treeMu pairs the daemon's scan with this generation.
	treeMu     sync.Mutex
	lastStaged atomic.Pointer[agent.NetworkShape]
	dirty      atomic.Bool // a changed shape still needs a Reload signal

	// restart carries reload requests to the Run loop. Buffered depth 1: a
	// pending signal already covers any newer shape.
	restart chan struct{}
}

// New returns an infiniband Simulator.
func New(h *host.Host, opts Options) *Simulator {
	return &Simulator{host: h, opts: opts, restart: make(chan struct{}, 1)}
}

// Name returns the simulator's stable identifier.
func (s *Simulator) Name() string { return name }

// Ready reports whether Stage succeeded and, where a daemon is expected, it is
// serving.
func (s *Simulator) Ready() bool {
	if !s.ready.Load() {
		return false
	}
	shape := s.lastStaged.Load()
	return !s.daemonExpected(shape) || s.serving.Load() == shape
}

// daemonExpected reports whether the tier and profile both require mock-ib.
func (s *Simulator) daemonExpected(shape *agent.NetworkShape) bool {
	return s.opts.Mode == ModeFull && shape != nil && shape.IBEnabled
}

// WaitForDelivery waits for the offered shape, not just any bound listener.
// Run keeps retrying independently, so a failed offer can be retried without
// starting a second supervisor or forcing a restart for an unchanged shape.
func (s *Simulator) WaitForDelivery(ctx context.Context) error {
	shape := s.lastStaged.Load()
	if !s.daemonExpected(shape) {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		if s.serving.Load() == shape {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return fmt.Errorf("listener not serving the staged shape: %w", ctx.Err())
}

// Stage converges the IB sysfs tree, tools and shims on what the profile
// declares. The empty root and the shims land on every node; the rendered HCAs
// and the tools that read them only where the tier simulates InfiniBand.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	s.ready.Store(false)
	zap.L().Info("staging simulator", zap.String("simulator", name))

	// The NRI plugin LD_PRELOADs the shims into every container it injects, so
	// a shim the loader cannot find is an ld.so error on every process the node
	// runs. Staging them and an empty root regardless of tier also masks any
	// real host InfiniBand.
	root := ibRoot(s.host)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	s.ibRootPath.Store(&root)

	if err := stageIBShims(s.host); err != nil {
		return err
	}

	socket := s.opts.SocketPath
	if socket == "" {
		socket = stockSocketPath(s.host)
	}
	s.socketPath.Store(&socket)

	net := state.NodeShape.Network
	simulating := s.opts.Mode != ModeOff && net.IBEnabled

	zap.L().Debug("resolved ib stage decision",
		zap.String("mode", string(s.opts.Mode)), zap.Bool("ib_enabled", net.IBEnabled),
		zap.Bool("simulating", simulating))

	// A profile that retracts InfiniBand has to take its HCAs with it: the tree
	// lives on a host mount that outlives the edit, and the daemon keys its
	// lifecycle off the staged shape.
	if err := s.stageTree(state, simulating); err != nil {
		return fmt.Errorf("render ib sysfs: %w", err)
	}

	if !simulating {
		if err := retractTools(s.host); err != nil {
			return err
		}

		s.ready.Store(true)
		zap.L().Info("simulator staged; not simulating", zap.String("simulator", name))

		return nil
	}

	for _, stage := range []func(*host.Host) error{
		stageIBTools, stageVerbsConfig, stageCheckFabric,
	} {
		if err := stage(s.host); err != nil {
			return err
		}
	}

	s.ready.Store(true)
	zap.L().Info("simulator staged", zap.String("simulator", name))
	return nil
}

func (s *Simulator) stageTree(state *agent.State, simulating bool) error {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()

	if err := stageSysfs(s.host, state, simulating); err != nil {
		// A failed render may have left a partial tree. Do not let a retrying
		// daemon build from it or reuse the generation on the next Stage.
		if s.lastStaged.Swap(nil) != nil {
			s.dirty.Store(true)
		}
		return err
	}
	shape := state.NodeShape.Network
	if prev := s.lastStaged.Load(); prev != nil {
		if *prev == shape {
			return nil
		}
		s.dirty.Store(true)
	}
	s.lastStaged.Store(&shape)
	return nil
}

// Discard removes the rendered tree and every file Stage copied into the
// overlay. It is a no-op when Stage never completed successfully.
func (s *Simulator) Discard(_ context.Context) error {
	if !s.ready.Load() {
		return nil
	}
	return s.discard()
}

// DiscardDelivery removes artifacts after an authorized withdrawal and daemon
// shutdown. The host mount can outlive the process, so local readiness is not
// evidence of ownership.
func (s *Simulator) DiscardDelivery(_ context.Context) error {
	s.ready.Store(false)
	return errors.Join(s.discard(), discardStockSocket(s.host))
}

func stockSocketPath(h *host.Host) string {
	return h.RootPath("run", socketName)
}

func discardStockSocket(h *host.Host) error {
	// Only the stock path is reserved across restarts. Leave overrides and
	// non-socket entries, including symlinks, alone.
	path := stockSocketPath(h)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect IB socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil
	}
	return fsutil.Remove(path)
}

func (s *Simulator) discard() error {
	zap.L().Info("discarding simulator", zap.String("simulator", name))
	return errors.Join(
		// The whole ib/ subtree: infiniband is its only writer.
		removeTree(ibRoot(s.host)),
		retractTools(s.host),
		discardShims(s.host),
	)
}

// retractTools removes the binaries and the verbs config an earlier shape
// staged. The shims are left in place; the NRI plugin preloads them on every
// tier, so they have to resolve even where nothing is simulated.
func retractTools(h *host.Host) error {
	return errors.Join(
		discardTools(h),
		removeTree(h.RootPath("driver/etc/libibverbs.d")),
	)
}

// discardTools removes the binaries and libraries Stage copied in. Named files
// rather than directories: driver/usr/bin and driver/usr/lib64 are shared with
// gpudriver, whose nvidia-smi and libnvidia-ml must survive.
func discardTools(h *host.Host) error {
	errs := make([]error, 0, 3+len(fallbackTools))
	errs = append(errs,
		removeStaged(h, filepath.Join(toolBundleRoot, "bin"), "driver/usr/bin"),
		removeStaged(h, filepath.Join(toolBundleRoot, "lib64"), "driver/usr/lib64"),
		fsutil.Remove(h.RootPath("driver/usr/bin/check-fabric")),
	)
	for _, tool := range fallbackTools {
		errs = append(errs, fsutil.Remove(h.RootPath("driver/usr/bin", tool)))
	}
	return errors.Join(errs...)
}

func discardShims(h *host.Host) error {
	matches, _ := filepath.Glob(h.RootPath("driver/usr/local/lib/libibmock*.so*"))
	errs := make([]error, 0, len(matches))
	for _, p := range matches {
		errs = append(errs, fsutil.Remove(p))
	}
	return errors.Join(errs...)
}

func removeTree(path string) error {
	if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// removeStaged deletes from dstRel every file that srcDir contributed.
func removeStaged(h *host.Host, srcDir, dstRel string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil // nothing was staged from here
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if err := fsutil.Remove(h.RootPath(dstRel, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// serverRestartBackoff throttles the Run loop when the daemon cannot be built,
// so a malformed tree cannot spin it hot.
const serverRestartBackoff = 2 * time.Second

// Run serves UMAD and verbs until ctx is cancelled, rebuilding the daemon
// whenever Reload reports a changed IB shape. The agent calls this on the Stage
// barrier, so the tree it scans already exists.
func (s *Simulator) Run(ctx context.Context) error {
	if s.opts.Mode != ModeFull {
		return nil
	}

	for ctx.Err() == nil {
		// Park rather than return when the profile declares no IB: Run is
		// launched once, so returning would strand a later edit that turns it on.
		if !s.daemonExpected(s.lastStaged.Load()) {
			zap.L().Debug("mock-ib daemon parked; profile declares no InfiniBand", zap.String("simulator", name))
			s.awaitRestart(ctx)
			continue
		}
		if err := s.serveOnce(ctx); err != nil && ctx.Err() == nil {
			zap.L().Error("mock-ib daemon exited", zap.String("simulator", name), zap.Error(err))
			select {
			case <-ctx.Done():
			case <-time.After(serverRestartBackoff):
			}
		}
	}
	return nil
}

func (s *Simulator) awaitRestart(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-s.restart:
	}
}

func (s *Simulator) buildServer() (*agent.NetworkShape, *daemon.Server, error) {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()

	shape := s.lastStaged.Load()
	if !s.daemonExpected(shape) {
		return nil, nil, nil
	}
	// A staged shape implies the root and socket paths have been set.
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath: *s.socketPath.Load(),
		IBRoot:     *s.ibRootPath.Load(),
		TCPPort:    s.opts.TCPPort,
		Fabric:     s.opts.Fabric,
	})
	return shape, srv, err
}

// serveOnce runs one daemon generation, returning when ctx is cancelled or a
// restart is requested. Peers re-register after a rebuild, so the fabric
// reconverges even though restarting drops the peer registry.
func (s *Simulator) serveOnce(ctx context.Context) error {
	shape, srv, err := s.buildServer()
	if err != nil || srv == nil {
		return err
	}

	genCtx, cancel := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		s.watchRestart(genCtx, shape)
		cancel()
	}()
	defer func() {
		cancel()
		<-watchDone // this generation must not consume the next one's restart
	}()

	ln, err := srv.Listen()
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	defer s.serving.Store(nil)

	if err := srv.Serve(genCtx, ln, func() {
		if genCtx.Err() == nil {
			s.serving.Store(shape)
		}
	}); err != nil && genCtx.Err() == nil {
		return err
	}
	return nil
}

func (s *Simulator) watchRestart(ctx context.Context, shape *agent.NetworkShape) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.restart:
			if s.lastStaged.Load() != shape {
				return
			}
			// An automatic retry may already be starting the requested shape.
		}
	}
}

// Reload rebuilds the daemon only when Stage saw the IB shape change, so an
// unrelated GPU-field edit never bounces the socket.
func (s *Simulator) Reload(_ context.Context, _ *agent.State) error {
	if s.opts.Mode != ModeFull || !s.dirty.Swap(false) {
		return nil
	}
	zap.L().Info("ib shape changed; restarting daemon", zap.String("simulator", name))
	select {
	case s.restart <- struct{}{}:
	default: // a restart is already pending
	}
	return nil
}
