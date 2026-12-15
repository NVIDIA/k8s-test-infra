// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type deliveryDrive func(context.Context, <-chan struct{}, DeliveryReconcile) error

func (f deliveryDrive) Run(ctx context.Context, requeues <-chan struct{}, apply DeliveryReconcile) error {
	return f(ctx, requeues, apply)
}

type withdrawalSim struct {
	mockSimApplier
	withdrawErr error
	withdrawals int
	revokes     int
}

func (s *withdrawalSim) Revoke(ctx context.Context) error {
	s.revokes++
	return s.mockSimApplier.Revoke(ctx)
}

func (s *withdrawalSim) RevokeDelivery(context.Context) error {
	s.withdrawals++
	return s.withdrawErr
}

func TestDeliveryWithdrawalDoesNotStageAnEmptyProfile(t *testing.T) {
	t.Parallel()
	s := &withdrawalSim{mockSimApplier: mockSimApplier{name: "driver"}}
	a := New(Config{Simulators: []Simulator{s}, Log: zap.NewNop()})
	state := &State{AssignmentRevision: 7, RackDeliveryGeneration: 12}
	claim := func() error { return nil }
	require.NoError(t, a.applyDelivery(t.Context(), state, claim))
	require.True(t, a.Staged().OK)

	authErr := errors.New("cannot sync withdrawal intent")
	require.ErrorIs(t, a.applyDelivery(t.Context(), nil, func() error { return authErr }), authErr)
	require.True(t, a.Staged().OK, "withdrawal must not close publication before recording intent")
	require.Zero(t, s.withdrawals)

	s.withdrawErr = errors.New("cannot withdraw publication")
	require.ErrorIs(t, a.applyDelivery(t.Context(), nil, nil), s.withdrawErr)
	require.False(t, a.Staged().OK)
	require.True(t, a.deliveryTouched, "failed withdrawal must leave shutdown cleanup eligible")
	require.Zero(t, s.discards.Load())
	s.withdrawErr = nil
	require.NoError(t, a.applyDelivery(t.Context(), nil, nil))
	require.False(t, a.Staged().OK)
	require.EqualValues(t, 1, s.discards.Load())
	require.EqualValues(t, 1, s.stageCalls.Load())
	require.Equal(t, 2, s.withdrawals)

	require.NoError(t, a.applyDelivery(t.Context(), &State{AssignmentRevision: 9, RackDeliveryGeneration: 2}, claim))
	require.True(t, a.Staged().OK)
	require.True(t, a.deliveryTouched, "a new assignment must restore shutdown cleanup eligibility")
	require.EqualValues(t, 2, s.stageCalls.Load())
}

func TestDeliveryShutdownAfterWithdrawalDoesNotTearDownSimulators(t *testing.T) {
	t.Parallel()
	sim := &withdrawalSim{mockSimApplier: mockSimApplier{name: "driver"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := deliveryDrive(func(ctx context.Context, _ <-chan struct{}, apply DeliveryReconcile) error {
		state := &State{AssignmentRevision: 1, RackDeliveryGeneration: 1}
		if err := apply(ctx, state, func() error { return nil }); err != nil {
			return err
		}
		if err := apply(ctx, nil, nil); err != nil {
			return err
		}
		cancel()
		return nil
	})
	a := New(Config{Simulators: []Simulator{sim}, Delivery: source, Log: zap.NewNop()})
	require.NoError(t, a.Run(ctx))
	require.Equal(t, 1, sim.withdrawals)
	require.Zero(t, sim.revokes, "shutdown must not revoke another publisher's artifacts or shared runtime state")
	require.EqualValues(t, 1, sim.discards.Load(), "only the live withdrawal should discard staged artifacts")
}

func TestDeliveryClaimFailureLeavesHostUntouched(t *testing.T) {
	t.Parallel()
	sim := &withdrawalSim{mockSimApplier: mockSimApplier{name: "driver"}}
	claimErr := errors.New("cannot sync ownership")
	source := deliveryDrive(func(ctx context.Context, _ <-chan struct{}, apply DeliveryReconcile) error {
		return apply(ctx, &State{AssignmentRevision: 1, RackDeliveryGeneration: 1}, func() error { return claimErr })
	})
	a := New(Config{Simulators: []Simulator{sim}, Delivery: source, Log: zap.NewNop()})
	require.ErrorIs(t, a.Run(t.Context()), claimErr)
	require.Zero(t, sim.stageCalls.Load())
	require.Zero(t, sim.discards.Load())
	require.Zero(t, sim.withdrawals)
}

func TestDeliveryEnrichmentFailureDoesNotAuthorizeMutation(t *testing.T) {
	t.Parallel()
	sim := &withdrawalSim{mockSimApplier: mockSimApplier{name: "driver"}}
	enrichErr := errors.New("cannot enrich assignment")
	a := New(Config{
		Simulators: []Simulator{sim}, Log: zap.NewNop(),
		Enrichers: []Enricher{enricherFunc{"test", func(*State) error { return enrichErr }}},
	})
	err := a.applyDelivery(t.Context(), &State{AssignmentRevision: 1}, func() error {
		t.Fatal("an enrichment failure must not record a mutation intent")
		return nil
	})
	require.ErrorIs(t, err, enrichErr)
	require.Zero(t, sim.stageCalls.Load())
}

func TestDeliveryRetriesStageWithoutFailingLiveness(t *testing.T) {
	t.Parallel()
	sim := &mockSimApplier{name: "driver"}
	sim.stageFailN.Store(1)
	a := New(Config{Simulators: []Simulator{sim}, Delivery: deliveryDrive(nil), Log: zap.NewNop()})
	state := &State{AssignmentRevision: 1}
	claim := func() error { return nil }
	require.ErrorContains(t, a.applyDelivery(t.Context(), state, claim), "stage error")
	require.True(t, a.Liveness().OK)
	require.False(t, a.Staged().OK)
	require.Equal(t, "stage failed: driver", a.Readiness().Components["stage"].Reason)
	require.NoError(t, a.applyDelivery(t.Context(), state, claim))
	require.True(t, a.Readiness().OK)
	require.True(t, a.Staged().OK)
}

func TestDeliveryReportsSynchronousDaemonReloadFailure(t *testing.T) {
	t.Parallel()
	reloadErr := errors.New("reload failed")
	daemon := &mockDaemon{name: "daemon", reloadErr: reloadErr}
	source := deliveryDrive(func(ctx context.Context, _ <-chan struct{}, apply DeliveryReconcile) error {
		claim := func() error { return nil }
		if err := apply(ctx, &State{AssignmentRevision: 1, RackDeliveryGeneration: 1}, claim); err != nil {
			return err
		}
		return apply(ctx, &State{AssignmentRevision: 1, RackDeliveryGeneration: 2}, claim)
	})
	a := New(Config{Simulators: []Simulator{daemon}, Delivery: source, Log: zap.NewNop()})
	require.ErrorIs(t, a.Run(t.Context()), reloadErr)
	require.Equal(t, []string{"stage", "apply", "stage", "reload", "apply"}, daemon.callLog())
}
