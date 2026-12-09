//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/cluster"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
)

const (
	networkOperatorNamespace = "nvidia-network-operator"
	networkOperatorRelease   = "network-operator"
	networkOperatorRepo      = "nvidia"
	networkOperatorRepoURL   = "https://helm.ngc.nvidia.com/nvidia"
	networkOperatorChart     = networkOperatorRepo + "/network-operator"
	// Keep the Network Operator pinned so upstream changes are tested
	// deliberately.
	networkOperatorVersion = "26.10.0"

	// networkOperatorNFDWorker is the DaemonSet of the NFD worker the
	// Network Operator chart deploys.
	networkOperatorNFDWorker = networkOperatorRelease + "-node-feature-discovery-worker"

	// nicVendorLabel is the label the chart's NodeFeatureRule
	// nvidia-nics-rules sets on a node with an NVIDIA NIC, and the one the
	// operator's components select nodes by.
	nicVendorLabel   = nfdLabelNamespace + nicVendorFeature
	nicVendorFeature = "pci-15b3.present"

	// nfdLabelSettle is how long the node's labels must stay as they are once
	// NFD has scanned the merged /sys.
	nfdLabelSettle = 30 * time.Second

	// mofedWaitLabel is the label the operator sets on each node with
	// nicVendorLabel. With no driver container in the NicClusterPolicy it is
	// false at once, and the operator's node components select on it too.
	mofedWaitLabel = "network.nvidia.com/operator.mofed.wait"

	// sriovDevicePlugin is the DaemonSet the operator creates for the
	// NicClusterPolicy's sriovDevicePlugin.
	sriovDevicePlugin = "network-operator-sriov-device-plugin"

	// nicFreeRelease is the Mokka release on the node without NICs. It has
	// the nvml-mock release's values with a profile that has no NIC slots.
	nicFreeRelease = "nvml-mock-no-nic"
	nicFreeProfile = "a100"

	// nicRemovalTimeout bounds how long the operator's components take to
	// leave a node whose NICs are gone: one NFD scan (60 s by default) after
	// the Mokka rollout, with margin.
	nicRemovalTimeout = 2 * time.Minute

	// nicClusterPolicy deploys one node component, the SR-IOV device plugin,
	// and no driver container. Its DaemonSet selects nicVendorLabel and
	// mofedWaitLabel=false.
	nicClusterPolicy = `apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
metadata:
  name: nic-cluster-policy
spec:
  sriovDevicePlugin:
    image: sriov-network-device-plugin
    repository: nvcr.io/nvidia/mellanox
    version: network-operator-v` + networkOperatorVersion + `
    config: |
      {"resourceList":[{"resourcePrefix":"nvidia.com","resourceName":"hostdev","selectors":{"vendors":["15b3"]}}]}
`
)

// networkOperatorNFDWorkerLabels are labels the Network Operator chart already
// gives its NFD worker pods. Mokka selects the worker by them, so the chart
// runs at its defaults. The instance label keeps another NFD on the cluster,
// such as the GPU Operator's, out.
var networkOperatorNFDWorkerLabels = map[string]string{
	"app.kubernetes.io/instance": networkOperatorRelease,
	"app.kubernetes.io/name":     "node-feature-discovery",
	"role":                       "worker",
}

// nicClassFunctionsByProfile pins the functions nvidia-nics-rules matches in
// each slotted profile's default NIC configuration, so a resolver bug can't
// move the expectation with it.
var nicClassFunctionsByProfile = map[string]map[pciFunction]int{
	// Four ConnectX-8 InfiniBand functions and the BlueField-3's two
	// Ethernet functions.
	"gb300": {{Class: "0207", Device: "1023"}: 4, {Class: "0200", Device: "a2dc"}: 2},
	// Eight ConnectX-9 Ethernet functions and the BlueField-4's four, as the
	// vr-nvl72 hardware capture lists them.
	"vrnvl72": {{Class: "0200", Device: "1025"}: 8, {Class: "0200", Device: "a2df"}: 4},
}

// The NVIDIA Network Operator, installed from its released chart at its
// defaults, places its components on the nodes its own NFD labels
// feature.node.kubernetes.io/pci-15b3.present. This scenario proves that NFD
// derives that label on a simulated NIC node once Mokka serves it the merged
// /sys, through one Mokka value and no change to the operator, and that the
// operator then places its SR-IOV device plugin on that node only.
//
// The cluster needs two workers. BeforeAll keeps the nvml-mock release, which
// runs the profile under test, on one of them (the NIC node) and gives the
// other a release with the same values and a profile without NIC slots (the
// node without NICs). It restarts the operator's NFD worker on the node's own
// /sys, whatever an earlier run left, and records what NFD gives the NIC node
// from it. Then it adds the worker to both releases' pod selectors and
// restarts it, because a container gets the merged /sys only when it is
// created. Last it applies a NicClusterPolicy with the SR-IOV device plugin
// and no driver container. The specs then assert on that state; only the
// last context changes it, by dropping the NIC node's NIC slots. Cleanup
// deletes the policy, puts Mokka's selectors back, uninstalls the operator
// and waits until NFD's labels are gone from the nodes, then deletes the
// second release and puts nvml-mock back on every worker with the values it
// had before.
//
// ContinueOnFailure because the specs report independent facts about the same
// state: the label, where NFD found the NICs, the host labels kept, and where
// the operator placed its components.
var _ = Describe("Network Operator on simulated NICs", Label("network-operator"), Ordered, ContinueOnFailure, func() {
	var (
		h           *harness.Harness
		profile     string
		node        string
		nicFreeNode string

		rendered    map[pciFunction]int
		hostLabels  map[string]string
		hostFeature nodeFeature
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "network-operator")
		assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())

		profiles := config.SelectedProfileNames()
		Expect(profiles).To(HaveLen(1), "the scenario checks the profile the cluster runs; set E2E_PROFILES to it")
		profile = profiles[0]

		var container string
		workers, err := h.Cluster.Workers(ctx)
		Expect(err).NotTo(HaveOccurred(), "list Kind worker nodes")
		// The NIC node is a worker the nvml-mock release runs on; an earlier
		// run on the cluster left it on that one only.
		Eventually(func() ([]string, error) {
			nodes, err := daemonSetPodNodes(ctx, h, nvmlMockNamespace, "nvml-mock")
			return slices.DeleteFunc(nodes, func(n string) bool {
				return !slices.ContainsFunc(workers, func(w cluster.Node) bool { return w.Name == n })
			}), err
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			ShouldNot(BeEmpty(), "no nvml-mock pod on a Kind worker")
		nodes, err := daemonSetPodNodes(ctx, h, nvmlMockNamespace, "nvml-mock")
		Expect(err).NotTo(HaveOccurred())
		for _, w := range workers {
			switch {
			case container == "" && slices.Contains(nodes, w.Name):
				node, container = w.Name, w.Container
			case nicFreeNode == "":
				nicFreeNode = w.Name
			}
		}
		Expect(container).NotTo(BeEmpty(), "no Kind container for an nvml-mock worker")
		Expect(nicFreeNode).NotTo(BeEmpty(), "the scenario needs a second Kind worker for the node without NICs")
		AddReportEntry("nodes", fmt.Sprintf("NIC node %s (%s), node without NICs %s (%s)", node, profile, nicFreeNode, nicFreeProfile))

		By("giving " + nicFreeNode + " a Mokka release without NIC slots")
		values, err := h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
		Expect(err).NotTo(HaveOccurred(), "read the values of the nvml-mock release")
		// Without the worker's selector, which a run that stopped before its
		// cleanup leaves.
		originals, err := podSelectorsWithout(values, networkOperatorNFDWorkerLabels)
		Expect(err).NotTo(HaveOccurred(), "read nri.hostSys.podSelectors of the nvml-mock release")
		DeferCleanup(func(ctx SpecContext) {
			rejoinNICFreeNode(ctx, h, values, profile, nicFreeNode)
			if hostLabels == nil {
				return
			}
			// The NFD worker last scanned the NIC node without its NICs. A
			// later run puts it back on the node's own /sys by waiting for
			// its scan to change, so leave it a scan that holds them again.
			waitOnNode(ctx, container, nriSysLayerReady, "the node agent never served the merged /sys")
			rolloutRestart(ctx, h, networkOperatorNamespace, networkOperatorNFDWorker)
			waitMergedScan(ctx, h, node, addCounts(hostFeature.nicFunctions(), rendered))
		})
		splitNICFreeNode(ctx, h, values, profile, node, nicFreeNode)
		// Read after the split, which sets the profile again where a run
		// stopped during the removal specs left the NIC node on a100.
		rendered = renderedNICFunctions(renderedNICs(ctx, h, profiles[0]))
		Expect(rendered).NotTo(BeEmpty(),
			"profile %s renders no NIC the Network Operator's rule matches; run it on a profile with NIC slots, such as gb300, with NodeNetworkSurfaces on", profiles[0])
		want, ok := nicClassFunctionsByProfile[profiles[0]]
		Expect(ok).To(BeTrue(), "no pinned NIC functions for profile %s: add them to nicClassFunctionsByProfile from its hardware capture", profiles[0])
		Expect(rendered).To(Equal(want), "NIC functions of profile %s", profiles[0])
		AddReportEntry("NIC functions Mokka renders", rendered)

		DeferCleanup(func(ctx SpecContext) {
			removeNetworkOperator(ctx, h, originals)
		})

		installNetworkOperator(ctx, h)
		By("restarting the operator's NFD worker on the node's own /sys")
		resetNetworkOperatorNFD(ctx, h, node, rendered, originals, "nvml-mock", nicFreeRelease)

		By("recording what NFD gives " + node + " from the node's own /sys")
		// Mokka's feature file gives this label through NFD's local source on
		// every Mokka node, so once it is there NFD has labelled the node.
		assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
			[]string{pciVendorLabel}, nfdLabelTimeout, nfdLabelPoll)
		hostFeature = networkOperatorNodeFeature(ctx, h, node)
		hostLabels, err = readNodeLabels(ctx, h, node)
		Expect(err).NotTo(HaveOccurred(), "read the labels of %s", node)
		AddReportEntry("NFD labels from the node's own /sys", len(nfdLabels(hostLabels)))

		By("selecting the Network Operator's NFD worker for the merged /sys")
		// The same Mokka values on both nodes: only the profile differs.
		selected := withSelector(originals, networkOperatorNFDWorkerLabels)
		setHostSysPodSelectors(ctx, h, "nvml-mock", selected)
		setHostSysPodSelectors(ctx, h, nicFreeRelease, selected)
		waitOnNode(ctx, container, nriSysLayerReady, "the node agent never served the merged /sys")
		rolloutRestart(ctx, h, networkOperatorNamespace, networkOperatorNFDWorker)

		By("applying a NicClusterPolicy with the SR-IOV device plugin and no driver container")
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Kube.Delete(ctx, []byte(nicClusterPolicy))).To(Succeed(), "delete the NicClusterPolicy")
		})
		Expect(h.Kube.Apply(ctx, []byte(nicClusterPolicy))).To(Succeed(), "apply the NicClusterPolicy")
	})

	It("gives the node no pci-15b3.present from its own /sys", Label("network-operator-nfd"), func() {
		if own := hostFeature.nicFunctions(); len(own) > 0 {
			Skip(fmt.Sprintf("the node has NVIDIA NICs of its own: %v", own))
		}
		Expect(hostLabels).NotTo(HaveKey(nicVendorLabel),
			"NFD labelled %s %s before it read the merged /sys", node, nicVendorFeature)
	})

	It("labels the NIC node pci-15b3.present once Mokka selects the operator's NFD", Label("network-operator-nfd"), func(ctx SpecContext) {
		if _, ok := hostLabels[nicVendorLabel]; ok {
			// Some of GitHub's hosted runners carry a real ConnectX function,
			// on either profile's leg. There the PCI-scan spec is the one that
			// shows NFD finds Mokka's NICs.
			Skip("the node's own NIC already gives it " + nicVendorLabel)
		}
		assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
			[]string{nicVendorLabel}, nfdLabelTimeout, nfdLabelPoll)
		assertions.NodeLabelEquals(ctx, h.Kube, node, nicVendorLabel, "true")
		// NFD lists every label it owns here; a label written by anything
		// else never appears.
		assertions.NodeAnnotationListContains(ctx, h.Kube, node,
			nfdOwnedLabelsAnnotation, nicVendorFeature)
	})

	It("finds Mokka's NIC functions in its PCI scan", Label("network-operator-nfd"), func(ctx SpecContext) {
		// NFD records no PCI address, so the functions are matched by class
		// and device: the scan must hold the node's own and Mokka's.
		waitMergedScan(ctx, h, node, addCounts(hostFeature.nicFunctions(), rendered))
	})

	It("does not take pci-15b3.present from a feature file", Label("network-operator-nfd"), func(ctx SpecContext) {
		labels := networkOperatorNodeFeature(ctx, h, node).Spec.Labels
		// Mokka's feature file gives pci-10de.present here, so the object holds
		// feature-file labels and the absence below means something.
		Expect(labels).To(HaveKey(pciVendorLabel), "the NodeFeature of %s lacks the feature-file label %s", node, pciVendorLabel)
		Expect(labels).NotTo(HaveKey(nicVendorFeature), "a feature file on %s sets %s", node, nicVendorFeature)
		Expect(labels).NotTo(HaveKey(nicVendorLabel), "a feature file on %s sets %s", node, nicVendorLabel)
	})

	It("keeps every label NFD gave the node from its own /sys", Label("network-operator-nfd"), func(ctx SpecContext) {
		Expect(nfdLabels(hostLabels)).NotTo(BeEmpty(), "NFD gave %s no labels to compare", node)
		// Compare only once NFD has scanned the merged /sys, and for long
		// enough for its master to apply the scan to the node.
		waitMergedScan(ctx, h, node, addCounts(hostFeature.nicFunctions(), rendered))
		Consistently(func() ([]string, error) {
			labels, err := readNodeLabels(ctx, h, node)
			return lostLabels(hostLabels, labels), err
		}).WithContext(ctx).WithTimeout(nfdLabelSettle).WithPolling(nfdLabelPoll).
			Should(BeEmpty(), "NFD labels %s lost or changed once NFD read the merged /sys", node)
	})
	// Where the host has an NVIDIA NIC of its own, as some of GitHub's hosted
	// runners do on either profile's leg, every Kind worker gets the label from
	// its own /sys: there is no node without NICs to place around. The skip is
	// written to the job summary too, so a green job that checked no
	// placement says so, once for the specs that skip.
	var noted sync.Once
	skipWhereHostHasNIC := func() {
		if _, ok := hostLabels[nicVendorLabel]; ok {
			reason := "the node's own NIC gives every worker " + nicVendorLabel
			noted.Do(func() {
				noteInJobSummary(fmt.Sprintf("Network Operator placement not checked on %s: %s", profile, reason))
			})
			Skip(reason)
		}
	}

	// The plugin is Ready because it scans its own /sys, which Mokka does not
	// serve it, and finds no NVIDIA NIC there to advertise: these specs prove
	// where the operator places it, not that it can use the simulated NICs.
	It("runs the SR-IOV device plugin on the NIC node only", Label("network-operator-placement"), func(ctx SpecContext) {
		skipWhereHostHasNIC()
		assertions.WaitDaemonSetReady(ctx, h.Kube, networkOperatorNamespace, sriovDevicePlugin,
			config.ReadyTimeout(), config.PollInterval())
		Eventually(func() ([]string, error) {
			return daemonSetPodNodes(ctx, h, networkOperatorNamespace, sriovDevicePlugin)
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(Equal([]string{node}), "nodes running %s", sriovDevicePlugin)
		Eventually(func() (string, error) {
			return nicClusterPolicyState(ctx, h)
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(Equal("ready"), "state of the NicClusterPolicy")
	})

	It("labels the NIC node mofed.wait=false", Label("network-operator-placement"), func(ctx SpecContext) {
		assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
			[]string{mofedWaitLabel}, config.ReadyTimeout(), config.PollInterval())
		assertions.NodeLabelEquals(ctx, h.Kube, node, mofedWaitLabel, "false")
	})

	It("leaves the node without NICs unlabelled", Label("network-operator-placement"), func(ctx SpecContext) {
		skipWhereHostHasNIC()
		// The NIC node's labels show the operator has acted on NFD's scan;
		// it labels every node in one pass. The node without NICs has none in
		// its own /sys or in Mokka's, so the label is absent whichever of the
		// two its worker scanned last.
		assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
			[]string{nicVendorLabel, mofedWaitLabel}, nfdLabelTimeout, nfdLabelPoll)
		labels, err := readNodeLabels(ctx, h, nicFreeNode)
		Expect(err).NotTo(HaveOccurred(), "read the labels of %s", nicFreeNode)
		Expect(labels).NotTo(HaveKey(nicVendorLabel), "the node without NICs %s", nicFreeNode)
		Expect(labels).NotTo(HaveKey(mofedWaitLabel), "the node without NICs %s", nicFreeNode)
	})

	// Kept last: it changes the state every spec above reads. NFD's worker is
	// not restarted, as a worker that restarts while its node has no NIC
	// slots does not see NICs added later until it restarts again.
	Context("once the NIC node's Mokka release drops its NIC slots", Label("network-operator-placement"), Ordered, func() {
		var (
			nfdPod         daemonPod
			upgradeStarted time.Time
		)

		BeforeAll(func(ctx SpecContext) {
			skipWhereHostHasNIC()
			// Without this the specs below would pass on a node that never
			// had the label or the plugin.
			assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
				[]string{nicVendorLabel, mofedWaitLabel}, nfdLabelTimeout, nfdLabelPoll)
			Eventually(func() ([]string, error) {
				return daemonSetPodNodes(ctx, h, networkOperatorNamespace, sriovDevicePlugin)
			}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
				Should(ContainElement(node), "nodes running %s", sriovDevicePlugin)
			nfdPod = nfdWorkerOn(ctx, h, node)

			By("switching " + node + " to " + nicFreeProfile + ", a profile without NIC slots")
			upgradeStarted = time.Now()
			setNVMLMockProfile(ctx, h, nicFreeProfile)
		})

		It("clears pci-15b3.present and mofed.wait within two minutes", func(ctx SpecContext) {
			Eventually(func() (map[string]string, error) {
				return readNodeLabels(ctx, h, node)
			}).WithContext(ctx).WithTimeout(nicRemovalTimeout).WithPolling(nfdLabelPoll).
				Should(And(Not(HaveKey(nicVendorLabel)), Not(HaveKey(mofedWaitLabel))),
					"labels of %s after its NIC slots went", node)
			AddReportEntry("labels gone after the Mokka upgrade started", time.Since(upgradeStarted).Round(time.Second).String())
		})

		It("removes the SR-IOV device plugin from the node", func(ctx SpecContext) {
			Eventually(func() ([]string, error) {
				return daemonSetPodNodes(ctx, h, networkOperatorNamespace, sriovDevicePlugin)
			}).WithContext(ctx).WithTimeout(nicRemovalTimeout).WithPolling(nfdLabelPoll).
				ShouldNot(ContainElement(node), "nodes running %s", sriovDevicePlugin)
		})

		It("needs no restart of the operator's NFD worker", func(ctx SpecContext) {
			Expect(nfdWorkerOn(ctx, h, node)).To(Equal(nfdPod), "the NFD worker on %s", node)
		})
	})
})

// installNetworkOperator installs the pinned Network Operator chart at its
// defaults but one. It deploys NFD with the NodeFeatureRule that labels NIC
// nodes, and no NicClusterPolicy. The chart turns NFD's post-delete cleanup
// off; with it on, uninstalling the operator removes NFD's labels from the
// nodes, so a later scenario starts without them.
func installNetworkOperator(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	Expect(h.Helm.RepoAdd(ctx, networkOperatorRepo, networkOperatorRepoURL)).To(Succeed(), "add the NVIDIA Helm repo")
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            networkOperatorRelease,
		Chart:           networkOperatorChart,
		Version:         networkOperatorVersion,
		Namespace:       networkOperatorNamespace,
		CreateNamespace: true,
		Set:             map[string]string{"node-feature-discovery.postDeleteCleanup": "true"},
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install the Network Operator")
	assertions.WaitDaemonSetReady(ctx, h.Kube, networkOperatorNamespace, networkOperatorNFDWorker,
		config.ReadyTimeout(), config.PollInterval())
}

// setHostSysPodSelectors sets a Mokka release's nri.hostSys.podSelectors to
// sels, keeping its other values. The chart names the DaemonSet after the
// release. It runs in cleanups too, so it makes its own temporary directory.
func setHostSysPodSelectors(ctx context.Context, h *harness.Harness, release string, sels []labelSelector) {
	GinkgoHelper()
	data, err := hostSysValues(sels)
	Expect(err).NotTo(HaveOccurred(), "encode nri.hostSys values")
	dir, err := os.MkdirTemp("", "nvml-mock-host-sys-")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = os.RemoveAll(dir) }()
	values := filepath.Join(dir, "host-sys.values.json")
	Expect(os.WriteFile(values, data, 0o600)).To(Succeed())
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        release,
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ReuseValues: true,
		ValuesFiles: []string{values},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "set nri.hostSys.podSelectors of %s to %s", release, data)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, release, config.ReadyTimeout(), config.PollInterval())
}

// splitNICFreeNode keeps the nvml-mock release on nicNode and gives
// nicFreeNode its own release, nicFreeRelease, with the same values and a
// profile without NIC slots. values are nvml-mock's values before the split.
// rejoinNICFreeNode undoes it, so a Tilt rollout that drops the pin can't put
// two node agents on nicFreeNode.
func splitNICFreeNode(ctx context.Context, h *harness.Harness, values []byte, profile, nicNode, nicFreeNode string) {
	GinkgoHelper()
	valuesFile := filepath.Join(GinkgoT().TempDir(), "nvml-mock.values.yaml")
	Expect(os.WriteFile(valuesFile, values, 0o600)).To(Succeed())

	// helm --set reads '.' as a path separator; the escape keeps the label
	// key in one piece.
	hostname := "nodeSelector." + strings.ReplaceAll(hostnameKey, ".", `\.`)
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ReuseValues: true,
		Set:         map[string]string{hostname: nicNode, "gpu.profile": profile},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "keep the nvml-mock release on %s", nicNode)
	// Another release's node agent may take the node only once this one has
	// torn down what it set up there.
	Eventually(func() ([]string, error) {
		return daemonSetPodNodes(ctx, h, nvmlMockNamespace, "nvml-mock")
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(ContainElement(nicFreeNode), "nvml-mock pods left on %s", nicFreeNode)

	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        nicFreeRelease,
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ValuesFiles: []string{valuesFile},
		Set: map[string]string{
			"gpu.profile": nicFreeProfile,
			hostname:      nicFreeNode,
			// The nvml-mock release owns the fake GPU operator's profile
			// ConfigMaps and, where Tilt enabled it, the control plane:
			// Helm won't let a second release adopt either.
			"integrations.fakeGpuOperator.enabled": "false",
			"controlPlane.enabled":                 "false",
		},
		Wait:    true,
		Timeout: config.HelmTimeout(),
	})).To(Succeed(), "install %s on %s", nicFreeRelease, nicFreeNode)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nicFreeRelease, config.ReadyTimeout(), config.PollInterval())
}

// rejoinNICFreeNode undoes splitNICFreeNode: it removes nicFreeRelease, waits
// until its node agent has left nicFreeNode, and upgrades nvml-mock with the
// values it had before the split, the profile under test and the selection
// of the operator's NFD worker, which a later run puts back itself.
func rejoinNICFreeNode(ctx context.Context, h *harness.Harness, values []byte, profile, nicFreeNode string) {
	GinkgoHelper()
	if err := h.Helm.Uninstall(ctx, nicFreeRelease, nvmlMockNamespace); err != nil {
		Expect(err.Error()).To(ContainSubstring("not found"), "uninstall %s", nicFreeRelease)
	}
	Eventually(func() ([]string, error) {
		return daemonSetPodNodes(ctx, h, nvmlMockNamespace, nicFreeRelease)
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "%s pods left on %s", nicFreeRelease, nicFreeNode)

	// Not GinkgoT().TempDir(): it registers a cleanup, which a cleanup can't.
	dir, err := os.MkdirTemp("", "nvml-mock-rejoin-")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = os.RemoveAll(dir) }()
	values, err = unpinned(values)
	Expect(err).NotTo(HaveOccurred(), "drop the hostname pin from the values of the nvml-mock release")
	valuesFile := filepath.Join(dir, "nvml-mock.values.yaml")
	Expect(os.WriteFile(valuesFile, values, 0o600)).To(Succeed())
	hostSys, err := hostSysValues(withSelector(nil, networkOperatorNFDWorkerLabels))
	Expect(err).NotTo(HaveOccurred(), "encode nri.hostSys values")
	hostSysFile := filepath.Join(dir, "host-sys.values.json")
	Expect(os.WriteFile(hostSysFile, hostSys, 0o600)).To(Succeed())
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ValuesFiles: []string{valuesFile, hostSysFile},
		Set:         map[string]string{"gpu.profile": profile},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "put the nvml-mock release back on every worker")
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
}

// setNVMLMockProfile switches the nvml-mock release to profile, keeping its
// other values.
func setNVMLMockProfile(ctx context.Context, h *harness.Harness, profile string) {
	GinkgoHelper()
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ReuseValues: true,
		Set:         map[string]string{"gpu.profile": profile},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "switch the nvml-mock release to %s", profile)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
}

// daemonSetPodNodes lists, sorted, the nodes that run a pod of the DaemonSet
// ds, terminating pods included.
func daemonSetPodNodes(ctx context.Context, h *harness.Harness, ns, ds string) ([]string, error) {
	var pods podList
	if err := h.Kube.GetJSON(ctx, &pods, "pods", "-n", ns); err != nil {
		return nil, err
	}
	return podNodes(pods.ofDaemonSet(ds)), nil
}

// nfdWorkerOn returns the operator's NFD worker pod on node.
func nfdWorkerOn(ctx context.Context, h *harness.Harness, node string) daemonPod {
	GinkgoHelper()
	var pods podList
	Expect(h.Kube.GetJSON(ctx, &pods, "pods", "-n", networkOperatorNamespace)).To(Succeed(),
		"list the pods in %s", networkOperatorNamespace)
	for _, p := range pods.ofDaemonSet(networkOperatorNFDWorker) {
		if p.Node == node {
			return p
		}
	}
	Fail(fmt.Sprintf("no %s pod on %s", networkOperatorNFDWorker, node))
	return daemonPod{}
}

// nicClusterPolicyState returns the state the operator reports for the
// NicClusterPolicy.
func nicClusterPolicyState(ctx context.Context, h *harness.Harness) (string, error) {
	var ncp struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	err := h.Kube.GetJSON(ctx, &ncp, "nicclusterpolicies.mellanox.com", "nic-cluster-policy")
	return ncp.Status.State, err
}

// resetNetworkOperatorNFD sets the pod selectors of the Mokka releases to
// originals, which don't select the operator's NFD worker, restarts the worker and waits until
// NFD has scanned and labelled the node from its own /sys. Otherwise the
// baseline would already hold Mokka's NICs and the PCI-scan spec would count
// them twice. A worker keeps the /sys it was created with, so it is
// restarted whatever Mokka's selectors said before.
func resetNetworkOperatorNFD(ctx context.Context, h *harness.Harness, node string, rendered map[pciFunction]int, originals []labelSelector, releases ...string) {
	GinkgoHelper()
	for _, release := range releases {
		setHostSysPodSelectors(ctx, h, release, originals)
	}
	// A container gets or loses the merged /sys only when it is created.
	rolloutRestart(ctx, h, networkOperatorNamespace, networkOperatorNFDWorker)

	var own map[pciFunction]int
	Eventually(func() (bool, error) {
		nf, err := readNodeFeature(ctx, h, node)
		own = nf.nicFunctions()
		return holdsAll(own, rendered), err
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(BeFalse(), "NFD's PCI scan of %s still holds Mokka's NICs after its worker restarted", node)
	if len(own) > 0 {
		return
	}
	// NFD's master drops the rule's label once the scan has no NVIDIA NIC.
	Eventually(func() (bool, error) {
		_, ok, err := h.Kube.NodeLabel(ctx, node, nicVendorLabel)
		return ok, err
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(BeFalse(), "%s kept %s after NFD's scan lost Mokka's NICs", node, nicVendorLabel)
}

// removeNetworkOperator undoes the operator's part of the scenario: it sets
// the nvml-mock release's pod selectors back to originals, uninstalls the operator, whose NFD then prunes its
// labels, removes the label the operator sets itself and the namespace, and
// waits until no node has a label NFD gave it.
func removeNetworkOperator(ctx context.Context, h *harness.Harness, originals []labelSelector) {
	GinkgoHelper()
	setHostSysPodSelectors(ctx, h, "nvml-mock", originals)
	if err := h.Helm.Uninstall(ctx, networkOperatorRelease, networkOperatorNamespace); err != nil {
		Expect(err.Error()).To(ContainSubstring("not found"), "uninstall the Network Operator")
	}
	_, err := h.Kube.KubectlCombined(ctx, "label", "nodes", "--all", mofedWaitLabel+"-")
	Expect(err).NotTo(HaveOccurred(), "remove %s from the nodes", mofedWaitLabel)
	_, err = h.Kube.KubectlCombined(ctx, "delete", "namespace", networkOperatorNamespace, "--ignore-not-found", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred(), "delete the %s namespace", networkOperatorNamespace)
	Eventually(func() ([]string, error) {
		return nodesLabelled(ctx, h, nicVendorLabel, pciVendorLabel)
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(BeEmpty(), "nodes that kept %s or %s after the Network Operator and its NFD were removed", nicVendorLabel, pciVendorLabel)
}

// nodesLabelled lists the nodes carrying any of keys, each as node:key.
func nodesLabelled(ctx context.Context, h *harness.Harness, keys ...string) ([]string, error) {
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := h.Kube.GetJSON(ctx, &nodes, "nodes"); err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes.Items {
		for _, k := range keys {
			if _, ok := n.Metadata.Labels[k]; ok {
				out = append(out, n.Metadata.Name+":"+k)
			}
		}
	}
	return out, nil
}

// networkOperatorNodeFeature reads the NodeFeature the operator's NFD worker
// publishes for node. The worker names it after the node.
func networkOperatorNodeFeature(ctx context.Context, h *harness.Harness, node string) nodeFeature {
	GinkgoHelper()
	var nf nodeFeature
	Eventually(func() (err error) {
		nf, err = readNodeFeature(ctx, h, node)
		return err
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(Succeed(), "read the NodeFeature of %s", node)
	return nf
}

// waitMergedScan waits until NFD's PCI scan of node holds want: the node's own
// NIC functions and the ones Mokka renders.
func waitMergedScan(ctx context.Context, h *harness.Harness, node string, want map[pciFunction]int) {
	GinkgoHelper()
	Eventually(func() (map[pciFunction]int, error) {
		nf, err := readNodeFeature(ctx, h, node)
		return nf.nicFunctions(), err
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(Equal(want), "vendor %s functions of classes %v in the pci.device feature of %s", nicVendor, nicClasses, node)
}

func readNodeFeature(ctx context.Context, h *harness.Harness, node string) (nodeFeature, error) {
	var nf nodeFeature
	err := h.Kube.GetJSON(ctx, &nf, "nodefeatures.nfd.k8s-sigs.io", node, "-n", networkOperatorNamespace)
	return nf, err
}

// readNodeLabels reads the whole label map, so the scenario can compare what
// NFD gave the node before and after the merged /sys.
func readNodeLabels(ctx context.Context, h *harness.Harness, node string) (map[string]string, error) {
	var obj struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	err := h.Kube.GetJSON(ctx, &obj, "node", node)
	return obj.Metadata.Labels, err
}

// noteInJobSummary adds a line to the GitHub Actions job summary when the
// suite runs in a workflow step, and to the spec's output in any case.
func noteInJobSummary(line string) {
	GinkgoWriter.Println(line)
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		GinkgoWriter.Printf("can't write the job summary: %v\n", err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := fmt.Fprintf(f, "> [!WARNING]\n> %s\n\n", line); err != nil {
		GinkgoWriter.Printf("can't write the job summary: %v\n", err)
	}
}
