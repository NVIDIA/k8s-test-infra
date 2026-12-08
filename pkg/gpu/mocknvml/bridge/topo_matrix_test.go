// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// trayDevice is a GPU or NIC as `nvidia-smi topo -m` lists it: the bus ID it
// passes for the device, and the device's place in the PCI tree.
type trayDevice struct {
	busID   string // a GPU's as NVML spells it, a NIC's as nvidia-smi records it
	devpath string // below /sys/devices
	numa    int
}

// tray is a captured node: the chart profile the mock serves for it, its
// devices in the order nvidia-smi lists them, and the captured matrix, one
// row per device, without the row label.
type tray struct {
	profile string
	devices []trayDevice
	matrix  []string
}

// The trays are tests/hardware-captures/{gb300-ib,vr-nvl72}/node-a: the
// places come from rdma-sysfs.txt (NICs) and the PCI listings (GPUs), the
// matrix from smi-topo-m.txt.
var (
	gb300Tray = tray{
		profile: "gb300",
		devices: []trayDevice{
			{"00000008:06:00.0", "pci0008:00/0008:00:00.0/0008:01:00.0/0008:02:03.0/0008:04:00.0/0008:05:00.0/0008:06:00.0", 0},
			{"00000009:06:00.0", "pci0009:00/0009:00:00.0/0009:01:00.0/0009:02:01.0/0009:04:00.0/0009:05:00.0/0009:06:00.0", 0},
			{"00000018:06:00.0", "pci0018:00/0018:00:00.0/0018:01:00.0/0018:02:03.0/0018:04:00.0/0018:05:00.0/0018:06:00.0", 1},
			{"00000019:06:00.0", "pci0019:00/0019:00:00.0/0019:01:00.0/0019:02:01.0/0019:04:00.0/0019:05:00.0/0019:06:00.0", 1},
			{"0000:03:00.0", "pci0000:00/0000:00:00.0/0000:01:00.0/0000:02:00.0/0000:03:00.0", 0},
			{"0002:03:00.0", "pci0002:00/0002:00:00.0/0002:01:00.0/0002:02:00.0/0002:03:00.0", 0},
			{"0010:03:00.0", "pci0010:00/0010:00:00.0/0010:01:00.0/0010:02:00.0/0010:03:00.0", 1},
			{"0012:03:00.0", "pci0012:00/0012:00:00.0/0012:01:00.0/0012:02:00.0/0012:03:00.0", 1},
			{"0016:01:00.0", "pci0016:00/0016:00:00.0/0016:01:00.0", 1},
			{"0016:01:00.1", "pci0016:00/0016:00:00.0/0016:01:00.1", 1},
		},
		matrix: []string{
			"X NV18 NV18 NV18 NODE NODE SYS SYS SYS SYS",
			"NV18 X NV18 NV18 NODE NODE SYS SYS SYS SYS",
			"NV18 NV18 X NV18 SYS SYS NODE NODE NODE NODE",
			"NV18 NV18 NV18 X SYS SYS NODE NODE NODE NODE",
			"NODE NODE SYS SYS X NODE SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE X SYS SYS SYS SYS",
			"SYS SYS NODE NODE SYS SYS X NODE NODE NODE",
			"SYS SYS NODE NODE SYS SYS NODE X NODE NODE",
			"SYS SYS NODE NODE SYS SYS NODE NODE X PIX",
			"SYS SYS NODE NODE SYS SYS NODE NODE PIX X",
		},
	}
	vrnvl72Tray = tray{
		profile: "vrnvl72",
		devices: []trayDevice{
			{"00000002:81:00.0", "pci0002:80/0002:80:00.0/0002:81:00.0", 0},
			{"00000002:C1:00.0", "pci0002:c0/0002:c0:00.0/0002:c1:00.0", 0},
			{"0000000A:81:00.0", "pci000a:80/000a:80:00.0/000a:81:00.0", 1},
			{"0000000A:E1:00.0", "pci000a:e0/000a:e0:00.0/000a:e1:00.0", 1},
			{"0001:03:00.0", "pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:00.0/0001:03:00.0", 0},
			{"0003:01:00.0", "pci0003:00/0003:00:00.0/0003:01:00.0", 0},
			{"0004:03:00.0", "pci0004:00/0004:00:00.0/0004:01:00.0/0004:02:00.0/0004:03:00.0", 0},
			{"0005:41:00.0", "pci0005:40/0005:40:00.0/0005:41:00.0", 0},
			{"0005:41:00.1", "pci0005:40/0005:40:00.0/0005:41:00.1", 0},
			{"0006:01:00.0", "pci0006:00/0006:00:00.0/0006:01:00.0", 0},
			{"0009:03:00.0", "pci0009:00/0009:00:00.0/0009:01:00.0/0009:02:00.0/0009:03:00.0", 1},
			{"000b:01:00.0", "pci000b:00/000b:00:00.0/000b:01:00.0", 1},
			{"000c:03:00.0", "pci000c:00/000c:00:00.0/000c:01:00.0/000c:02:00.0/000c:03:00.0", 1},
			{"000d:41:00.0", "pci000d:40/000d:40:00.0/000d:41:00.0", 1},
			{"000d:41:00.1", "pci000d:40/000d:40:00.0/000d:41:00.1", 1},
			{"000e:01:00.0", "pci000e:00/000e:00:00.0/000e:01:00.0", 1},
		},
		matrix: []string{
			"X NV36 NV36 NV36 NODE NODE NODE NODE NODE NODE SYS SYS SYS SYS SYS SYS",
			"NV36 X NV36 NV36 NODE NODE NODE NODE NODE NODE SYS SYS SYS SYS SYS SYS",
			"NV36 NV36 X NV36 SYS SYS SYS SYS SYS SYS NODE NODE NODE NODE NODE NODE",
			"NV36 NV36 NV36 X SYS SYS SYS SYS SYS SYS NODE NODE NODE NODE NODE NODE",
			"NODE NODE SYS SYS X NODE NODE NODE NODE NODE SYS SYS SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE X NODE NODE NODE NODE SYS SYS SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE NODE X NODE NODE NODE SYS SYS SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE NODE NODE X PIX NODE SYS SYS SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE NODE NODE PIX X NODE SYS SYS SYS SYS SYS SYS",
			"NODE NODE SYS SYS NODE NODE NODE NODE NODE X SYS SYS SYS SYS SYS SYS",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS X NODE NODE NODE NODE NODE",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS NODE X NODE NODE NODE NODE",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS NODE NODE X NODE NODE NODE",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS NODE NODE NODE X PIX NODE",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS NODE NODE NODE PIX X NODE",
			"SYS SYS NODE NODE SYS SYS SYS SYS SYS SYS NODE NODE NODE NODE NODE X",
		},
	}
)

var nvlinkCell = regexp.MustCompile(`^NV[0-9]+$`)

// cellLevel is the level a captured cell reads as; nvidia-smi prints NV#
// with a link count it reads elsewhere.
var cellLevel = map[string]engine.TopoMatrixLevel{
	"PIX": engine.TopoMatrixPIX, "PXB": engine.TopoMatrixPXB, "PHB": engine.TopoMatrixPHB,
	"NODE": engine.TopoMatrixNODE, "SYS": engine.TopoMatrixSYS,
}

// unanswered is the word the tests prefill, which no level equals, so a cell
// the call leaves alone shows.
const unanswered = 0xdeadbeef

// Every cell of both captured trays' matrices, GPU pairs from the profile and
// the rest from the PCI tree, as the export-table call nvidia-smi makes.
func TestTopoMatrixSlot_AnswersTheCapturedTrays(t *testing.T) {
	for _, tr := range []tray{gb300Tray, vrnvl72Tray} {
		t.Run(tr.profile, func(t *testing.T) {
			newChartProfileEngine(t, tr.profile)
			sysPCIDevicesForTest(t, tr.devices)
			for i, a := range tr.devices {
				row := strings.Fields(tr.matrix[i])
				require.Len(t, row, len(tr.devices))
				for j, b := range tr.devices {
					if i == j {
						continue
					}
					want, ok := cellLevel[row[j]]
					if nvlinkCell.MatchString(row[j]) {
						want, ok = engine.TopoMatrixNVLink, true
					}
					require.True(t, ok, "captured cell %q", row[j])
					got, ret := topoMatrixLevelForTest(a.busID, b.busID, unanswered)
					require.Equal(t, nvml.SUCCESS, ret)
					require.Equal(t, uint32(want), got, "%s <-> %s, captured %s", a.busID, b.busID, row[j])
				}
			}
		})
	}
}

// A pair outside the tree reads SYS, and the call still succeeds: nvidia-smi
// gives up on the whole matrix at any error, and the word it prefilled would
// print a link the pair does not have.
func TestTopoMatrixSlot_AnswersSYSForAnUnknownPair(t *testing.T) {
	newChartProfileEngine(t, vrnvl72Tray.profile)
	sysPCIDevicesForTest(t, vrnvl72Tray.devices)
	for _, pair := range [][2]string{
		{"0001:03:00.0", "00ff:01:00.0"},     // a NIC the tree does not hold
		{"00000002:81:00.0", "not-a-bus-id"}, // a bus ID that does not parse
	} {
		got, ret := topoMatrixLevelForTest(pair[0], pair[1], unanswered)
		require.Equal(t, nvml.SUCCESS, ret, "%v", pair)
		require.Equal(t, uint32(4), got, "%v: SYS", pair)
	}
}

// newChartProfileEngine points the engine singleton at the chart's profile,
// which carries the trays' bus IDs. Tests using it cannot run in parallel.
func newChartProfileEngine(t *testing.T, profile string) {
	t.Helper()
	t.Setenv("MOCK_NVML_CONFIG", filepath.Join("..", "..", "..", "..", "deployments", "nvml-mock", "helm", "nvml-mock", "profiles", profile+".yaml"))
	t.Setenv("MOCK_NVML_OVERRIDES", filepath.Join(t.TempDir(), "overrides.yaml"))
	engine.ResetForTesting()
	t.Cleanup(engine.ResetForTesting)
	e := engine.GetEngine()
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { require.Equal(t, nvml.SUCCESS, e.Shutdown()) })
}

// sysPCIDevicesForTest lays the devices out as sysfs does, a directory per
// function under devices/ and a link to it under bus/pci/devices/, and points
// the bridge there.
func sysPCIDevicesForTest(t *testing.T, devices []trayDevice) {
	t.Helper()
	root := t.TempDir()
	links := filepath.Join(root, "bus", "pci", "devices")
	require.NoError(t, os.MkdirAll(links, 0o755))
	for _, d := range devices {
		dir := filepath.Join(root, "devices", filepath.FromSlash(d.devpath))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "numa_node"), []byte(strconv.Itoa(d.numa)+"\n"), 0o644))
		require.NoError(t, os.Symlink("../../../devices/"+d.devpath, filepath.Join(links, path.Base(d.devpath))))
	}
	old := sysPCIDevices
	sysPCIDevices = links
	t.Cleanup(func() { sysPCIDevices = old })
}
