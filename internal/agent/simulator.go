// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
)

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

// Applier is implemented by simulators whose staged artifacts something outside
// the node acts on (containerd, NFD, the GPU Operator validator).
// Only gpudriver, pcibus, and cri implement this interface.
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

// Reporter is implemented by simulators that fail open: a surface they can't
// serve whole degrades the node without failing it. Report names a /readyz
// component per surface. A component's OK says whether its surface is whole
// and its Reason what the node serves; neither ever fails /readyz.
type Reporter interface {
	Report() map[string]health.Probe
}
