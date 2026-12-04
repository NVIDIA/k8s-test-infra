// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package inject

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
// there. It withdraws the marker as soon as the node stops serving, or, when
// the agent itself stops, once this plugin stops. It never removes the
// binary; the next install replaces it. A node without NIC slots says no by
// the marker's absence. Injecting a hook the runtime cannot run would fail
// the container, so the reference is emitted only while the binary has the
// size the marker records.
func attachProcfsHook(cfg Config, container Container, adjustment *Adjustment) {
	binary := procfshook.BinaryPath(cfg.HostOverlayPath)
	want, err := procfshook.ReadServing(procfshook.ServingPath(cfg.HostOverlayPath))
	if errors.Is(err, fs.ErrNotExist) {
		zap.L().Debug("this node serves no /proc/driver; the container keeps its own",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name))
		return
	}
	if err == nil {
		var info fs.FileInfo
		if info, err = os.Stat(binary); err == nil && info.Size() != want.Size {
			err = fmt.Errorf("the procfs hook binary has %d bytes, the node agent installed %d (sha256 %s)", info.Size(), want.Size, want.SHA256)
		}
	}
	if err != nil {
		zap.L().Warn("the procfs hook is not as the node agent installed it; the container keeps its own /proc/driver",
			zap.String("namespace", container.Namespace), zap.String("container", container.Name), zap.Error(err))
		return
	}
	adjustment.Hooks = append(adjustment.Hooks, Hook{
		Path: binary,
		Args: procfshook.Args(binary, procfshook.Options{
			Source:   procfshook.SourcePath(cfg.HostOverlayPath),
			Reports:  procfshook.ReportsPath(cfg.HostOverlayPath),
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
// both. It fails open: it returns every selector that parses, and an error
// naming each one it dropped. An empty selector would select every pod with
// a hostPath /sys, so it is dropped too. A list that is not JSON gives no
// selectors.
func ParseHostSysSelectors(raw string) ([]labels.Selector, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var specs []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		return nil, fmt.Errorf("host /sys pod selectors: %w", err)
	}
	selectors := make([]labels.Selector, 0, len(specs))
	var dropped []error
	for i, rawSpec := range specs {
		selector, err := parseHostSysSelector(rawSpec)
		if err != nil {
			dropped = append(dropped, fmt.Errorf("host /sys pod selector %d %s: %w", i, rawSpec, err))
			continue
		}
		selectors = append(selectors, selector)
	}
	return selectors, errors.Join(dropped...)
}

func parseHostSysSelector(raw json.RawMessage) (labels.Selector, error) {
	var spec metav1.LabelSelector
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, err
	}
	if len(spec.MatchLabels) == 0 && len(spec.MatchExpressions) == 0 {
		return nil, errors.New("an empty selector would select every pod; give each matchLabels or matchExpressions")
	}
	return metav1.LabelSelectorAsSelector(&spec)
}
