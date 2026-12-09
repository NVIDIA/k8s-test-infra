// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"fmt"
	"slices"
)

// DRADevice is one device a DRA driver published, with the topology
// attributes it resolved from the node's PCI sysfs. An empty PCIeRoot or a nil
// NUMANode means the attribute was not published.
type DRADevice struct {
	Node     string
	Device   string
	PCIeRoot string
	NUMANode *int64
}

// DRATopologyProblems lists what keeps devices from matching a profile: a
// device missing either attribute, and a node whose GPUs sit on other NUMA
// nodes than wantNUMA, the sorted set the profile places its GPUs on. Comparing
// per node keeps one broken node from hiding behind a healthy one. It returns
// nil when every device matches.
func DRATopologyProblems(devices []DRADevice, wantNUMA []int) []string {
	if len(devices) == 0 {
		return []string{"no devices published"}
	}

	var problems []string
	numaByNode := map[string][]int{}
	var nodes []string
	for _, d := range devices {
		if d.PCIeRoot == "" {
			problems = append(problems, fmt.Sprintf("%s/%s: no resource.kubernetes.io/pcieRoot", d.Node, d.Device))
		}
		if d.NUMANode == nil {
			problems = append(problems, fmt.Sprintf("%s/%s: no resource.kubernetes.io/numaNode", d.Node, d.Device))
			continue
		}
		if _, seen := numaByNode[d.Node]; !seen {
			nodes = append(nodes, d.Node)
		}
		if n := int(*d.NUMANode); !slices.Contains(numaByNode[d.Node], n) {
			numaByNode[d.Node] = append(numaByNode[d.Node], n)
		}
	}
	if len(problems) > 0 {
		return problems
	}

	slices.Sort(nodes)
	for _, node := range nodes {
		got := numaByNode[node]
		slices.Sort(got)
		if !slices.Equal(got, wantNUMA) {
			problems = append(problems, fmt.Sprintf("%s: GPUs on NUMA nodes %v, want %v", node, got, wantNUMA))
		}
	}
	return problems
}
