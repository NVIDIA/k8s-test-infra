// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procfshook

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Options configure one hook run. The NRI plugin passes each as a flag.
type Options struct {
	// Source is the staged /proc/driver on the node.
	Source string
	// Report is where the run's outcome goes; empty reports nothing.
	Report string
	// Deadline is when the hook gives up and exits 0.
	Deadline time.Duration
	// Wait is how long the hook waits for the agent to stage the GPUs below
	// Source before it binds the directory anyway.
	Wait time.Duration
}

// Args returns the hook's command line for opts: what the NRI plugin puts in
// the injected hook, with the binary's path as argv[0], as runc expects.
func Args(binary string, opts Options) []string {
	return []string{
		binary,
		"--source=" + opts.Source,
		"--report=" + opts.Report,
		"--deadline=" + opts.Deadline.String(),
		"--wait=" + opts.Wait.String(),
	}
}

// Main runs the hook and returns when it is done. It never fails: a hook that
// exits non-zero, or that the runtime kills at its timeout, fails container
// creation, and a missing /proc/driver must never cost a container. A
// watchdog therefore ends the run at the deadline whatever it is doing, and
// exit is called exactly once, with 0.
func Main(args []string, stdin io.Reader, stderr io.Writer, exit func(int)) {
	opts := Options{Deadline: Deadline, Wait: Wait}
	flags := flag.NewFlagSet(BinaryName, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.Source, "source", "", "staged /proc/driver on the node")
	flags.StringVar(&opts.Report, "report", "", "where to report the outcome of this run")
	flags.DurationVar(&opts.Deadline, "deadline", opts.Deadline, "give up and exit 0 after this long; below the runtime's hook timeout")
	flags.DurationVar(&opts.Wait, "wait", opts.Wait, "how long to wait for the staged GPUs before binding anyway")

	var (
		reported  sync.Once
		exited    sync.Once
		container atomic.Value
		gate      settle
	)
	container.Store("")
	// exitZero is the only way out, and it never waits on a write: a hook
	// that the runtime kills at its timeout fails the container.
	exitZero := func() { exited.Do(func() { exit(0) }) }
	finish := func(r Report) {
		reported.Do(func() {
			r.Time = time.Now().UTC()
			r.Container = container.Load().(string)
			logf(stderr, "container %s: %s: %s", r.Container, r.Outcome, r.Detail)
			if opts.Report != "" {
				if err := WriteReport(opts.Report, r); err != nil {
					logf(stderr, "report: %v", err)
				}
			}
		})
		exitZero()
	}
	defer func() {
		if p := recover(); p != nil {
			finish(Report{Outcome: OutcomeSkipped, Detail: fmt.Sprintf("panic: %v", p)})
		}
	}()

	if err := flags.Parse(args); err != nil {
		finish(Report{Outcome: OutcomeSkipped, Detail: err.Error()})
		return
	}
	// The watchdog reports a timeout, and exits once ExitGrace has passed
	// even if that report, or a report already under way, is stuck. It
	// reports a timeout only if it settles the run before the mount is
	// attached, so the report never says the container kept its own
	// /proc/driver when it did not.
	go func() {
		time.Sleep(opts.Deadline)
		go func() {
			if gate.claim() {
				finish(Report{Outcome: OutcomeTimedOut, Detail: fmt.Sprintf("gave up after %s", opts.Deadline)})
			}
		}()
		time.Sleep(ExitGrace)
		exitZero()
	}()

	st, err := decodeState(stdin)
	if err != nil {
		finish(Report{Outcome: OutcomeSkipped, Detail: err.Error()})
		return
	}
	container.Store(st.ID)
	outcome, detail := deliver(st, opts, time.Now().Add(opts.Wait), &gate)
	finish(Report{Outcome: outcome, Detail: detail})
}

// settle decides once whether a run attached its mount or timed out: the
// watchdog and the attach each settle it, and whichever comes first owns
// the outcome.
type settle struct {
	mu      sync.Mutex
	settled bool
}

// claim settles the run as timed out, unless it is settled already. It waits
// for an attach under way, which then wins.
func (s *settle) claim() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled {
		return false
	}
	s.settled = true
	return true
}

// attach runs fn, which attaches the mount, unless the run timed out first,
// and reports whether it ran.
func (s *settle) attach(fn func() error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled {
		return false, nil
	}
	s.settled = true
	return true, fn()
}

// rootfsPath returns the container's root filesystem: root.path from the
// bundle's config.json, relative to the bundle unless absolute. containerd
// keeps it at <bundle>/rootfs; CRI-O elsewhere. A bundle without config.json
// gets the OCI default.
func rootfsPath(bundle string) (string, error) {
	data, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return filepath.Join(bundle, "rootfs"), nil
	}
	if err != nil {
		return "", fmt.Errorf("read the bundle's config.json: %w", err)
	}
	var spec struct {
		Root struct {
			Path string `json:"path"`
		} `json:"root"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("decode the bundle's config.json: %w", err)
	}
	if spec.Root.Path == "" {
		return "", errors.New("the bundle's config.json names no root.path")
	}
	if filepath.IsAbs(spec.Root.Path) {
		return filepath.Clean(spec.Root.Path), nil
	}
	return filepath.Join(bundle, spec.Root.Path), nil
}

// ociState is the part of the OCI runtime state the hook reads on stdin.
type ociState struct {
	ID     string `json:"id"`
	Bundle string `json:"bundle"`
}

func decodeState(stdin io.Reader) (ociState, error) {
	var st ociState
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&st); err != nil {
		return st, fmt.Errorf("decode OCI state: %w", err)
	}
	// The bundle is the runtime's own value, never the image's; still, a
	// relative path would resolve against the hook's working directory.
	if !filepath.IsAbs(st.Bundle) {
		return st, fmt.Errorf("OCI state bundle %q is not an absolute path", st.Bundle)
	}
	return st, nil
}

// waitStaged waits until the agent has staged the GPUs below source, or
// until. A container created while the agent restages them would otherwise
// start without; binding the directory anyway still shows them once staged.
func waitStaged(source string, until time.Time) bool {
	for {
		if _, err := os.Stat(filepath.Join(source, StagedEntry)); err == nil {
			return true
		}
		if !time.Now().Before(until) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func logf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, "%s %s: %s\n", time.Now().UTC().Format(time.RFC3339Nano), BinaryName, fmt.Sprintf(format, args...))
}
