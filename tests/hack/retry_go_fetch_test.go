// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hack

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeGo writes a command that prints the given Go error for its first
// `failures` runs, then succeeds. It counts its runs in a file.
func fakeGo(t *testing.T, goError string, failures int) (cmd, count string) {
	t.Helper()
	dir := t.TempDir()
	count = filepath.Join(dir, "count")
	cmd = filepath.Join(dir, "fake-go")
	script := `#!/bin/bash
n=$(( $(cat "` + count + `" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "` + count + `"
if [ "$n" -le ` + strconv.Itoa(failures) + ` ]; then
	echo "go: example.com/x@v1.0.0: reading https://proxy.example/example.com/x/@v/v1.0.0.zip: ` + goError + `" >&2
	exit 1
fi
echo "FOO=${FOO:-}"
`
	require.NoError(t, os.WriteFile(cmd, []byte(script), 0o755))
	return cmd, count
}

func runRetry(t *testing.T, cmd string, attempts int) (out string, exitCode int) {
	t.Helper()
	c := exec.Command(filepath.Join(repoRoot(t), "hack", "retry-go-fetch.sh"), cmd)
	c.Env = append(os.Environ(),
		"GO_FETCH_BASE_DELAY=0",
		"GO_FETCH_ATTEMPTS="+strconv.Itoa(attempts),
		"FOO=bar")
	b, err := c.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(b), exitErr.ExitCode()
	}
	require.NoError(t, err)
	return string(b), 0
}

func runs(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	require.NoError(t, err)
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	require.NoError(t, err)
	return n
}

func TestRetryGoFetchRetries5xxUntilTheCommandSucceeds(t *testing.T) {
	for _, status := range []string{"502 Bad Gateway", "503 Service Unavailable", "504 Gateway Time-out"} {
		t.Run(status, func(t *testing.T) {
			cmd, count := fakeGo(t, status, 2)
			out, code := runRetry(t, cmd, 5)
			require.Equal(t, 0, code, out)
			require.Equal(t, 3, runs(t, count))
			require.Contains(t, out, "FOO=bar", "the command keeps the caller's environment")
		})
	}
}

func TestRetryGoFetchStopsAfterItsAttempts(t *testing.T) {
	cmd, count := fakeGo(t, "503 Service Unavailable", 10)
	out, code := runRetry(t, cmd, 3)
	require.Equal(t, 1, code, out)
	require.Equal(t, 3, runs(t, count))
	require.Contains(t, out, "still answered 5xx after 3 tries")
}

// With a 1s base, the first wait is 1-2s and the second 2-4s: the wait doubles,
// plus a random part up to the same length. Takes up to 6s.
func TestRetryGoFetchWaitsLongerEachTime(t *testing.T) {
	cmd, _ := fakeGo(t, "502 Bad Gateway", 2)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(repoRoot(t), "hack", "retry-go-fetch.sh"), cmd)
	c.Env = append(os.Environ(), "GO_FETCH_BASE_DELAY=1", "GO_FETCH_ATTEMPTS=3")
	b, err := c.CombinedOutput()
	require.NoError(t, err, string(b))
	waits := regexp.MustCompile(`try \d of 3 in (\d+)s`).FindAllStringSubmatch(string(b), -1)
	require.Len(t, waits, 2, string(b))
	first, _ := strconv.Atoi(waits[0][1])
	second, _ := strconv.Atoi(waits[1][1])
	require.GreaterOrEqual(t, first, 1)
	require.LessOrEqual(t, first, 2)
	require.GreaterOrEqual(t, second, 2)
	require.LessOrEqual(t, second, 4)
}

func TestRetryGoFetchFailsAtOnceOnOtherErrors(t *testing.T) {
	for _, status := range []string{"401 Unauthorized", "403 Forbidden", "404 Not Found"} {
		t.Run(status, func(t *testing.T) {
			cmd, count := fakeGo(t, status, 10)
			out, code := runRetry(t, cmd, 5)
			require.Equal(t, 1, code, out)
			require.Equal(t, 1, runs(t, count))
			require.Contains(t, out, status, "Go's own error is still printed")
		})
	}
}
