//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/netdev"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

// nodeNetDev lists the interfaces of the node's network namespace: hostPID
// makes the node's init PID 1 in the node agent's container.
const nodeNetDev = "/proc/1/net/dev"

// nicEntriesScript prints "<class> <function> <name>" for every RDMA device
// and netdev below a function of the node's PCI tree, where a consumer that
// walks /sys/bus/pci/devices finds them.
var nicEntriesScript = "cd " + assertions.PCIDevicesDir + ` && for d in *; do for c in infiniband net; do ` +
	`for e in "$d/$c"/*; do if [ -e "$e" ]; then echo "$c $d ${e##*/}"; fi; done; done; done`

// requireNICSurfaces checks, on every simulated node, that each NIC function
// of the vrnvl72 capture carries the RDMA device and netdev the capture shows
// on it, that the netdev is a link in the node's network namespace, and that
// its port hears an LLDP neighbor if and only if it is a ConnectX-9. It reads
// the surfaces as a consumer does, from the PCI tree, the node's interfaces
// and lldpcli, and joins them to the table by PCI address after the node's
// domain moves, never to Mokka's NIC declaration.
func requireNICSurfaces(ctx context.Context, h *harness.Harness, profileName string) {
	GinkgoHelper()
	if profileName != "vrnvl72" {
		Skip("the NIC surface table is vrnvl72's")
	}
	if !config.NodeNetworkSurfaces() {
		Skip("the NodeNetworkSurfaces gate is off, so the node renders no NIC surfaces")
	}
	for _, n := range sgpuNodes(ctx, h) {
		agent := nvmlPodOnNode(ctx, h, n.Name)
		agent.Container = nodeAgentContainer
		expected := vrnvl72.NewNICNode(domainMoves(ctx, rdmaTopoNode{name: n.Name, container: n.Container}))
		var got vrnvl72.NICRendered
		// lldpd hears a switch only after its first frame, up to 30s after
		// the port comes up.
		Eventually(func() ([]string, error) {
			var err error
			if got, err = renderedNICSurfaces(ctx, h, agent); err != nil {
				return nil, err
			}
			return vrnvl72.NICProblems(expected, got), nil
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(BeEmpty(), "NIC surfaces on node %s", n.Name)
		GinkgoWriter.Printf("NIC surfaces on %s: RDMA devices %v, netdevs %v, LLDP neighbors %v\n",
			n.Name, got.RDMA, got.Netdevs, got.Neighbors)
	}
}

// renderedNICSurfaces reads, in the node agent's container on a node, the
// RDMA devices and netdevs below each PCI function, the node's interfaces and
// the switches its lldpd hears.
func renderedNICSurfaces(ctx context.Context, h *harness.Harness, agent kube.PodRef) (vrnvl72.NICRendered, error) {
	var got vrnvl72.NICRendered
	entries, err := h.Kube.ExecSh(ctx, agent, nicEntriesScript)
	if err != nil {
		return got, fmt.Errorf("list the NIC entries of %s on %s: %w: %s", assertions.PCIDevicesDir, agent.Pod, err, entries.Combined())
	}
	if got.RDMA, got.Netdevs, err = vrnvl72.NICParseEntries([]byte(entries.Stdout)); err != nil {
		return got, err
	}
	links, err := h.Kube.ExecQuiet(ctx, agent, "cat", nodeNetDev)
	if err != nil {
		return got, fmt.Errorf("read %s on %s: %w: %s", nodeNetDev, agent.Pod, err, links.Combined())
	}
	got.Links = vrnvl72.NICParseNetDev([]byte(links.Stdout))
	lldp, err := h.Kube.ExecQuiet(ctx, agent, "lldpcli", "-u", netdev.DefaultLLDPSocket, "-f", "json0", "show", "neighbors")
	if err != nil {
		return got, fmt.Errorf("lldpcli on %s: %w: %s", agent.Pod, err, lldp.Combined())
	}
	got.Neighbors, err = vrnvl72.NICParseNeighbors([]byte(lldp.Stdout))
	return got, err
}
