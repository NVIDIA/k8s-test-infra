// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package procfshook delivers the node agent's staged /proc/driver to a
// container through an OCI createContainer hook, only for the node daemons
// MEP-0014 serves.
//
// A static Go reader such as Topograph reads GPU UUIDs from
// /proc/driver/nvidia/gpus/<bdf>/information. No LD_PRELOAD shim reaches it,
// and runc refuses a spec mount inside /proc, so the mount has to be made by a
// hook that runc runs in the container's mount namespace, after the rootfs
// mounts and before pivot_root.
//
// The node agent installs the hook binary and reads the outcome of its last
// run; the NRI plugin injects a reference to it. The binary parses its flags
// with the standard library and logs plain lines to stderr, not with the
// project's CLI and logging libraries: the runtime starts it once per
// selected container under a two-second deadline, so it keeps its startup
// and dependencies to the minimum a root process in that path needs. This package holds what the
// three share: the layout under the overlay root and the run report.
package procfshook

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

const (
	// DirRelPath holds the hook binary and its last run report, relative to
	// the overlay root. The node agent owns it.
	DirRelPath = "procfs-hook"
	// BinaryName is the hook binary, both in the image and under DirRelPath.
	BinaryName = "mokka-procfs-hook"
	// ReportName is the outcome of the hook's most recent run.
	ReportName = "last-run.json"
	// SourceRelPath is the staged /proc/driver the hook binds, relative to
	// the overlay root: the simulated nvidia/ beside the node's own entries.
	SourceRelPath = "driver/proc/driver"
	// StagedEntry is the directory whose presence means the agent has staged
	// the GPUs below SourceRelPath.
	StagedEntry = "nvidia"
	// ServingName marks a node that serves /proc/driver to new containers.
	// The binary outlives it: the agent withdraws the marker at once, and
	// removes the binary only after the NRI plugin stops, because a hook
	// already handed to the runtime still runs it.
	ServingName = "serving"
)

// Timeouts. The runtime kills a hook that outlives Timeout and fails the
// container, so the hook gives up on its own at Deadline, well before it, and
// stops waiting for the staged tree at Wait, before that.
const (
	Timeout  = 5 * time.Second
	Deadline = 2 * time.Second
	Wait     = 1500 * time.Millisecond
	// ExitGrace is how long, past Deadline, the hook waits for its report
	// and log to be written before it exits anyway.
	ExitGrace = 500 * time.Millisecond
)

// BinaryPath is where the node agent installs the hook under root.
func BinaryPath(root string) string { return filepath.Join(root, DirRelPath, BinaryName) }

// ServingPath is the marker under root; see ServingName.
func ServingPath(root string) string { return filepath.Join(root, DirRelPath, ServingName) }

// ReportPath is where the hook reports its last run under root.
func ReportPath(root string) string { return filepath.Join(root, DirRelPath, ReportName) }

// SourcePath is the staged /proc/driver under root.
func SourcePath(root string) string { return filepath.Join(root, SourceRelPath) }

// Outcome is what one hook run did.
type Outcome string

const (
	// OutcomeMounted means the staged tree is mounted read-only at /proc/driver.
	OutcomeMounted Outcome = "mounted"
	// OutcomeSkipped means the container keeps its own /proc/driver, because the
	// tree is not staged, or because delivering it safely was not possible.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeTimedOut means the hook gave up at its deadline.
	OutcomeTimedOut Outcome = "timed-out"
)

// Report is the outcome of one hook run, as the node agent reads it.
type Report struct {
	Time      time.Time `json:"time"`
	Container string    `json:"container"`
	Outcome   Outcome   `json:"outcome"`
	Detail    string    `json:"detail,omitempty"`
}

// WriteReport replaces the report at path. Concurrent hook runs each replace
// it whole, so the agent reads one run or the other, never a mix.
func WriteReport(path string, r Report) error {
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode hook report: %w", err)
	}
	return fsutil.Write(path, data, 0o644)
}

// ReadReport reads the report at path. ok is false when no run has reported
// yet.
func ReadReport(path string) (r Report, ok bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Report{}, false, nil
	}
	if err != nil {
		return Report{}, false, fmt.Errorf("read hook report: %w", err)
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return Report{}, false, fmt.Errorf("decode hook report %s: %w", path, err)
	}
	return r, true, nil
}
