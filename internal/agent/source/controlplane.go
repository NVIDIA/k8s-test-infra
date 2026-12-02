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
	load(delivery.NodeIdentity) (delivery.Response, error)
	save(delivery.Response) error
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
func (s *ControlPlaneSource) Run(ctx context.Context, requeues <-chan struct{}, reconcile func(context.Context, *agent.State) error) error {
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
	pending      *delivery.Response // accepted high-water mark, including a failed application
	materialized bool
	fenced       bool
}

func (p deliveryProgress) needsIdentityCheck() bool {
	return p.node.NodeUID == "" || p.fenced || time.Since(p.verifiedAt) >= identityInterval
}

func (s *ControlPlaneSource) poll(ctx context.Context, p *deliveryProgress, reconcile func(context.Context, *agent.State) error) error {
	if p.needsIdentityCheck() {
		if err := s.verifyNode(ctx, p, reconcile); err != nil {
			return err
		}
	}
	if p.node.NodeUID == "" {
		return errors.New("cannot verify identity: Node is absent")
	}

	// Restore a matching cache even without a reachable control plane. If a
	// newer candidate failed previously, retry it even during the outage.
	applyErr := s.apply(ctx, p, p.pending, reconcile)
	if p.fenced || ctx.Err() != nil {
		return applyErr
	}
	snapshot, err := s.fetch(ctx, p, reconcile)
	if err != nil {
		return errors.Join(applyErr, err)
	}
	if p.pending != nil && snapshot.Cursor == p.pending.Cursor {
		return errors.Join(applyErr, snapshot.ValidateSuccessor(*p.pending))
	}
	return s.offer(ctx, p, snapshot, reconcile)
}

func (s *ControlPlaneSource) fetch(ctx context.Context, p *deliveryProgress, reconcile func(context.Context, *agent.State) error) (delivery.Response, error) {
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

func (s *ControlPlaneSource) offer(ctx context.Context, p *deliveryProgress, snapshot delivery.Response, reconcile func(context.Context, *agent.State) error) error {
	if p.pending != nil {
		if err := snapshot.ValidateSuccessor(*p.pending); err != nil {
			return err
		}
	}
	return s.apply(ctx, p, &snapshot, reconcile)
}

func (s *ControlPlaneSource) verifyNode(ctx context.Context, p *deliveryProgress, reconcile func(context.Context, *agent.State) error) error {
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
		if err := reconcile(ctx, nil); err != nil {
			return fmt.Errorf("withdraw previous Node identity: %w", err)
		}
		*p = deliveryProgress{}
	}
	if uid != "" && p.node.NodeUID == "" {
		p.node = delivery.NodeIdentity{NodeName: s.name, NodeUID: uid}
		if snapshot, err := s.store.load(p.node); err == nil {
			p.committed = &snapshot
			p.pending = &snapshot
		} else if !errors.Is(err, os.ErrNotExist) {
			zap.L().Warn("ignoring unusable control-plane checkpoint", zap.Error(err))
		}
	}
	p.verifiedAt = time.Now()
	return nil
}

func (s *ControlPlaneSource) apply(ctx context.Context, p *deliveryProgress, candidate *delivery.Response, reconcile func(context.Context, *agent.State) error) error {
	if candidate == nil || p.fenced {
		return nil
	}
	if candidate != p.pending || !p.materialized {
		if p.committed != candidate {
			if err := s.confirmCandidate(ctx, p, candidate, reconcile); err != nil {
				return err
			}
		}
		state, err := projectSnapshot(candidate)
		if err != nil {
			return fmt.Errorf("project control-plane snapshot: %w", err)
		}
		// An invalid profile cannot change the host. Once reconciliation starts,
		// keep the fence even on error because changes may already be visible.
		p.pending = candidate
		p.materialized = false
		if err := reconcile(ctx, state); err != nil {
			return fmt.Errorf("apply control-plane snapshot: %w", err)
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
	p.committed = candidate
	return nil
}

func (s *ControlPlaneSource) confirmCandidate(ctx context.Context, p *deliveryProgress, candidate *delivery.Response, reconcile func(context.Context, *agent.State) error) error {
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
