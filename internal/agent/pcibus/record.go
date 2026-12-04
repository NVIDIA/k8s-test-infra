// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcibus

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

// writePCIDomainRecord records the PCI domains the node renders in place of
// declared ones, and the declared domains they were chosen for, beside the
// tree, so the next start with the same profile keeps them and a capture of
// the node can undo them. A node that moved nothing has no record.
// Discard leaves it: a node that comes back keeps its addresses.
func writePCIDomainRecord(h *host.Host, state *agent.State) error {
	path := h.RootPath(pcidomain.RecordFile)
	if len(state.PCIDomains.Remaps) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", pcidomain.RecordFile, err)
		}
		return nil
	}
	data, err := yaml.Marshal(pcidomain.RecordOf(state))
	if err != nil {
		return err
	}
	if err := fsutil.Write(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", pcidomain.RecordFile, err)
	}
	return nil
}
