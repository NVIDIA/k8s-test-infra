// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeliveryTokenFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	version := filepath.Join(dir, "version")
	require.NoError(t, os.WriteFile(version, []byte(" token\n"), 0o600))
	require.NoError(t, os.Symlink(version, path))
	read := deliveryToken(path)
	token, err := read(t.Context())
	require.NoError(t, err)
	require.Equal(t, "token", token)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = read(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, err = deliveryToken(dir)(t.Context())
	require.ErrorContains(t, err, "must be a regular file")
}
