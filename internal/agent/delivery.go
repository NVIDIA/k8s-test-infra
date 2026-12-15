// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
)

// DeliveredStateSource drives reconciliation until cancellation. A nil State
// withdraws the assignment. The callback must succeed before the source can
// persist or advance its applied cursor.
type DeliveredStateSource interface {
	Run(context.Context, <-chan struct{}, DeliveryReconcile) error
}

// DeliveryReconcile calls authorize after enrichment and before host mutation.
// A nil state withdraws the assignment. A nil authorize is allowed only for
// withdrawal already authorized by an existing ownership record.
type DeliveryReconcile func(ctx context.Context, state *State, authorize func() error) error

type daemonRun struct {
	cancel context.CancelFunc
	done   <-chan struct{}
}

// deliveryApplier makes a required setup error visible to delivery without
// changing file mode's best-effort behavior.
type deliveryApplier interface {
	ApplyDelivery(context.Context, *State) error
}

// deliveryWaiter is implemented only by simulators whose asynchronous startup
// must complete before delivery can acknowledge an assignment.
type deliveryWaiter interface {
	WaitForDelivery(context.Context) error
}

// deliveryRevoker retracts an assignment without uninstalling shared runtime
// tooling. Ordinary shutdown can still perform the full Revoke operation.
type deliveryRevoker interface {
	RevokeDelivery(context.Context) error
}

// deliveryDiscarder removes owned staging artifacts even if they were staged
// by a previous process. The delivery source authorizes the withdrawal.
type deliveryDiscarder interface {
	DiscardDelivery(context.Context) error
}

func (a *Agent) applySimulator(ctx context.Context, app Applier, state *State) error {
	if a.delivery != nil {
		if required, ok := app.(deliveryApplier); ok {
			return required.ApplyDelivery(ctx, state)
		}
	}
	return app.Apply(ctx, state)
}

func (a *Agent) applyDelivery(ctx context.Context, state *State, authorize func() error) error {
	if state == nil {
		if authorize != nil {
			if err := authorize(); err != nil {
				return fmt.Errorf("authorize delivery withdrawal: %w", err)
			}
		}
		return a.withdrawDelivery(ctx)
	}
	enriched, err := a.enrich(ctx, state)
	if err != nil {
		return err
	}
	beforeStage := func() error {
		if err := authorize(); err != nil {
			return fmt.Errorf("authorize delivery assignment: %w", err)
		}
		a.deliveryTouched = true
		return nil
	}
	if err := a.reconcileBeforeStage(ctx, enriched, beforeStage); err != nil {
		return err
	}
	for _, sim := range a.simulators {
		waiter, ok := sim.(deliveryWaiter)
		if !ok {
			continue
		}
		if err := waiter.WaitForDelivery(ctx); err != nil {
			return fmt.Errorf("wait for %s: %w", sim.Name(), err)
		}
	}
	return nil
}

func (a *Agent) withdrawDelivery(ctx context.Context) error {
	// Close NRI's gate before waiting for decisions already holding the lock.
	// No workload using an existing injection is drained by this operation.
	a.staged.Store(false)
	if err := a.withStagingLock(ctx, func() error {
		if err := a.revokeDelivery(ctx); err != nil {
			return err
		}
		if err := a.stopDeliveryDaemons(ctx); err != nil {
			return err
		}
		return a.discardDelivery(ctx)
	}); err != nil {
		return err
	}
	// After withdrawal another publisher may reuse these paths. Shutdown
	// must not touch them unless a new assignment has been accepted.
	a.deliveryTouched = false
	return nil
}

func (a *Agent) revokeDelivery(ctx context.Context) error {
	var errs error
	for _, sim := range a.simulators {
		if app, ok := sim.(Applier); ok {
			revoke := app.Revoke
			if live, ok := app.(deliveryRevoker); ok {
				revoke = live.RevokeDelivery
			}
			if err := revoke(ctx); err != nil {
				errs = errors.Join(errs, fmt.Errorf("revoke %s: %w", sim.Name(), err))
			}
		}
	}
	return errs
}

func (a *Agent) stopDeliveryDaemons(ctx context.Context) error {
	for _, daemon := range a.started {
		daemon.cancel()
	}
	for name, daemon := range a.started {
		select {
		case <-daemon.done:
			delete(a.started, name)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (a *Agent) discardDelivery(ctx context.Context) error {
	var errs error
	for _, sim := range a.simulators {
		discard := sim.Discard
		if owned, ok := sim.(deliveryDiscarder); ok {
			discard = owned.DiscardDelivery
		}
		if err := discard(ctx); err != nil {
			errs = errors.Join(errs, fmt.Errorf("discard %s: %w", sim.Name(), err))
		}
	}
	return errs
}
