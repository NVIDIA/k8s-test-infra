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

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// An override document that cannot be locked, read or written is the node's
// failure, not the caller's: the CLI exits 1 for it, apart from the usage code
// a rejected value gets, and prints the step that failed.
func TestCLI_OverrideIOFailureExitsOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parent := filepath.Join(dir, "not-a-dir")
	require.NoError(t, os.WriteFile(parent, nil, 0o600))

	_, errStr, code := runCLI(t, filepath.Join(parent, "overrides.yaml"),
		"--config", writeConfig(t, dir), "temp", "--gpu", "0", "85")

	require.Equal(t, 1, code)
	require.Equal(t, "lock: mkdir "+parent+": not a directory\n", errStr)
}

// Without the profile only an index or all names a GPU, and an index goes
// unchecked, so the warning a load failure prints names every target kind it
// costs, serial: and bdf: as well as a UUID.
func TestCLI_ConfigWarningNamesEveryTargetItCosts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.yaml")

	_, errStr, code := runCLI(t, filepath.Join(dir, "overrides.yaml"),
		"--config", missing, "fail", "--gpu", "0", "--mode", "lost")

	require.Equalf(t, 0, code, "an index still works without the profile: %s", errStr)
	require.Contains(t, errStr, `warning: could not load config "`+missing+`": `)
	require.Contains(t, errStr, "; UUID, serial: and bdf: targets cannot resolve, and --gpu indexes go unchecked\n")
}

// The --config usage names every target the profile resolves.
func TestCLI_ConfigUsageNamesEveryTargetItResolves(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	require.Equal(t, 0, run([]string{"--help"}, &out, &errb), errb.String())

	var usage string
	for line := range strings.Lines(out.String()) {
		if strings.Contains(line, "--config string") {
			usage = line
		}
	}
	require.Contains(t, usage, "config path for UUID, serial: and bdf: targets, the --gpu bounds check and validation")
}
