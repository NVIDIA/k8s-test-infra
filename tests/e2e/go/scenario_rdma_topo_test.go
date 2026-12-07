//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/rdmatopo"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

const (
	// renderedSysTree is the PCI tree the node agent renders on the node,
	// which the merged /sys of a pod is built from.
	renderedSysTree = "/var/lib/nvml-mock/sys"

	// rdmaTopoCache keeps the verified rdma_topo script between runs, so a
	// later run needs no network. Git and Docker ignore it.
	rdmaTopoCache = ".rdma-topo"

	// rdmaSourceNICSlots is what rdma-source reports on a node whose RDMA
	// devices come from its NIC slots rather than the legacy infiniband block.
	rdmaSourceNICSlots = "nic-slots"

	// pcibusComponent is the node agent's /readyz component for the PCI tree.
	// It gives a reason only when the tree holds the GPUs without the NIC
	// functions.
	pcibusComponent = "pcibus"
)

// rdmaTopoComponents are the node agent's /readyz components for what
// rdma_topo reads: the rendered PCI tree, with its NIC functions from the NIC
// slots, at the domains the node moved.
var rdmaTopoComponents = []string{pcibusComponent, "pci-domains", "rdma-source"}

// rdma-core's rdma_topo, pinned in tests/e2e/rdma-topo.lock.json, lists the
// same NIC-GPU pairs from a gb300 node's rendered PCI tree as the GB300 tray
// does: it pairs each ConnectX-8 NIC with its Data Direct function by VPD and
// that function with the GPU under the same PCIe switch (#995). It runs on a
// copy of the tree on the test host, with Python, so it needs no image. It
// runs in the gb300 leg with the NodeNetworkSurfaces gate on, whichever
// configuration the NICs are in, and skips elsewhere.
var _ = Describe("rdma_topo topology on gb300", Label("rdma-topo"), Ordered, func() {
	var (
		h      *harness.Harness
		script string
		nodes  []rdmaTopoNode
	)

	BeforeAll(func(ctx SpecContext) {
		h, script, nodes = setupRDMATopo(ctx, "gb300", "the pairing table is GB300's")
	})

	It("reports the PCI tree, its domain moves and the NIC-slot RDMA source up in the node agent's /readyz", func(ctx SpecContext) {
		expectRDMATopoComponentsUp(ctx, h, nodes)
	})

	It("lists each scale-out NIC with the Data Direct function and GPU the GB300 capture pairs it with", func(ctx SpecContext) {
		for _, n := range nodes {
			pairs, err := rdmatopo.Topology(ctx, script, copyRenderedDevices(ctx, n))
			Expect(err).NotTo(HaveOccurred(), "node %s", n.name)
			GinkgoWriter.Printf("rdma_topo on %s: %+v\n", n.name, pairs)
			// Only the tables and the domain moves: rdma_topo reads neither
			// the node's ports nor Mokka's NIC declaration.
			expected := gb300.NewNode(domainMoves(ctx, n))
			Expect(rdmatopo.Problems(expected, pairs, gb300.Pairs)).To(BeEmpty(), "node %s", n.name)
		}
	})
})

// A vrnvl72 node has no Data Direct function and its GPUs sit directly on root
// ports, so rdma_topo reads the tree as NUMA-based: it lists one complex per
// NUMA node, with that node's GPUs and ConnectX-9 functions, rather than
// NIC-GPU pairs. rdma_topo groups only ConnectX NIC functions, and v66.0
// doesn't classify the BlueField-4 (15b3:a2df), so its functions are in no
// complex; a release that counts it as a ConnectX NIC fails the spec. It runs
// in the vrnvl72 leg with the NodeNetworkSurfaces gate on and skips elsewhere.
var _ = Describe("rdma_topo topology on vrnvl72", Label("rdma-topo"), Ordered, func() {
	var (
		h      *harness.Harness
		script string
		nodes  []rdmaTopoNode
	)

	BeforeAll(func(ctx SpecContext) {
		h, script, nodes = setupRDMATopo(ctx, "vrnvl72", "the NUMA groups are vrnvl72's")
	})

	It("reports the PCI tree, its domain moves and the NIC-slot RDMA source up in the node agent's /readyz", func(ctx SpecContext) {
		expectRDMATopoComponentsUp(ctx, h, nodes)
	})

	It("lists each NUMA node with the GPUs and ConnectX-9 functions the vrnvl72 capture places on it", func(ctx SpecContext) {
		for _, n := range nodes {
			complexes, err := rdmatopo.NUMATopology(ctx, script, copyRenderedDevices(ctx, n))
			Expect(err).NotTo(HaveOccurred(), "node %s", n.name)
			GinkgoWriter.Printf("rdma_topo on %s: %+v\n", n.name, complexes)
			// As on gb300, only the table and the domain moves: a NIC
			// declared on another NUMA node lands in another complex.
			expected := vrnvl72.NewNUMANode(domainMoves(ctx, n))
			Expect(rdmatopo.NUMAProblems(expected, complexes)).To(BeEmpty(), "node %s", n.name)
		}
	})
})

// setupRDMATopo skips the spec unless the run selects only profile and the
// NodeNetworkSurfaces gate is on. When it skips for the profile, it gives why
// as the reason. Otherwise it fetches the pinned rdma_topo and returns the
// cluster, the script's path and the simulated nodes.
func setupRDMATopo(ctx SpecContext, profile, why string) (*harness.Harness, string, []rdmaTopoNode) {
	GinkgoHelper()
	if !slices.Equal(config.SelectedProfileNames(), []string{profile}) {
		Skip(why + "; runs with E2E_PROFILES=" + profile)
	}
	if !config.NodeNetworkSurfaces() {
		Skip("the NodeNetworkSurfaces gate is off, so the node renders no NIC functions")
	}
	_, err := exec.LookPath("python3")
	Expect(err).NotTo(HaveOccurred(), "rdma_topo is a Python script; install python3 on the test host")
	lock, err := rdmatopo.LoadLock(filepath.Join(repoRoot(), "tests", "e2e", "rdma-topo.lock.json"))
	Expect(err).NotTo(HaveOccurred())
	script, err := lock.Fetch(ctx, filepath.Join(repoRoot(), rdmaTopoCache))
	Expect(err).NotTo(HaveOccurred(), "rdma_topo %s", lock.Release)
	h := setupCluster(ctx, "rdma-topo")
	sgpus := sgpuNodes(ctx, h)
	nodes := make([]rdmaTopoNode, 0, len(sgpus))
	for _, n := range sgpus {
		nodes = append(nodes, rdmaTopoNode{name: n.Name, container: n.Container, agent: nvmlPodOnNode(ctx, h, n.Name)})
	}
	return h, script, nodes
}

// expectRDMATopoComponentsUp waits until every node's agent reports the
// components rdma_topo depends on up.
func expectRDMATopoComponentsUp(ctx SpecContext, h *harness.Harness, nodes []rdmaTopoNode) {
	GinkgoHelper()
	for _, n := range nodes {
		Eventually(func() error { return componentsUp(ctx, h, n.agent, rdmaTopoComponents) }).WithContext(ctx).
			WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(Succeed(), "node %s", n.name)
	}
}

// copyRenderedDevices copies n's rendered PCI tree to a temporary directory,
// removed after the spec, and returns its bus/pci/devices directory.
func copyRenderedDevices(ctx SpecContext, n rdmaTopoNode) string {
	GinkgoHelper()
	tree, err := os.MkdirTemp("", "rdma-topo-"+n.name+"-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, tree)
	// docker cp keeps the tree's relative links, which rdma_topo resolves to
	// walk each device's upstream path.
	res, err := runner.RunQuiet(ctx, "docker", "cp", n.container+":"+renderedSysTree, tree)
	Expect(err).NotTo(HaveOccurred(), "copy %s from %s: %s", renderedSysTree, n.name, res.Combined())
	return filepath.Join(tree, "sys", "bus", "pci", "devices")
}

// rdmaTopoNode is a simulated node and the nvml-mock pod whose node agent
// answers its /readyz.
type rdmaTopoNode struct {
	name      string
	container string
	agent     kube.PodRef
}

// componentsUp checks that the node agent's /readyz on pod lists each of the
// components in names as up and not off, that the node takes its RDMA devices
// from its NIC slots, and that its PCI tree holds the NIC functions.
func componentsUp(ctx context.Context, h *harness.Harness, pod kube.PodRef, names []string) error {
	r, err := nodeAgentReadyz(ctx, h, pod.Pod)
	if err != nil {
		return err
	}
	var problems []string
	for _, name := range names {
		raw, ok := r.Components[name]
		if !ok {
			problems = append(problems, name+": missing")
			continue
		}
		p, err := componentProblem(name, raw)
		if err != nil {
			return err
		}
		if p != "" {
			problems = append(problems, name+": "+p)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s: %s", pod.Pod, strings.Join(problems, "; "))
	}
	return nil
}

// componentProblem says what is wrong with the /readyz component name, whose
// JSON is raw, for a node with NIC slots, if anything is.
func componentProblem(name string, raw json.RawMessage) (string, error) {
	var c struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", fmt.Errorf("parse /readyz component %s: %w: %s", name, err, raw)
	}
	switch {
	case !c.OK:
		return "degraded: " + c.Reason, nil
	case strings.HasPrefix(c.Reason, "off:"):
		// Off is healthy on a node without NIC slots, but this node needs
		// these surfaces on.
		return c.Reason, nil
	case name == "rdma-source" && c.Reason != rdmaSourceNICSlots:
		return fmt.Sprintf("%q, want %q", c.Reason, rdmaSourceNICSlots), nil
	case name == pcibusComponent && c.Reason != "":
		return c.Reason, nil
	}
	return "", nil
}

// domainMoves is the node's record of the PCI domains it renders as others;
// none when the node keeps a record of none.
func domainMoves(ctx context.Context, n rdmaTopoNode) map[string]string {
	GinkgoHelper()
	if res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "test", "-e", gb300.DomainMovesFile); err != nil {
		Expect(res.ExitCode).To(Equal(1), "test -e %s on %s: %s", gb300.DomainMovesFile, n.name, res.Combined())
		return nil
	}
	res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "cat", gb300.DomainMovesFile)
	Expect(err).NotTo(HaveOccurred(), "read %s on %s: %s", gb300.DomainMovesFile, n.name, res.Combined())
	moves, err := gb300.ParseDomainMoves([]byte(res.Stdout))
	Expect(err).NotTo(HaveOccurred(), "node %s", n.name)
	return moves
}
