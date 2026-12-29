// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// mockSimApplier implements Simulator and Applier.
// stageFailN controls how many Stage calls fail before succeeding.
type mockSimApplier struct {
	name       string
	stageFailN atomic.Int32 // decremented per call; negative = always succeed
	stageCalls atomic.Int32
	applyCalls atomic.Int32
	discards   atomic.Int32
	applyErr   error
	// applyGate, when set, holds Apply until it is closed, so a test can
	// inspect the agent mid-Apply.
	applyGate chan struct{}
	// discardExpired records whether Discard ran on an already-expired context,
	// which is how a teardown with no budget left shows up.
	discardExpired atomic.Bool
	// duringTeardown, when set, runs from Revoke and Discard so a test can
	// inspect the agent while it tears down.
	duringTeardown func()
}

func (m *mockSimApplier) Name() string { return m.name }
func (m *mockSimApplier) Stage(_ context.Context, _ *State) error {
	m.stageCalls.Add(1)
	if m.stageFailN.Add(-1) >= 0 {
		return errors.New("stage error")
	}
	return nil
}
func (m *mockSimApplier) Discard(ctx context.Context) error {
	m.discards.Add(1)
	m.discardExpired.Store(ctx.Err() != nil)
	if m.duringTeardown != nil {
		m.duringTeardown()
	}
	return nil
}
func (m *mockSimApplier) Ready() bool { return m.stageFailN.Load() < 0 }
func (m *mockSimApplier) Apply(_ context.Context, _ *State) error {
	m.applyCalls.Add(1)
	if m.applyGate != nil {
		<-m.applyGate
	}
	return m.applyErr
}
func (m *mockSimApplier) Revoke(_ context.Context) error {
	if m.duringTeardown != nil {
		m.duringTeardown()
	}
	return nil
}

// mockDaemon implements Simulator, Applier and Daemon, logging each synchronous
// lifecycle call so tests can pin the wave ordering. Run is counted rather than
// logged: it runs on its own goroutine, so its position is not deterministic.
type mockDaemon struct {
	name      string
	reloadErr error

	mu    sync.Mutex
	calls []string

	runCalls    atomic.Int32
	reloadCalls atomic.Int32
}

func (m *mockDaemon) record(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

func (m *mockDaemon) callLog() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

func (m *mockDaemon) Name() string { return m.name }
func (m *mockDaemon) Stage(_ context.Context, _ *State) error {
	m.record("stage")
	return nil
}
func (m *mockDaemon) Discard(_ context.Context) error { return nil }
func (m *mockDaemon) Ready() bool                     { return true }
func (m *mockDaemon) Apply(_ context.Context, _ *State) error {
	m.record("apply")
	return nil
}
func (m *mockDaemon) Revoke(_ context.Context) error { return nil }

// Run returns immediately instead of blocking on ctx, so errgroup.Wait finishes
// when the source drains rather than idling out the test timeout.
func (m *mockDaemon) Run(_ context.Context) error {
	m.runCalls.Add(1)
	return nil
}

func (m *mockDaemon) Reload(_ context.Context, _ *State) error {
	m.reloadCalls.Add(1)
	m.record("reload")
	return m.reloadErr
}

// readySim is a Simulator whose readiness is set directly, so a probe test can
// pin one simulator down without also driving a reconcile.
type readySim struct {
	name  string
	ready bool
}

func (s readySim) Name() string                            { return s.name }
func (s readySim) Stage(_ context.Context, _ *State) error { return nil }
func (s readySim) Discard(_ context.Context) error         { return nil }
func (s readySim) Ready() bool                             { return s.ready }

// chanSource is a finite StateSource backed by a pre-filled, closed channel.
type chanSource struct{ ch chan Update }

func newChanSource(updates ...Update) *chanSource {
	ch := make(chan Update, len(updates))
	for _, u := range updates {
		ch <- u
	}
	close(ch)
	return &chanSource{ch: ch}
}

func (s *chanSource) Watch(_ context.Context) <-chan Update { return s.ch }
func (s *chanSource) Close() error                          { return nil }

func newAgent(t *testing.T, sim *mockSimApplier, updates ...Update) *Agent {
	t.Helper()
	return newAgentWith(t, sim, updates...)
}

func newAgentWith(t *testing.T, sim Simulator, updates ...Update) *Agent {
	t.Helper()
	return New(Config{
		Simulators: []Simulator{sim},
		Source:     newChanSource(updates...),
		Log:        zap.NewNop(),
	})
}

func runAgent(t *testing.T, a *Agent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_ = a.Run(ctx)
}

// TestReconcile_StageFailurePreventsApply pins the ordering invariant:
// Apply must never be called when any Stage returns an error.
func TestReconcile_StageFailurePreventsApply(t *testing.T) {
	sim := &mockSimApplier{name: "test"}
	sim.stageFailN.Store(1) // fail the first (only) call
	a := newAgent(t, sim, Update{State: &State{}, At: time.Now()})
	runAgent(t, a)

	require.Equal(t, int32(1), sim.stageCalls.Load())
	require.Equal(t, int32(0), sim.applyCalls.Load(), "Apply must not run when Stage fails")

	live := a.Liveness()
	require.False(t, live.OK)
	require.Equal(t, "stage failed: test", live.Reason, "/healthz must name the simulator that failed")
	require.False(t, a.Staged().OK, "/stagedz must remain closed when initial staging fails")
}

// TestReconcile_StageSuccessRunsApply verifies Apply is called after Stage succeeds.
func TestReconcile_StageSuccessRunsApply(t *testing.T) {
	sim := &mockSimApplier{name: "test"} // stageFailN == 0 → first Add(-1) = -1 < 0 → success
	a := newAgent(t, sim, Update{State: &State{}, At: time.Now()})
	runAgent(t, a)

	require.Equal(t, int32(1), sim.stageCalls.Load())
	require.Equal(t, int32(1), sim.applyCalls.Load())
	require.True(t, a.Liveness().OK)
	require.False(t, a.Staged().OK, "a stopped agent must not advertise staged files")
}

func TestStagedIgnoresSimulatorServiceReadiness(t *testing.T) {
	t.Parallel()

	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators: []Simulator{readySim{name: "delayed", ready: false}},
		Source:     &chanSource{ch: updates},
		Log:        zap.NewNop(),
	})
	require.False(t, a.Staged().OK)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	require.Eventually(t, func() bool { return a.Staged().OK }, time.Second, time.Millisecond,
		"a staged tree must open the gate while a simulator is still not ready")
	require.False(t, a.Readiness().OK, "ongoing simulator readiness remains independent")

	cancel()
	require.NoError(t, <-done)
	require.False(t, a.Staged().OK, "a stopped agent must close the staged gate")
}

func TestAgentClosesStagedGateBeforeTeardown(t *testing.T) {
	t.Parallel()

	lockPath := t.TempDir() + "/" + staginggate.FileName
	sim := &mockSimApplier{name: "test"}
	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators:      []Simulator{sim},
		Source:          &chanSource{ch: updates},
		Log:             zap.NewNop(),
		StagingLockPath: lockPath,
	})
	// Teardown may proceed without the lock, which is safe only because
	// /stagedz already reports unstaged by then.
	var stagedDuringTeardown atomic.Bool
	sim.duringTeardown = func() {
		if a.Staged().OK {
			stagedDuringTeardown.Store(true)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	require.Eventually(t, func() bool { return a.Staged().OK }, time.Second, time.Millisecond)
	lock, acquired, err := staginggate.Shared(lockPath)
	require.NoError(t, err)
	require.True(t, acquired, "a staged agent must release its exclusive staging lock")
	require.NoError(t, lock.Close())

	cancel()
	require.NoError(t, <-done)
	require.Equal(t, int32(1), sim.discards.Load())
	require.False(t, stagedDuringTeardown.Load(), "/stagedz must report unstaged before teardown starts")
	require.False(t, a.Staged().OK, "a stopped agent must not advertise staged files")
}

func TestTeardownProceedsWhenStagingLockIsHeld(t *testing.T) {
	t.Parallel()

	lockPath := t.TempDir() + "/" + staginggate.FileName
	sim := &mockSimApplier{name: "test"}
	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators:      []Simulator{sim},
		Source:          &chanSource{ch: updates},
		Log:             zap.NewNop(),
		ShutdownTimeout: 200 * time.Millisecond,
		StagingLockPath: lockPath,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	require.Eventually(t, func() bool { return a.Staged().OK }, time.Second, time.Millisecond)

	holder, acquired, err := staginggate.Shared(lockPath)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, holder.Close()) })

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "a lock that outlives the grace period must not fail shutdown")
	case <-time.After(2 * time.Second):
		t.Fatal("a held staging lock hung agent shutdown")
	}
	require.Equal(t, int32(1), sim.discards.Load(), "teardown must still run without the lock")
	require.False(t, sim.discardExpired.Load(), "waiting for the lock must leave teardown part of its budget")
}

// TestApplyFailureKeepsStagedGateOpen pins /stagedz to Stage alone. Nothing
// retries a failed Apply until the state changes again, so an Apply failure
// that closed the gate would stop injection on the node until then.
func TestApplyFailureKeepsStagedGateOpen(t *testing.T) {
	t.Parallel()

	sim := &mockSimApplier{name: "test", applyErr: errors.New("apply error")}
	updates := make(chan Update, 2)
	a := New(Config{
		Simulators: []Simulator{sim},
		Source:     &chanSource{ch: updates},
		Log:        zap.NewNop(),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	updates <- Update{State: &State{Generation: 1}, At: time.Now()}
	require.Eventually(t, func() bool { return sim.applyCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.True(t, a.Staged().OK, "an initial Apply failure must not hold NRI back")

	updates <- Update{State: &State{Generation: 2}, At: time.Now()}
	require.Eventually(t, func() bool { return sim.applyCalls.Load() == 2 }, time.Second, time.Millisecond)
	require.True(t, a.Staged().OK, "a restage whose Apply fails must reopen the gate")

	cancel()
	require.NoError(t, <-done)
}

// TestStartedWaitsForTheFirstApplyWave pins /startedz, the startup probe that
// holds NRI back, behind the first Apply wave: the cri simulator restarts the
// container runtime there, and NRI created during that restart fails.
func TestStartedWaitsForTheFirstApplyWave(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		applyErr error
	}{
		{name: "apply succeeds"},
		// A failed Apply is not retried until the state changes, so it must
		// not hold NRI back.
		{name: "apply fails", applyErr: errors.New("apply error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sim := &mockSimApplier{name: "test", applyErr: tc.applyErr, applyGate: make(chan struct{})}
			updates := make(chan Update, 1)
			updates <- Update{State: &State{}, At: time.Now()}
			a := New(Config{
				Simulators: []Simulator{sim},
				Source:     &chanSource{ch: updates},
				Log:        zap.NewNop(),
			})
			require.False(t, a.Started().OK)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()

			require.Eventually(t, func() bool { return sim.applyCalls.Load() == 1 }, time.Second, time.Millisecond)
			require.True(t, a.Staged().OK, "/stagedz opens before Apply")
			require.False(t, a.Started().OK, "/startedz must stay closed while Apply runs")

			close(sim.applyGate)
			require.Eventually(t, func() bool { return a.Started().OK }, time.Second, time.Millisecond,
				"/startedz must open once the Apply wave returns")

			cancel()
			require.NoError(t, <-done)
			require.False(t, a.Started().OK, "a stopped agent must close the startup gate")
		})
	}
}

func TestStartedStaysClosedWhenStageFails(t *testing.T) {
	sim := &mockSimApplier{name: "test"}
	sim.stageFailN.Store(1)
	a := newAgent(t, sim, Update{State: &State{}, At: time.Now()})
	runAgent(t, a)

	require.False(t, a.Started().OK, "an agent that never staged must not let NRI start")
}

// waitingApplier holds its Apply until it is released or its context ends, the
// way the cri simulator holds on a container runtime restart.
type waitingApplier struct {
	name      string
	entered   chan struct{}
	release   chan struct{}
	ctx       atomic.Pointer[context.Context]
	sawCancel atomic.Bool
}

func newWaitingApplier(name string) *waitingApplier {
	return &waitingApplier{name: name, entered: make(chan struct{}), release: make(chan struct{})}
}

func (w *waitingApplier) Name() string                            { return w.name }
func (w *waitingApplier) Stage(_ context.Context, _ *State) error { return nil }
func (w *waitingApplier) Discard(_ context.Context) error         { return nil }
func (w *waitingApplier) Ready() bool                             { return true }
func (w *waitingApplier) Revoke(_ context.Context) error          { return nil }

// Apply runs once per test: closing entered a second time would panic.
func (w *waitingApplier) Apply(ctx context.Context, _ *State) error {
	w.ctx.Store(&ctx)
	close(w.entered)
	select {
	case <-w.release:
	case <-ctx.Done():
		w.sawCancel.Store(true)
	}
	return nil
}

func waitEntered(t *testing.T, w *waitingApplier) {
	t.Helper()
	select {
	case <-w.entered:
	case <-time.After(time.Second):
		t.Fatalf("%s: Apply never ran", w.name)
	}
}

// TestApplyFailureDoesNotCancelSiblingAppliers covers the cri simulator
// restarting the container runtime while another applier fails: systemd
// finishes the restart either way, so cancelling it would only end the Apply
// wave, and open /startedz, while the runtime is still down.
func TestApplyFailureDoesNotCancelSiblingAppliers(t *testing.T) {
	t.Parallel()

	failing := &mockSimApplier{name: "failing", applyErr: errors.New("apply error")}
	waiting := newWaitingApplier("waiting")
	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators: []Simulator{failing, waiting},
		Source:     &chanSource{ch: updates},
		Log:        zap.NewNop(),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	waitEntered(t, waiting)
	require.Eventually(t, func() bool { return failing.applyCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return (*waiting.ctx.Load()).Err() != nil }, 100*time.Millisecond, time.Millisecond,
		"a sibling's Apply failure must not cancel another applier")
	require.False(t, a.Started().OK, "/startedz must wait for every applier")

	close(waiting.release)
	require.Eventually(t, func() bool { return a.Started().OK }, time.Second, time.Millisecond)
	require.False(t, waiting.sawCancel.Load())

	cancel()
	require.NoError(t, <-done)
}

// TestShutdownInterruptsTheApplyWave keeps teardown inside the pod's grace
// period: an applier waiting on the container runtime must stop on shutdown,
// so Revoke and Discard still run before the kubelet kills the pod.
func TestShutdownInterruptsTheApplyWave(t *testing.T) {
	t.Parallel()

	waiting := newWaitingApplier("waiting")
	updates := make(chan Update, 1)
	updates <- Update{State: &State{}, At: time.Now()}
	a := New(Config{
		Simulators: []Simulator{waiting},
		Source:     &chanSource{ch: updates},
		Log:        zap.NewNop(),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	waitEntered(t, waiting)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for an Apply that holds until released")
	}
	require.True(t, waiting.sawCancel.Load(), "shutdown must cancel the Apply wave")
	require.False(t, a.Started().OK)
}

// TestSupervise_ReloadRunsBetweenStageAndApply pins the supervisor wave to the
// barrier: a daemon sees a state change after its Stage lands, before Apply.
func TestSupervise_ReloadRunsBetweenStageAndApply(t *testing.T) {
	sim := &mockDaemon{name: "daemon"}
	a := newAgentWith(t, sim,
		Update{State: &State{Generation: 1}, At: time.Now()},
		Update{State: &State{Generation: 2}, At: time.Now()},
	)
	runAgent(t, a)

	require.Equal(t,
		[]string{"stage", "apply", "stage", "reload", "apply"},
		sim.callLog(),
	)
}

// TestSupervise_RunStartsOnceAcrossReconciles verifies a daemon launches once
// however many states arrive; later ones reach it through Reload.
func TestSupervise_RunStartsOnceAcrossReconciles(t *testing.T) {
	sim := &mockDaemon{name: "daemon"}
	a := newAgentWith(t, sim,
		Update{State: &State{Generation: 1}, At: time.Now()},
		Update{State: &State{Generation: 2}, At: time.Now()},
		Update{State: &State{Generation: 3}, At: time.Now()},
	)
	runAgent(t, a)

	require.Equal(t, int32(1), sim.runCalls.Load(), "Run must be launched exactly once")
	require.Equal(t, int32(2), sim.reloadCalls.Load(), "Reload must run on every reconcile after the first")
}

// TestSupervise_ReloadErrorDoesNotFailReconcile verifies a failed Reload is
// logged and skipped, leaving the daemon on its previous state and Apply intact.
func TestSupervise_ReloadErrorDoesNotFailReconcile(t *testing.T) {
	sim := &mockDaemon{name: "daemon", reloadErr: errors.New("reload error")}
	a := newAgentWith(t, sim,
		Update{State: &State{Generation: 1}, At: time.Now()},
		Update{State: &State{Generation: 2}, At: time.Now()},
	)
	runAgent(t, a)

	require.Equal(t,
		[]string{"stage", "apply", "stage", "reload", "apply"},
		sim.callLog(),
	)
	require.True(t, a.Liveness().OK)
}

// TestSupervise_StageFailureSkipsSupervisorWave verifies a daemon does not start
// against surfaces Stage failed to write.
func TestSupervise_StageFailureSkipsSupervisorWave(t *testing.T) {
	sim := &failingStageDaemon{}
	a := newAgentWith(t, sim, Update{State: &State{}, At: time.Now()})
	runAgent(t, a)

	require.Equal(t, int32(0), sim.runCalls.Load(), "Run must not start when Stage fails")
	require.Equal(t, int32(0), sim.reloadCalls.Load())
}

// failingStageDaemon is a Daemon whose Stage always fails.
type failingStageDaemon struct{ mockDaemon }

func (f *failingStageDaemon) Stage(_ context.Context, _ *State) error {
	return errors.New("stage error")
}

// startingDaemon is a Daemon with a Start, which records whether Run had
// already been launched when it ran.
type startingDaemon struct {
	mockDaemon
	startErr     error
	startedAfter atomic.Bool
}

func (s *startingDaemon) Start(_ context.Context, _ *State) error {
	s.record("start")
	s.startedAfter.Store(s.runCalls.Load() > 0)
	return s.startErr
}

// TestSupervise_StartRunsBeforeRunAndApply pins Start to the first reconcile's
// barrier: after Stage, before Run is launched and before the Apply wave
// publishes what Start wrote, and never again. A failed Start still starts
// Run.
func TestSupervise_StartRunsBeforeRunAndApply(t *testing.T) {
	for _, startErr := range []error{nil, errors.New("start error")} {
		sim := &startingDaemon{mockDaemon: mockDaemon{name: "daemon"}, startErr: startErr}
		a := newAgentWith(t, sim,
			Update{State: &State{Generation: 1}, At: time.Now()},
			Update{State: &State{Generation: 2}, At: time.Now()},
		)
		runAgent(t, a)

		require.Equal(t,
			[]string{"stage", "start", "apply", "stage", "reload", "apply"},
			sim.callLog(),
		)
		require.False(t, sim.startedAfter.Load(), "Start must run before Run is launched")
		require.Equal(t, int32(1), sim.runCalls.Load())
		require.True(t, a.Liveness().OK)
	}
}

// TestAgentLiveness_Recovery verifies liveness passes again once Stage succeeds.
func TestAgentLiveness_Recovery(t *testing.T) {
	sim := &mockSimApplier{name: "test"}
	sim.stageFailN.Store(1) // first Stage fails, second succeeds
	a := newAgent(t, sim,
		Update{State: &State{Generation: 1}, At: time.Now()},
		Update{State: &State{Generation: 2}, At: time.Now()},
	)
	runAgent(t, a)

	require.Equal(t, int32(2), sim.stageCalls.Load())
	require.True(t, a.Liveness().OK, "liveness must recover once Stage succeeds")
}

// One simulator that is not ready must sink the whole probe: health.Handler
// keys the status code off Probe.OK alone, so an aggregate that stayed true
// would serve 200 for a node that is not serving.
func TestAgentReadiness_AggregatesSimulators(t *testing.T) {
	for _, c := range []struct {
		name   string
		sims   []Simulator
		wantOK bool
		want   map[string]bool
	}{
		{
			name:   "all ready",
			sims:   []Simulator{readySim{"gpudriver", true}, readySim{"ib", true}},
			wantOK: true,
			want:   map[string]bool{"gpudriver": true, "ib": true},
		},
		{
			name:   "one not ready",
			sims:   []Simulator{readySim{"gpudriver", true}, readySim{"ib", false}},
			wantOK: false,
			want:   map[string]bool{"gpudriver": true, "ib": false},
		},
		{
			name:   "none ready",
			sims:   []Simulator{readySim{"gpudriver", false}, readySim{"ib", false}},
			wantOK: false,
			want:   map[string]bool{"gpudriver": false, "ib": false},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			probe := New(Config{Simulators: c.sims}).Readiness()

			require.Equal(t, c.wantOK, probe.OK)
			require.Len(t, probe.Components, len(c.want))
			for name, ready := range c.want {
				require.Equal(t, ready, probe.Components[name].OK,
					"/readyz must attribute the result to %s", name)
			}
		})
	}
}

// requeueSim reports each Stage and asks for a reconcile on demand.
type requeueSim struct {
	readySim
	requeue chan struct{}
	staged  chan *State
}

func (s *requeueSim) Stage(_ context.Context, state *State) error {
	s.staged <- state
	return nil
}
func (s *requeueSim) Requeue() <-chan struct{} { return s.requeue }

// A simulator that finishes work in the background gets it staged without
// waiting for the next State.
func TestRequeueRestagesTheLatestState(t *testing.T) {
	t.Parallel()

	sim := &requeueSim{
		readySim: readySim{name: "requeue", ready: true},
		requeue:  make(chan struct{}),
		staged:   make(chan *State, 4),
	}
	updates := make(chan Update, 1)
	a := New(Config{Simulators: []Simulator{sim}, Source: &chanSource{ch: updates}, Log: zap.NewNop()})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	state := &State{Generation: 7}
	updates <- Update{State: state}
	require.Same(t, state, <-sim.staged)

	sim.requeue <- struct{}{}
	require.Same(t, state, <-sim.staged)

	cancel()
	require.NoError(t, <-done)
}

var (
	_ Applier           = (*portsSim)(nil)
	_ LivePortsChanger  = (*portsSim)(nil)
	_ LivePortsFollower = (*portsSim)(nil)
)

// portsSim stages, applies and follows the live ports, reporting each.
type portsSim struct {
	readySim
	changed  chan struct{}
	staged   chan struct{}
	applied  chan struct{}
	followed chan struct{}
	fail     atomic.Bool
}

func (s *portsSim) Stage(context.Context, *State) error {
	s.staged <- struct{}{}
	if s.fail.Load() {
		return errors.New("stage failed")
	}
	return nil
}
func (s *portsSim) Apply(context.Context, *State) error { s.applied <- struct{}{}; return nil }
func (s *portsSim) Revoke(context.Context) error        { return nil }
func (s *portsSim) LivePortsChanged() <-chan struct{}   { return s.changed }
func (s *portsSim) FollowLivePorts(context.Context)     { s.followed <- struct{}{} }

// A port that moves changes only what Apply reads, so the agent has the
// followers follow it without restaging the tree or taking the staging lock,
// which would leave the containers NRI decides on meanwhile unmodified.
func TestLivePortsChangeFollowsWithoutRestaging(t *testing.T) {
	t.Parallel()

	sim := &portsSim{
		readySim: readySim{name: "ports", ready: true},
		changed:  make(chan struct{}),
		staged:   make(chan struct{}, 4),
		applied:  make(chan struct{}, 4),
		followed: make(chan struct{}, 4),
	}
	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	updates := make(chan Update, 2)
	a := New(Config{
		Simulators:      []Simulator{sim},
		Source:          &chanSource{ch: updates},
		Log:             zap.NewNop(),
		StagingLockPath: lockPath,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	updates <- Update{State: &State{Generation: 1}}
	<-sim.staged
	<-sim.applied

	// NRI holds its side of the lock while it decides; the agent's exclusive
	// side would wait for it.
	lock, err := staginggate.Exclusive(ctx, lockPath)
	require.NoError(t, err)
	sim.changed <- struct{}{}
	select {
	case <-sim.followed:
	case <-ctx.Done():
		t.Fatal("the followers did not follow the live ports")
	}
	require.NoError(t, lock.Close())
	require.Empty(t, sim.staged, "a port move restaged the tree")
	require.Empty(t, sim.applied, "a port move ran the whole Apply wave")

	// After a failed Stage wave the rendered tree may be half written; the
	// next successful reconcile's Apply reads the file.
	sim.fail.Store(true)
	updates <- Update{State: &State{Generation: 2}}
	<-sim.staged
	require.Eventually(t, func() bool { return !a.staged.Load() }, time.Second, time.Millisecond)
	sim.changed <- struct{}{}
	require.Never(t, func() bool { return len(sim.followed) != 0 }, 50*time.Millisecond, time.Millisecond,
		"followed the ports over a failed Stage wave")

	cancel()
	require.NoError(t, <-done)
}

var (
	_ NICFaultsChanger  = (*faultsSim)(nil)
	_ NICFaultsFollower = (*faultsSim)(nil)
)

// faultsSim is portsSim for the NIC faults.
type faultsSim struct {
	portsSim
	faultsChanged  chan struct{}
	faultsFollowed chan struct{}
}

func (s *faultsSim) NICFaultsChanged() <-chan struct{} { return s.faultsChanged }
func (s *faultsSim) FollowNICFaults(context.Context)   { s.faultsFollowed <- struct{}{} }

// A change to the NIC faults in force is followed between reconciles, as a
// live-ports change is: no restage, no Apply wave, no staging lock.
func TestNICFaultsChangeFollowsWithoutRestaging(t *testing.T) {
	t.Parallel()

	sim := &faultsSim{
		portsSim: portsSim{
			readySim: readySim{name: "nic-faults", ready: true},
			changed:  make(chan struct{}),
			staged:   make(chan struct{}, 4),
			applied:  make(chan struct{}, 4),
			followed: make(chan struct{}, 4),
		},
		faultsChanged:  make(chan struct{}),
		faultsFollowed: make(chan struct{}, 4),
	}
	lockPath := filepath.Join(t.TempDir(), staginggate.FileName)
	updates := make(chan Update, 2)
	a := New(Config{
		Simulators:      []Simulator{sim},
		Source:          &chanSource{ch: updates},
		Log:             zap.NewNop(),
		StagingLockPath: lockPath,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	updates <- Update{State: &State{Generation: 1}}
	<-sim.staged
	<-sim.applied

	lock, err := staginggate.Exclusive(ctx, lockPath)
	require.NoError(t, err)
	sim.faultsChanged <- struct{}{}
	select {
	case <-sim.faultsFollowed:
	case <-ctx.Done():
		t.Fatal("the followers did not follow the NIC faults")
	}
	require.NoError(t, lock.Close())
	require.Empty(t, sim.staged, "a fault change restaged the tree")
	require.Empty(t, sim.applied, "a fault change ran the whole Apply wave")
	require.Empty(t, sim.followed, "a fault change followed the live ports")

	sim.fail.Store(true)
	updates <- Update{State: &State{Generation: 2}}
	<-sim.staged
	require.Eventually(t, func() bool { return !a.staged.Load() }, time.Second, time.Millisecond)
	sim.faultsChanged <- struct{}{}
	require.Never(t, func() bool { return len(sim.faultsFollowed) != 0 }, 50*time.Millisecond, time.Millisecond,
		"followed the faults over a failed Stage wave")

	cancel()
	require.NoError(t, <-done)
}

// A NIC declaration the source couldn't resolve degrades the node: readiness
// stays up, because the GPUs still serve, and says what the node does instead.
// The change is recorded as an Event once, not on every reconcile, and the
// next state that resolves clears it.
func TestReadinessReportsAnIgnoredNICDeclaration(t *testing.T) {
	t.Parallel()

	const reason = `slot nic0: profile cx8-c8280z has no configuration "eth"`
	updates := make(chan Update, 3)
	updates <- Update{State: &State{NICError: reason, NICsKept: true}, At: time.Now()}
	events := &recordedEvents{}
	a := New(Config{
		Simulators: []Simulator{readySim{"gpudriver", true}}, Source: &chanSource{ch: updates},
		Log: zap.NewNop(), Events: events,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	require.Eventually(t, func() bool { return a.Staged().OK }, time.Second, time.Millisecond)
	probe := a.Readiness()
	require.True(t, probe.OK)
	require.True(t, probe.Components["nics"].OK)
	want := "NIC declaration ignored, keeping the NICs last resolved: " + reason
	require.Equal(t, want, probe.Components["nics"].Reason)

	updates <- Update{State: &State{NICError: reason, NICsKept: true, NodeShape: NodeShape{NumGPUs: 1}}, At: time.Now()}
	updates <- Update{State: &State{}, At: time.Now()}
	require.Eventually(t, func() bool { _, ok := a.Readiness().Components["nics"]; return !ok }, time.Second, time.Millisecond)
	require.Equal(t, []string{
		"Warning " + ReasonNICDeclarationIgnored + ": " + want,
		"Normal " + ReasonNICDeclarationResolved + ": NIC declaration resolved",
	}, events.list())

	cancel()
	require.NoError(t, <-done)
}

// reasonSim is a ready Simulator that serves less than its state asks for.
type reasonSim struct{ readySim }

func (reasonSim) Reason() string { return "NIC functions left out" }

// A Simulator that reports a reason keeps its readiness and shows the reason.
func TestReadinessShowsASimulatorsReason(t *testing.T) {
	t.Parallel()
	a := New(Config{
		Simulators: []Simulator{reasonSim{readySim{"pcibus", true}}, readySim{"gpudriver", true}},
		Source:     newChanSource(), Log: zap.NewNop(),
	})
	probe := a.Readiness()
	require.True(t, probe.OK)
	require.Equal(t, health.Probe{OK: true, Reason: "NIC functions left out"}, probe.Components["pcibus"])
	require.Equal(t, health.Probe{OK: true}, probe.Components["gpudriver"])
}

// The pci-domains component says what the node did about declared PCI
// domains its host uses, after the first reconcile: off, a remap, a host NIC
// it notes, or a clash it renders anyway, which degrades the component and
// never the probe. Each
// remap and problem is recorded as an Event once, however many States repeat
// it.
func TestReadinessReportsPCIDomains(t *testing.T) {
	t.Parallel()

	remap := PCIDomainRemap{From: "0000", To: "0001", Reason: "the host uses it (3 functions, first 0000:00:00.0)"}
	nic := PCIDomainProblem{Reason: ReasonHostNICVisible, Message: "host function 0000:03:00.0 is a Mellanox NIC"}
	clash := PCIDomainProblem{Reason: ReasonPCIDomainClash, Message: "the host now uses PCI domain 0001 (1 function)", Subject: "0001"}
	updates := make(chan Update, 4)
	updates <- Update{State: &State{PCIDomains: PCIDomainState{Off: "the profile declares no NIC slots"}}, At: time.Now()}
	events := &recordedEvents{}
	a := New(Config{
		Simulators: []Simulator{readySim{"gpudriver", true}}, Source: &chanSource{ch: updates},
		Log: zap.NewNop(), Events: events,
	})
	_, listed := a.Readiness().Components[PCIDomainsComponent]
	require.False(t, listed, "nothing to say before the first reconcile")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	component := func() health.Probe { return a.Readiness().Components[PCIDomainsComponent] }
	require.Eventually(t, func() bool { return component().Reason != "" }, time.Second, time.Millisecond)
	require.Equal(t, health.Probe{OK: true, Reason: "off: the profile declares no NIC slots"}, component())

	updates <- Update{State: &State{PCIDomains: PCIDomainState{Remaps: []PCIDomainRemap{remap}, Problems: []PCIDomainProblem{nic}}}, At: time.Now()}
	require.Eventually(t, func() bool { return len(events.list()) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, health.Probe{OK: true, Reason: "PCI domain 0000 renders as 0001: the host uses it (3 functions, first 0000:00:00.0); " +
		nic.Message}, component(), "a host NIC is a note: after the move it sits apart from the simulated devices")
	remap.Reason = "the host used it when the node started"
	updates <- Update{State: &State{PCIDomains: PCIDomainState{Remaps: []PCIDomainRemap{remap}, Problems: []PCIDomainProblem{nic, clash}}}, At: time.Now()}
	want := health.Probe{OK: false, Reason: "PCI domain 0000 renders as 0001: the host used it when the node started; " +
		nic.Message + "; " + clash.Message}
	require.Eventually(t, func() bool { return component().Reason == want.Reason }, time.Second, time.Millisecond)
	require.Equal(t, want, component())
	require.True(t, a.Readiness().OK, "a clash never fails readiness")
	// The component is set before the Events are recorded.
	require.Eventually(t, func() bool { return len(events.list()) == 3 }, time.Second, time.Millisecond)
	require.Equal(t, []string{
		"Normal " + ReasonPCIDomainRemapped + ": PCI domain 0000 renders as 0001: the host uses it (3 functions, first 0000:00:00.0)",
		"Warning " + ReasonHostNICVisible + ": " + nic.Message,
		"Warning " + ReasonPCIDomainClash + ": " + clash.Message,
	}, events.list())

	// The same clash with another host function count is not a new one.
	recount := clash
	recount.Message = "the host now uses PCI domain 0001 (2 functions)"
	updates <- Update{State: &State{PCIDomains: PCIDomainState{Remaps: []PCIDomainRemap{remap}, Problems: []PCIDomainProblem{nic, recount}}}, At: time.Now()}
	require.Eventually(t, func() bool { return strings.Contains(component().Reason, recount.Message) }, time.Second, time.Millisecond)
	require.Len(t, events.list(), 3)

	cancel()
	require.NoError(t, <-done)
}

// The rdma-source component names the node's source and never fails
// readiness; an Event and a log line mark each change, the first included.
func TestReadinessReportsRDMASource(t *testing.T) {
	t.Parallel()

	legacy := State{RDMASource: RDMASourceLegacy}
	legacy.NodeShape.Network.IBEnabled = true
	ib := State{RDMASource: RDMASourceNICSlots, NICs: nicstate.NICs{Devices: []nicstate.RDMADevice{{Name: "mlx5_0"}}}}
	ib.NodeShape.Network.IBEnabled = true
	updates := make(chan Update, 5)
	updates <- Update{State: &legacy, At: time.Now()}
	events := &recordedEvents{}
	a := New(Config{
		Simulators: []Simulator{readySim{"gpudriver", true}}, Source: &chanSource{ch: updates},
		Log: zap.NewNop(), Events: events,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	component := func() health.Probe { return a.Readiness().Components[RDMASourceComponent] }
	require.Eventually(t, func() bool { return len(events.list()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, health.Probe{OK: true, Reason: RDMASourceLegacy}, component())

	again := legacy
	again.Generation = 1
	updates <- Update{State: &again, At: time.Now()}
	updates <- Update{State: &ib, At: time.Now()}
	require.Eventually(t, func() bool { return component().Reason == RDMASourceNICSlots }, time.Second, time.Millisecond)
	require.True(t, a.Readiness().OK)
	require.Eventually(t, func() bool { return len(events.list()) == 2 }, time.Second, time.Millisecond)
	updates <- Update{State: &State{RDMASource: RDMASourceNICSlots, RDMAOff: true}, At: time.Now()}
	require.Eventually(t, func() bool { return len(events.list()) == 3 }, time.Second, time.Millisecond)
	require.Equal(t, []string{
		"Normal " + ReasonRDMASourceSelected + ": RDMA devices come from the profile's infiniband block (legacy)",
		"Normal " + ReasonRDMASourceSelected + ": RDMA devices come from the profile's NIC slots; its infiniband block is ignored",
		"Normal " + ReasonRDMASourceSelected + ": the node shows no RDMA devices: the InfiniBand mock tier is off",
	}, events.list())

	cancel()
	require.NoError(t, <-done)
}

// A node with no RDMA source, as with the NodeNetworkSurfaces gate off, where
// no enricher decides one, reports no rdma-source component and no Event.
func TestReadinessWithoutRDMASource(t *testing.T) {
	t.Parallel()

	state := State{}
	state.NodeShape.Network.IBEnabled = true
	updates := make(chan Update, 1)
	updates <- Update{State: &state, At: time.Now()}
	events := &recordedEvents{}
	// Stage runs after the reconcile reports the source, so a staged State
	// was reported.
	sim := &requeueSim{readySim: readySim{name: "gpudriver", ready: true}, staged: make(chan *State, 1)}
	a := New(Config{Simulators: []Simulator{sim}, Source: &chanSource{ch: updates}, Log: zap.NewNop(), Events: events})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	select {
	case <-sim.staged:
	case <-time.After(5 * time.Second):
		t.Fatal("the State was never staged")
	}
	require.NotContains(t, a.Readiness().Components, RDMASourceComponent)
	require.Empty(t, events.list())

	cancel()
	require.NoError(t, <-done)
}

// recordedEvents keeps the Events an agent records.
type recordedEvents struct {
	mu     sync.Mutex
	events []string
}

func (r *recordedEvents) Warning(reason, message string) { r.add("Warning", reason, message) }
func (r *recordedEvents) Normal(reason, message string)  { r.add("Normal", reason, message) }

func (r *recordedEvents) add(kind, reason, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, kind+" "+reason+": "+message)
}

func (r *recordedEvents) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// A degraded fail-open surface names itself on /readyz without failing it,
// over the simulator's own entry of that name.
func TestReadinessShowsTheBoardWithoutFailing(t *testing.T) {
	t.Parallel()
	board := health.NewBoard()
	a := New(Config{Simulators: []Simulator{readySim{"gpudriver", true}, readySim{"netdev", true}}, Log: zap.NewNop(), Board: board})

	board.Set("netdev", health.Probe{Reason: "1 of 2 network ports not created"})
	probe := a.Readiness()
	require.True(t, probe.OK)
	require.True(t, probe.Components["gpudriver"].OK)
	require.Equal(t, health.Probe{Reason: "1 of 2 network ports not created"}, probe.Components["netdev"])

	require.True(t, New(Config{Log: zap.NewNop()}).Readiness().OK, "an agent without one gets its own")
}

type finalizingSimulator struct {
	*mockSimApplier
	finish func()
}

func (s finalizingSimulator) FinishStage(*State) { s.finish() }

func TestFinishStageRunsOnlyAfterSuccessUnderLock(t *testing.T) {
	t.Parallel()
	lockPath := t.TempDir() + "/" + staginggate.FileName
	renderer := &mockSimApplier{name: "renderer"}
	renderer.stageFailN.Store(1)
	var a *Agent
	finished := false
	overlay := finalizingSimulator{&mockSimApplier{name: "overlay"}, func() {
		require.Equal(t, int32(2), renderer.stageCalls.Load())
		require.False(t, a.Staged().OK)
		require.Zero(t, renderer.applyCalls.Load())
		_, acquired, err := staginggate.Shared(lockPath)
		require.NoError(t, err)
		require.False(t, acquired)
		finished = true
	}}
	a = New(Config{Simulators: []Simulator{overlay, renderer}, StagingLockPath: lockPath, Log: zap.NewNop()})
	require.Error(t, a.reconcile(t.Context(), &State{}))
	require.False(t, finished)
	require.NoError(t, a.reconcile(t.Context(), &State{}))
	require.True(t, finished)
	require.True(t, a.Staged().OK)
}
