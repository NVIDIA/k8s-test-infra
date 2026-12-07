// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
)

// ReasonStalePorts is the Warning Event naming running selected containers
// that see a port as it was before netdev re-created it.
const ReasonStalePorts = "SysOverlayStalePorts"

// WatchStalePorts reads, every interval until ctx ends, the file where the
// NRI plugin lists the running selected containers whose ports were
// re-created since they started, as every node agent restart re-creates
// them. Each time the list changes and is not empty, it records a Warning
// Event on the node agent's pod naming them. The surface stays up: the
// containers only need a restart. Nil events records none, as where the
// agent cannot record Kubernetes Events.
func WatchStalePorts(ctx context.Context, path string, interval time.Duration, events agent.Events) {
	if path == "" {
		return
	}
	if events == nil {
		events = noEvents{}
	}
	last := ""
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			zap.L().Debug("could not read the containers that need a restart", zap.Error(err))
		} else if names := strings.Join(strings.Fields(string(b)), ", "); names != last {
			if names != "" {
				zap.L().Warn("selected containers need a restart to see their re-created ports", zap.String("containers", names))
				events.Warning(ReasonStalePorts, staleReason(names))
			}
			last = names
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func staleReason(names string) string {
	return "restart these selected containers to see the network ports again; they started before the node agent re-created the ports: " + names
}
