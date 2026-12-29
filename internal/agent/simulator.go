// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import "context"

// Simulator owns one simulated component's reconciliation lifecycle.
// Stage and Discard are exact inverses.
type Simulator interface {
	Name() string
	// Stage materializes artifacts that are not yet externally visible.
	// Re-runs on every State change and must be idempotent.
	Stage(ctx context.Context, state *State) error
	// Discard is the inverse of Stage and runs only on shutdown.
	Discard(ctx context.Context) error
	// Ready reports whether the simulator is successfully done staging and publishing its artifacts.
	Ready() bool
}

// Reasoner is an optional Simulator that serves less than its state asks for
// without failing: Readiness keeps the component's OK and shows the reason.
// Empty means nothing to report.
type Reasoner interface {
	Reason() string
}

// StagePreparer is an optional host transition that must finish before any
// simulator stages files. Calls run in order under the staging lock.
// State enrichment remains read-only; this step may restore previous host state.
type StagePreparer interface {
	PrepareStage(ctx context.Context, state *State) error
}

// StageFinalizer publishes optional surfaces that depend on other simulators'
// staged files. It runs after a successful Stage wave under the staging lock,
// before NRI can select mounts. Unavailable surfaces must fail open.
type StageFinalizer interface {
	FinishStage(state *State)
}

// Applier is implemented by simulators whose staged artifacts something outside
// the node acts on (containerd, NFD, the GPU Operator validator).
// gpudriver, pcibus, cri, numa and sysoverlay implement this interface.
type Applier interface {
	// Apply publishes artifacts after all Stage calls have completed (barrier).
	Apply(ctx context.Context, state *State) error
	// Revoke is the inverse of Apply and runs on shutdown before Discard.
	Revoke(ctx context.Context) error
}

// Daemon is implemented by simulators that supervise a long-running background
// process (fabricmanager marker loop, mock-ib server). The agent launches Run
// on the Stage barrier of the first successful reconcile, so a daemon may
// assume its own Stage artifacts exist.
type Daemon interface {
	// Run blocks until ctx is cancelled. ctx is the agent's lifetime, so a Run
	// survives every subsequent state update.
	Run(ctx context.Context) error
	// Reload delivers later States to the running daemon, so a profile edit
	// applies without a pod restart. No-op for daemons holding no staged state.
	Reload(ctx context.Context, state *State) error
}

// DaemonStarter is an optional part of a Daemon: Start runs once, on the Stage
// barrier of the first successful reconcile, before Run is launched and before
// the Apply wave, as Reload does on later reconciles. A daemon does there what
// appliers must see on the first reconcile too, which Run, on its own
// goroutine, can't promise. Start must not block.
type DaemonStarter interface {
	Start(ctx context.Context, state *State) error
}

// Requeuer is implemented by simulators whose Stage publishes work they finish
// in the background, such as a download. Each value on Requeue reconciles the
// latest State again, so that work is staged under the same staging lock as
// the rest of the tree instead of being written while NRI decides.
type Requeuer interface {
	Requeue() <-chan struct{}
}

// LivePortsChanger is implemented by a simulator that changes the live-ports
// file outside a reconcile, as netdev does when a port moves or comes back.
// Each value on LivePortsChanged has every LivePortsFollower follow the file,
// without a reconcile: a reconcile restages the whole tree under the
// exclusive staging lock, and NRI leaves the containers created meanwhile
// unmodified.
type LivePortsChanger interface {
	LivePortsChanged() <-chan struct{}
}

// LivePortsFollower is implemented by a simulator whose Apply reads the
// live-ports file. FollowLivePorts redoes that part of Apply. The agent calls
// it between reconciles, and only once the last Stage wave succeeded.
type LivePortsFollower interface {
	FollowLivePorts(ctx context.Context)
}

// NICFaultsChanger is implemented by the simulator that owns the node's NIC
// fault source (MEP-0020), which reads the fault document and signals each
// change to the faults in force on NICFaultsChanged. Each value has every
// NICFaultsFollower follow the change without a reconcile, for the same
// reason a live-ports change does: a reconcile restages the whole tree under
// the exclusive staging lock.
type NICFaultsChanger interface {
	NICFaultsChanged() <-chan struct{}
}

// NICFaultsFollower is implemented by a simulator that shows the NIC faults
// in force, such as the fault applier. FollowNICFaults reads the source's
// latest snapshot and redoes what depends on it. The agent calls it between
// reconciles, and only once the last Stage wave succeeded.
type NICFaultsFollower interface {
	FollowNICFaults(ctx context.Context)
}
