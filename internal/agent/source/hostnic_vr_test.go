// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// vrBindings binds host NIC i, at 0000:<05+i>:00, to vrnvl72's slot nic<i>.
func vrBindings(n int) string {
	parts := make([]string, 0, n)
	for i := range n {
		parts = append(parts, fmt.Sprintf(`{slot: nic%d, address: "0000:%02x:00"}`, i, 5+i))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Eight single-function ConnectX-9 host NICs fill vrnvl72's eight slots. The
// slots have no Data Direct device, so nothing simulated stays: no NIC
// function, RDMA device or netdev, and the frontend slot, which no binding
// names, renders nothing. Each host function shows its slot's NUMA node, 0
// for nic0..nic3 and 1 for nic4..nic7. The host NICs need no V3 to pair:
// with one shared V3, or none, nothing is reported and no vpd is replaced.
func TestHostNICsFillVRSlots(t *testing.T) {
	for name, edit := range map[string]func([]fakehost.NIC){
		"unique V3s": func([]fakehost.NIC) {},
		"shared or no V3": func(nics []fakehost.NIC) {
			for i := range nics {
				nics[i].V3 = nics[0].V3
			}
			nics[7].V3 = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			nics := fakehost.EightConnectX9NICs()
			edit(nics)
			n := newProfileHostNICNode(t, "vrnvl72", nics)
			hostTree := snapshot(t, n.host.SysPath())
			state := n.run(vrBindings(8))

			require.Empty(t, n.events.warnings)
			p := n.component()
			require.True(t, p.OK)
			require.NotContains(t, p.Reason, "Mokka V3")
			wantNUMA := map[string]int{}
			for i := range 8 {
				require.Contains(t, p.Reason, fmt.Sprintf("nic%d=0000:%02x:00 (mlx5_%d) numa_node %d", i, 5+i, i, i/4))
				wantNUMA[fmt.Sprintf("0000:%02x:00.0", 5+i)] = i / 4
			}
			require.Equal(t, wantNUMA, state.HostNICNUMANodes())
			require.Len(t, state.HostNICs, 8)
			for _, hn := range state.HostNICs {
				require.False(t, hn.MokkaV3, hn.Slot)
				require.Nil(t, hn.Functions[0].VPD, "%s shows the host's vpd", hn.Slot)
			}

			require.Empty(t, state.NICs.Functions, "no simulated NIC function")
			require.Empty(t, state.NICs.Devices, "no simulated RDMA device")
			require.Empty(t, state.NICs.Netdevs, "no simulated netdev")
			require.Empty(t, state.NICs.Bridges, "no NIC switch port")
			require.False(t, slices.ContainsFunc(state.NICs.Instances, func(in nicstate.Instance) bool { return in.Slot == "frontend0" }))
			require.Empty(t, state.PCIDomains.Remaps, "no domain move")
			require.Empty(t, state.PCIDomains.Problems)
			require.Len(t, state.NICs.GPUs, 4)

			devices := n.host.RootPath(pcisysfs.PCIDevicesRelPath)
			for _, g := range state.NICs.GPUs {
				require.FileExists(t, filepath.Join(devices, g.Address, "vendor"))
			}
			entries, err := os.ReadDir(devices)
			require.NoError(t, err)
			for _, e := range entries {
				b, err := os.ReadFile(filepath.Join(devices, e.Name(), "vendor"))
				if err != nil {
					continue
				}
				require.NotEqual(t, "0x15b3", strings.TrimSpace(string(b)), "simulated Mellanox function %s", e.Name())
			}
			rdma, err := os.ReadDir(n.host.RootPath("sys/class/infiniband"))
			require.NoError(t, err)
			names := make([]string, 0, len(rdma))
			for _, e := range rdma {
				names = append(names, e.Name())
			}
			require.Equal(t, []string{"mlx5_0", "mlx5_1", "mlx5_2", "mlx5_3", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_7"}, names, "only the host's")
			require.Equal(t, hostTree, snapshot(t, n.host.SysPath()), "the node's /sys is never written")
		})
	}
}
