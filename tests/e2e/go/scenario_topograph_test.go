//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/topograph"
)

const (
	topographNamespace = "topograph"
	topographRelease   = "topograph"
	// A refresh this short keeps the port-down spec within a minute; the
	// broker accepts any positive duration.
	topographRefresh = 15 * time.Second
	// Covers the broker's first record, and a port coming back: its neighbor
	// returns with the agent's next LLDP frame (every 30 s), then the broker's
	// next refresh publishes it.
	topographTimeout = 3 * time.Minute

	// The NIC configuration the GB300 pairing table holds for.
	topographNICConfiguration = "eth-multiplane"

	// Node paths the M1 surfaces publish (MEP-0014, M1 design): the live
	// ports the netdev simulator writes under the node agent's host path, and
	// the socket of the node's lldpd.
	livePortsFile = "/var/lib/nvml-mock/network/ports"
	lldpdSocket   = "/run/nvml-mock/lldpd/lldpd.socket"

	// The file Topograph trips over when the bonding module is loaded.
	bondingMasters = "/sys/class/net/bonding_masters"
)

// nicSurfaceComponents are the node agent's /readyz components for the
// surfaces Topograph reads. Each reports whether its surface degraded without
// failing the probe, so the e2e checks them by name before anything else.
var nicSurfaceComponents = []string{"pci-domains", "rdma-source", "netdev", "lldp", "sys-overlay", "procfs-hook"}

// rdmaSourceNICSlots is what rdma-source reports on a node whose RDMA devices
// come from its NIC slots rather than the legacy infiniband block.
const rdmaSourceNICSlots = "nic-slots"

// topographNode is a simulated node the scenario checks.
type topographNode struct {
	name      string
	container string
	agent     kube.PodRef
}

// Unmodified Topograph, pinned in tests/e2e/topograph.lock.json, publishes the
// GPU-to-NIC mapping of a gb300 node whose ConnectX-8 NICs run on Ethernet:
// each scale-out NIC with the GPU the GB300 tray pairs it with, crosswise, and
// the switch it is cabled to; no front-end NIC; and a NIC whose port goes down
// leaves at the next refresh (#1455).
//
// Ordered: each spec needs the one before it, and the first two stop the run
// with the reason when the node can't serve Topograph at all.
var _ = Describe("Topograph GPU-to-NIC mapping on gb300 Ethernet", Label("topograph"), Ordered, func() {
	var (
		h     *harness.Harness
		lock  topograph.Lock
		nodes []topographNode
		// installed and failed decide the cleanup: a run that fails leaves
		// Topograph installed for its diagnostics.
		installed, failed bool
	)

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			failed = true
		}
	})

	BeforeAll(func(ctx SpecContext) {
		Expect(config.SelectedProfileNames()).To(Equal([]string{"gb300"}),
			"the pairing table is GB300's; run with E2E_PROFILES=gb300")
		var err error
		lock, err = topograph.LoadLock(filepath.Join(repoRoot(), "tests", "e2e", "topograph.lock.json"))
		Expect(err).NotTo(HaveOccurred())
		h = setupCluster(ctx, "topograph")
		nodes = simulatedNodes(ctx, h)
		// Registered here, it runs after every spec: a broker left on a
		// reused cluster would keep failing its refreshes in later runs.
		DeferCleanup(func(ctx SpecContext) {
			switch {
			case !installed:
			case failed:
				GinkgoWriter.Printf("leaving Topograph installed in namespace %s for diagnostics\n", topographNamespace)
			default:
				uninstallTopograph(ctx, h, lock)
			}
		})
	})

	It("finds no class/net/bonding_masters on the nodes", func(ctx SpecContext) {
		for _, n := range nodes {
			res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "test", "-e", bondingMasters)
			if err == nil {
				Fail(fmt.Sprintf("node %s has %s, so the bonding module is loaded on this host. "+
					"Topograph %s fails every refresh on it: it reads class/net/<entry>/device/subsystem, "+
					"which a regular file answers with ENOTDIR. This is a Topograph gap, not a Mokka one, "+
					"and the e2e doesn't hide the file: run on a host without the bonding module until "+
					"Topograph skips entries that aren't directories.", n.name, bondingMasters, lock.Commit[:12]))
			}
			Expect(res.ExitCode).To(Equal(1), "test -e %s on %s: %s", bondingMasters, n.name, res.Combined())
		}
	})

	It("reports every NIC surface up in the node agent's /readyz", func(ctx SpecContext) {
		for _, n := range nodes {
			Eventually(func() error { return nicSurfacesUp(ctx, h, n.agent) }).WithContext(ctx).
				WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
				Should(Succeed(), "node %s", n.name)
		}
	})

	It("runs lldpd at the release Topograph's lldpcli speaks", func(ctx SpecContext) {
		for _, n := range nodes {
			agent := n.agent
			agent.Container = nodeAgentContainer
			res, err := h.Kube.ExecQuiet(ctx, agent, "lldpd", "-v")
			Expect(err).NotTo(HaveOccurred(), "lldpd -v on %s: %s", n.name, res.Combined())
			Expect(strings.TrimSpace(res.Stdout)).To(Equal(lock.API.LLDPDRelease),
				"lldpcli %s reports no neighbors, and exits 0, against another lldpd release", lock.API.LLDPDRelease)
		}
	})

	It("installs the pinned Topograph once Mokka is ready", func(ctx SpecContext) {
		installed = true
		installTopograph(ctx, h, lock, socketGroup(ctx, nodes[0]))
	})

	It("publishes each scale-out NIC with the GPU the GB300 capture pairs it with, and its switch", func(ctx SpecContext) {
		for _, n := range nodes {
			expected := expectedNode(ctx, h, n)
			Eventually(func() ([]string, error) {
				return publishedProblems(ctx, h, lock, expected, nil)
			}).WithContext(ctx).WithTimeout(topographTimeout).WithPolling(config.PollInterval()).
				Should(BeEmpty(), "NodeNICTopology of %s", n.name)
		}
	})

	It("drops a NIC whose port goes down at the next refresh, and publishes it again once it is up", func(ctx SpecContext) {
		n := nodes[0]
		expected := expectedNode(ctx, h, n)
		i := slices.IndexFunc(expected.Ports, topograph.Port.ScaleOut)
		Expect(i).NotTo(Equal(-1), "%s has no scale-out port", n.name)
		port := expected.Ports[i].Interface

		By("setting " + port + " down on " + n.name)
		setLink(ctx, n, port, "down")
		DeferCleanup(func(ctx SpecContext) { setLink(ctx, n, port, "up") })
		Eventually(func() ([]string, error) {
			return publishedProblems(ctx, h, lock, expected, map[string]bool{port: true})
		}).WithContext(ctx).WithTimeout(topographTimeout).WithPolling(config.PollInterval()).
			Should(BeEmpty(), "%s down on %s", port, n.name)

		By("setting " + port + " up again")
		setLink(ctx, n, port, "up")
		Eventually(func() ([]string, error) {
			return publishedProblems(ctx, h, lock, expected, nil)
		}).WithContext(ctx).WithTimeout(topographTimeout).WithPolling(config.PollInterval()).
			Should(BeEmpty(), "%s up on %s", port, n.name)
	})
})

// simulatedNodes pairs each simulated GPU node with its nvml-mock pod, whose
// node agent answers /readyz and runs the lldpd the broker reads.
func simulatedNodes(ctx context.Context, h *harness.Harness) []topographNode {
	GinkgoHelper()
	sgpu := sgpuNodes(ctx, h)
	nodes := make([]topographNode, 0, len(sgpu))
	for _, n := range sgpu {
		nodes = append(nodes, topographNode{name: n.Name, container: n.Container, agent: nvmlPodOnNode(ctx, h, n.Name)})
	}
	return nodes
}

// nicSurfacesUp checks the node agent's /readyz on pod for every NIC surface
// component, and that the node takes its RDMA devices from its NIC slots.
func nicSurfacesUp(ctx context.Context, h *harness.Harness, pod kube.PodRef) error {
	r, err := nodeAgentReadyz(ctx, h, pod.Pod)
	if err != nil {
		return err
	}
	var problems []string
	for _, name := range nicSurfaceComponents {
		raw, ok := r.Components[name]
		if !ok {
			problems = append(problems, name+": missing")
			continue
		}
		var c struct {
			OK     bool   `json:"ok"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("parse /readyz component %s: %w: %s", name, err, raw)
		}
		switch {
		case !c.OK:
			problems = append(problems, fmt.Sprintf("%s: degraded: %s", name, c.Reason))
		case strings.HasPrefix(c.Reason, "off:"):
			// Off is healthy on a node without NIC slots, but Topograph
			// needs every surface on this one.
			problems = append(problems, fmt.Sprintf("%s: %s", name, c.Reason))
		case name == "rdma-source" && c.Reason != rdmaSourceNICSlots:
			problems = append(problems, fmt.Sprintf("%s: %q, want %q", name, c.Reason, rdmaSourceNICSlots))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s: %s", pod.Pod, strings.Join(problems, "; "))
	}
	return nil
}

// socketGroup is the group that owns the node lldpd's socket, which the
// broker joins to read it.
func socketGroup(ctx context.Context, n topographNode) int {
	GinkgoHelper()
	res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "stat", "-c", "%g", lldpdSocket)
	Expect(err).NotTo(HaveOccurred(), "stat %s on %s: %s", lldpdSocket, n.name, res.Combined())
	gid, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	Expect(err).NotTo(HaveOccurred(), "group of %s: %q", lldpdSocket, res.Stdout)
	Expect(gid).NotTo(BeZero(), "the broker must not join group 0 to read %s", lldpdSocket)
	return gid
}

// installTopograph installs the pinned chart with only the nic-topology addon
// configured: the broker on every simulated node, reading the node lldpd's
// socket, in a namespace that admits its hostPath volumes.
func installTopograph(ctx context.Context, h *harness.Harness, lock topograph.Lock, gid int) {
	GinkgoHelper()
	image, chart := config.TopographImage(), config.TopographChart()
	Expect(image).NotTo(BeEmpty(), "E2E_TOPOGRAPH_IMAGE is unset; build it with make topograph-image")
	Expect(chart).NotTo(BeEmpty(), "E2E_TOPOGRAPH_CHART is unset; make topograph-image unpacks it")
	repo, tag := splitImage(image)

	// The broker mounts hostPath volumes, which Pod Security "baseline"
	// rejects.
	Expect(h.Kube.Apply(ctx, []byte(`apiVersion: v1
kind: Namespace
metadata:
  name: `+topographNamespace+`
  labels:
    pod-security.kubernetes.io/enforce: privileged
`))).To(Succeed())

	values := map[string]any{
		"image": map[string]any{"repository": repo, "tag": tag, "pullPolicy": "Never"},
		"nodeDataBroker": map[string]any{
			"nodeSelector":       map[string]string{sgpuNodeLabel: sgpuNodeLabelValue},
			"podSecurityContext": map[string]any{"supplementalGroups": []int{gid}},
		},
	}
	topograph.MergeValues(values, lock.API.AddonValues(map[string]any{
		"enabled":         true,
		"refreshInterval": topographRefresh.String(),
		"switchSource": map[string]any{
			"name":     "host-lldp",
			"hostLLDP": map[string]any{"socket": lldpdSocket},
		},
	}))
	data, err := yaml.Marshal(values)
	Expect(err).NotTo(HaveOccurred())
	path := filepath.Join(GinkgoT().TempDir(), "topograph-values.yaml")
	Expect(os.WriteFile(path, data, 0o600)).To(Succeed())

	By(fmt.Sprintf("helm upgrade --install topograph %s (%s)", lock.Commit[:12], image))
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        topographRelease,
		Chart:       chart,
		Namespace:   topographNamespace,
		ValuesFiles: []string{path},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "install Topograph")
}

// uninstallTopograph removes the release, its namespace and the addon's CRD,
// which the chart may leave behind.
func uninstallTopograph(ctx context.Context, h *harness.Harness, lock topograph.Lock) {
	GinkgoHelper()
	Expect(h.Helm.Uninstall(ctx, topographRelease, topographNamespace)).To(Succeed(), "uninstall Topograph")
	for _, obj := range [][]string{{"namespace", topographNamespace}, {"crd", lock.API.CRDName()}} {
		out, err := h.Kube.KubectlCombined(ctx, "delete", obj[0], obj[1], "--ignore-not-found", "--wait")
		Expect(err).NotTo(HaveOccurred(), "delete %s %s: %s", obj[0], obj[1], out)
	}
}

// domainMoves is the node's record of the PCI domains it renders as others;
// none when the node keeps a record of none.
func domainMoves(ctx context.Context, n topographNode) map[string]string {
	GinkgoHelper()
	if res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "test", "-e", topograph.DomainMovesFile); err != nil {
		Expect(res.ExitCode).To(Equal(1), "test -e %s on %s: %s", topograph.DomainMovesFile, n.name, res.Combined())
		return nil
	}
	res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "cat", topograph.DomainMovesFile)
	Expect(err).NotTo(HaveOccurred(), "read %s on %s: %s", topograph.DomainMovesFile, n.name, res.Combined())
	moves, err := topograph.ParseDomainMoves([]byte(res.Stdout))
	Expect(err).NotTo(HaveOccurred(), "node %s", n.name)
	return moves
}

// expectedNode is what node n should publish, from Mokka's state rather than
// from Topograph: its live ports, the NIC slot of each, from the NIC state
// the node agent resolves, and its GPUs by the index that state gives them.
func expectedNode(ctx context.Context, h *harness.Harness, n topographNode) topograph.Node {
	GinkgoHelper()
	uid, err := h.Kube.KubectlCombined(ctx, "get", "node", n.name, "-o", "jsonpath={.metadata.uid}")
	Expect(err).NotTo(HaveOccurred(), "uid of node %s: %s", n.name, uid)

	res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "cat", livePortsFile)
	Expect(err).NotTo(HaveOccurred(), "read %s on %s: %s", livePortsFile, n.name, res.Combined())
	ports, err := topograph.ParsePorts(res.Stdout)
	Expect(err).NotTo(HaveOccurred(), "parse %s on %s", livePortsFile, n.name)

	document, err := h.Kube.ConfigMapData(ctx, nvmlMockNamespace, "nvml-mock-config", "config.yaml")
	Expect(err).NotTo(HaveOccurred(), "read the nvml-mock config")
	nics, err := source.ResolveNICs([]byte(document), n.name)
	Expect(err).NotTo(HaveOccurred(), "resolve the NIC state of %s", n.name)
	for _, inst := range nics.Instances {
		if _, paired := topograph.GB300EthernetPairs[inst.Slot]; paired {
			Expect(inst.Configuration).To(Equal(topographNICConfiguration),
				"slot %s: the pairing table holds for %s; install nvml-mock with tests/e2e/ci/nvml-mock-topograph.values.yaml",
				inst.Slot, topographNICConfiguration)
		}
	}
	slots := make(map[string]string, len(nics.Netdevs))
	for _, d := range nics.Netdevs {
		slots[strings.ToLower(d.Address)] = d.Slot
	}
	// The resolved state holds the declared GPU addresses; Topograph reads
	// them after the agent moves any domain the host uses.
	moves := domainMoves(ctx, n)
	gpus := make(map[string]int, len(nics.GPUs))
	for _, g := range nics.GPUs {
		gpus[topograph.MoveDomain(g.Address, moves)] = int(g.Index)
	}
	Expect(gpus).NotTo(BeEmpty(), "the resolved NIC state of %s has no GPU", n.name)

	return topograph.Node{
		Name:  n.name,
		UID:   strings.TrimSpace(uid),
		Ports: ports,
		Slots: slots,
		GPUs:  gpus,
	}
}

// publishedProblems compares the NodeNICTopology published for n with what
// it should hold, ports in down excluded; an error means none is published.
func publishedProblems(ctx context.Context, h *harness.Harness, lock topograph.Lock, n topograph.Node,
	down map[string]bool) ([]string, error) {
	var list struct {
		Items []topograph.NodeNICTopology `json:"items"`
	}
	if err := h.Kube.GetJSON(ctx, &list, lock.API.QualifiedResource(), "-n", topographNamespace,
		"-l", lock.API.PluginLabel); err != nil {
		return nil, err
	}
	for _, t := range list.Items {
		if t.Spec.NodeRef.Name == n.Name {
			return n.Problems(t, topograph.GB300EthernetPairs, down), nil
		}
	}
	return nil, errors.New("no " + lock.API.Kind + " for node " + n.Name + " yet")
}

// setLink acts on the node end of a port because that is the end Topograph's
// broker reads; the far end, inside the node agent, is left alone.
func setLink(ctx context.Context, n topographNode, ifname, state string) {
	GinkgoHelper()
	res, err := runner.RunQuiet(ctx, "docker", "exec", n.container, "ip", "link", "set", ifname, state)
	Expect(err).NotTo(HaveOccurred(), "ip link set %s %s on %s: %s", ifname, state, n.name, res.Combined())
}
