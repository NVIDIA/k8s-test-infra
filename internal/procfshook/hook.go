// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package procfshook

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	// even if that report, or a report already under way, is stuck.
	go func() {
		time.Sleep(opts.Deadline)
		go finish(Report{Outcome: OutcomeTimedOut, Detail: fmt.Sprintf("gave up after %s", opts.Deadline)})
		time.Sleep(ExitGrace)
		exitZero()
	}()

	st, err := decodeState(stdin)
	if err != nil {
		finish(Report{Outcome: OutcomeSkipped, Detail: err.Error()})
		return
	}
	container.Store(st.ID)
	outcome, detail := deliver(st, opts, time.Now().Add(opts.Wait))
	finish(Report{Outcome: outcome, Detail: detail})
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
