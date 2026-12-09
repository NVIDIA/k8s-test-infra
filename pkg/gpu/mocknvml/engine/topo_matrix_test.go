// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func place(path string, numa int) PCIPlace {
	return PCIPlace{Path: strings.Split(path, "/"), NUMANode: numa}
}

func TestPCILevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		a, b PCIPlace
		want TopoMatrixLevel
	}{
		{
			name: "root complexes on one NUMA node",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0", 0),
			b:    place("pci0002:00/0002:00:00.0/0002:01:00.0", 0),
			want: TopoMatrixNODE,
		},
		{
			name: "root complexes on two NUMA nodes",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0", 0),
			b:    place("pci0002:00/0002:00:00.0/0002:01:00.0", 1),
			want: TopoMatrixSYS,
		},
		{
			name: "root complexes without a NUMA node",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0", -1),
			b:    place("pci0002:00/0002:00:00.0/0002:01:00.0", -1),
			want: TopoMatrixSYS,
		},
		{
			name: "two root ports of one root complex",
			a:    place("pci0001:00/0001:00:01.0/0001:01:00.0", 0),
			b:    place("pci0001:00/0001:00:02.0/0001:02:00.0", 0),
			want: TopoMatrixPHB,
		},
		{
			name: "two functions below one root port",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0", 0),
			b:    place("pci0001:00/0001:00:00.0/0001:01:00.1", 0),
			want: TopoMatrixPIX,
		},
		{
			name: "two downstream ports of one switch",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:00.0/0001:03:00.0", 0),
			b:    place("pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:01.0/0001:04:00.0", 0),
			want: TopoMatrixPIX,
		},
		{
			name: "one function a switch deeper than the other",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:00.0/0001:03:00.0", 0),
			b:    place("pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:01.0/0001:04:00.0/0001:05:00.0/0001:06:00.0", 0),
			want: TopoMatrixPXB,
		},
		{
			name: "two switches below one root port",
			a:    place("pci0001:00/0001:00:00.0/0001:01:00.0/0001:02:00.0/0001:03:00.0", 0),
			b:    place("pci0001:00/0001:00:00.0/0001:04:00.0/0001:05:00.0/0001:06:00.0", 0),
			want: TopoMatrixPXB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, PCILevel(tc.a, tc.b))
			require.Equal(t, tc.want, PCILevel(tc.b, tc.a), "the level is symmetric")
		})
	}
}

// The encoding is nvidia-smi's, not ours to choose: these are the values
// nvidia-smi 580.65.06 and 615.71.09 print as each level. No capture has a PXB
// or PHB cell, so this literal check is what pins those two.
func TestTopoMatrixLevelEncoding(t *testing.T) {
	t.Parallel()
	require.Equal(t,
		map[string]uint32{"PIX": 0, "PXB": 1, "PHB": 2, "NODE": 3, "SYS": 4, "NVLink": 5},
		map[string]uint32{
			"PIX": uint32(TopoMatrixPIX), "PXB": uint32(TopoMatrixPXB), "PHB": uint32(TopoMatrixPHB),
			"NODE": uint32(TopoMatrixNODE), "SYS": uint32(TopoMatrixSYS), "NVLink": uint32(TopoMatrixNVLink),
		})

	for in, want := range map[nvml.GpuTopologyLevel]uint32{
		nvml.TOPOLOGY_SINGLE:     0,
		nvml.TOPOLOGY_MULTIPLE:   1,
		nvml.TOPOLOGY_HOSTBRIDGE: 2,
		nvml.TOPOLOGY_NODE:       3,
		nvml.TOPOLOGY_SYSTEM:     4,
	} {
		got, ok := topoMatrixLevelOf(in)
		require.True(t, ok, "level %d", in)
		require.Equal(t, want, uint32(got), "level %d", in)
	}
	_, ok := topoMatrixLevelOf(nvml.TOPOLOGY_INTERNAL)
	require.False(t, ok, "INTERNAL is no cell of the matrix")
}

func TestParsePCIPlace(t *testing.T) {
	t.Parallel()
	got, err := ParsePCIPlace("../../../devices/pci0002:00/0002:00:00.0/0002:01:00.0", 1)
	require.NoError(t, err)
	require.Equal(t, PCIPlace{Path: []string{"pci0002:00", "0002:00:00.0", "0002:01:00.0"}, NUMANode: 1}, got)

	got, err = ParsePCIPlace("../../../devices/platform/soc/pci0003:00/0003:00:00.0", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"pci0003:00", "0003:00:00.0"}, got.Path, "a host bridge below a platform bus is the root")

	for _, link := range []string{"../../../devices/virtual/net/eth0", "../../../devices/pci0002:00"} {
		_, err := ParsePCIPlace(link, 0)
		require.Error(t, err, link)
	}
}

func TestSysfsPCIAddress(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"0000000A:E1:00.0": "000a:e1:00.0", // a GPU's busId
		"000d:41:00.1":     "000d:41:00.1", // a NIC's, as nvidia-smi records it
	} {
		got, err := SysfsPCIAddress(in)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := SysfsPCIAddress("not-a-bus-id")
	require.Error(t, err)
}

// The GPU cells of the matrix come from the profile: NV# where NVLink joins
// the pair, the pairwise PCIe level elsewhere, which is what
// nvmlDeviceGetTopologyCommonAncestor reports for the same pair.
func TestGPUPairTopoMatrixLevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		profile string
		// want returns the cell between GPUs i and j.
		want func(i, j int) TopoMatrixLevel
	}{
		{"vrnvl72", func(_, _ int) TopoMatrixLevel { return TopoMatrixNVLink }},
		{"a100", func(_, _ int) TopoMatrixLevel { return TopoMatrixNVLink }},
		{"t4", func(_, _ int) TopoMatrixLevel { return TopoMatrixPIX }}, // one root complex
		{"b200", func(i, j int) TopoMatrixLevel { // standalone: one root complex per NUMA node
			if i/4 == j/4 {
				return TopoMatrixPIX
			}
			return TopoMatrixSYS
		}},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			t.Parallel()
			e, buses := profileEngine(t, tc.profile)
			for i := range buses {
				for j := range buses {
					got, ok := e.GPUPairTopoMatrixLevel(buses[i], buses[j])
					if i == j {
						require.False(t, ok, "GPU%d with itself", i)
						continue
					}
					require.True(t, ok, "GPU%d-GPU%d", i, j)
					require.Equal(t, tc.want(i, j), got, "GPU%d-GPU%d", i, j)
				}
			}
		})
	}

	e, buses := profileEngine(t, "vrnvl72")
	_, ok := e.GPUPairTopoMatrixLevel(buses[0], "0001:03:00.0")
	require.False(t, ok, "a NIC is not the engine's to answer")
	got, ok := e.GPUPairTopoMatrixLevel(strings.ToLower(buses[0]), "0002:c1:00.0")
	require.True(t, ok, "a bus ID in sysfs spelling names the same GPU")
	require.Equal(t, TopoMatrixNVLink, got)
}

// profileEngine is an initialised engine on a built-in profile, and its GPUs'
// bus IDs as NVML reports them.
func profileEngine(t *testing.T, profile string) (*Engine, []string) {
	t.Helper()
	yc, err := LoadYAMLConfig(filepath.Join("..", "configs", "mock-nvml-config-"+profile+".yaml"))
	require.NoError(t, err)
	n := len(yc.Devices)
	if yc.System.NumDevices > 0 {
		n = yc.System.NumDevices
	}
	e := NewEngine(&Config{NumDevices: n, DriverVersion: yc.System.DriverVersion, YAMLConfig: yc})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })
	buses := make([]string, n)
	for i := range n {
		h, ret := e.DeviceGetHandleByIndex(i)
		require.Equal(t, nvml.SUCCESS, ret)
		pci, ret := e.LookupDevice(h).GetPciInfo()
		require.Equal(t, nvml.SUCCESS, ret)
		buses[i] = busIDString(pci.BusId[:])
	}
	return e, buses
}
