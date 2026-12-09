// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func numaPtr(n int64) *int64 { return &n }

func TestDRATopologyProblems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		devices  []DRADevice
		wantNUMA []int
		want     []string
	}{
		{
			name: "every GPU resolved on the profile's NUMA nodes",
			devices: []DRADevice{
				{Node: "w0", Device: "gpu-0", PCIeRoot: "pci0000:00", NUMANode: numaPtr(0)},
				{Node: "w0", Device: "gpu-2", PCIeRoot: "pci0000:40", NUMANode: numaPtr(1)},
				{Node: "w1", Device: "gpu-0", PCIeRoot: "pci0000:00", NUMANode: numaPtr(0)},
				{Node: "w1", Device: "gpu-2", PCIeRoot: "pci0000:40", NUMANode: numaPtr(1)},
			},
			wantNUMA: []int{0, 1},
			want:     nil,
		},
		{
			// #1373: the driver read the node's real sysfs and found neither.
			name: "GPU published without topology attributes",
			devices: []DRADevice{
				{Node: "w0", Device: "gpu-0", PCIeRoot: "pci0000:00", NUMANode: numaPtr(0)},
				{Node: "w0", Device: "gpu-1"},
			},
			wantNUMA: []int{0},
			want: []string{
				"w0/gpu-1: no resource.kubernetes.io/pcieRoot",
				"w0/gpu-1: no resource.kubernetes.io/numaNode",
			},
		},
		{
			name: "node whose GPUs report the wrong NUMA nodes",
			devices: []DRADevice{
				{Node: "w0", Device: "gpu-0", PCIeRoot: "pci0000:00", NUMANode: numaPtr(0)},
				{Node: "w0", Device: "gpu-2", PCIeRoot: "pci0000:40", NUMANode: numaPtr(0)},
			},
			wantNUMA: []int{0, 1},
			want:     []string{"w0: GPUs on NUMA nodes [0], want [0 1]"},
		},
		{
			name:     "nothing published",
			devices:  nil,
			wantNUMA: []int{0},
			want:     []string{"no devices published"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, DRATopologyProblems(tt.devices, tt.wantNUMA))
		})
	}
}
