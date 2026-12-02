// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package numa

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/kubelet"
	"go.uber.org/zap"
)

const name = "numa"

const helperSource = "/usr/local/bin/mokka-kubelet-helper"

// After a failed host transition, the retry delay starts at applyRetryFirst and doubles
// up to applyRetryLimit.
const (
	applyRetryFirst = 5 * time.Second
	applyRetryLimit = 5 * time.Minute
)

// Options controls the node filesystem and kubelet configuration.
type Options struct {
	Enabled              bool
	Policy               string
	CPUManagerPolicy     string
	ReservedCPUs         string
	MemoryManagerPolicy  string
	SystemReservedMemory string
	SystemReservedCPU    string
}

// Simulator reapplies the node NUMA view after boot and restores it on disable.
type Simulator struct {
	host         *host.Host
	opts         Options
	ready        atomic.Bool
	desired      string
	setup        *hostSetup
	helperSource string

	// PrepareStage and Apply use the retry fields; the agent serializes
	// reconcile passes.
	requeue    chan struct{}
	retryFirst time.Duration
	retryDelay time.Duration
	retryTimer *time.Timer
}

// New constructs a simulator without changing the node.
func New(h *host.Host, opts Options) (*Simulator, error) {
	return newSimulator(h, opts, hostOperations{})
}

func newSimulator(h *host.Host, opts Options, ops hostOperations) (*Simulator, error) {
	opts = opts.withDefaults()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	sim := &Simulator{
		host:         h,
		opts:         opts,
		helperSource: helperSource,
		setup:        newHostSetup(h, ops),
		requeue:      make(chan struct{}, 1),
		retryFirst:   applyRetryFirst,
	}
	return sim, nil
}

// Requeue retries a failed host transition without waiting for a new State.
// A host failure is often brief, and a failed restore can leave kubelet stopped.
func (s *Simulator) Requeue() <-chan struct{} { return s.requeue }

// Name provides the component key for the agent's readiness report.
func (s *Simulator) Name() string { return name }

// Ready stays false until Apply succeeds because Stage only prepares files. When
// simulation is disabled, Apply restores any previous setup before reporting ready.
func (s *Simulator) Ready() bool { return s.ready.Load() }

// Stage validates and renders the topology without changing the node mount.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	s.ready.Store(false)
	zap.L().Info("staging simulator", zap.String("simulator", name))
	if !s.opts.Enabled {
		return nil
	}
	plan := state.NodeShape.NUMA
	if plan == nil {
		return errors.New("NUMA layout is not resolved")
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	s.desired = s.configurationKey(data)
	applied, err := s.matchApplied()
	if err != nil {
		return err
	}
	if !applied {
		if err := Render(s.host, plan); err != nil {
			return err
		}
	}
	if err := s.stageKubeletConfig(plan); err != nil {
		return err
	}
	if err := s.stageHelper(); err != nil {
		return err
	}
	return fsutil.Write(s.host.RootPath("numa", "desired"), []byte(s.desired+"\n"), 0700)
}

func (s *Simulator) matchApplied() (bool, error) {
	previous, err := readApplied(s.host)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(previous) > 0 && strings.TrimSpace(string(previous)) != s.desired {
		return false, errors.New("NUMA topology or policy changed on an active node; restore the node in PrepareStage before staging the new layout")
	}
	return len(previous) > 0, nil
}

// Apply installs or restores the node setup from the privileged agent pod. A
// failure schedules a retry with backoff; see Requeue.
func (s *Simulator) Apply(ctx context.Context, _ *agent.State) error {
	err := s.apply(ctx)
	s.scheduleRetry(err)
	return err
}

// scheduleRetry requeues after a failed host transition, doubling the delay each time,
// and resets the delay after a success.
func (s *Simulator) scheduleRetry(err error) {
	if s.retryTimer != nil {
		s.retryTimer.Stop()
		s.retryTimer = nil
	}
	if err == nil {
		s.retryDelay = 0
		return
	}
	if s.retryDelay == 0 {
		s.retryDelay = s.retryFirst
	}
	zap.L().Warn("NUMA reconciliation failed; retrying", zap.String("simulator", name), zap.Duration("retry_in", s.retryDelay))
	s.retryTimer = time.AfterFunc(s.retryDelay, func() {
		select {
		case s.requeue <- struct{}{}:
		default: // a requeue is already pending
		}
	})
	s.retryDelay = min(2*s.retryDelay, applyRetryLimit)
}

func (s *Simulator) apply(ctx context.Context) error {
	_, err := readApplied(s.host)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !s.opts.Enabled && os.IsNotExist(err) {
		registered, err := kubelet.BootResetRegistered(s.host)
		if err != nil {
			return err
		}
		if !registered {
			s.ready.Store(true)
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	action := "apply"
	if s.opts.Enabled {
		err = s.setup.apply(ctx)
	} else {
		action = "restore"
		err = s.setup.restore(ctx)
	}
	if err != nil {
		return fmt.Errorf("%s node NUMA filesystem: %w", action, err)
	}
	s.ready.Store(true)
	zap.L().Info("node NUMA simulation reconciled", zap.String("simulator", name), zap.String("action", action), zap.String("policy", s.opts.Policy))
	return nil
}

func (s *Simulator) stageHelper() error {
	return fsutil.Copy(s.helperSource, s.host.RootPath("kubelet/mokka-kubelet-helper"), 0700)
}

// Revoke keeps node state across pod teardown; explicit disable restores it.
func (s *Simulator) Revoke(context.Context) error { return nil }

// RevokeDelivery restores kubelet configuration and mounts owned by the
// assignment. Unlike Pod replacement, withdrawal must not leave the simulated
// topology in place. The outer reconcile retries a failed restore.
func (s *Simulator) RevokeDelivery(ctx context.Context) error {
	s.ready.Store(false)
	s.scheduleRetry(nil)
	_, err := readApplied(s.host)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		registered, err := kubelet.BootResetRegistered(s.host)
		if err != nil || !registered {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	return s.setup.restore(ctx)
}

// Discard retains staging files and the boot helper across pod replacement.
func (s *Simulator) Discard(context.Context) error { return nil }

var _ agent.Simulator = (*Simulator)(nil)
var _ agent.StagePreparer = (*Simulator)(nil)
var _ agent.Applier = (*Simulator)(nil)
var _ agent.Requeuer = (*Simulator)(nil)

func (opts Options) withDefaults() Options {
	if opts.Policy == "" {
		opts.Policy = "single-numa-node"
	}
	if opts.CPUManagerPolicy == "" {
		opts.CPUManagerPolicy = "none"
	}
	if opts.MemoryManagerPolicy == "" {
		opts.MemoryManagerPolicy = "none"
	}
	if opts.SystemReservedMemory == "" {
		opts.SystemReservedMemory = "256Mi"
	}
	return opts
}

func (opts Options) validate() error {
	if !slices.Contains([]string{"none", "best-effort", "restricted", "single-numa-node"}, opts.Policy) {
		return fmt.Errorf("unsupported NUMA topology policy %q", opts.Policy)
	}
	if !slices.Contains([]string{"none", "static"}, opts.CPUManagerPolicy) {
		return fmt.Errorf("unsupported CPU Manager policy %q", opts.CPUManagerPolicy)
	}
	if !slices.Contains([]string{"none", "static"}, opts.MemoryManagerPolicy) {
		return fmt.Errorf("unsupported Memory Manager policy %q", opts.MemoryManagerPolicy)
	}
	return opts.validateManagers()
}

func (opts Options) validateManagers() error {
	if opts.SystemReservedCPU != "" && opts.ReservedCPUs != "" {
		return errors.New("systemReservedCPU and reservedCPUs are mutually exclusive")
	}
	if !opts.Enabled {
		return nil
	}
	if opts.MemoryManagerPolicy == "static" && opts.CPUManagerPolicy != "static" {
		return errors.New("static Memory Manager requires static CPU Manager")
	}
	return nil
}

func (s *Simulator) configurationKey(topology []byte) string {
	// The shared layout includes GPU locality, so a GPU-only move also resets the node.
	key := fmt.Sprintf("%x:true:%s:%s:%s:%s:%s", sha256.Sum256(topology), s.opts.Policy, s.opts.CPUManagerPolicy, s.opts.ReservedCPUs, kubeletMemoryPolicy(s.opts.MemoryManagerPolicy), s.opts.SystemReservedMemory)
	if s.opts.SystemReservedCPU != "" {
		key += ":system-cpu=" + s.opts.SystemReservedCPU
	}
	return key
}
