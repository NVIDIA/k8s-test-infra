// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package syslayer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A port name goes into an overlay's lowerdir= option, so it must be one the
// kernel takes as an interface name and must not split that option.
func TestValidPortName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"enp3s0f0np0", true},
		{"ib0", true},
		{"a-b_c.d@e", true},
		{"fifteen-bytes-x", true},
		{"sixteen-bytes-xx", false},
		{"", false},
		{".", false},
		{"..", false},
		{"a/b", false},
		{"a:b", false},
		{"a,b", false},
		{"a b", false},
		{"a\tb", false},
		{"a\nb", false},
		{"a\vb", false},
		{"a\fb", false},
		{"a\rb", false},
		{"a\xa0b", false},
	} {
		require.Equal(t, tc.want, ValidPortName(tc.name), "%q", tc.name)
	}
}

func TestReadBootID(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "boot_id")
	require.NoError(t, os.WriteFile(path, []byte("11111111-2222-3333-4444-555555555555\n"), 0o644))
	id, err := ReadBootID(path)
	require.NoError(t, err)
	require.Equal(t, "11111111-2222-3333-4444-555555555555", id)

	require.NoError(t, os.WriteFile(path, []byte("\n"), 0o644))
	_, err = ReadBootID(path)
	require.Error(t, err, "an empty boot ID")
	_, err = ReadBootID(filepath.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Only a marker written in the current boot says the layer is ready: the
// kernel booted since may refuse sysfs as an overlay lower layer.
func TestCheckReadyNeedsAMarkerFromThisBoot(t *testing.T) {
	t.Parallel()
	const boot = "11111111-2222-3333-4444-555555555555"
	root := t.TempDir()
	require.ErrorIs(t, CheckReady(root, boot), os.ErrNotExist)

	require.NoError(t, os.MkdirAll(Dir(root), 0o755))
	require.NoError(t, os.WriteFile(ReadyPath(root), ReadyMarker(boot), 0o644))
	require.NoError(t, CheckReady(root, boot))

	require.ErrorIs(t, CheckReady(root, "66666666-7777-8888-9999-000000000000"), ErrStaleMarker, "a marker from another boot")
	require.NoError(t, os.WriteFile(ReadyPath(root), nil, 0o644))
	require.ErrorIs(t, CheckReady(root, boot), ErrStaleMarker, "an empty marker from an agent that wrote no boot ID")
	require.NoError(t, os.WriteFile(ReadyPath(root), []byte("sysfs accepted as an overlay lower layer\n"), 0o644))
	require.ErrorIs(t, CheckReady(root, boot), ErrStaleMarker, "the marker an older agent wrote")
}

// The layer holds the rendered tree's sys/devices under its own devices/, and
// nothing outside it.
func TestServedPath(t *testing.T) {
	t.Parallel()
	got, ok := ServedPath("/r", "sys/devices/pci0000:00/0000:00:01.0/infiniband/mlx5_0/ports/1/state")
	require.True(t, ok)
	require.Equal(t, "/r/sys-layer/devices/pci0000:00/0000:00:01.0/infiniband/mlx5_0/ports/1/state", got)

	for _, rel := range []string{"sys/class/net/eth0/operstate", "sys/devices/../class/x", "state/nic-faults.yaml", "sys/devices"} {
		_, ok := ServedPath("/r", rel)
		require.Falsef(t, ok, "%s is served", rel)
	}
}
