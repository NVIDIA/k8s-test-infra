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
	"os"
	"path/filepath"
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
