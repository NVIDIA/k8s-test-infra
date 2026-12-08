// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package smitopo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func capture(t *testing.T, tray string) Matrix {
	t.Helper()
	out, err := os.ReadFile(filepath.Join("..", "..", "..", "hardware-captures", tray, "node-a", "smi-topo-m.txt"))
	require.NoError(t, err)
	m, err := Parse(string(out))
	require.NoError(t, err)
	return m
}

func TestParse_ReadsTheCapturedTrays(t *testing.T) {
	t.Parallel()
	vr := capture(t, "vr-nvl72")
	require.Len(t, vr.Devices, 16)
	require.Equal(t, "GPU0", vr.Devices[0])
	require.Equal(t, "NIC11", vr.Devices[15])
	require.Equal(t, "X", vr.Cells["GPU0"]["GPU0"])
	require.Equal(t, "NV36", vr.Cells["GPU0"]["GPU3"])
	require.Equal(t, "PIX", vr.Cells["NIC3"]["NIC4"])
	require.Equal(t, "SYS", vr.Cells["NIC11"]["GPU0"])
	require.Equal(t, "mlx5_10", vr.NICs["NIC10"])
	require.Equal(t, map[string]string{CPUAffinity: "88-175,264-351", NUMAAffinity: "1", GPUNUMAID: "N/A"}, vr.Affinity["GPU2"])
	require.NotContains(t, vr.Affinity, "NIC0", "NIC rows have no affinity")
	require.Len(t, vr.Legend, 7)
	require.True(t, strings.HasPrefix(vr.Legend[0], "X"))

	gb := capture(t, "gb300-ib")
	require.Len(t, gb.Devices, 10)
	require.Equal(t, "PIX", gb.Cells["NIC5"]["NIC4"])
	require.Empty(t, Diff(gb, gb))
}

// topo is a small matrix in nvidia-smi's layout, two GPUs and two NICs, with
// the affinity values given.
func topo(nic1 string, cells [4][4]string, affinity [2][3]string) string {
	var b strings.Builder
	b.WriteString("\t\x1b[4mGPU0\tGPU1\tNIC0\tNIC1\tCPU Affinity\tNUMA Affinity\tGPU NUMA ID\x1b[0m\n")
	for i, label := range []string{"GPU0", "GPU1", "NIC0", "NIC1"} {
		b.WriteString(label + "\t" + strings.Join(cells[i][:], "\t"))
		if i < 2 {
			b.WriteString("\t" + affinity[i][0] + "\t" + affinity[i][1] + "\t\t" + affinity[i][2] + "\n")
		} else {
			b.WriteString("\t\t\t\t\n")
		}
	}
	b.WriteString("\nLegend:\n\n  X    = Self\n  PIX  = Connection traversing at most a single PCIe bridge\n")
	b.WriteString("\nNIC Legend:\n\n  NIC0: mlx5_0\n  NIC1: " + nic1 + "\n\n")
	return b.String()
}

var (
	cells = [4][4]string{
		{" X ", "NV18", "NODE", "SYS"},
		{"NV18", " X ", "SYS", "NODE"},
		{"NODE", "SYS", " X ", "SYS"},
		{"SYS", "NODE", "SYS", " X "},
	}
	affinity = [2][3]string{{"0-71", "0", "N/A"}, {"72-143", "1", "N/A"}}
)

func TestDiff(t *testing.T) {
	t.Parallel()
	want, err := Parse(topo("mlx5_1", cells, affinity))
	require.NoError(t, err)

	moved := cells
	moved[1][2], moved[2][1] = "PIX", "PIX"
	// The same NICs with their numbers swapped: the cells move with them.
	renumbered := strings.Replace(topo("mlx5_1", [4][4]string{
		{" X ", "NV18", "SYS", "NODE"},
		{"NV18", " X ", "NODE", "SYS"},
		{"SYS", "NODE", " X ", "SYS"},
		{"NODE", "SYS", "SYS", " X "},
	}, affinity), "NIC0: mlx5_0\n  NIC1: mlx5_1", "NIC0: mlx5_1\n  NIC1: mlx5_0", 1)
	host := [2][3]string{{"0-3", "0", "0"}, {"0-3", "1", "1"}}
	numa := [2][3]string{{"0-71", "1", "N/A"}, {"72-143", "1", "N/A"}}
	for _, tc := range []struct {
		name   string
		got    string
		ignore []string
		want   []string
	}{
		{"the same matrix", topo("mlx5_1", cells, affinity), nil, nil},
		{"a cell differs", topo("mlx5_1", moved, affinity), nil, []string{
			"GPU1-mlx5_0: got PIX, want SYS", "mlx5_0-GPU1: got PIX, want SYS",
		}},
		{"another RDMA device", topo("mlx5_7", cells, affinity), nil, []string{
			"devices: got [GPU0 GPU1 mlx5_0 mlx5_7], want [GPU0 GPU1 mlx5_0 mlx5_1]",
			"NIC legend: got map[NIC0:mlx5_0 NIC1:mlx5_7], want map[NIC0:mlx5_0 NIC1:mlx5_1]",
		}},
		// Every cell matches by RDMA name; only the numbering differs.
		{"the NICs numbered the other way", renumbered, nil, []string{
			"NIC legend: got map[NIC0:mlx5_1 NIC1:mlx5_0], want map[NIC0:mlx5_0 NIC1:mlx5_1]",
		}},
		{"the host's CPUs and NUMA IDs, ignored", topo("mlx5_1", cells, host), []string{CPUAffinity, GPUNUMAID}, nil},
		{"the host's CPUs and NUMA IDs", topo("mlx5_1", cells, host), []string{CPUAffinity}, []string{
			`GPU0 GPU NUMA ID: got "0", want "N/A"`, `GPU1 GPU NUMA ID: got "1", want "N/A"`,
		}},
		{"a NUMA affinity differs", topo("mlx5_1", cells, numa), []string{CPUAffinity, GPUNUMAID}, []string{
			`GPU0 NUMA Affinity: got "1", want "0"`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := Parse(tc.got)
			require.NoError(t, err)
			require.Equal(t, tc.want, Diff(want, got, tc.ignore...))
		})
	}

	got, err := Parse(strings.Replace(topo("mlx5_1", cells, affinity), "  PIX  = Connection traversing at most a single PCIe bridge\n", "", 1))
	require.NoError(t, err)
	require.Len(t, Diff(want, got), 1, "a legend line is missing")
}

func TestParse_Rejects(t *testing.T) {
	t.Parallel()
	good := topo("mlx5_1", cells, affinity)
	for name, out := range map[string]string{
		"no matrix":            "Failed to run topology matrix\n",
		"a short row":          strings.Replace(good, "NIC1\tSYS\tNODE\tSYS\t X ", "NIC1\tSYS", 1),
		"a NIC without legend": strings.Replace(good, "  NIC1: mlx5_1\n", "", 1),
		"missing affinity":     strings.Replace(good, "72-143\t1\t\tN/A", "72-143\t\t\t", 1),
	} {
		_, err := Parse(out)
		require.Error(t, err, name)
	}
}
