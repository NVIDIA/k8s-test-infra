// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicsysfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A render with verbs devices keeps ClassVerbs' abi_version in place, so a
// reader that opens it during the render never misses it. The file stays
// open across the render, which keeps a new file from reusing its inode.
func TestRenderKeepsTheABIVersionInPlace(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	abi := filepath.Join(root, ClassVerbs, ABIVersion)
	held, err := os.Open(abi)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, held.Close()) })
	before, err := held.Stat()
	require.NoError(t, err)

	renderFixture(t, root, fixtureNICs("0000:0000:0000:0001"))

	after, err := os.Stat(abi)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "abi_version keeps its inode")
}
