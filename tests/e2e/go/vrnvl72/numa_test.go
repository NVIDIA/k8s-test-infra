// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package vrnvl72

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// numaCaptureDir is the Vera Rubin NVL72 tray capture the NUMA groups come
// from.
var numaCaptureDir = filepath.Join("..", "..", "..", "hardware-captures", "vr-nvl72", "node-a")

// PCI vendor/device IDs the capture lists the tray's functions with.
const (
	numaConnectX9  = "0x15b3/0x1025"
	numaBlueField4 = "0x15b3/0xa2df"
)

func TestNUMAGroupsMatchTheCapture(t *testing.T) {
	t.Parallel()
	want := map[int]NUMAGroup{}
	for _, f := range numaCaptureFunctions(t) {
		g := want[f.numa]
		switch {
		case f.vendor == "0x10de" && strings.HasPrefix(f.class, "0x0302") && f.driver == "nvidia":
			g.GPUs = append(g.GPUs, f.addr)
		case f.vendor+"/"+f.device == numaConnectX9:
			g.ConnectX9 = append(g.ConnectX9, f.addr)
		case f.vendor+"/"+f.device == numaBlueField4:
			g.BlueField4 = append(g.BlueField4, f.addr)
		default:
			continue
		}
		want[f.numa] = g
	}
	require.Equal(t, want, NUMAGroups, "pci-all-functions.txt, in address order")
}

func TestNUMAGroupsMatchTheRDMADevices(t *testing.T) {
	t.Parallel()
	devices := numaCaptureRDMA(t)
	require.Len(t, devices, 12, "every ConnectX-9 and BlueField-4 function has an RDMA device")
	for name, d := range devices {
		g, ok := NUMAGroups[d.numa]
		require.True(t, ok, "%s: NUMA node %d", name, d.numa)
		switch d.device {
		case "0x1025":
			require.Contains(t, g.ConnectX9, d.addr, "%s is a ConnectX-9 on NUMA node %d", name, d.numa)
		case "0xa2df":
			require.Contains(t, g.BlueField4, d.addr, "%s is a BlueField-4 on NUMA node %d", name, d.numa)
		default:
			require.Failf(t, "unexpected device", "%s: device %s", name, d.device)
		}
	}
}

func TestNewNUMANodeMovesDomains(t *testing.T) {
	t.Parallel()
	n := NewNUMANode(map[string]string{"0001": "0010", "000a": "001a"})
	require.Equal(t, []string{"0010:03:00.0", "0003:01:00.0", "0004:03:00.0", "0006:01:00.0"}, n.Groups[0].ConnectX9)
	require.Equal(t, []string{"001a:81:00.0", "001a:e1:00.0"}, n.Groups[1].GPUs)
	require.Equal(t, NUMAGroups[0].BlueField4, n.Groups[0].BlueField4)
	require.Equal(t, "0001:03:00.0", NUMAGroups[0].ConnectX9[0], "the tray's table stays at its own addresses")
	require.Equal(t, NUMAGroups, NewNUMANode(nil).Groups)
}

// numaFunction is one line of pci-all-functions.txt.
type numaFunction struct {
	addr, vendor, device, class, driver string
	numa                                int
}

// numaCaptureFunctions reads pci-all-functions.txt in address order, the
// order NUMAGroups lists each node's functions in, so the comparison doesn't
// hang on the order the capture tool walked the bus.
func numaCaptureFunctions(t *testing.T) []numaFunction {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(numaCaptureDir, "pci-all-functions.txt"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	out := make([]numaFunction, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		attrs := map[string]string{}
		for _, kv := range fields[1:] {
			k, v, _ := strings.Cut(kv, "=")
			attrs[k] = v
		}
		numa, err := strconv.Atoi(attrs["numa"])
		require.NoError(t, err, line)
		out = append(out, numaFunction{addr: fields[0], vendor: attrs["vendor"], device: attrs["device"],
			class: attrs["class"], driver: attrs["driver"], numa: numa})
	}
	slices.SortFunc(out, func(a, b numaFunction) int { return strings.Compare(a.addr, b.addr) })
	return out
}

// numaRDMADevice is an RDMA device's PCI function in rdma-sysfs.txt.
type numaRDMADevice struct {
	addr, device string
	numa         int
}

// numaCaptureRDMA reads where rdma-sysfs.txt's "== mlx5_N" blocks put each
// RDMA device's function. The capture tool reads them through the RDMA class
// rather than the PCI bus, so they confirm pci-all-functions.txt's NUMA nodes
// from a second source.
func numaCaptureRDMA(t *testing.T) map[string]numaRDMADevice {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(numaCaptureDir, "rdma-sysfs.txt"))
	require.NoError(t, err)
	out := map[string]numaRDMADevice{}
	var name string
	for _, line := range strings.Split(string(data), "\n") {
		if n, ok := strings.CutPrefix(line, "== "); ok {
			name = strings.TrimSpace(n)
			out[name] = numaRDMADevice{numa: -1}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || name == "" {
			continue
		}
		d := out[name]
		switch k {
		case "devpath":
			d.addr = path.Base(v)
		case "device/device":
			d.device = v
		case "device/numa_node":
			d.numa, err = strconv.Atoi(v)
			require.NoError(t, err, "%s: numa_node", name)
		}
		out[name] = d
	}
	return out
}
