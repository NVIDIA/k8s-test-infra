// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package nri is the containerd Node Resource Interface plugin that injects the
// nvml-mock overlay into containers as they are created.
//
// It is the runtime-coupled half of the plugin: it registers with containerd,
// translates the runtime's container types to and from the decision types in
// internal/nri/inject, and reports whether injection is actually happening.
// That last part matters because the plugin fails open — a plugin containerd
// has unregistered stays alive and silently stops injecting.
package nri

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/nri/inject"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// Plugin serves containerd's CreateContainer events for the lifetime of Run.
type Plugin struct {
	cfg    Config
	health *pluginHealth
	// board holds the /readyz components that report without failing it.
	board       *health.Board
	agentClient *http.Client
	// pluginLock tells the node agent this plugin runs, so the agent keeps
	// what the plugin injects references to. Run takes it and releases it.
	pluginLock atomic.Pointer[staginggate.Lock]
	// served are the running containers given per-port mounts, compared
	// with the node's ports every staleInterval.
	served        servedPorts
	staleInterval time.Duration
	// stagingWait is how long a container decision waits for a staging
	// wave to finish before it fails open.
	stagingWait time.Duration
}

// NewPlugin returns a Plugin that will register as cfg describes.
func NewPlugin(cfg Config) *Plugin {
	board := health.NewBoard()
	if err := cfg.InvalidHostSysPodSelectors; err != nil {
		board.Set(HostSysPodSelectorsComponent, health.Unhealthy("ignored: %v", err))
	}
	return &Plugin{
		cfg:           cfg,
		health:        newPluginHealth(time.Now, wedgeFactor),
		board:         board,
		agentClient:   &http.Client{Timeout: agentCheckTimeout},
		staleInterval: staleCheckInterval,
		stagingWait:   stagingWait,
	}
}

// Liveness fails only for a wedged handler; wire it to /healthz.
func (p *Plugin) Liveness() health.Probe { return p.health.liveness() }

// Readiness fails for every window in which injection is silently not
// happening; wire it to /readyz. Ignored host /sys pod selectors show as the
// host-sys-pod-selectors component, which never fails the probe: GPU
// injection and the other ways to opt in still work.
func (p *Plugin) Readiness() health.Probe {
	probe := p.injectionReadiness()
	p.board.Merge(&probe)
	return probe
}

// HostSysPodSelectorsComponent is the /readyz component that names the host
// /sys pod selectors the plugin ignored.
const HostSysPodSelectorsComponent = "host-sys-pod-selectors"

// injectionReadiness fails while the plugin is not registered or the node
// agent keeps it from injecting new containers.
func (p *Plugin) injectionReadiness() health.Probe {
	if probe := p.health.readiness(); !probe.OK {
		return probe
	}
	lock, reason := p.agentAccess(context.Background(), 0)
	if reason != "" {
		return health.Unhealthy("not injecting new containers: %s", reason)
	}
	if lock != nil {
		releaseAgentLock(lock)
	}
	return health.OK()
}

// agentCheckTimeout bounds the node-agent check on the container-creation path.
// The agent answers over loopback in well under a millisecond; the slack keeps
// a briefly busy agent from costing a container its injection, at the price of
// this much extra latency per container while the agent is frozen.
const agentCheckTimeout = 500 * time.Millisecond

// stagingWait bounds how long a container decision waits for the node agent
// to release the staging lock. When a port moves into a pod, as dranet does
// while it creates the pod's containers, the agent holds the lock while it
// rewrites the live-ports file; without a wait, the pod that took the port
// can be the one left unmocked. A Stage wave holds it longer: about a quarter
// of a second for gb300 in Kind, and seconds on a node short of CPU.
//
// containerd's NRI handles one request at a time per node, so while a
// decision waits, every other container created on the node waits behind it.
// The same holds during the agent's first stage and its teardown, where each
// gated container waits the whole bound. With the two agentCheckTimeout
// requests after the wait, the worst case reaches containerd's default 2 s
// plugin_request_timeout; waitForStaging halves what is left of a shorter one.
const stagingWait = time.Second

// waitForStaging bounds the wait for a staging wave: at most wait, and at most
// half of what is left of the runtime's request, so the decision still
// answers in time.
func waitForStaging(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, wait)
}

// agentAccess holds a shared staging lock until the caller has decided its
// adjustment, or says why the node agent's tree cannot be used right now. It
// waits up to wait for a staging wave in progress to finish. The agent takes
// the exclusive side before any Stage or teardown mutation, and its /stagedz
// endpoint tells a live staged agent from a stopped one, whose lock file
// outlives it.
func (p *Plugin) agentAccess(ctx context.Context, wait time.Duration) (lock *staginggate.Lock, reason string) {
	if p.cfg.AgentStagedURL == "" {
		return nil, ""
	}
	lock, acquired, err := p.sharedStagingLock(ctx, wait)
	if err != nil {
		return nil, fmt.Sprintf("staging lock unavailable: %v", err)
	}
	if !acquired {
		if wait > 0 {
			return nil, "node agent is still staging after the wait"
		}
		return nil, "node agent is staging"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.AgentStagedURL, nil)
	if err != nil {
		releaseAgentLock(lock)
		return nil, fmt.Sprintf("invalid node agent URL: %v", err)
	}
	resp, err := p.agentClient.Do(req)
	if err != nil {
		releaseAgentLock(lock)
		return nil, fmt.Sprintf("node agent unreachable: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		zap.L().Debug("close node agent staged response", zap.Error(err))
	}
	if resp.StatusCode != http.StatusOK {
		releaseAgentLock(lock)
		return nil, "node agent has not staged the driver tree"
	}
	return lock, ""
}

// sharedStagingLock takes the shared side of the staging lock, waiting up to
// wait for a staging wave in progress to finish; without a wait it never
// blocks.
func (p *Plugin) sharedStagingLock(ctx context.Context, wait time.Duration) (*staginggate.Lock, bool, error) {
	if wait <= 0 {
		return staginggate.Shared(p.cfg.StagingLockPath)
	}
	waitCtx, cancel := waitForStaging(ctx, wait)
	defer cancel()
	start := time.Now()
	lock, acquired, err := staginggate.SharedWithin(waitCtx, p.cfg.StagingLockPath)
	if waited := time.Since(start); acquired && waited > time.Millisecond {
		zap.L().Debug("waited for the node agent to stage", zap.Duration("waited", waited))
	}
	return lock, acquired, err
}

// takePluginLock takes the plugin's lifetime lock once its file exists. The
// node agent creates it when it starts; until then the plugin injects no
// hooks. Without native sidecars the plugin can start first, so each
// container decision tries again, quietly: the container's own warning says
// what it missed.
func (p *Plugin) takePluginLock(log func(string, ...zap.Field)) {
	if p.cfg.StagingLockPath == "" || p.pluginLock.Load() != nil {
		return
	}
	lock, err := staginggate.HoldPlugin(staginggate.PluginLockPath(p.cfg.StagingLockPath))
	if err != nil {
		log("NRI plugin lock unavailable; injecting no hooks until it is", zap.Error(err))
		return
	}
	if !p.pluginLock.CompareAndSwap(nil, lock) {
		_ = lock.Close() // another decision took it first
	}
}

// holdsPluginLock reports whether the node agent knows this plugin runs. A
// plugin without the agent's coordination has nothing to tell.
func (p *Plugin) holdsPluginLock() bool {
	return p.cfg.StagingLockPath == "" || p.pluginLock.Load() != nil
}

// releasePluginLock runs once the plugin no longer answers the runtime, so
// the agent may remove what it injected.
func (p *Plugin) releasePluginLock() {
	if lock := p.pluginLock.Swap(nil); lock != nil {
		if err := lock.Close(); err != nil {
			zap.L().Warn("release NRI plugin lock", zap.Error(err))
		}
	}
}

func releaseAgentLock(lock *staginggate.Lock) {
	if err := lock.Close(); err != nil {
		zap.L().Warn("release staging lock", zap.Error(err))
	}
}

// Run registers with the runtime and serves until ctx is cancelled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.releasePluginLock()
	go p.watchStale(ctx)
	var warnings throttle
	for {
		p.takePluginLock(zap.L().Warn)
		err := p.register(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// A configuration error never registers: exit instead of retrying.
		if errors.Is(err, errCreateStub) {
			return err
		}
		// Re-register in-process: containerd restarts (the container toolkit
		// restarts it on each rollout) would otherwise cost the kubelet's crash
		// backoff, with every container created meanwhile unmocked.
		log := zap.L().Debug
		if warnings.allow(time.Now()) {
			log = zap.L().Warn
		}
		log("not registered with the runtime; retrying", zap.Duration("in", reregisterInterval), zap.Error(err))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reregisterInterval):
		}
	}
}

// errCreateStub marks a configuration the NRI stub rejects.
var errCreateStub = errors.New("create nri stub")

// reregisterInterval paces registration attempts while the runtime is down.
const reregisterInterval = 500 * time.Millisecond

// reregisterWarnInterval spaces the warnings of a runtime that stays down;
// the attempts in between log at debug.
const reregisterWarnInterval = time.Minute

// throttle allows one event per reregisterWarnInterval.
type throttle struct {
	last time.Time
}

func (t *throttle) allow(now time.Time) bool {
	if !t.last.IsZero() && now.Sub(t.last) < reregisterWarnInterval {
		return false
	}
	t.last = now
	return true
}

func (p *Plugin) register(ctx context.Context) error {
	// The stub checks the index only at registration, which would look like a
	// runtime that is down.
	if err := api.CheckPluginIndex(p.cfg.PluginIndex); err != nil {
		return fmt.Errorf("%w: %w", errCreateStub, err)
	}
	pluginStub, err := stub.New(
		p,
		stub.WithSocketPath(p.cfg.SocketPath),
		stub.WithPluginName(p.cfg.PluginName),
		stub.WithPluginIdx(p.cfg.PluginIndex),
		// Until the plugin registers again, new containers come up unmocked;
		// clearing the flag shows that window as a NotReady pod.
		stub.WithOnClose(func() {
			zap.L().Warn("runtime closed the connection; no longer registered")
			p.health.setRegistered(false)
		}),
	)
	if err != nil {
		return fmt.Errorf("%w: %w", errCreateStub, err)
	}
	p.health.setTimeoutSource(pluginStub)

	// Debug: repeated on every attempt while the runtime is down; Configure
	// logs the registration itself.
	zap.L().Debug("registering NRI plugin",
		zap.String("index", p.cfg.PluginIndex), zap.String("name", p.cfg.PluginName), zap.String("socket", p.cfg.SocketPath))

	if err := pluginStub.Run(ctx); err != nil {
		return fmt.Errorf("nri stub: %w", err)
	}
	return errors.New("nri stub stopped")
}

// Configure is the last step of registration, so it is the point at which the
// plugin actually starts receiving containers.
func (p *Plugin) Configure(_ context.Context, _, runtime, version string) (stub.EventMask, error) {
	zap.L().Info("configured by runtime", zap.String("runtime", runtime), zap.String("nri_version", version))
	p.health.setRegistered(true)

	var events stub.EventMask
	events.Set(api.Event_CREATE_CONTAINER)
	if p.cfg.MemoryNodes != "" {
		events.Set(api.Event_UPDATE_CONTAINER)
	}
	if p.cfg.StalePortsPath != "" {
		events.Set(api.Event_STOP_CONTAINER, api.Event_REMOVE_CONTAINER)
	}
	return events, nil
}

// CreateContainer decides the adjustment, then renders it for the runtime.
func (p *Plugin) CreateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	defer p.health.begin()()
	adjustment, updates, err := p.createContainer(ctx, pod, container)
	if err != nil {
		return nil, nil, err
	}
	mems, changed, err := p.memoryNodes(container.GetLinux().GetResources())
	if err != nil {
		return nil, nil, err
	}
	if changed {
		if adjustment == nil {
			adjustment = &api.ContainerAdjustment{}
		}
		adjustment.SetLinuxCPUSetMems(mems)
	}
	return adjustment, updates, nil
}

// injectConfig is the injection config for one container's decision: with
// the agent's placeholder URL, it asks the agent for RDMA placeholders within
// ctx and agentCheckTimeout.
func (p *Plugin) injectConfig(ctx context.Context) inject.Config {
	cfg := p.cfg.Inject
	if url := p.cfg.AgentRDMAPlaceholdersURL; url != "" {
		cfg.RDMAPlaceholders = func(names []string) error {
			ctx, cancel := context.WithTimeout(ctx, agentCheckTimeout)
			defer cancel()
			return rdmadev.RequestPlaceholders(ctx, p.agentClient, url, names)
		}
	}
	return cfg
}

func (p *Plugin) createContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	candidate := containerFromNRI(pod, container)
	// Containers NRI skips anyway never reach the gate, so a closed gate is
	// reported only for containers it actually leaves unmocked.
	if reason, skipped := inject.Skip(p.cfg.Inject, candidate); skipped {
		zap.L().Debug("container left unmodified",
			zap.String("pod", pod.GetName()), zap.String("container", container.GetName()), zap.String("reason", reason))
		return nil, nil, nil
	}

	if inject.Gated(p.cfg.Inject, candidate) {
		lock, reason := p.agentAccess(ctx, p.stagingWait)
		if reason != "" {
			// Fail open, as the plugin does everywhere else: blocking creation
			// behind the agent would stall every new pod on the node. The warning
			// and the readiness failure are what keep this container visible.
			zap.L().Warn("node agent tree unavailable; leaving container unmodified",
				zap.String("namespace", pod.GetNamespace()), zap.String("pod", pod.GetName()),
				zap.String("container", container.GetName()), zap.String("reason", reason))
			return nil, nil, nil
		}
		if lock != nil {
			defer releaseAgentLock(lock)
		}
	}

	// Before the decision, so the agent sees this plugin before it could
	// withdraw the hook's serving marker.
	p.takePluginLock(zap.L().Debug)
	adjustment, ok := inject.Adjust(p.injectConfig(ctx), candidate)
	if !ok {
		zap.L().Debug("container left unmodified", zap.String("pod", pod.GetName()), zap.String("container", container.GetName()))
		return nil, nil, nil
	}
	if len(adjustment.Hooks) > 0 && !p.holdsPluginLock() {
		// Without the lock the agent may be withdrawing the hook's serving
		// marker; the container keeps its own /proc/driver, as it would a
		// moment later.
		zap.L().Warn("not holding the NRI plugin lock; leaving the container's /proc/driver as it is",
			zap.String("namespace", pod.GetNamespace()), zap.String("pod", pod.GetName()), zap.String("container", container.GetName()))
		adjustment.Hooks = nil
	}
	zap.L().Debug("container adjusted",
		zap.String("pod", pod.GetName()), zap.String("container", container.GetName()),
		zap.Int("mounts", len(adjustment.Mounts)), zap.Int("devices", len(adjustment.Devices)))
	p.served.remember(pod, container, adjustment.Annotations)
	return adjustmentToNRI(adjustment), nil, nil
}
