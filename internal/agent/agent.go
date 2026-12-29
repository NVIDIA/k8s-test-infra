// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package agent implements the Mokka Node Agent: a level-triggered reconciler
// and supervisor that compiles desired GPU simulation state and fans it out to
// per-component Simulators in parallel.
package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// Agent is the reconciler and supervisor for all simulators.
type Agent struct {
	simulators      []Simulator
	enrichers       []Enricher
	source          StateSource
	log             *zap.Logger
	shutdownTimeout time.Duration
	stagingLockPath string
	owner           string
	ownerPath       string
	// claimed is set once this agent has named its pod in the owner marker. It
	// needs no mutex, as started doesn't.
	claimed bool
	board   *health.Board
	// enrichRetryFirst is the first delay before a failed enrichment is retried.
	enrichRetryFirst time.Duration
	live             atomic.Pointer[health.Probe]   // last Stage wave outcome, served on /healthz
	staged           atomic.Bool                    // latest Stage wave completed; false while restaging and during teardown
	applied          atomic.Bool                    // an Apply wave has returned, successfully or not
	nicStatus        atomic.Pointer[string]         // what the node does about an ignored NIC declaration, if one was
	pciDomains       atomic.Pointer[PCIDomainState] // what the node did about declared PCI domains its host uses, last reconcile
	rdmaSource       atomic.Pointer[string]         // where the node's RDMA devices come from, as last reported
	events           Events

	// Daemons launch into this group from reconcile but bind to supervisorCtx,
	// so they outlive the reconcile that started them.
	supervisor    *errgroup.Group
	supervisorCtx context.Context //nolint:containedctx // agent lifetime, outlives each reconcile
	// started needs no mutex: reconcile only runs on reconcileLoop's goroutine.
	started map[string]bool
}

// Config carries Agent constructor arguments.
type Config struct {
	Simulators []Simulator
	// Enrichers run in this order on each new State, before Stage.
	Enrichers       []Enricher
	Source          StateSource
	Log             *zap.Logger
	ShutdownTimeout time.Duration
	StagingLockPath string
	// Owner identifies the agent's pod in the marker at OwnerPath, so that an
	// agent whose node another pod has staged since leaves that setup in place
	// when it stops. Empty disables the marker.
	Owner     string
	OwnerPath string
	// Events records what an operator should see on the node agent's pod.
	// Nil records nothing.
	Events Events
	// Board holds the components of fail-open surfaces, which Readiness
	// shows without failing; the parts that set them get it at
	// construction. Nil gives the agent a board of its own.
	Board *health.Board
}

// Events records Kubernetes Events on the node agent's pod.
type Events interface {
	Warning(reason, message string)
	Normal(reason, message string)
}

// Event reasons the agent records.
const (
	ReasonNICDeclarationIgnored  = "NICDeclarationIgnored"
	ReasonNICDeclarationResolved = "NICDeclarationResolved"
	// ReasonPCIDomainRemapped: a declared PCI domain renders as a free one
	// because the host uses it.
	ReasonPCIDomainRemapped = "PCIDomainRemapped"
	// ReasonPCIDomainClash: the node renders a PCI domain the host uses, as
	// no free domain fits or the host took it while the node ran.
	ReasonPCIDomainClash = "PCIDomainClash"
	// ReasonHostNICVisible: a host Mellanox NIC sits in a declared PCI
	// domain, so a consumer of a merged /sys sees it beside the simulated
	// NICs.
	ReasonHostNICVisible = "HostNICVisible"
	// ReasonRDMASourceSelected: the node's RDMA devices now come from
	// another source (State.RDMASource).
	ReasonRDMASourceSelected = "RDMASourceSelected"
)

type noEvents struct{}

func (noEvents) Warning(string, string) {}
func (noEvents) Normal(string, string)  {}

// New returns an Agent from cfg.
func New(cfg Config) *Agent {
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 30 * time.Second
	}
	a := &Agent{
		simulators:       cfg.Simulators,
		enrichers:        cfg.Enrichers,
		source:           cfg.Source,
		log:              cfg.Log,
		shutdownTimeout:  cfg.ShutdownTimeout,
		stagingLockPath:  cfg.StagingLockPath,
		owner:            cfg.Owner,
		ownerPath:        cfg.OwnerPath,
		enrichRetryFirst: enrichRetryFirst,
		events:           cfg.Events,
		board:            cfg.Board,
		started:          make(map[string]bool),
	}
	if a.board == nil {
		a.board = health.NewBoard()
	}
	if a.events == nil {
		a.events = noEvents{}
	}
	a.setLive(health.OK())
	return a
}

func (a *Agent) setLive(probe health.Probe) { a.live.Store(&probe) }

// Liveness passes while the last Stage wave completed without error, naming the
// simulators that failed when it did. It recovers once Stage succeeds again.
func (a *Agent) Liveness() health.Probe { return *a.live.Load() }

// Staged passes once the latest Stage wave has written the tree NRI injects.
// It closes during restaging and teardown, and stays closed after a failed
// Stage. It ignores Apply and daemon readiness, including an intentional
// fabricmanager initialization delay.
func (a *Agent) Staged() health.Probe {
	if a.staged.Load() {
		return health.OK()
	}
	return health.Unhealthy("driver tree not staged")
}

// Started passes once the first Apply wave has returned, successfully or not,
// and the tree is staged. It gates NRI's startup: the cri simulator restarts the
// container runtime during Apply, and the kubelet cannot create the NRI
// container while the runtime is down. Later Apply waves do not close it, so
// it is a startup gate only; NRI's per-container check reads Staged.
func (a *Agent) Started() health.Probe {
	if !a.applied.Load() {
		return health.Unhealthy("first apply wave not finished")
	}
	return a.Staged()
}

// Readiness aggregates every simulator's readiness and attributes the result
// per simulator, so a red /readyz names which one is not serving.
func (a *Agent) Readiness() health.Probe {
	probe := health.Probe{OK: true, Components: make(map[string]health.Probe, len(a.simulators))}
	for _, sim := range a.simulators {
		ready := sim.Ready()
		if !ready {
			probe.OK = false
		}
		component := health.Probe{OK: ready}
		if r, ok := sim.(Reasoner); ok {
			component.Reason = r.Reason()
		}
		probe.Components[sim.Name()] = component
	}
	// A bad NIC declaration degrades the node rather than failing it: its GPUs
	// still serve, so readiness stays up and says what the node does instead.
	if status := a.nicStatus.Load(); status != nil && *status != "" {
		probe.Components[NICsComponent] = health.Probe{OK: true, Reason: *status}
	}
	// Fail-open surfaces, such as pci-domains, say whether they are whole,
	// never failing the probe.
	a.board.Merge(&probe)
	return probe
}

// Run starts the agent and blocks until ctx is cancelled or a required component
// fails. On return it executes a best-effort Revoke → Discard teardown, unless
// another pod has staged the node since.
func (a *Agent) Run(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)

	// Daemons launch from reconcile, not here — they need their Stage artifacts
	// on disk first. Publishing the group up front does not race errgroup's
	// Go-after-Wait rule: reconcile runs inside reconcileLoop, so Wait cannot
	// advance while a Go call is still possible.
	a.supervisor, a.supervisorCtx = g, gctx

	a.log.Info("agent started; watching state source", zap.Int("simulators", len(a.simulators)))

	g.Go(func() error { return a.reconcileLoop(gctx) })

	err := g.Wait()

	a.log.Info("agent stopping; tearing down simulators")
	a.staged.Store(false)

	// Teardown: Revoke then Discard, best-effort with a fresh context because
	// gctx is already cancelled at this point.
	teardownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.shutdownTimeout)
	defer cancel()
	teardown := func() error {
		if a.replaced() {
			return nil
		}
		a.revoke(teardownCtx)
		// Revoke can wait on the container runtime, long enough for a new pod
		// to stage meanwhile.
		if a.replaced() {
			return nil
		}
		a.discard(teardownCtx)
		a.releaseNode()
		return nil
	}
	// In-flight NRI decisions get at most half the budget, so teardown keeps
	// the other half even when a wedged plugin never releases the lock.
	lockCtx, cancelLock := context.WithTimeout(teardownCtx, a.shutdownTimeout/2)
	defer cancelLock()
	teardownErr := a.withStagingLock(lockCtx, teardown)
	if errors.Is(teardownErr, errStagingLockUnavailable) {
		// The pod is terminating and the grace period is finite. /stagedz
		// already reports unstaged, so NRI starts no new decisions; only one
		// already in flight can race this teardown.
		a.log.Warn("staging lock unavailable; tearing down without it", zap.Error(teardownErr))
		teardownErr = teardown()
	}

	return errors.Join(err, teardownErr)
}

func (a *Agent) reconcileLoop(ctx context.Context) error {
	updates := a.source.Watch(ctx)
	requeues := merge(ctx, requeueChannels(a.simulators))
	livePortsChanged := merge(ctx, livePortsChangedChannels(a.simulators))
	var latest *State // the last fully enriched State
	var pending pendingState
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-requeues:
			// Before the first State there is nothing to restage; reconciling
			// that State picks up whatever the requeue was for.
			if latest != nil {
				a.reconcileLogged(ctx, latest)
			}
		case <-livePortsChanged:
			a.followLivePorts(ctx)
		case <-pending.retry:
			latest = a.enrichOrRetry(ctx, &pending, latest)
		case u, ok := <-updates:
			if !ok {
				return nil // source closed
			}
			if u.Err != nil {
				a.log.Warn("state source error; keeping cached state", zap.Error(u.Err))
				continue
			}
			// Enrich once per new State: a requeue reuses the result, so a
			// node change alone never produces a different layout. A new
			// State replaces one that is still waiting to be enriched.
			pending = pendingState{state: u.State}
			latest = a.enrichOrRetry(ctx, &pending, latest)
		}
	}
}

func (a *Agent) reconcileLogged(ctx context.Context, state *State) {
	if err := a.reconcile(ctx, state); err != nil {
		a.log.Error("reconcile failed", zap.Int64("generation", state.Generation), zap.Error(err))
	} else {
		a.log.Debug("reconcile succeeded", zap.Int64("generation", state.Generation))
	}
}

// followLivePorts has every LivePortsFollower follow the live-ports file.
// Before the first successful Stage wave, or after one that failed, there is
// nothing to follow: the next reconcile's Apply reads the file anyway. It runs
// on the reconcile loop, so it never overlaps a Stage wave and needs no lock.
func (a *Agent) followLivePorts(ctx context.Context) {
	if !a.staged.Load() {
		return
	}
	for _, sim := range a.simulators {
		if f, ok := sim.(LivePortsFollower); ok {
			f.FollowLivePorts(ctx)
		}
	}
}

func requeueChannels(sims []Simulator) []<-chan struct{} {
	var chans []<-chan struct{}
	for _, sim := range sims {
		if r, ok := sim.(Requeuer); ok {
			chans = append(chans, r.Requeue())
		}
	}
	return chans
}

func livePortsChangedChannels(sims []Simulator) []<-chan struct{} {
	var chans []<-chan struct{}
	for _, sim := range sims {
		if c, ok := sim.(LivePortsChanger); ok {
			chans = append(chans, c.LivePortsChanged())
		}
	}
	return chans
}

// merge merges requests into one channel. Requests that arrive while one is
// pending coalesce, since one pass serves them all.
func merge(ctx context.Context, chans []<-chan struct{}) <-chan struct{} {
	merged := make(chan struct{}, 1)
	for _, c := range chans {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-c:
					select {
					case merged <- struct{}{}:
					default:
					}
				}
			}
		}()
	}
	return merged
}

// reconcile prepares host transitions, runs Stage in parallel, waits for the barrier,
// starts (or reloads) the daemons, then runs Apply on all appliers in parallel.
//
// Stage holds the staging lock while replacing the tree NRI injects,
// while the daemons and Apply publish nothing NRI reads when it decides,
// except sysoverlay's layer, which it changes only in place and serves only
// once its marker is written.
func (a *Agent) reconcile(ctx context.Context, state *State) error {
	a.reportNICs(state)
	a.reportPCIDomains(state)
	a.reportRDMASource(state)
	var replaced bool
	if err := a.withStagingLock(ctx, func() error {
		// The loop can pick up a queued request after ctx is cancelled, and a
		// stopping agent must not take the node back from its replacement.
		if err := ctx.Err(); err != nil {
			return err
		}
		// Restaging would overwrite the other pod's files. If that pod leaves
		// first, it removes the marker, and the next wave stages again.
		if replaced = a.claimed && a.replaced(); replaced {
			return nil
		}
		return a.stage(ctx, state)
	}); err != nil {
		return err
	}
	if replaced {
		return nil
	}
	// Open the gate only after the lock is released, so NRI can always take its
	// shared side once /stagedz passes. Apply publishes nothing NRI needs: the
	// cri simulator withdraws NRI's CDI spec during Stage, and NRI falls back to
	// raw device nodes until Apply republishes it. The PCI discovery view
	// is staged already. Node daemons wait for the separate network marker
	// before receiving any network mounts. A failed Apply is not retried
	// until the state changes, so it must not keep the gate shut.
	a.staged.Store(true)

	// Supervisor wave sits on the barrier: a daemon starts against surfaces Stage
	// has written, and before Apply publishes them off-node.
	a.supervise(ctx, state)

	// Apply wave: appliers run after the Stage barrier, which orders their
	// cross-component dependencies (a CDI spec references chardevs Stage wrote).
	// A failing applier does not cancel the others: the cri simulator may be
	// restarting the container runtime, which systemd finishes regardless, and
	// cutting that wait short would return, and open /startedz, while the
	// runtime is still down. Shutdown still cancels ctx, so teardown keeps its
	// place in the pod's grace period. The wave returns the first error.
	// Only simulators that also implement Applier participate.
	var applyG errgroup.Group
	for _, sim := range a.simulators {
		app, ok := sim.(Applier)
		if !ok {
			continue
		}
		applyG.Go(func() error {
			if err := app.Apply(ctx, state); err != nil {
				return fmt.Errorf("apply %s: %w", applierName(app), err)
			}
			return nil
		})
	}
	err := applyG.Wait()
	a.applied.Store(true)
	return err
}

// errStagingLockUnavailable marks a failure to take the staging lock, as
// opposed to a failure of the work the lock guards.
var errStagingLockUnavailable = errors.New("staging lock unavailable")

// withStagingLock runs fn while holding the exclusive staging lock, so no NRI
// adjustment is decided against a tree that is being changed.
func (a *Agent) withStagingLock(ctx context.Context, fn func() error) (err error) {
	if a.stagingLockPath == "" {
		return fn()
	}
	lock, err := staginggate.Exclusive(ctx, a.stagingLockPath)
	if err != nil {
		return fmt.Errorf("%w: %w", errStagingLockUnavailable, err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	return fn()
}

// stage runs the Stage wave with the gate closed. A failure leaves it closed and
// fails liveness, so kubelet restarts the agent into a fresh reconcile.
func (a *Agent) stage(ctx context.Context, state *State) error {
	a.staged.Store(false)
	// Claimed before the first write, so a pod stopping meanwhile keeps its
	// hands off what this wave stages.
	if err := a.claimNode(); err != nil {
		a.setLive(health.Unhealthy("claim node failed"))
		return err
	}
	for _, sim := range a.simulators {
		prep, ok := sim.(StagePreparer)
		if !ok {
			continue
		}
		if err := prep.PrepareStage(ctx, state); err != nil {
			a.setLive(health.Unhealthy("prepare stage failed: %s", sim.Name()))
			return fmt.Errorf("prepare stage %s: %w", sim.Name(), err)
		}
	}
	// Stage wave: all simulators run concurrently and are fully isolated from
	// each other — a failure never cancels sibling goroutines. All errors are
	// collected; if any Stage failed the Apply wave is skipped entirely, because
	// appliers depend on Stage artifacts being present (e.g. CDI spec → chardevs).
	var (
		wg          sync.WaitGroup
		stageMu     sync.Mutex
		stageErrs   []error
		stageFailed []string
	)
	for _, sim := range a.simulators {
		wg.Go(func() {
			if err := sim.Stage(ctx, state); err != nil {
				a.log.Error("stage failed", zap.String("simulator", sim.Name()), zap.Error(err))
				stageMu.Lock()
				stageErrs = append(stageErrs, fmt.Errorf("stage %s: %w", sim.Name(), err))
				stageFailed = append(stageFailed, sim.Name())
				stageMu.Unlock()
			}
		})
	}

	wg.Wait()

	if len(stageErrs) > 0 {
		slices.Sort(stageFailed)
		a.setLive(health.Unhealthy("stage failed: %s", strings.Join(stageFailed, ", ")))
		return errors.Join(stageErrs...)
	}

	for _, sim := range a.simulators {
		if finalizer, ok := sim.(StageFinalizer); ok {
			finalizer.FinishStage(state)
		}
	}
	a.setLive(health.OK())
	return nil
}

// supervise launches each Daemon's Run once, after its Start if it has one,
// and delivers later States via Reload. Once, because a daemon owns a socket
// or port that a second instance would fight over rather than converge with.
// Start and Reload run here, before the Apply wave; Run runs on its own.
func (a *Agent) supervise(ctx context.Context, state *State) {
	for _, sim := range a.simulators {
		d, ok := sim.(Daemon)
		if !ok {
			continue
		}

		if a.started[sim.Name()] {
			// Non-fatal: the daemon keeps serving the previous state, which
			// beats tearing it down.
			if err := d.Reload(ctx, state); err != nil {
				a.log.Error("daemon reload failed", zap.String("simulator", sim.Name()), zap.Error(err))
			}
			continue
		}

		a.started[sim.Name()] = true
		a.log.Info("starting simulator daemon", zap.String("simulator", sim.Name()))
		if s, ok := sim.(DaemonStarter); ok {
			// Non-fatal, as a failed Reload is: Run still starts.
			if err := s.Start(ctx, state); err != nil {
				a.log.Error("daemon start failed", zap.String("simulator", sim.Name()), zap.Error(err))
			}
		}
		a.supervisor.Go(func() error {
			if err := d.Run(a.supervisorCtx); err != nil {
				a.log.Error("simulator daemon exited", zap.String("simulator", sim.Name()), zap.Error(err))
			}
			return nil // daemon errors are non-fatal to the agent
		})
	}
}

// revoke calls Revoke on all Applier simulators concurrently, best-effort.
func (a *Agent) revoke(ctx context.Context) {
	var g errgroup.Group
	for _, sim := range a.simulators {
		app, ok := sim.(Applier)
		if !ok {
			continue
		}

		g.Go(func() error {
			if err := app.Revoke(ctx); err != nil {
				a.log.Error("revoke failed", zap.String("applier", applierName(app)), zap.Error(err))
			}
			return nil
		})
	}
	_ = g.Wait()
}

// discard calls Discard on all simulators concurrently, best-effort.
func (a *Agent) discard(ctx context.Context) {
	var g errgroup.Group
	for _, sim := range a.simulators {
		g.Go(func() error {
			if err := sim.Discard(ctx); err != nil {
				a.log.Error("discard failed", zap.String("simulator", sim.Name()), zap.Error(err))
			}
			return nil
		})
	}
	_ = g.Wait()
}

// applierName returns a human-readable name for an Applier.
// Appliers that also implement Simulator expose their Name(); others fall back
// to the Go type name which is always unique and deterministic.
func applierName(a Applier) string {
	if n, ok := a.(interface{ Name() string }); ok {
		return n.Name()
	}
	return fmt.Sprintf("%T", a)
}

// reportNICs publishes what the node does about its NIC declaration on
// /readyz, and logs and records an Event when that changes, so a bad edit is
// reported once rather than on every reconcile.
func (a *Agent) reportNICs(state *State) {
	status := state.NICStatus()
	prev := a.nicStatus.Swap(&status)
	switch {
	case prev != nil && *prev == status:
	case status != "":
		a.log.Error(status)
		a.events.Warning(ReasonNICDeclarationIgnored, status)
	case prev != nil && *prev != "":
		a.log.Info("NIC declaration resolved")
		a.events.Normal(ReasonNICDeclarationResolved, "NIC declaration resolved")
	}
}

// NICsComponent is the /readyz component that says why the node ignored its
// NIC declaration, present only while it does.
const NICsComponent = "nics"

// PCIDomainsComponent is the /readyz component that reports the node's PCI
// domain moves.
const PCIDomainsComponent = "pci-domains"

// reportPCIDomains publishes what the node did about declared PCI domains its
// host uses on /readyz, where a clash degrades the component, never the probe
// (fail open), and logs and records an Event for each remap or
// problem the previous State didn't have, so each is reported once.
func (a *Agent) reportPCIDomains(state *State) {
	cur := state.PCIDomains
	a.board.Set(PCIDomainsComponent, cur.Status())
	prev := a.pciDomains.Swap(&cur)
	if prev == nil {
		prev = &PCIDomainState{}
	}
	for _, r := range cur.Remaps {
		if !slices.ContainsFunc(prev.Remaps, func(p PCIDomainRemap) bool { return p.From == r.From && p.To == r.To }) {
			a.log.Info(r.Message())
			a.events.Normal(ReasonPCIDomainRemapped, r.Message())
		}
	}
	for _, p := range cur.Problems {
		if !slices.ContainsFunc(prev.Problems, p.same) {
			a.log.Warn(p.Message)
			a.events.Warning(p.Reason, p.Message)
		}
	}
}

// RDMASourceComponent is the /readyz component that names where the node's
// RDMA devices come from. It never fails: its reason is the source.
const RDMASourceComponent = "rdma-source"

// rdmaSourceMessage says where the node's RDMA devices come from, or why it
// shows none.
func rdmaSourceMessage(state *State) string {
	switch {
	case state.RDMASource != RDMASourceNICSlots && !state.NodeShape.Network.IBEnabled:
		return "the node shows no RDMA devices: the profile's infiniband block is off"
	case state.RDMASource != RDMASourceNICSlots:
		return "RDMA devices come from the profile's infiniband block (legacy)"
	case state.RDMAOff:
		return "the node shows no RDMA devices: the InfiniBand mock tier is off"
	case len(state.NICs.Devices) == 0:
		return "the node shows no RDMA devices: its NIC slots declare none"
	case state.NodeShape.Network.IBEnabled:
		return "RDMA devices come from the profile's NIC slots; its infiniband block is ignored"
	default:
		return "RDMA devices come from the profile's NIC slots"
	}
}

// reportRDMASource publishes the node's RDMA source on /readyz, and logs and
// records an Event when the source or its message differs from the previous
// State's, the first included: a node that stays on its NIC slots but stops
// showing RDMA devices gets an Event saying why. The agent's rdmasource
// enricher sets a source on every State, gate on or off; a State without one
// (no such enricher) reports nothing.
func (a *Agent) reportRDMASource(state *State) {
	cur := state.RDMASource
	if cur == "" {
		return // no rdmasource enricher
	}
	a.board.Set(RDMASourceComponent, health.Probe{OK: true, Reason: cur})
	msg := rdmaSourceMessage(state)
	if prev := a.rdmaSource.Swap(&msg); prev != nil && *prev == msg {
		return
	}
	a.log.Info(msg, zap.String("rdma_source", cur))
	a.events.Normal(ReasonRDMASourceSelected, msg)
}
