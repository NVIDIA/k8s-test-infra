// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Command flake-report reads the `go test -json` output of the flake-hunt
// workflow's runners and prints a Markdown table of every test that failed,
// with how many of its runs failed and the first error line.
//
// Each argument is one runner's directory, holding results.json (the
// `go test -json` stream) and exit-code (the exit status of `make`). The
// directory name, without the artifact's flake-hunt- prefix and a trailing
// -<shard>, labels the run: flake-hunt-unit-3 and flake-hunt-unit-5 are both
// "unit".
//
// It exits 1 when any test or package failed, when a runner exited non-zero
// without a failure in its output, or when a runner left no exit-code (it was
// cancelled or timed out), so the workflow fails with it.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// event is one line of `go test -json` (see `go doc test2json`).
type event struct {
	Action      string
	Package     string
	Test        string
	Output      string
	ImportPath  string
	FailedBuild string
}

type key struct {
	label, pkg, test string
}

type result struct {
	key
	runs, fails int
	firstError  string
}

type runner struct {
	name     string
	label    string
	exitCode int
	// unfinished: no exit-code, the runner stopped before make returned.
	unfinished bool
	events     []event
}

var (
	shardSuffix = regexp.MustCompile(`-\d+$`)
	// A location such as "foo_test.go:42:" that t.Error, t.Fatal and testify
	// print before the message.
	location = regexp.MustCompile(`^\s*\S+\.go:\d+:`)
	// testify prints its message on a later "Error:" line.
	testifyError = regexp.MustCompile(`^\s*Error:\s*(.*)$`)
	// A changed line in testify's diff, after its "\t\t" indent: "+x" or "-x",
	// not the "+++ Actual" and "--- Expected" headers.
	diffLine = regexp.MustCompile(`^\s*([-+]([^-+].*|))$`)
)

const maxErrorLen = 200

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: flake-report <runner dir>...")
		os.Exit(2)
	}
	runners := make([]runner, 0, len(os.Args)-1)
	for _, dir := range os.Args[1:] {
		r, err := readRunner(dir)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		runners = append(runners, r)
	}
	passed, err := report(os.Stdout, runners)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !passed {
		os.Exit(1)
	}
}

func readRunner(dir string) (runner, error) {
	name := strings.TrimPrefix(filepath.Base(filepath.Clean(dir)), "flake-hunt-")
	r := runner{name: name, label: shardSuffix.ReplaceAllString(name, "")}
	// A runner cancelled or timed out mid-run uploads its partial results with
	// no exit-code: report it as unfinished and keep what it did run.
	code, err := os.ReadFile(filepath.Join(dir, "exit-code"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.unfinished = true
	case err != nil:
		return r, err
	default:
		if r.exitCode, err = strconv.Atoi(strings.TrimSpace(string(code))); err != nil {
			return r, fmt.Errorf("%s: exit-code: %w", dir, err)
		}
	}
	f, err := os.Open(filepath.Join(dir, "results.json"))
	if err != nil {
		return r, err
	}
	defer func() { _ = f.Close() }()
	r.events, err = parse(f)
	if err != nil {
		return r, fmt.Errorf("%s: %w", dir, err)
	}
	return r, nil
}

// parse reads a `go test -json` stream. Lines that are not JSON, such as a
// make error or a docker pull, are skipped.
func parse(r io.Reader) ([]event, error) {
	var events []event
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e event
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		events = append(events, e)
	}
	return events, sc.Err()
}

// tallier counts the runs and failures of every test in one runner's events,
// and the failures of packages that failed with no failed test (a build
// error, a panic outside a test, a timeout).
type tallier struct {
	label   string
	results map[key]*result
	// Output since each test's latest run, and each package's output.
	output      map[key][]string
	buildOutput map[string][]string
	// A test fails when its subtest does. That failure is the subtest's, so it
	// counts as a run of the parent, not a failure; a failed assertion of the
	// parent's own, in another run, still counts.
	childFailed map[key]bool
	// On a timeout Go writes the panic into the running test's output but sends
	// a fail event only for the package, so the tests still running at a
	// package failure are the ones it stopped. A test paused by t.Parallel()
	// is not running until its cont event: if the package stops first, it
	// never ran.
	running map[key]bool
	// A -run pattern whose subtest part matches nothing still runs and passes
	// the parent, then prints "[no tests to run]". Those passes must not count,
	// or a misspelled subtest goes green.
	noTests map[string]bool
}

func tally(r runner) map[key]*result {
	t := &tallier{
		label:       r.label,
		results:     map[key]*result{},
		output:      map[key][]string{},
		buildOutput: map[string][]string{},
		childFailed: map[key]bool{},
		running:     map[key]bool{},
		noTests:     map[string]bool{},
	}
	for _, e := range r.events {
		t.add(e)
	}
	t.dropNoTestPasses()
	return t.results
}

func (t *tallier) dropNoTestPasses() {
	for k, res := range t.results {
		if t.noTests[k.pkg] && k.test != "" && res.fails == 0 {
			delete(t.results, k)
		}
	}
}

func (t *tallier) get(k key) *result {
	if t.results[k] == nil {
		t.results[k] = &result{key: k}
	}
	return t.results[k]
}

func (t *tallier) add(e event) {
	k := key{t.label, e.Package, e.Test}
	switch e.Action {
	case "run":
		t.running[k] = true
		t.output[k] = nil
		t.childFailed[k] = false
	case "output":
		t.addOutput(k, e)
	case "build-output":
		t.buildOutput[e.ImportPath] = append(t.buildOutput[e.ImportPath], e.Output)
	case "fail":
		t.failed(k, e)
	case "pause":
		delete(t.running, k)
	case "cont":
		t.running[k] = true
	case "skip":
		delete(t.running, k)
	case "pass":
		delete(t.running, k)
		if e.Test != "" {
			t.get(k).runs++
		}
	}
}

func (t *tallier) addOutput(k key, e event) {
	if e.Test == "" && strings.Contains(e.Output, "[no tests to run]") {
		t.noTests[e.Package] = true
	}
	t.output[k] = append(t.output[k], e.Output)
}

func (t *tallier) failed(k key, e event) {
	delete(t.running, k)
	if e.Test == "" {
		t.stoppedTestsFailed(e.Package)
		t.packageFailed(k, e)
		return
	}
	t.testFailed(k, e)
}

// Subtests go before their parents, as Go reports them, so a parent stopped
// inside its subtest counts that as the subtest's failure, not its own.
func (t *tallier) stoppedTestsFailed(pkg string) {
	var stopped []key
	for k := range t.running {
		if k.pkg == pkg {
			stopped = append(stopped, k)
		}
	}
	slices.SortFunc(stopped, func(a, b key) int {
		return cmp.Or(strings.Count(b.test, "/")-strings.Count(a.test, "/"), strings.Compare(a.test, b.test))
	})
	for _, k := range stopped {
		delete(t.running, k)
		t.testFailed(k, event{Package: pkg, Test: k.test})
	}
}

func (t *tallier) packageFailed(k key, e event) {
	res := t.get(k)
	res.runs++
	res.fails++
	if res.firstError != "" {
		return
	}
	lines := t.output[k]
	if e.FailedBuild != "" {
		lines = t.buildOutput[e.FailedBuild]
	}
	res.firstError = firstError(lines)
}

func (t *tallier) testFailed(k key, e event) {
	res := t.get(k)
	res.runs++
	for i := strings.LastIndex(e.Test, "/"); i > 0; i = strings.LastIndex(e.Test[:i], "/") {
		t.childFailed[key{t.label, e.Package, e.Test[:i]}] = true
	}
	if t.childFailed[k] {
		return
	}
	res.fails++
	if res.firstError == "" {
		res.firstError = firstError(t.output[k])
	}
}

// firstError picks the line that says what went wrong: a testify assertion's
// location with its message, else the first panic, else the last plain
// file:line location, else the first line that is not go test's own.
//
// t.Log prints the same file:line form as t.Error, and make test runs with -v,
// so a log line can come before the failure: a panic or timeout after a t.Log
// must win over it. Among plain locations the last one is where t.Fatal
// stopped the test.
func firstError(lines []string) string {
	split := make([]string, 0, len(lines))
	for _, l := range lines {
		split = append(split, strings.Split(strings.TrimRight(l, "\n"), "\n")...)
	}
	at := failureLocation(split)
	if at >= 0 && isTestify(split, at) {
		return clip(describe(split, at))
	}
	for _, l := range split {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "panic:") {
			return clip(t)
		}
	}
	if at >= 0 {
		return clip(describe(split, at))
	}
	for _, l := range split {
		if t := strings.TrimSpace(l); !isGoTestLine(t) {
			return clip(t)
		}
	}
	return ""
}

// The first testify assertion wins, since it opens the block that names the
// failure; without one, the last location, since t.Fatal stops the test there.
func failureLocation(split []string) int {
	at := -1
	for i, l := range split {
		if location.MatchString(l) && (at < 0 || !isTestify(split, at)) {
			at = i
		}
	}
	return at
}

// testify leaves its location line empty and puts the message on a later
// "Error:" line; for "Not equal:" only the diff says what differs.
func describe(split []string, at int) string {
	msg := strings.TrimSpace(split[at])
	block := assertionBlock(split[at+1:])
	if strings.HasSuffix(msg, ":") {
		if m := firstMatch(block, testifyError); m != "" {
			msg += " " + m
		}
	}
	if strings.HasSuffix(msg, "Not equal:") {
		if d := firstMatch(block, diffLine); d != "" {
			msg += " " + d
		}
	}
	return msg
}

// A later location line starts another message, whose "Error:" or diff line
// must not be read as this one's.
func assertionBlock(lines []string) []string {
	for i, l := range lines {
		if location.MatchString(l) {
			return lines[:i]
		}
	}
	return lines
}

func firstMatch(lines []string, re *regexp.Regexp) string {
	for _, l := range lines {
		if m := re.FindStringSubmatch(l); m != nil {
			return strings.TrimSpace(m[1])
		}
	}
	return ""
}

// testify prints "file.go:N:" with nothing after it, then "Error Trace:".
func isTestify(split []string, i int) bool {
	return i+1 < len(split) && strings.Contains(split[i+1], "Error Trace:")
}

// go test's own framing says that a test failed, not why.
func isGoTestLine(t string) bool {
	return t == "" || t == "FAIL" || strings.HasPrefix(t, "=== ") || strings.HasPrefix(t, "--- ") ||
		strings.HasPrefix(t, "FAIL\t") || strings.HasPrefix(t, "coverage:")
}

func clip(s string) string {
	if len(s) > maxErrorLen {
		s = s[:maxErrorLen] + "…"
	}
	return s
}

// The same test on several shards of one kind (unit, privileged) is one row,
// so its failures read out of all its runs.
type summary struct {
	all       map[key]*result
	totalRuns int
	broken    []string
}

func summarize(runners []runner) summary {
	s := summary{all: map[key]*result{}}
	for _, r := range runners {
		failed := s.merge(tally(r))
		switch {
		case r.unfinished:
			s.broken = append(s.broken, r.name+" stopped before its tests finished, so its results are partial; see its log")
		case r.exitCode != 0 && !failed:
			s.broken = append(s.broken, fmt.Sprintf("%s exited %d with no failed test in its output; see its log", r.name, r.exitCode))
		}
	}
	// A package pattern or -run regex that matches nothing runs no test.
	if s.totalRuns == 0 {
		s.broken = append(s.broken, "no test ran: check the packages and run inputs")
	}
	return s
}

// The result says whether this runner had a failure, which tells a crashed
// runner (non-zero exit, nothing failed) from one whose tests failed.
func (s *summary) merge(results map[key]*result) bool {
	failed := false
	for k, res := range results {
		failed = failed || res.fails > 0
		if k.test != "" {
			s.totalRuns += res.runs
		}
		prev := s.all[k]
		if prev == nil {
			s.all[k] = res
			continue
		}
		prev.runs += res.runs
		prev.fails += res.fails
		if prev.firstError == "" {
			prev.firstError = res.firstError
		}
	}
	return failed
}

// report prints the summary and says whether every runner passed.
func report(w io.Writer, runners []runner) (bool, error) {
	s := summarize(runners)
	failures := failedLeaves(s.all)
	var b strings.Builder
	fmt.Fprintf(&b, "## Flake hunt\n\n%d test runs on %d runners.\n\n", s.totalRuns, len(runners))
	for _, msg := range s.broken {
		fmt.Fprintf(&b, "- :x: %s.\n", msg)
	}
	if len(s.broken) > 0 {
		b.WriteString("\n")
	}
	if len(failures) == 0 {
		b.WriteString("No test failed.\n")
	} else {
		fmt.Fprintf(&b, "%d tests failed at least once.\n\n", len(failures))
		b.WriteString("| Test | Failed | Package | Run | First error |\n|---|---|---|---|---|\n")
		for _, f := range failures {
			test := f.test
			if test == "" {
				test = "(package)"
			}
			fmt.Fprintf(&b, "| `%s` | %d / %d | `%s` | %s | %s |\n",
				cell(test), f.fails, f.runs, cell(f.pkg), f.label, text(f.firstError))
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return false, err
	}
	return len(failures) == 0 && len(s.broken) == 0, nil
}

// failedLeaves lists the failed tests, most failures first. A package row
// stays only when none of its tests failed.
func failedLeaves(all map[key]*result) []*result {
	failedTestIn := map[key]bool{}
	for k, res := range all {
		if res.fails > 0 && k.test != "" {
			failedTestIn[key{k.label, k.pkg, ""}] = true
		}
	}
	var out []*result
	for k, res := range all {
		if res.fails > 0 && (k.test != "" || !failedTestIn[k]) {
			out = append(out, res)
		}
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}

// Most failures first, then a stable order, so two summaries of the same run
// compare line by line.
func less(a, b *result) bool {
	if a.fails != b.fails {
		return a.fails > b.fails
	}
	if a.pkg != b.pkg {
		return a.pkg < b.pkg
	}
	if a.test != b.test {
		return a.test < b.test
	}
	return a.label < b.label
}

// cell makes s safe inside a Markdown table cell, in or out of a code span.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.ReplaceAll(s, "`", "'")
}

// text also keeps the error text from being read as HTML.
func text(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return cell(strings.ReplaceAll(s, ">", "&gt;"))
}
