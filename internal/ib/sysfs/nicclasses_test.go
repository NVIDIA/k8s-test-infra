// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysfs

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// One uverbs device file per device, one umad per port and one issm per
// InfiniBand port; fewer devices take theirs away, and none clears the
// classes. The verbs class is the NIC renderer's, so it stays untouched.
func TestRenderNICClasses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	loaded := UMAD{Loaded: true, Mode: 0o666}
	devices := []ClassDevice{
		{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, InfiniBand: true}}},
		{Name: "mlx5_1", Ports: []ClassPort{{Number: 1}}},
	}
	verbs := filepath.Join(root, "sys/class/infiniband_verbs/uverbs0")
	require.NoError(t, os.MkdirAll(verbs, 0o755))
	require.NoError(t, RenderNICClasses(root, devices, loaded))
	names := func(dir string) []string {
		entries, _ := os.ReadDir(filepath.Join(root, dir))
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	require.ElementsMatch(t, []string{"abi_version", "umad0", "umad1", "issm0"}, names("sys/class/infiniband_mad"))
	require.ElementsMatch(t, []string{"uverbs0", "uverbs1", "umad0", "umad1", "issm0"}, names("dev/infiniband"))
	b, err := os.ReadFile(filepath.Join(root, "sys/class/infiniband_mad/issm0/ibdev"))
	require.NoError(t, err)
	require.Equal(t, "mlx5_0\n", string(b))
	for _, f := range []string{"umad0", "issm0"} {
		fi, err := os.Stat(filepath.Join(root, "dev/infiniband", f))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o666), fi.Mode().Perm(), "%s takes umadMode", f)
	}

	require.NoError(t, RenderNICClasses(root, devices[1:], loaded))
	require.ElementsMatch(t, []string{"abi_version", "umad0"}, names("sys/class/infiniband_mad"))
	require.ElementsMatch(t, []string{"uverbs0", "umad0"}, names("dev/infiniband"))

	require.NoError(t, RenderNICClasses(root, nil, loaded))
	for _, dir := range NICClassDirs {
		require.NoDirExists(t, filepath.Join(root, dir))
	}
	require.DirExists(t, verbs)
}

// Without ib_umad the node has no infiniband_mad class and no umad or issm
// files, and turning it off takes them away.
func TestRenderNICClassesWithoutUMAD(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, InfiniBand: true}}}}
	require.NoError(t, RenderNICClasses(root, devices, UMAD{Loaded: true, Mode: 0o600}))
	require.FileExists(t, filepath.Join(root, "dev/infiniband/umad0"))

	require.NoError(t, RenderNICClasses(root, devices, UMAD{}))
	require.NoDirExists(t, filepath.Join(root, "sys/class/infiniband_mad"))
	entries, err := os.ReadDir(filepath.Join(root, "dev/infiniband"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "uverbs0", entries[0].Name())
}

// A port without a port_guid file, as the kernel has it, takes its GUID from
// GID 0.
func TestScanTakesThePortGUIDFromGID0(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	port := filepath.Join(root, "sys/class/infiniband/mlx5_0/ports/1")
	require.NoError(t, os.MkdirAll(filepath.Join(port, "gids"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(port, "lid"), []byte("0x12\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(port, "gids/0"), []byte("fe80:0000:0000:0000:0002:c903:0000:0001\n"), 0o644))
	ports, err := Scan(root)
	require.NoError(t, err)
	require.Len(t, ports, 1)
	require.Equal(t, uint16(0x12), ports[0].LID)
	require.Contains(t, ports[0].PortGUID, "0001")
}

// Every port of a device is advertised with its own number, so the daemon
// opens each one.
func TestScanAdvertisesEveryPort(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i, n := range []string{"1", "2"} {
		port := filepath.Join(root, "sys/class/infiniband/mlx5_0/ports", n)
		require.NoError(t, os.MkdirAll(filepath.Join(port, "gids"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(port, "lid"), []byte("0x0\n"), 0o644))
		gid := "fe80:0000:0000:0000:0002:c903:0000:000" + strconv.Itoa(i+1) + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(port, "gids/0"), []byte(gid), 0o644))
	}
	ports, err := Scan(root)
	require.NoError(t, err)
	require.Len(t, ports, 2)
	got := []int{ports[0].Port, ports[1].Port}
	require.ElementsMatch(t, []int{1, 2}, got)
	require.NotEqual(t, ports[0].PortGUID, ports[1].PortGUID)
}
