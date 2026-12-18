// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// stream builds a `go test -json` stream, one event per line.
func stream(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// Three runs of TestFlaky (-count=3), one failing with a testify assertion,
// a subtest failing twice, and a test that always passes.
var unitStream = stream(
	`{"Action":"start","Package":"example.com/a"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"=== RUN   TestFlaky\n"}`,
	`{"Action":"pass","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"    flaky_test.go:42: \n"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"        \tError Trace:\t/src/flaky_test.go:42\n"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"        \tError:      \tShould be true\n"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"--- FAIL: TestFlaky (0.10s)\n"}`,
	`{"Action":"fail","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"pass","Package":"example.com/a","Test":"TestFlaky"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestParent"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestParent/child"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestParent/child","Output":"    parent_test.go:7: got 1, want <2>\n"}`,
	`{"Action":"fail","Package":"example.com/a","Test":"TestParent/child"}`,
	`{"Action":"fail","Package":"example.com/a","Test":"TestParent"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestParent"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestParent/child"}`,
	`{"Action":"output","Package":"example.com/a","Test":"TestParent/child","Output":"    parent_test.go:7: got 3, want <2>\n"}`,
	`{"Action":"fail","Package":"example.com/a","Test":"TestParent/child"}`,
	`{"Action":"fail","Package":"example.com/a","Test":"TestParent"}`,
	`{"Action":"run","Package":"example.com/a","Test":"TestSteady"}`,
	`{"Action":"pass","Package":"example.com/a","Test":"TestSteady"}`,
	`{"Action":"skip","Package":"example.com/a","Test":"TestSkipped"}`,
	`{"Action":"output","Package":"example.com/a","Output":"FAIL\n"}`,
	`{"Action":"fail","Package":"example.com/a"}`,
)

func writeRunner(t *testing.T, root, name, results, exitCode string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "results.json"), []byte(results), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "exit-code"), []byte(exitCode+"\n"), 0o644))
	return dir
}

func run(t *testing.T, dirs ...string) (string, bool) {
	t.Helper()
	runners := make([]runner, 0, len(dirs))
	for _, d := range dirs {
		r, err := readRunner(d)
		require.NoError(t, err)
		runners = append(runners, r)
	}
	var out bytes.Buffer
	ok, err := report(&out, runners)
	require.NoError(t, err)
	return out.String(), ok
}

func TestCountsFailuresOutOfRunsWithTheFirstError(t *testing.T) {
	root := t.TempDir()
	out, ok := run(t, writeRunner(t, root, "unit-0", unitStream, "1"))

	require.False(t, ok)
	require.Contains(t, out, "| `TestParent/child` | 2 / 2 | `example.com/a` | unit | parent_test.go:7: got 1, want &lt;2&gt; |")
	require.Contains(t, out, "| `TestFlaky` | 1 / 3 | `example.com/a` | unit | flaky_test.go:42: Should be true |")
	// The parent failed only because its subtest did, and the package only
	// because its tests did.
	require.NotContains(t, out, "`TestParent` |")
	require.NotContains(t, out, "(package)")
	require.NotContains(t, out, "TestSteady")
	require.Contains(t, out, "2 tests failed at least once.")
	require.Contains(t, out, "8 test runs on 1 runners.")
	// Most failures first.
	require.Less(t, strings.Index(out, "TestParent/child"), strings.Index(out, "TestFlaky"))
}

func TestAddsUpTheSameTestAcrossShardsButNotAcrossRunKinds(t *testing.T) {
	root := t.TempDir()
	privileged := stream(
		`{"Action":"run","Package":"example.com/a","Test":"TestFlaky"}`,
		`{"Action":"output","Package":"example.com/a","Test":"TestFlaky","Output":"    flaky_test.go:9: as root\n"}`,
		`{"Action":"fail","Package":"example.com/a","Test":"TestFlaky"}`,
	)
	out, _ := run(t,
		writeRunner(t, root, "unit-0", unitStream, "1"),
		writeRunner(t, root, "flake-hunt-unit-1", unitStream, "1"),
		writeRunner(t, root, "privileged", privileged, "1"),
	)

	require.Contains(t, out, "| `TestFlaky` | 2 / 6 | `example.com/a` | unit |")
	require.Contains(t, out, "| `TestFlaky` | 1 / 1 | `example.com/a` | privileged | flaky_test.go:9: as root |")
}

func TestAddsTheFirstChangedLineToTestifysNotEqual(t *testing.T) {
	lines := []string{
		"    probe_test.go:31: \n",
		"        \tError Trace:\t/src/probe_test.go:31\n",
		"        \tError:      \tNot equal: \n",
		"        \t            \texpected: \"a\\nb\\n\"\n",
		"        \t            \tactual  : \"a\\nb\\nc\\n\"\n",
		"        \t            \tDiff:\n",
		"        \t            \t--- Expected\n",
		"        \t            \t+++ Actual\n",
		"        \t            \t@@ -1,2 +1,3 @@\n",
		"        \t            \t a\n",
		"        \t            \t+c\n",
	}
	require.Equal(t, "probe_test.go:31: Not equal: +c", firstError(lines))
}

func TestReportsAPackageThatFailedWithoutAFailedTest(t *testing.T) {
	root := t.TempDir()
	build := stream(
		`{"ImportPath":"example.com/b [example.com/b.test]","Action":"build-output","Output":"# example.com/b\n"}`,
		`{"ImportPath":"example.com/b [example.com/b.test]","Action":"build-output","Output":"b/b_test.go:3:2: undefined: nope\n"}`,
		`{"ImportPath":"example.com/b [example.com/b.test]","Action":"build-fail"}`,
		`{"Action":"start","Package":"example.com/b"}`,
		`{"Action":"output","Package":"example.com/b","Output":"FAIL\texample.com/b [build failed]\n"}`,
		`{"Action":"fail","Package":"example.com/b","FailedBuild":"example.com/b [example.com/b.test]"}`,
	)
	panicked := stream(
		`{"Action":"output","Package":"example.com/c","Output":"panic: test timed out after 2h0m0s\n"}`,
		`{"Action":"fail","Package":"example.com/c"}`,
	)
	out, ok := run(t,
		writeRunner(t, root, "unit-0", build, "1"),
		writeRunner(t, root, "unit-1", panicked, "1"),
	)

	require.False(t, ok)
	require.Contains(t, out, "| `(package)` | 1 / 1 | `example.com/b` | unit | b/b_test.go:3:2: undefined: nope |")
	require.Contains(t, out, "| `(package)` | 1 / 1 | `example.com/c` | unit | panic: test timed out after 2h0m0s |")
}

func TestFailsWhenARunnerExitedNonZeroWithNoFailure(t *testing.T) {
	root := t.TempDir()
	passed := stream(
		`{"Action":"run","Package":"example.com/a","Test":"TestSteady"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestSteady"}`,
		`{"Action":"pass","Package":"example.com/a"}`,
	)
	out, ok := run(t,
		writeRunner(t, root, "unit-0", passed, "0"),
		writeRunner(t, root, "privileged", "make: *** [test-privileged] Error 125\n", "2"),
	)

	require.False(t, ok)
	require.Contains(t, out, "privileged exited 2 with no failed test in its output")
	require.Contains(t, out, "No test failed.")
}

func TestPassesWhenEveryRunPassed(t *testing.T) {
	root := t.TempDir()
	passed := stream(
		`{"Action":"run","Package":"example.com/a","Test":"TestSteady"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestSteady"}`,
		`{"Action":"pass","Package":"example.com/a"}`,
	)
	out, ok := run(t, writeRunner(t, root, "unit-0", passed, "0"), writeRunner(t, root, "unit-1", "", "0"))

	require.True(t, ok, out)
	require.Contains(t, out, "1 test runs on 2 runners.")
	require.Contains(t, out, "No test failed.")
}

func TestFirstErrorSkipsLogLines(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  string
	}{
		"t.Log before t.Error": {
			lines: []string{"    x_test.go:5: setting up\n", "    x_test.go:9: boom\n", "--- FAIL: TestX (0.00s)\n"},
			want:  "x_test.go:9: boom",
		},
		"testify assertion before a later log": {
			lines: []string{
				"    x_test.go:5: setting up\n",
				"    x_test.go:7: \n",
				"        \tError Trace:\t/src/x_test.go:7\n",
				"        \tError:      \tShould be true\n",
				"    x_test.go:8: cleanup\n",
			},
			want: "x_test.go:7: Should be true",
		},
		"panic after a t.Log": {
			lines: []string{"    a_test.go:12: ready\n", "--- FAIL: TestPanic (0.00s)\n", "panic: boom\n"},
			want:  "panic: boom",
		},
		"panic after other output": {
			lines: []string{"some log without a location\n", "panic: boom [recovered]\n", "goroutine 7 [running]:\n"},
			want:  "panic: boom [recovered]",
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, firstError(tc.lines))
		})
	}
}

func TestFirstErrorComesFromTheFailingRunNotAnEarlierPass(t *testing.T) {
	root := t.TempDir()
	twoRuns := stream(
		`{"Action":"run","Package":"example.com/a","Test":"TestX"}`,
		`{"Action":"output","Package":"example.com/a","Test":"TestX","Output":"    x_test.go:4: iteration 1\n"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestX"}`,
		`{"Action":"run","Package":"example.com/a","Test":"TestX"}`,
		`{"Action":"output","Package":"example.com/a","Test":"TestX","Output":"panic: real failure\n"}`,
		`{"Action":"fail","Package":"example.com/a","Test":"TestX"}`,
	)
	out, _ := run(t, writeRunner(t, root, "unit-0", twoRuns, "1"))

	require.Contains(t, out, "| `TestX` | 1 / 2 | `example.com/a` | unit | panic: real failure |")
}

func TestClipsALongError(t *testing.T) {
	got := firstError([]string{"    x_test.go:1: " + strings.Repeat("y", 500) + "\n"})
	require.Len(t, []rune(got), maxErrorLen+1)
	require.True(t, strings.HasSuffix(got, "…"))
}

func TestKeepsAnUnfinishedRunnersResultsAndFails(t *testing.T) {
	root := t.TempDir()
	dir := writeRunner(t, root, "flake-hunt-unit-2", unitStream, "1")
	require.NoError(t, os.Remove(filepath.Join(dir, "exit-code")))

	out, ok := run(t, dir)

	require.False(t, ok)
	require.Contains(t, out, "unit-2 stopped before its tests finished, so its results are partial")
	require.Contains(t, out, "| `TestFlaky` | 1 / 3 |")
}

func TestKeepsAParentsOwnFailureButNotOneCausedByItsSubtest(t *testing.T) {
	root := t.TempDir()
	runs := stream(
		// Run 1: the subtest fails, so the parent does.
		`{"Action":"run","Package":"example.com/a","Test":"TestP"}`,
		`{"Action":"run","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"output","Package":"example.com/a","Test":"TestP/sub","Output":"    p_test.go:3: sub broke\n"}`,
		`{"Action":"fail","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"fail","Package":"example.com/a","Test":"TestP"}`,
		// Run 2: the subtest passes and the parent's own check fails.
		`{"Action":"run","Package":"example.com/a","Test":"TestP"}`,
		`{"Action":"run","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"output","Package":"example.com/a","Test":"TestP","Output":"    p_test.go:9: parent broke\n"}`,
		`{"Action":"fail","Package":"example.com/a","Test":"TestP"}`,
		// Run 3: both pass.
		`{"Action":"run","Package":"example.com/a","Test":"TestP"}`,
		`{"Action":"run","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestP/sub"}`,
		`{"Action":"pass","Package":"example.com/a","Test":"TestP"}`,
	)
	out, _ := run(t, writeRunner(t, root, "unit-0", runs, "1"))

	require.Contains(t, out, "| `TestP/sub` | 1 / 3 | `example.com/a` | unit | p_test.go:3: sub broke |")
	require.Contains(t, out, "| `TestP` | 1 / 3 | `example.com/a` | unit | p_test.go:9: parent broke |")
}

func TestFailsWhenNoTestRan(t *testing.T) {
	root := t.TempDir()
	out, ok := run(t, writeRunner(t, root, "unit-0", "", "0"), writeRunner(t, root, "unit-1", "", "0"))

	require.False(t, ok)
	require.Contains(t, out, "no test ran: check the packages and run inputs")
}

// fixture is a real `go test -json` stream under testdata, trimmed to the
// lines that matter.
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return string(b)
}

// go test -json -count=3 -run 'TestParent/chlid': the parent runs and
// passes, the misspelled subtest never runs.
func TestFailsWhenOnlyAParentRanForAMisspelledSubtest(t *testing.T) {
	root := t.TempDir()
	out, ok := run(t, writeRunner(t, root, "unit-0", fixture(t, "misspelled-subtest.json"), "0"))

	require.False(t, ok)
	require.Contains(t, out, "0 test runs on 1 runners.")
	require.Contains(t, out, "no test ran: check the packages and run inputs")
}

// go test -json -timeout=2s: the test that hung gets no fail event of its own.
func TestChargesATimeoutToTheTestThatWasRunning(t *testing.T) {
	root := t.TempDir()
	out, ok := run(t, writeRunner(t, root, "unit-0", fixture(t, "timeout.json"), "1"))

	require.False(t, ok)
	require.Contains(t, out, "| `TestSlow` | 1 / 1 | `example.com/m/a` | unit | panic: test timed out after 2s |")
	require.NotContains(t, out, "no test ran")
	require.NotContains(t, out, "(package)")
}

// go test -json -v: t.Log("ready") then panic("boom").
func TestReportsThePanicNotTheLogLineBeforeIt(t *testing.T) {
	root := t.TempDir()
	out, _ := run(t, writeRunner(t, root, "unit-0", fixture(t, "panic-after-log.json"), "1"))

	require.Contains(t, out, "| `TestPanic` | 1 / 1 | `example.com/m/a` | unit | panic: boom [recovered, repanicked] |")
}

// go test -json -timeout=2s with the hang inside TestOuter/inner: both are
// running when the package fails, and the parent stopped only because its
// subtest did.
func TestChargesATimeoutInASubtestToTheSubtestOnly(t *testing.T) {
	root := t.TempDir()
	out, _ := run(t, writeRunner(t, root, "unit-0", fixture(t, "timeout-in-subtest.json"), "1"))

	require.Contains(t, out, "| `TestOuter/inner` | 1 / 1 | `example.com/m/a` | unit | panic: test timed out after 2s |")
	require.NotContains(t, out, "| `TestOuter` |")
}

// go test -json -v -parallel=1 -timeout=2s: TestHang hangs, while TestP1 and
// TestP2 stay paused behind it and never run.
func TestChargesATimeoutOnlyToTheTestThatWasNotPaused(t *testing.T) {
	root := t.TempDir()
	out, _ := run(t, writeRunner(t, root, "unit-0", fixture(t, "timeout-with-paused-tests.json"), "1"))

	require.Contains(t, out, "1 tests failed at least once.")
	require.Contains(t, out, "| `TestHang` | 1 / 1 | `example.com/m/a` | unit | panic: test timed out after 2s |")
	require.NotContains(t, out, "TestP1")
	require.NotContains(t, out, "TestP2")
}
