// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/NVIDIA/k8s-test-infra/internal/procfshook"
)

// nodeSysfs is the node's /sys. A hostPath volume of it reaches the runtime
// as a bind mount with this source; the container's own sysfs has the
// source "sysfs".
const nodeSysfs = "/sys"

// Node daemons such as Topograph, NFD and node_exporter read the node itself
// through a hostPath /sys and their own /proc, not through the overlay, so the
// GPU and InfiniBand selections never reach them. MEP-0014 serves them the
// simulated node instead, under one rule for every surface:
//
//	the container mounts the node's /sys through a hostPath
//	AND (its pod carries the host-sys label OR matches a values selector)
//
// GPU-only users opt nothing in, so they see no change. Mokka's own pods read
// the node's real /sys on purpose and are never served.

// hostSysSelected applies that rule. Excluded namespaces never get here.
func hostSysSelected(cfg Config, container Container) bool {
	if !cfg.NodeNetworkSurfaces || len(hostSysMounts(cfg, container)) == 0 {
		return false
	}
	if strings.EqualFold(container.PodLabels[cfg.HostSysLabel], "true") {
		return true
	}
	set := labels.Set(container.PodLabels)
	for _, selector := range cfg.HostSysSelectors {
		if selector.Matches(set) {
			return true
		}
	}
	return false
}

// hostSysMounts returns where the container mounts the node's /sys, or nil
// for a container that mounts Mokka's own tree: Mokka's pods read the node's
// real /sys, and must not get the merged view.
func hostSysMounts(cfg Config, container Container) []string {
	var destinations []string
	for _, m := range container.Mounts {
		source := filepath.Clean(m.Source)
		if source == cfg.HostOverlayPath || strings.HasPrefix(source, cfg.HostOverlayPath+"/") {
			return nil
		}
		if source == nodeSysfs && m.Type != "sysfs" {
			destinations = append(destinations, filepath.Clean(m.Destination))
		}
	}
	return destinations
}

// attachProcfsHook has the runtime run the procfs hook in the container, so
// a static Go reader finds the simulated GPUs under /proc/driver. runc
// refuses a spec mount inside /proc, so a hook makes the mount instead.
//
// The node agent marks a node that serves the view and installs the binary
// there; it withdraws the marker as soon as the node stops serving, and
// removes the binary only after this plugin stops. A node without NIC slots
// says no by the marker's absence, and injecting a hook the runtime cannot
// run would fail the container, so the reference is emitted only while both
// are there.
func attachProcfsHook(cfg Config, container Container, adjustment *Adjustment) {
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	for _, required := range []string{procfshook.ServingPath(cfg.HostOverlayPath), binary} {
		if _, err := os.Stat(required); err != nil {
			zap.L().Debug("this node serves no /proc/driver; the container keeps its own",
				zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
			return
		}
	}
	adjustment.Hooks = append(adjustment.Hooks, Hook{
		Path: binary,
		Args: procfshook.Args(binary, procfshook.Options{
			Source:   procfshook.SourcePath(cfg.HostOverlayPath),
			Report:   procfshook.ReportPath(cfg.HostOverlayPath),
			Deadline: procfshook.Deadline,
			Wait:     procfshook.Wait,
		}),
		Timeout: procfshook.Timeout,
	})
	zap.L().Debug("serving /proc/driver to a node daemon",
		zap.String("namespace", container.Namespace), zap.String("container", container.Name))
}

// Hook is an OCI createContainer hook: a node binary the runtime runs in the
// container's mount namespace, after its mounts and before pivot_root.
type Hook struct {
	Path string
	Args []string
	// Timeout is when the runtime kills the hook and fails the container.
	Timeout time.Duration
}

// ParseHostSysSelectors reads the chart's pod selectors: a JSON list of
// Kubernetes label selectors, each with matchLabels, matchExpressions or
// both. An empty selector would select every pod with a hostPath /sys, so it
// is refused.
func ParseHostSysSelectors(raw string) ([]labels.Selector, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var specs []metav1.LabelSelector
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		return nil, fmt.Errorf("host /sys pod selectors: %w", err)
	}
	selectors := make([]labels.Selector, 0, len(specs))
	for i := range specs {
		if len(specs[i].MatchLabels) == 0 && len(specs[i].MatchExpressions) == 0 {
			return nil, errors.New("host /sys pod selectors: an empty selector would select every pod; give each matchLabels or matchExpressions")
		}
		selector, err := metav1.LabelSelectorAsSelector(&specs[i])
		if err != nil {
			return nil, fmt.Errorf("host /sys pod selector %d: %w", i, err)
		}
		selectors = append(selectors, selector)
	}
	return selectors, nil
}
