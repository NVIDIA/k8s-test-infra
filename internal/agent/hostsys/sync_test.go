// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostsys

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A reader never finds a changed file empty: the new bytes go over the old
// ones, and a shorter value cuts the tail only afterwards, through the same
// inode.
func TestWriteInPlaceKeepsTheInodeAndTheLength(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "vendor")
	require.NoError(t, writeInPlace(path, []byte("0x10de\n"), 0o644))
	before, err := os.Stat(path)
	require.NoError(t, err)

	for _, content := range []string{"0x15b3\n", "0x8086\n", "0x1\n", "0x10de0000\n"} {
		require.NoError(t, writeInPlace(path, []byte(content), 0o644))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, content, string(data))
		after, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, inodeOf(before), inodeOf(after))
	}
}
