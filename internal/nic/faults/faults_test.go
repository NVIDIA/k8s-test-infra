// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faults

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseReadsPortAndInterfaceFaults(t *testing.T) {
	t.Parallel()
	d, err := Parse([]byte(`version: 1
ports:
  - device: mlx5_1
    port: 1
    state: down
  - device: mlx5_0
    port: 2
    state: down
netdevs:
  - name: eth1
    operstate: down
`))
	require.NoError(t, err)
	require.Equal(t, []PortFault{
		{Device: "mlx5_0", Port: 2, State: PortDown},
		{Device: "mlx5_1", Port: 1, State: PortDown},
	}, d.Ports, "sorted by device and port")
	require.Equal(t, []NetdevFault{{Name: "eth1", OperState: OperDown}}, d.Netdevs)

	f, ok := d.Port("mlx5_1", 1)
	require.True(t, ok)
	require.Equal(t, "mlx5_1 port 1", f.String())
	_, ok = d.Port("mlx5_1", 2)
	require.False(t, ok)
	_, ok = d.Netdev("eth1")
	require.True(t, ok)
}

// A document a newer Mokka wrote is refused by its version, before any field
// this one doesn't know, so the error says what to do about it.
func TestParseRefusesANewerVersionByName(t *testing.T) {
	t.Parallel()
	_, err := Parse([]byte("version: 2\nmissingCharDevices:\n  - device: mlx5_2\n"))
	require.ErrorIs(t, err, ErrNewerVersion)
	require.ErrorContains(t, err, "version 2")
}

func TestParseIsStrict(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"no version":        "ports: []\n",
		"version 0":         "version: 0\n",
		"unknown field":     "version: 1\nport:\n  - device: mlx5_0\n",
		"unknown key":       "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: down\n    speed: 1\n",
		"unknown state":     "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: polling\n",
		"port 0":            "version: 1\nports:\n  - device: mlx5_0\n    port: 0\n    state: down\n",
		"no device":         "version: 1\nports:\n  - port: 1\n    state: down\n",
		"device with slash": "version: 1\nports:\n  - device: ../mlx5_0\n    port: 1\n    state: down\n",
		"same port twice":   "version: 1\nports:\n  - {device: mlx5_0, port: 1, state: down}\n  - {device: mlx5_0, port: 1, state: down}\n",
		"long netdev":       "version: 1\nnetdevs:\n  - name: enP1234p3s0f0np0x\n    operstate: down\n",
		"netdev up":         "version: 1\nnetdevs:\n  - name: eth0\n    operstate: up\n",
		"same netdev twice": "version: 1\nnetdevs:\n  - {name: eth0, operstate: down}\n  - {name: eth0, operstate: down}\n",
		"not yaml":          "version: 1\nports: [\n",
	} {
		_, err := Parse([]byte(doc))
		require.Errorf(t, err, "%s parsed", name)
	}
}

func TestEmptyDocumentHasNoFaults(t *testing.T) {
	t.Parallel()
	d, err := Parse([]byte("  \n"))
	require.NoError(t, err)
	require.True(t, d.Empty())
	d, err = Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.NoError(t, err)
	require.True(t, d.Empty())
	require.Equal(t, Version, d.Version)
}

// Save writes what Load reads back, and a document without faults leaves no
// file behind.
func TestSaveRoundTripsAndRemovesAnEmptyDocument(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), RelPath)
	d := New()
	d.SetPort(PortFault{Device: "mlx5_0", Port: 1, State: PortDown})
	d.SetPort(PortFault{Device: "mlx5_0", Port: 1, State: PortDown})
	d.SetNetdev(NetdevFault{Name: "eth0", OperState: OperDown})
	require.NoError(t, d.Save(path))

	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, d, got)
	require.Len(t, got.Ports, 1, "setting a port twice keeps one entry")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())

	require.True(t, got.ClearPort("mlx5_0", 1))
	require.False(t, got.ClearPort("mlx5_0", 1))
	require.True(t, got.ClearNetdev("eth0"))
	require.NoError(t, got.Save(path))
	require.NoFileExists(t, path)
}

func TestSaveRefusesAnInvalidDocument(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), RelPath)
	d := New()
	d.Ports = append(d.Ports, PortFault{Device: "mlx5_0", Port: 0, State: PortDown})
	require.Error(t, d.Save(path))
	require.NoFileExists(t, path)
}

// Remove clears a document of any version without reading it.
func TestRemoveDoesNotParse(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), RelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("version: 9\nsomething: new\n"), 0o644))
	_, err := Load(path)
	require.ErrorIs(t, err, ErrNewerVersion)

	require.NoError(t, Remove(path))
	require.NoFileExists(t, path)
	require.NoError(t, Remove(path), "a missing document is already clear")
}
