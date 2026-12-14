// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// One umad class entry per port and one issm per SMI port, each
// with the dev file of its device file; fewer devices take theirs away, and
// none clears the classes and the device files. The verbs class is the NIC
// renderer's, so it stays untouched.
func TestRenderNICClasses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	loaded := UMAD{Loaded: true, Mode: 0o666}
	devices := []ClassDevice{
		{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, SMI: true}}},
		{Name: "mlx5_1", Ports: []ClassPort{{Number: 1}}},
	}
	verbs := filepath.Join(root, "sys/class/infiniband_verbs/uverbs0")
	require.NoError(t, os.MkdirAll(verbs, 0o755))
	require.NoError(t, RenderNICClasses(root, devices, loaded))
	require.ElementsMatch(t, []string{"abi_version", "umad0", "umad1", "issm0"}, names(t, root, "sys/class/infiniband_mad"))
	require.Equal(t, "mlx5_0\n", read(t, root, "sys/class/infiniband_mad/issm0/ibdev"))
	for file, want := range map[string]string{"umad0": "120:0", "umad1": "120:1", "issm0": "120:64"} {
		require.Equal(t, want+"\n", read(t, root, "sys/class/infiniband_mad/"+file+"/dev"), "%s names its device file's number", file)
	}
	require.DirExists(t, filepath.Join(root, "dev/infiniband"), "the device files' directory, for the NRI plugin to serve")

	require.NoError(t, RenderNICClasses(root, devices[1:], loaded))
	require.ElementsMatch(t, []string{"abi_version", "umad0"}, names(t, root, "sys/class/infiniband_mad"))

	require.NoError(t, StageDeviceFiles(root, devices, loaded, fakeMknod, nil))
	require.NoError(t, RenderNICClasses(root, nil, loaded))
	require.NoDirExists(t, filepath.Join(root, "sys/class/infiniband_mad"))
	require.NoDirExists(t, filepath.Join(root, "dev"), "the device files go with the devices")
	require.DirExists(t, verbs)
}

// One uverbs device file per device, one umad per port, one issm per SMI
// port and rdma_cm, each with the number rdmadev gives it and
// the mode udev gives it; fewer devices take theirs away.
func TestStageDeviceFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	loaded := UMAD{Loaded: true, Mode: 0o660}
	devices := []ClassDevice{
		{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, SMI: true}}},
		{Name: "mlx5_1", Ports: []ClassPort{{Number: 1}}},
	}
	require.NoError(t, StageDeviceFiles(root, devices, loaded, fakeMknod, nil))
	require.Equal(t, map[string]string{
		"uverbs0": "120:192 0666", "uverbs1": "120:193 0666",
		"umad0": "120:0 0660", "umad1": "120:1 0660", "issm0": "120:64 0660",
		"rdma_cm": "120:128 0666",
	}, fakeNodes(t, root))

	require.NoError(t, StageDeviceFiles(root, devices[1:], loaded, fakeMknod, nil))
	require.Equal(t, map[string]string{"uverbs0": "120:192 0666", "umad0": "120:0 0660", "rdma_cm": "120:128 0666"}, fakeNodes(t, root))
}

// A port's issm takes its umad's number, as ib_umad numbers both by the
// port, not the device: an SMI port after three ports without one (one of
// them a device's second port) gets umad3 and issm3 (120:67), and a port
// without an SMI gets a umad and no issm.
func TestISSMTakesItsPortsUMADNumber(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	loaded := UMAD{Loaded: true, Mode: 0o660}
	devices := []ClassDevice{
		{Name: "mlx5_0", Ports: []ClassPort{{Number: 1}}},
		{Name: "mlx5_1", Ports: []ClassPort{{Number: 1}, {Number: 2}}},
		{Name: "mlx5_2", Ports: []ClassPort{{Number: 1, SMI: true}}},
		{Name: "mlx5_3", Ports: []ClassPort{{Number: 1}}},
	}
	require.NoError(t, RenderNICClasses(root, devices, loaded))
	require.ElementsMatch(t, []string{"abi_version", "umad0", "umad1", "umad2", "umad3", "umad4", "issm3"}, names(t, root, "sys/class/infiniband_mad"))
	require.Equal(t, "mlx5_1\n", read(t, root, "sys/class/infiniband_mad/umad2/ibdev"))
	require.Equal(t, "2\n", read(t, root, "sys/class/infiniband_mad/umad2/port"))
	require.Equal(t, "mlx5_2\n", read(t, root, "sys/class/infiniband_mad/issm3/ibdev"))
	require.Equal(t, "1\n", read(t, root, "sys/class/infiniband_mad/issm3/port"))
	require.Equal(t, "120:67\n", read(t, root, "sys/class/infiniband_mad/issm3/dev"))

	require.NoError(t, StageDeviceFiles(root, devices, loaded, fakeMknod, nil))
	require.Equal(t, map[string]string{
		"uverbs0": "120:192 0666", "uverbs1": "120:193 0666", "uverbs2": "120:194 0666", "uverbs3": "120:195 0666",
		"umad0": "120:0 0660", "umad1": "120:1 0660", "umad2": "120:2 0660", "umad3": "120:3 0660", "umad4": "120:4 0660",
		"issm3":   "120:67 0660",
		"rdma_cm": "120:128 0666",
	}, fakeNodes(t, root))
}

// Without ib_umad there are no umad or issm files, and turning it off takes
// them away.
func TestStageDeviceFilesWithoutUMAD(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, SMI: true}}}}
	require.NoError(t, RenderNICClasses(root, devices, UMAD{Loaded: true, Mode: 0o600}))
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{Loaded: true, Mode: 0o600}, fakeMknod, nil))
	require.Contains(t, fakeNodes(t, root), "umad0")

	require.NoError(t, RenderNICClasses(root, devices, UMAD{}))
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, nil))
	require.NoDirExists(t, filepath.Join(root, "sys/class/infiniband_mad"))
	require.Equal(t, map[string]string{"uverbs0": "120:192 0666", "rdma_cm": "120:128 0666"}, fakeNodes(t, root))
}

// Without mknod, as on a kernel that uses Mokka's major, the directory stays
// and holds nothing: no empty file a consumer could take for a device
// file. A file mknod fails to make is left out too, and the error names it.
func TestNoDeviceFilesWithoutMknod(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, SMI: true}}}}
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, nil))
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, nil, nil))
	require.DirExists(t, filepath.Join(root, "dev/infiniband"))
	require.Empty(t, names(t, root, "dev/infiniband"))

	failing := func(path string, n rdmadev.Number, mode os.FileMode) error {
		if filepath.Base(path) == "rdma_cm" {
			return errors.New("refused")
		}
		return fakeMknod(path, n, mode)
	}
	err := StageDeviceFiles(root, devices, UMAD{}, failing, nil)
	require.ErrorContains(t, err, "refused")
	require.Equal(t, map[string]string{"uverbs0": "120:192 0666"}, fakeNodes(t, root))
}

// The empty files an earlier version wrote become device files, and
// a device file that already has its number and mode is kept, as running
// consumers bind the directory. Making a device needs CAP_MKNOD.
func TestStageDeviceFilesReplacesEmptyFiles(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1, SMI: true}}}}
	umad := UMAD{Loaded: true, Mode: 0o660}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dev/infiniband"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "dev/infiniband/uverbs0"), nil, 0o644))
	require.NoError(t, StageDeviceFiles(root, devices, umad, rdmadev.Mknod, nil))
	for name, n := range map[string]rdmadev.Number{"uverbs0": rdmadev.Verbs(0), "rdma_cm": rdmadev.RDMACM} {
		require.True(t, rdmadev.IsNode(filepath.Join(root, "dev/infiniband", name), n, 0o666), name)
	}
	issm, _ := rdmadev.ISSM(0)
	require.True(t, rdmadev.IsNode(filepath.Join(root, "dev/infiniband/issm0"), issm, 0o660))

	before := inode(t, filepath.Join(root, "dev/infiniband/uverbs0"))
	require.NoError(t, StageDeviceFiles(root, devices, umad, func(string, rdmadev.Number, os.FileMode) error {
		return errors.New("a device file that is right is not made again")
	}, nil))
	require.Equal(t, before, inode(t, filepath.Join(root, "dev/infiniband/uverbs0")))
}

// Placeholders stand in for the node's own device files under names the
// simulation lacks: every render keeps them, a name the simulation renders
// takes its device file instead, and without mknod they go with the rest.
func TestStageDeviceFilesKeepsPlaceholders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1}}}}
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, nil))
	require.NoError(t, MakePlaceholders(root, []string{"umad0", "issm0"}, fakeMknod))
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, []string{"umad0", "issm0", "../x"}))
	require.Equal(t, map[string]string{
		"uverbs0": "120:192 0666", "rdma_cm": "120:128 0666",
		"umad0": "120:129 0600", "issm0": "120:129 0600",
	}, fakeNodes(t, root))

	require.NoError(t, StageDeviceFiles(root, devices, UMAD{Loaded: true, Mode: 0o660}, fakeMknod, []string{"umad0", "issm0"}))
	require.Equal(t, map[string]string{
		"uverbs0": "120:192 0666", "rdma_cm": "120:128 0666",
		"umad0": "120:0 0660", "issm0": "120:129 0600",
	}, fakeNodes(t, root), "a name the simulation renders is its device file")

	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, nil))
	require.Equal(t, map[string]string{"uverbs0": "120:192 0666", "rdma_cm": "120:128 0666"}, fakeNodes(t, root), "a placeholder no longer asked for goes")

	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, nil, []string{"umad0"}))
	require.Empty(t, names(t, root, "dev/infiniband"), "without mknod there are no placeholders either")
}

// MakePlaceholders makes only what the directory lacks, leaves device files
// and earlier placeholders alone, takes a name made meanwhile as made, and
// refuses bad names and a node that stages no device files.
func TestMakePlaceholders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.ErrorContains(t, MakePlaceholders(root, []string{"umad0"}, fakeMknod), "no RDMA device files are staged")

	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1}}}}
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, fakeMknod, nil))
	require.NoError(t, MakePlaceholders(root, []string{"uverbs0", "umad0"}, fakeMknod))
	require.Equal(t, map[string]string{"uverbs0": "120:192 0666", "rdma_cm": "120:128 0666", "umad0": "120:129 0600"}, fakeNodes(t, root))

	require.NoError(t, MakePlaceholders(root, []string{"umad0"}, func(string, rdmadev.Number, os.FileMode) error {
		return errors.New("a placeholder that is there is not made again")
	}))
	require.NoError(t, MakePlaceholders(root, []string{"issm0"}, func(path string, _ rdmadev.Number, _ os.FileMode) error {
		return &os.PathError{Op: "mknod", Path: path, Err: fs.ErrExist}
	}), "a name another writer made meanwhile is made")

	err := MakePlaceholders(root, []string{"../escape", "issm1"}, fakeMknod)
	require.ErrorContains(t, err, "invalid placeholder name")
	require.NoFileExists(t, filepath.Join(root, "dev/escape"))
	require.FileExists(t, filepath.Join(root, "dev/infiniband/issm1"), "the valid names are still made")
}

// A real placeholder is a character device with rdmadev.Placeholder, and a
// render keeps it in place, so a container that bound it keeps it.
// Making a device needs CAP_MKNOD.
func TestPlaceholdersAreDeviceFiles(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	root := t.TempDir()
	devices := []ClassDevice{{Name: "mlx5_0", Ports: []ClassPort{{Number: 1}}}}
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, rdmadev.Mknod, nil))
	require.NoError(t, MakePlaceholders(root, []string{"umad0"}, rdmadev.Mknod))
	full := filepath.Join(root, "dev/infiniband/umad0")
	require.True(t, rdmadev.IsNode(full, rdmadev.Placeholder, rdmadev.PlaceholderMode))
	before := inode(t, full)
	require.NoError(t, StageDeviceFiles(root, devices, UMAD{}, rdmadev.Mknod, []string{"umad0"}))
	require.Equal(t, before, inode(t, full))
}

// fakeMknod stands in for mknod, which needs root: it writes the number and
// mode into a regular file.
func fakeMknod(path string, n rdmadev.Number, mode os.FileMode) error {
	return os.WriteFile(path, []byte(fmt.Sprintf("%s %04o", n, mode.Perm())), 0o600)
}

// fakeNodes reads back what fakeMknod made in dev/infiniband.
func fakeNodes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range names(t, root, "dev/infiniband") {
		out[name] = read(t, root, filepath.Join("dev/infiniband", name))
	}
	return out
}

func names(t *testing.T, root, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, dir))
	require.NoError(t, err)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	require.NoError(t, err)
	return string(b)
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	require.NoError(t, err)
	return fi.Sys().(*syscall.Stat_t).Ino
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
