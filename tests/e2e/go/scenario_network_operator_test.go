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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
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
// /sys, through one Mokka value and no change to the operator.
//
// BeforeAll records what NFD gives the node while it reads only the node's own
// /sys (putting its worker back there first if an earlier run on the cluster
// left it selected), then selects the operator's NFD worker and restarts it, because a
// container gets the merged /sys only when it is created. The specs then
// assert on that state, so later placement specs (#1560) can be added here.
//
// ContinueOnFailure because the specs report independent facts about the same
// state: the label, where NFD found the NICs, and the host labels kept.
var _ = Describe("Network Operator NFD on simulated NICs", Label("network-operator"), Ordered, ContinueOnFailure, func() {
	var (
		h    *harness.Harness
		node string

		rendered    map[pciFunction]int
		hostLabels  map[string]string
		hostFeature nodeFeature
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "network-operator")
		assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())

		profiles := config.SelectedProfileNames()
		Expect(profiles).To(HaveLen(1), "the scenario checks the profile the cluster runs; set E2E_PROFILES to it")
		rendered = renderedNICFunctions(renderedNICs(ctx, h, profiles[0]))
		Expect(rendered).NotTo(BeEmpty(),
			"profile %s renders no NIC the Network Operator's rule matches; run it on a profile with NIC slots, such as gb300, with NodeNetworkSurfaces on", profiles[0])
		want, ok := nicClassFunctionsByProfile[profiles[0]]
		Expect(ok).To(BeTrue(), "no pinned NIC functions for profile %s: add them to nicClassFunctionsByProfile from its hardware capture", profiles[0])
		Expect(rendered).To(Equal(want), "NIC functions of profile %s", profiles[0])
		AddReportEntry("NIC functions Mokka renders", rendered)

		var container string
		_, node = nvmlMockPodOnWorker(ctx, h)
		workers, err := h.Cluster.Workers(ctx)
		Expect(err).NotTo(HaveOccurred(), "list Kind worker nodes")
		for _, w := range workers {
			if w.Name == node {
				container = w.Container
			}
		}
		Expect(container).NotTo(BeEmpty(), "no Kind container for node %s", node)

		installNetworkOperator(ctx, h)
		if nvmlMockSelectsNFDWorker(ctx, h) {
			By("putting the operator's NFD worker back on the node's own /sys, where an earlier run left it")
			resetNetworkOperatorNFD(ctx, h, node)
		}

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
		setHostSysPodSelectors(ctx, h, networkOperatorNFDWorkerLabels)
		waitOnNode(ctx, container, nriSysLayerReady, "the node agent never served the merged /sys")
		rolloutRestart(ctx, h, networkOperatorNamespace, networkOperatorNFDWorker)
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
})

// installNetworkOperator installs the pinned Network Operator chart at its
// defaults. It deploys NFD with the NodeFeatureRule that labels NIC nodes, and
// no NicClusterPolicy.
func installNetworkOperator(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	Expect(h.Helm.RepoAdd(ctx, networkOperatorRepo, networkOperatorRepoURL)).To(Succeed(), "add the NVIDIA Helm repo")
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            networkOperatorRelease,
		Chart:           networkOperatorChart,
		Version:         networkOperatorVersion,
		Namespace:       networkOperatorNamespace,
		CreateNamespace: true,
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install the Network Operator")
	assertions.WaitDaemonSetReady(ctx, h.Kube, networkOperatorNamespace, networkOperatorNFDWorker,
		config.ReadyTimeout(), config.PollInterval())
}

// setHostSysPodSelectors sets the pods Mokka serves the merged /sys to those
// carrying each of selectors, keeping the other values the job installed Mokka
// with.
func setHostSysPodSelectors(ctx context.Context, h *harness.Harness, selectors ...map[string]string) {
	GinkgoHelper()
	data, err := hostSysValues(selectors...)
	Expect(err).NotTo(HaveOccurred(), "encode nri.hostSys values")
	values := filepath.Join(GinkgoT().TempDir(), "host-sys.values.json")
	Expect(os.WriteFile(values, data, 0o600)).To(Succeed())
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ReuseValues: true,
		ValuesFiles: []string{values},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "set nri.hostSys.podSelectors to %v", selectors)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
}

// nvmlMockSelectsNFDWorker reports whether Mokka already serves the operator's
// NFD worker the merged /sys, as an earlier run on the same cluster leaves it.
func nvmlMockSelectsNFDWorker(ctx context.Context, h *harness.Harness) bool {
	GinkgoHelper()
	type container struct {
		Args []string `json:"args"`
	}
	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []container `json:"initContainers"`
					Containers     []container `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	Expect(h.Kube.GetJSON(ctx, &ds, "daemonset", "-n", nvmlMockNamespace, "nvml-mock")).To(Succeed(), "read the nvml-mock DaemonSet")
	pod := ds.Spec.Template.Spec
	return slices.ContainsFunc(slices.Concat(pod.InitContainers, pod.Containers), func(c container) bool {
		return hostSysArgsSelect(c.Args, networkOperatorNFDWorkerLabels)
	})
}

// resetNetworkOperatorNFD puts the operator's NFD worker back on the node's
// own /sys and waits until NFD has scanned and labelled the node from it.
// Otherwise the baseline would already hold Mokka's NICs and the PCI-scan spec
// would count them twice.
func resetNetworkOperatorNFD(ctx context.Context, h *harness.Harness, node string) {
	GinkgoHelper()
	merged := networkOperatorNodeFeature(ctx, h, node).nicFunctions()
	setHostSysPodSelectors(ctx, h)
	// A container gets or loses the merged /sys only when it is created.
	rolloutRestart(ctx, h, networkOperatorNamespace, networkOperatorNFDWorker)

	// Mokka renders NICs on this node, so the restarted worker's scan differs
	// from the one that read the merged /sys.
	var own map[pciFunction]int
	Eventually(func() (map[pciFunction]int, error) {
		nf, err := readNodeFeature(ctx, h, node)
		own = nf.nicFunctions()
		return own, err
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		ShouldNot(Equal(merged), "NFD's PCI scan of %s still holds Mokka's NICs after its worker restarted", node)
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
