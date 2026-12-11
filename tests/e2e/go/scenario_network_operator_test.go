//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

	// mofedWaitLabel is the label the operator sets on each node with
	// nicVendorLabel. With no driver container in the NicClusterPolicy it is
	// false at once, and the operator's node components select on it too.
	mofedWaitLabel = "network.nvidia.com/operator.mofed.wait"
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
// BeforeAll restarts the operator's NFD worker on the node's own /sys,
// whatever an earlier run left, and records what NFD gives the node from it.
// Then it adds the worker to Mokka's pod selectors and restarts it, because a
// container gets the merged /sys only when it is created. The specs then
// assert on that state, so later placement specs (#1560) can be added here.
// Cleanup puts Mokka's selectors back as they were, uninstalls the operator
// and waits until NFD's labels are gone from the nodes.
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

		values, err := h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
		Expect(err).NotTo(HaveOccurred(), "read the values of the nvml-mock release")
		// Without the worker's selector, which a run that stopped before its
		// cleanup leaves.
		originals, err := podSelectorsWithout(values, networkOperatorNFDWorkerLabels)
		Expect(err).NotTo(HaveOccurred(), "read nri.hostSys.podSelectors of the nvml-mock release")
		DeferCleanup(func(ctx SpecContext) {
			removeNetworkOperator(ctx, h, originals)
		})

		installNetworkOperator(ctx, h)
		By("restarting the operator's NFD worker on the node's own /sys")
		resetNetworkOperatorNFD(ctx, h, node, rendered, originals)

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
		setHostSysPodSelectors(ctx, h, withSelector(originals, networkOperatorNFDWorkerLabels))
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

// setHostSysPodSelectors sets the nvml-mock release's
// nri.hostSys.podSelectors to sels, keeping its other values. It runs in
// cleanups too, so it makes its own temporary directory.
func setHostSysPodSelectors(ctx context.Context, h *harness.Harness, sels []labelSelector) {
	GinkgoHelper()
	data, err := hostSysValues(sels)
	Expect(err).NotTo(HaveOccurred(), "encode nri.hostSys values")
	dir, err := os.MkdirTemp("", "nvml-mock-host-sys-")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = os.RemoveAll(dir) }()
	values := filepath.Join(dir, "host-sys.values.json")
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
	})).To(Succeed(), "set nri.hostSys.podSelectors to %s", data)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
}

// resetNetworkOperatorNFD sets Mokka's pod selectors to originals, which
// don't select the operator's NFD worker, restarts the worker and waits until
// NFD has scanned and labelled the node from its own /sys. Otherwise the
// baseline would already hold Mokka's NICs and the PCI-scan spec would count
// them twice. A worker keeps the /sys it was created with, so it is
// restarted whatever Mokka's selectors said before.
func resetNetworkOperatorNFD(ctx context.Context, h *harness.Harness, node string, rendered map[pciFunction]int, originals []labelSelector) {
	GinkgoHelper()
	setHostSysPodSelectors(ctx, h, originals)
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

// removeNetworkOperator undoes the scenario: it sets Mokka's pod selectors
// back to originals, uninstalls the operator, whose NFD then prunes its
// labels, removes the label the operator sets itself and the namespace, and
// waits until no node has a label NFD gave it.
func removeNetworkOperator(ctx context.Context, h *harness.Harness, originals []labelSelector) {
	GinkgoHelper()
	setHostSysPodSelectors(ctx, h, originals)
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
