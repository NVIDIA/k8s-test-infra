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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
)

const (
	// DirRelPath holds the hook binary and its run reports, relative to the
	// overlay root. The node agent owns it.
	DirRelPath = "procfs-hook"
	// BinaryName is the hook binary, both in the image and under DirRelPath.
	BinaryName = "mokka-procfs-hook"
	// ReportsName is the directory below DirRelPath where each hook run
	// leaves its own report, until the node agent has recorded it.
	ReportsName = "runs"
	// SourceRelPath is the staged /proc/driver the hook binds, relative to
	// the overlay root: the simulated nvidia/ beside the node's own entries.
	SourceRelPath = "driver/proc/driver"
	// StagedEntry is the directory whose presence means the agent has staged
	// the GPUs below SourceRelPath.
	StagedEntry = "nvidia"
	// ServingName marks a node that serves /proc/driver to new containers,
	// and records the binary the agent installed, as a Serving.
	// The binary always outlives it: the agent withdraws the marker but
	// never removes the binary, because a hook already handed to the
	// runtime still runs it. The next install replaces it.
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

// ReportsPath is where hook runs report under root; see ReportsName.
func ReportsPath(root string) string { return filepath.Join(root, DirRelPath, ReportsName) }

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

// WriteReport adds r to dir as a file of its own, named by r.Time and the
// writing process, so runs that finish together never replace each other's
// report before the agent reads it.
func WriteReport(dir string, r Report) error {
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode hook report: %w", err)
	}
	name := fmt.Sprintf("%020d-%d%s", r.Time.UnixNano(), os.Getpid(), reportExt)
	return fsutil.Write(filepath.Join(dir, name), data, 0o644)
}

const reportExt = ".json"

// ReadReports returns the reports in dir, oldest first, with the path of
// each, so the caller removes a report once it has recorded it. A report that
// cannot be read or decoded comes back with its error, so the caller can
// remove it too rather than meet it on every read.
func ReadReports(dir string) ([]StoredReport, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list hook reports: %w", err)
	}
	var out []StoredReport
	for _, e := range entries {
		// fsutil.Write stages a report under a dot-prefixed temporary name.
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), reportExt) {
			continue
		}
		stored := StoredReport{Path: filepath.Join(dir, e.Name())}
		data, err := os.ReadFile(stored.Path)
		if err == nil {
			err = json.Unmarshal(data, &stored.Report)
		}
		if err != nil {
			stored.Err = fmt.Errorf("hook report %s: %w", stored.Path, err)
		}
		out = append(out, stored)
	}
	// The names start with the zero-padded run time.
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// StoredReport is one report as ReadReports found it.
type StoredReport struct {
	Report
	Path string
	// Err says why the report could not be read; Report is then empty.
	Err error
}

// Serving is what the serving marker records about the installed binary. The
// NRI plugin injects the hook only while the binary on disk has Size: a
// truncated binary would fail the container instead of skipping it. SHA256
// is there for whoever debugs a node; the plugin does not hash the binary.
type Serving struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// DescribeBinary returns the Serving record of the binary at path.
func DescribeBinary(path string) (Serving, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return Serving{}, fmt.Errorf("open hook binary: %w", err)
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return Serving{}, fmt.Errorf("read hook binary: %w", err)
	}
	return Serving{Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

// WriteServing writes the marker at path, replacing it whole.
func WriteServing(path string, s Serving) error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode serving marker: %w", err)
	}
	return fsutil.Write(path, data, 0o644)
}

// ReadServing reads the marker at path. A missing marker returns an error
// that wraps fs.ErrNotExist.
func ReadServing(path string) (Serving, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return Serving{}, err
	}
	var s Serving
	if err := json.Unmarshal(data, &s); err != nil {
		return Serving{}, fmt.Errorf("decode serving marker %s: %w", path, err)
	}
	if s.Size <= 0 {
		return Serving{}, fmt.Errorf("serving marker %s records no binary size", path)
	}
	return s, nil
}
