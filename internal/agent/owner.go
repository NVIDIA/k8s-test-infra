// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// OwnerRelPath is the marker, under the host root, naming the pod that staged
// the node last. Pods of two releases can overlap on a node, and they share
// every staged path, so the marker is what tells a stopping agent whether the
// files are still its own.
const OwnerRelPath = "state/owner"

// claimNode names this agent's pod in the owner marker.
func (a *Agent) claimNode() error {
	if a.owner == "" {
		return nil
	}
	if err := fsutil.Write(a.ownerPath, []byte(a.owner), 0o644); err != nil {
		return fmt.Errorf("claim node: %w", err)
	}
	a.claimed = true
	return nil
}

// replaced reports whether another pod has staged the node since this agent
// did. An unreadable marker counts as not replaced, so an uninstall still
// cleans the node.
func (a *Agent) replaced() bool {
	if a.owner == "" {
		return false
	}
	owner, err := os.ReadFile(a.ownerPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			a.log.Warn("cannot read the owner marker; tearing down", zap.Error(err))
		}
		return false
	}
	if string(owner) == a.owner {
		return false
	}
	a.log.Info("another node agent pod has staged this node; leaving its setup in place",
		zap.String("owner", string(owner)))
	return true
}

// releaseNode removes the owner marker once this agent's setup is gone.
func (a *Agent) releaseNode() {
	if a.owner == "" {
		return
	}
	if err := fsutil.Remove(a.ownerPath); err != nil {
		a.log.Error("release node failed", zap.Error(err))
	}
}
