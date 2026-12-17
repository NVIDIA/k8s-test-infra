// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package faults

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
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
	_, err := Parse([]byte("version: 4\nlinkFlaps:\n  - device: mlx5_2\n"))
	require.ErrorIs(t, err, ErrNewerVersion)
	require.ErrorContains(t, err, "version 4")
}

func TestParseIsStrict(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"no version":         "ports: []\n",
		"version 0":          "version: 0\n",
		"unknown field":      "version: 1\nport:\n  - device: mlx5_0\n",
		"unknown key":        "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: down\n    speed: 1\n",
		"unknown state":      "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: polling\n",
		"port 0":             "version: 1\nports:\n  - device: mlx5_0\n    port: 0\n    state: down\n",
		"no device":          "version: 1\nports:\n  - port: 1\n    state: down\n",
		"device with slash":  "version: 1\nports:\n  - device: ../mlx5_0\n    port: 1\n    state: down\n",
		"same port twice":    "version: 1\nports:\n  - {device: mlx5_0, port: 1, state: down}\n  - {device: mlx5_0, port: 1, state: down}\n",
		"long netdev":        "version: 1\nnetdevs:\n  - name: enP1234p3s0f0np0x\n    operstate: down\n",
		"netdev up":          "version: 1\nnetdevs:\n  - name: eth0\n    operstate: up\n",
		"same netdev twice":  "version: 1\nnetdevs:\n  - {name: eth0, operstate: down}\n  - {name: eth0, operstate: down}\n",
		"not yaml":           "version: 1\nports: [\n",
		"counters in v1":     "version: 1\ncounters:\n  - {device: mlx5_0, port: 1, name: symbol_error, value: 1}\n",
		"port and netdev":    "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, netdev: eth0, name: carrier_changes, value: 1}\n",
		"counter port 0":     "version: 2\ncounters:\n  - {device: mlx5_0, port: 0, name: symbol_error, value: 1}\n",
		"counter no name":    "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, value: 1}\n",
		"counter in a dir":   "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, name: ../state, value: 1}\n",
		"negative value":     "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, name: symbol_error, value: -1}\n",
		"negative rate":      "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, name: symbol_error, value: 1, ratePerSecond: -1, since: 2026-01-01T00:00:00Z}\n",
		"rate without since": "version: 2\ncounters:\n  - {device: mlx5_0, port: 1, name: symbol_error, value: 1, ratePerSecond: 1}\n",
		"same counter twice": "version: 2\ncounters:\n  - {netdev: eth0, name: carrier_changes, value: 1}\n  - {netdev: eth0, name: carrier_changes, value: 2}\n",
		"chardev in v2":      "version: 2\nmissingCharDevices:\n  - device: mlx5_0\n",
		"chardev no device":  "version: 3\nmissingCharDevices:\n  - {}\n",
		"chardev in a dir":   "version: 3\nmissingCharDevices:\n  - device: ../mlx5_0\n",
		"chardev unknown":    "version: 3\nmissingCharDevices:\n  - device: mlx5_0\n    port: 1\n",
		"same device twice":  "version: 3\nmissingCharDevices:\n  - device: mlx5_0\n  - device: mlx5_0\n",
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
	require.Equal(t, 1, d.Version)
}

func TestParseReadsCounterFaults(t *testing.T) {
	t.Parallel()
	d, err := Parse([]byte(`version: 2
counters:
  - device: mlx5_1
    port: 1
    name: symbol_error
    value: 10
    ratePerSecond: 2.5
    since: 2026-01-01T00:00:00Z
  - netdev: eth0
    name: carrier_changes
    value: 18446744073709551615
`))
	require.NoError(t, err)
	require.Equal(t, []CounterFault{
		{Device: "mlx5_1", Port: 1, Name: "symbol_error", Value: 10, RatePerSecond: 2.5, Since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Netdev: "eth0", Name: "carrier_changes", Value: math.MaxUint64},
	}, d.Counters, "ports' counters first, then interfaces'")
	c, ok := d.Counter(CounterFault{Device: "mlx5_1", Port: 1, Name: "symbol_error"})
	require.True(t, ok)
	require.Equal(t, "mlx5_1 port 1 counter symbol_error", c.String())
	require.Equal(t, "interface eth0 counter carrier_changes", d.Counters[1].String())
	_, ok = d.Counter(CounterFault{Device: "mlx5_1", Port: 2, Name: "symbol_error"})
	require.False(t, ok)
}

// A counter grows by whole counts from the time its fault was set, never
// before it and never past its maximum: it stops there, as the hardware's
// does, rather than wrap.
func TestCounterAt(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := CounterFault{Value: 10, RatePerSecond: 2.5, Since: since}
	require.Equal(t, uint64(10), c.At(since, math.MaxUint64))
	require.Equal(t, uint64(10), c.At(since.Add(-time.Hour), math.MaxUint64), "a clock before since adds nothing")
	require.Equal(t, uint64(12), c.At(since.Add(time.Second), math.MaxUint64))
	require.Equal(t, uint64(35), c.At(since.Add(10*time.Second), math.MaxUint64))
	require.True(t, c.Growing())

	held := CounterFault{Value: 7, Since: since}
	require.Equal(t, uint64(7), held.At(since.Add(time.Hour), math.MaxUint64))
	require.False(t, held.Growing())

	big := CounterFault{Value: math.MaxUint64 - 5, RatePerSecond: 1e6, Since: since}
	require.Equal(t, uint64(math.MaxUint64), big.At(since.Add(time.Hour), math.MaxUint64))

	// A 4-bit counter growing 1/s from 10 stops at 15.
	narrow := CounterFault{Value: 10, RatePerSecond: 1, Since: since}
	require.Equal(t, uint64(14), narrow.At(since.Add(4*time.Second), 15))
	require.Equal(t, uint64(15), narrow.At(since.Add(5*time.Second), 15))
	require.Equal(t, uint64(15), narrow.At(since.Add(time.Hour), 15))
	// A document written by hand above the maximum shows the maximum.
	over := CounterFault{Value: 300, Since: since}
	require.Equal(t, uint64(255), over.At(since, 255))
}

// A writer stamps the lowest version that holds the document, so an agent
// that reads only version 1 still applies port and interface faults, and
// refuses by its version a document with a counter fault.
func TestSaveStampsTheLowestVersionThatHoldsTheDocument(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), RelPath)
	d := New()
	d.SetPort(PortFault{Device: "mlx5_0", Port: 1, State: PortDown})
	require.NoError(t, d.Save(path))
	require.Equal(t, 1, versionOf(t, path))

	counter := CounterFault{Device: "mlx5_0", Port: 1, Name: "link_downed", Value: 1}
	d.SetCounter(counter)
	d.SetCounter(counter)
	require.NoError(t, d.Save(path))
	require.Equal(t, 2, versionOf(t, path))
	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, d, got)
	require.Len(t, got.Counters, 1, "setting a counter twice keeps one entry")

	require.True(t, got.ClearCounter(counter))
	require.False(t, got.ClearCounter(counter))
	require.NoError(t, got.Save(path))
	require.Equal(t, 1, versionOf(t, path), "without counters the document is version 1 again")
}

func versionOf(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var head struct {
		Version int `json:"version"`
	}
	require.NoError(t, yaml.Unmarshal(data, &head))
	return head.Version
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

func TestParseReadsMissingCharDevices(t *testing.T) {
	t.Parallel()
	d, err := Parse([]byte(`version: 3
missingCharDevices:
  - device: mlx5_2
  - device: mlx5_0
`))
	require.NoError(t, err)
	require.Equal(t, []CharDeviceFault{{Device: "mlx5_0"}, {Device: "mlx5_2"}}, d.MissingCharDevices, "sorted by device")
	require.Equal(t, []string{"mlx5_0", "mlx5_2"}, d.MissingCharDeviceNames())
	require.True(t, d.CharDevicesMissing("mlx5_2"))
	require.False(t, d.CharDevicesMissing("mlx5_1"))
	require.False(t, d.Empty())
}

// A missing character device fault makes the document version 3, and the
// version goes back down with the fault, so an agent that reads only
// version 2 refuses the document only while it holds one.
func TestSaveStampsVersion3ForMissingCharDevices(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), RelPath)
	d := New()
	d.SetCounter(CounterFault{Device: "mlx5_0", Port: 1, Name: "link_downed", Value: 1})
	d.SetCharDevicesMissing("mlx5_1")
	d.SetCharDevicesMissing("mlx5_1")
	require.NoError(t, d.Save(path))
	require.Equal(t, 3, versionOf(t, path))
	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, d, got)
	require.Len(t, got.MissingCharDevices, 1, "setting a device twice keeps one entry")

	require.True(t, got.ClearCharDevicesMissing("mlx5_1"))
	require.False(t, got.ClearCharDevicesMissing("mlx5_1"))
	require.NoError(t, got.Save(path))
	require.Equal(t, 2, versionOf(t, path))

	stale := &Doc{Version: 2, MissingCharDevices: []CharDeviceFault{{Device: "mlx5_1"}}}
	require.ErrorContains(t, stale.Validate(), "missing character device faults need version 3")
}
