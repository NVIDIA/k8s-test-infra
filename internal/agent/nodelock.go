// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// NodeLockRelPath is the lock, under the node's /run, that an agent holds for
// as long as it runs. Pods of two releases can overlap on a node and share
// every staged path, so only one of them may configure it at a time. It lives
// outside the tree that workloads get, because any process that can open the
// file can hold the lock and stall the agent.
const NodeLockRelPath = "mokka/node-agent.lock"

// nodeLockNotice is how long an agent waits for the node before it says so.
const nodeLockNotice = time.Second

// holdNode waits until no other agent runs on the node, and returns a func
// that hands the node over. The kernel drops the lock when an agent is killed.
// The file stays behind on purpose: were it removed, one agent could hold the
// deleted file while another locked a new one.
func (a *Agent) holdNode(ctx context.Context) (release func(), err error) {
	if a.nodeLockPath == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(a.nodeLockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create node lock directory: %w", err)
	}
	notice := time.AfterFunc(nodeLockNotice, func() {
		a.log.Info("another node agent still runs on this node; waiting for it to stop",
			zap.String("lock", a.nodeLockPath))
	})
	defer notice.Stop()
	lock, err := staginggate.Exclusive(ctx, a.nodeLockPath)
	if err != nil {
		return nil, fmt.Errorf("hold node: %w", err)
	}
	return func() {
		if err := lock.Close(); err != nil {
			a.log.Error("release node failed", zap.Error(err))
		}
	}, nil
}
