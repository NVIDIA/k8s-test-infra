// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

const (
	identityInterval = 5 * time.Minute
	identityTimeout  = 5 * time.Second
)

type snapshotClient interface {
	Fetch(context.Context, delivery.Request) (delivery.Response, error)
}

type checkpointStore interface {
	load(delivery.NodeIdentity) (checkpointContents, error)
	record(owner *delivery.NodeIdentity, snapshot, intent *delivery.Response) error
	save(delivery.Response) error
	clear() error
}

// ControlPlaneSource polls one Node and owns its last-applied cursor. Polling,
// reconciling and checkpoint promotion run in sequence so a received snapshot
// cannot be acknowledged before its application succeeds.
type ControlPlaneSource struct {
	name     string
	lookup   func(context.Context, string) (string, error)
	client   snapshotClient
	store    checkpointStore
	interval time.Duration
}

// NewControlPlaneSource starts with no Node identity. lookup must read the
// Node by name from a trusted source; an empty UID with no error means the
// Node is confirmed absent. Transport credentials are separate from lookup.
func NewControlPlaneSource(name string, lookup func(context.Context, string) (string, error), client *DeliveryClient, dir string, interval time.Duration) (*ControlPlaneSource, error) {
	if name == "" || lookup == nil || client == nil || !filepath.IsAbs(dir) || interval <= 0 || interval > identityInterval {
		return nil, errors.New("control-plane source requires a Node name, identity lookup, client, absolute checkpoint directory and poll interval up to five minutes")
	}
	base := client.base
	base.Path = ""
	store := deliveryCheckpoint{dir: dir, authority: base.String()}
	cacheDir, err := store.openDir()
	if err != nil {
		return nil, err
	}
	if err := cacheDir.Close(); err != nil {
		return nil, err
	}
	return &ControlPlaneSource{name: name, lookup: lookup, client: client, interval: interval, store: store}, nil
}

// Run polls until cancellation. A nil State requests withdrawal rather than
// staging an empty NVML configuration.
func (s *ControlPlaneSource) Run(ctx context.Context, requeues <-chan struct{}, reconcile agent.DeliveryReconcile) error {
	var state deliveryProgress
	delay := time.Duration(rand.Int64N(int64(s.interval)))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	backoff := s.interval
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-requeues:
			if !ok {
				requeues = nil
				continue
			}
			if state.pending != nil && state.pending.State == delivery.Assigned {
				state.materialized = false
				if err := s.apply(ctx, &state, state.pending, reconcile); err != nil {
					zap.L().Warn("control-plane restage did not complete", zap.Error(err))
				}
			}
		case <-timer.C:
			pollErr := s.poll(ctx, &state, reconcile)
			delay = s.nextDelay(pollErr, &backoff)
			timer.Reset(delay)
		}
	}
}

func (s *ControlPlaneSource) nextDelay(err error, backoff *time.Duration) time.Duration {
	delay := s.interval
	if err == nil {
		*backoff = s.interval
	} else {
		var status *DeliveryHTTPError
		delay = *backoff
		if errors.As(err, &status) {
			delay = max(delay, status.RetryAfter)
		}
		*backoff = min(2*(*backoff), max(s.interval, maxDeliveryRetryAfter))
		zap.L().Warn("control-plane poll did not complete", zap.Error(err), zap.Duration("retry_in", delay))
	}
	return delay + time.Duration(rand.Int64N(max(1, int64(delay/5))))
}

type deliveryProgress struct {
	node         delivery.NodeIdentity
	verifiedAt   time.Time
	committed    *delivery.Response
	intent       *delivery.Response // durable floor for fresh offers
	pending      *delivery.Response // local replay or authorized retry
	materialized bool               // pending has completed host reconciliation
	owned        bool
	fenced       bool
}

func (p deliveryProgress) needsIdentityCheck() bool {
	return p.node.NodeUID == "" || p.fenced || time.Since(p.verifiedAt) >= identityInterval
}

func (s *ControlPlaneSource) poll(ctx context.Context, p *deliveryProgress, reconcile agent.DeliveryReconcile) error {
	if p.needsIdentityCheck() {
		if err := s.verifyNode(ctx, p, reconcile); err != nil {
			return err
		}
	}
	if p.node.NodeUID == "" {
		return errors.New("cannot verify identity: Node is absent")
	}

	// Recover locally even without a reachable control plane. An interrupted
	// withdrawal must complete before any assignment can reopen publication.
	applyErr := s.apply(ctx, p, p.pending, reconcile)
	// An ownerless withdrawal has no durable intent but still needs to be saved.
	uncommittedWithdrawal := p.pending != nil && p.pending != p.committed && p.pending.State == delivery.Unassigned
	if p.fenced || ctx.Err() != nil || uncommittedWithdrawal {
		return applyErr
	}
	return s.fetchAndApply(ctx, p, reconcile, applyErr)
}

func (s *ControlPlaneSource) fetchAndApply(ctx context.Context, p *deliveryProgress, reconcile agent.DeliveryReconcile, applyErr error) error {
	snapshot, err := s.fetch(ctx, p, reconcile)
	if err != nil {
		return errors.Join(applyErr, err)
	}
	floor := p.intent
	if floor == nil {
		floor = p.committed
	}
	if floor != nil {
		if err := snapshot.ValidateSuccessor(*floor); err != nil {
			return errors.Join(applyErr, err)
		}
	}
	if p.pending != nil && snapshot.Cursor == p.pending.Cursor {
		return errors.Join(applyErr, snapshot.ValidateSuccessor(*p.pending))
	}
	return s.apply(ctx, p, &snapshot, reconcile)
}

func (s *ControlPlaneSource) fetch(ctx context.Context, p *deliveryProgress, reconcile agent.DeliveryReconcile) (delivery.Response, error) {
	request := delivery.Request{Node: p.node}
	if p.committed != nil {
		request.LastApplied = &p.committed.Cursor
	}
	snapshot, err := s.client.Fetch(ctx, request)
	var status *DeliveryHTTPError
	if errors.As(err, &status) && status.StatusCode == http.StatusConflict && status.Code == delivery.NodeUIDMismatch {
		return delivery.Response{}, errors.Join(err, s.verifyNode(ctx, p, reconcile))
	}
	return snapshot, err
}

func (s *ControlPlaneSource) verifyNode(ctx context.Context, p *deliveryProgress, reconcile agent.DeliveryReconcile) error {
	lookupCtx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	uid, err := s.lookup(lookupCtx, s.name)
	if err != nil {
		return fmt.Errorf("verify Node identity: %w", err)
	}
	if uid != p.node.NodeUID && p.node.NodeUID != "" {
		p.fenced = true
	}
	if p.fenced {
		if err := s.resetFencedNode(ctx, p, reconcile); err != nil {
			return err
		}
	}
	if p.node.NodeUID == "" {
		if err := s.restoreCheckpoint(ctx, p, delivery.NodeIdentity{NodeName: s.name, NodeUID: uid}, reconcile); err != nil {
			return err
		}
	}
	p.verifiedAt = time.Now()
	return nil
}

func (s *ControlPlaneSource) resetFencedNode(ctx context.Context, p *deliveryProgress, reconcile agent.DeliveryReconcile) error {
	if p.owned {
		if err := withdrawStale(ctx, reconcile); err != nil {
			return err
		}
		if err := s.store.clear(); err != nil {
			return err
		}
	}
	*p = deliveryProgress{}
	return nil
}

func (s *ControlPlaneSource) restoreCheckpoint(ctx context.Context, p *deliveryProgress, node delivery.NodeIdentity, reconcile agent.DeliveryReconcile) error {
	cached, err := s.store.load(node)
	if err != nil && !errors.Is(err, errCheckpointAbsent) {
		if !cached.ownershipKnown {
			return fmt.Errorf("verify delivery checkpoint ownership: %w", err)
		}
		zap.L().Warn("ignoring unusable control-plane checkpoint snapshot", zap.Error(err))
	}
	pending := cached.snapshot
	if cached.intent != nil && cached.intent.State == delivery.Unassigned {
		// Never replay the old assignment once withdrawal has been authorized.
		pending = cached.intent
	} else if cached.owned && (cached.snapshot == nil || cached.snapshot.State == delivery.Unassigned) {
		// An interrupted assignment with no assigned baseline cannot be
		// replayed. Clean it up without forgetting the floor for fresh offers.
		if err := s.cleanupInterruptedAssignment(ctx, cached, reconcile); err != nil {
			return err
		}
		cached.owned = false
	}
	p.node, p.owned = node, cached.owned
	p.committed, p.intent, p.pending = cached.snapshot, cached.intent, pending
	return nil
}

func (s *ControlPlaneSource) cleanupInterruptedAssignment(ctx context.Context, cached checkpointContents, reconcile agent.DeliveryReconcile) error {
	if err := withdrawStale(ctx, reconcile); err != nil {
		return err
	}
	if cached.snapshot == nil && cached.intent == nil {
		return s.store.clear()
	}
	return s.store.record(nil, cached.snapshot, cached.intent)
}

func withdrawStale(ctx context.Context, reconcile agent.DeliveryReconcile) error {
	if err := reconcile(ctx, nil, nil); err != nil {
		return fmt.Errorf("withdraw stale delivery ownership: %w", err)
	}
	return nil
}

func (s *ControlPlaneSource) apply(ctx context.Context, p *deliveryProgress, candidate *delivery.Response, reconcile agent.DeliveryReconcile) error {
	if candidate == nil || p.fenced {
		return nil
	}
	if candidate != p.pending || !p.materialized {
		if err := s.materialize(ctx, p, candidate, reconcile); err != nil {
			return err
		}
		p.materialized = true
	}
	if p.committed == p.pending {
		return nil
	}
	if err := s.confirmCandidate(ctx, p, candidate, reconcile); err != nil {
		return err
	}
	if err := s.store.save(*candidate); err != nil {
		return err
	}
	p.committed, p.intent = candidate, nil
	p.owned = candidate.State == delivery.Assigned
	return nil
}

func (s *ControlPlaneSource) materialize(ctx context.Context, p *deliveryProgress, candidate *delivery.Response, reconcile agent.DeliveryReconcile) error {
	if p.committed != candidate {
		if err := s.confirmCandidate(ctx, p, candidate, reconcile); err != nil {
			return err
		}
	}
	state, err := projectSnapshot(candidate)
	if err != nil {
		return fmt.Errorf("project control-plane snapshot: %w", err)
	}
	if candidate.State == delivery.Unassigned && !p.owned {
		p.pending = candidate
		return nil
	}
	// The callback runs after enrichment and before host mutation. A local
	// baseline replay must not replace a newer intent or advance the receipt.
	authorized := false
	if err := reconcile(ctx, state, func() error {
		if err := s.authorizeCandidate(ctx, p, candidate); err != nil {
			return err
		}
		authorized = true
		return nil
	}); err != nil {
		return fmt.Errorf("apply control-plane snapshot: %w", err)
	}
	if !authorized {
		return errors.New("delivery reconcile completed without mutation authorization")
	}
	return nil
}

func (s *ControlPlaneSource) authorizeCandidate(ctx context.Context, p *deliveryProgress, candidate *delivery.Response) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if candidate != p.committed && candidate != p.intent {
		if err := s.store.record(&p.node, p.committed, candidate); err != nil {
			return err
		}
		p.intent = candidate
	}
	p.pending, p.materialized, p.owned = candidate, false, true
	return nil
}

func (s *ControlPlaneSource) confirmCandidate(ctx context.Context, p *deliveryProgress, candidate *delivery.Response, reconcile agent.DeliveryReconcile) error {
	if err := s.verifyNode(ctx, p, reconcile); err != nil {
		return err
	}
	if p.node != candidate.Node {
		return errors.New("control-plane snapshot no longer matches the Node identity")
	}
	return ctx.Err()
}

func projectSnapshot(snapshot *delivery.Response) (*agent.State, error) {
	if snapshot.State == delivery.Unassigned {
		return nil, nil
	}
	opts := LocalProjectionOptions(agent.NodeMeta{NodeName: snapshot.Node.NodeName, Hostname: os.Getenv("HOSTNAME"), HostRoot: "/host"})
	state, err := ProjectConfiguration(*snapshot.Configuration, opts)
	if err != nil {
		return nil, err
	}
	state.AssignmentRevision = snapshot.AssignmentRevision
	state.RackDeliveryGeneration = snapshot.RackDeliveryGeneration
	return state, nil
}
