//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/internal/nfd"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
)

const (
	nfdNamespace = "node-feature-discovery"
	nfdRelease   = "nfd"
	// The OCI chart on registry.k8s.io, not the github.io Helm repo: that
	// repo's index points at GitHub release downloads, which failed every NFD
	// e2e run during a GitHub outage.
	nfdChart = "oci://registry.k8s.io/nfd/charts/node-feature-discovery"
	// Keep NFD pinned so upstream changes are tested deliberately.
	nfdVersion = "0.19.0"

	// The label under test. NFD's local source turns a features.d line
	// "pci-10de.present=true" into exactly this key.
	pciVendorLabel = "feature.node.kubernetes.io/pci-10de.present"

	// NFD records every label it owns in this annotation, as a comma-separated
	// list of label names WITHOUT the feature.node.kubernetes.io/ prefix (its
	// default namespace). A label written by anything else never appears here,
	// which makes this the direct ownership discriminator rather than an
	// inference from ordering. Measured in the Task 1 experiment.
	nfdOwnedLabelsAnnotation = "nfd.node.kubernetes.io/feature-labels"
	pciVendorFeature         = "pci-10de.present"

	// Container path of the feature file the node agent writes
	// (internal/agent/pcibus); the hostPath behind it is nodeLabels.featuresDir.
	nfdFeatureFile = "/host/etc/" + nfd.FeaturesDir + "/nvml-mock.features"

	// Named explicitly so the read stays pinned to the container that mounts
	// featuresDir even if the pod grows another one.
	nodeAgentContainer = "node-agent"

	nfdLabelTimeout = 3 * time.Minute
	nfdLabelPoll    = 5 * time.Second
)

// Proves provenance of the NFD PCI vendor label two independent ways: by
// ordering (with NFD absent the label must not exist, because nothing in
// nvml-mock may write it, and it must appear once NFD is installed) and by
// ownership (NFD lists the label in its own feature-labels annotation, which a
// hand-written label never reaches). Either one alone can be fooled — the
// ordering half by a race, the ownership half by an NFD version that stops
// annotating — so both are asserted. See issue #505.
//
// Ordered because the absent-check is only meaningful before NFD is installed;
// ContinueOnFailure because the three specs report independent facts (no label,
// the feature file, the label after NFD) and a plain Ordered container stops at
// the first failure, hiding the other two.
//
// Cleanup uninstalls NFD and waits until its label is gone, so the
// absent-check holds for the next scenario on the same cluster.
var _ = Describe("nvml-mock NFD label provenance", Label("nfd"), Ordered, ContinueOnFailure, func() {
	var (
		h    *harness.Harness
		pod  kube.PodRef
		node string
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "nfd")
		assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
		DeferCleanup(func(ctx SpecContext) { uninstallNFD(ctx, h) })

		// Derive the node from where an nvml-mock pod actually runs — never
		// h.Kube.FirstNodeName, which returns Items[0]: on the demo kind
		// config that is the CONTROL PLANE, and the NFD chart schedules no
		// worker there (no control-plane toleration). Targeting it would make
		// the absent-check pass for the wrong reason and the present-check
		// fail forever. Measured in the Task 1 experiment.
		// Using the mock pod's node also guarantees the feature file and the
		// label assertion refer to the same machine. The worker-role invariant
		// is enforced inside that helper, by Kind's own node classification.
		pod, node = nvmlMockPodOnWorker(ctx, h)
	})

	It("does not create the PCI vendor label without NFD", Label("nfd-provenance"), func(ctx SpecContext) {
		// Ordered by BeforeAll's WaitDaemonSetReady: node-agent is the only
		// container and it has a readinessProbe, so the DaemonSet is not Ready
		// until the feature file this negative check depends on exists.
		// Without that, demoRelease's maxUnavailable=100% lets `helm --wait`
		// return on merely-scheduled pods and the check passes vacuously.
		assertions.NodeLabelAbsent(ctx, h.Kube, node, pciVendorLabel)
	})

	It("writes the feature file NFD's local source reads", Label("nfd-provenance"), func(ctx SpecContext) {
		agent := pod
		agent.Container = nodeAgentContainer

		res, err := h.Kube.ExecSh(ctx, agent, "cat "+nfdFeatureFile)
		Expect(err).NotTo(HaveOccurred(), "reading %s: %s", nfdFeatureFile, res.Combined())
		features := nfd.Decode([]byte(res.Stdout))
		Expect(features.Has(pciVendorFeature)).To(BeTrue(),
			"feature file %s must publish %s, got %q", nfdFeatureFile, pciVendorFeature, res.Stdout)
		Expect(features[pciVendorFeature]).To(Equal("true"),
			"feature file contents drive the label NFD creates")
	})

	It("gets the label from NFD once NFD is installed", Label("nfd-provenance"), func(ctx SpecContext) {
		installNFD(ctx, h)

		assertions.WaitNodeLabelsPresent(ctx, h.Kube, node,
			[]string{pciVendorLabel}, nfdLabelTimeout, nfdLabelPoll)
		assertions.NodeLabelEquals(ctx, h.Kube, node, pciVendorLabel, "true")

		// Presence alone cannot tell "NFD derived it" from "something else wrote
		// it", so assert ownership directly: NFD patches the label and this
		// annotation in the same node update, so once the label is observed the
		// annotation is too — no second wait needed.
		assertions.NodeAnnotationListContains(ctx, h.Kube, node,
			nfdOwnedLabelsAnnotation, pciVendorFeature)
	})
})

// installNFD installs the pinned NFD chart. Optional values select the
// components required by a scenario.
func installNFD(ctx context.Context, h *harness.Harness, valuesFiles ...string) {
	GinkgoHelper()
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		ValuesFiles:     valuesFiles,
		Name:            nfdRelease,
		Chart:           nfdChart,
		Version:         nfdVersion,
		Namespace:       nfdNamespace,
		CreateNamespace: true,
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install NFD")
}

// uninstallNFD removes the release installNFD made and its namespace, then
// waits until no node carries pciVendorLabel. The pinned chart prunes NFD's
// labels from the nodes when it is uninstalled.
func uninstallNFD(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	if err := h.Helm.Uninstall(ctx, nfdRelease, nfdNamespace); err != nil {
		Expect(err.Error()).To(ContainSubstring("not found"), "uninstall NFD")
	}
	_, err := h.Kube.KubectlCombined(ctx, "delete", "namespace", nfdNamespace, "--ignore-not-found", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred(), "delete the %s namespace", nfdNamespace)
	Eventually(func() ([]string, error) {
		return nodesLabelled(ctx, h, pciVendorLabel)
	}).WithContext(ctx).WithTimeout(nfdLabelTimeout).WithPolling(nfdLabelPoll).
		Should(BeEmpty(), "nodes that kept %s after NFD was uninstalled", pciVendorLabel)
}

// nvmlMockPodOnWorker returns a running nvml-mock pod scheduled on a Kind
// WORKER node, plus that node's name.
//
// The pod is selected by node role, never by list position. The chart's default
// toleration is `operator: Exists`, so the mock DaemonSet also lands on the
// control plane; the API returns pods in name order and DaemonSet pod names
// carry a random suffix, so a positional pick (FirstPodName -> Items[0]) hits
// the control-plane pod about one run in four — and the NFD chart schedules no
// worker there, which would make this whole scenario fail for a reason that has
// nothing to do with the label. Names are sorted so repeated runs on the same
// cluster agree on which worker they target.
func nvmlMockPodOnWorker(ctx context.Context, h *harness.Harness) (kube.PodRef, string) {
	GinkgoHelper()
	workers, err := h.Cluster.Workers(ctx)
	Expect(err).NotTo(HaveOccurred(), "list Kind worker nodes")
	Expect(workers).NotTo(BeEmpty(), "NFD-derived labels need at least one Kind worker node")
	isWorker := make(map[string]bool, len(workers))
	for _, w := range workers {
		isWorker[w.Name] = true
	}

	var (
		ref  kube.PodRef
		node string
	)
	Eventually(func() (string, error) {
		names, err := h.Kube.RunningPodNames(ctx, nvmlMockNamespace, nvmlMockSelector)
		if err != nil {
			return "", err
		}
		slices.Sort(names)
		for _, name := range names {
			n, err := h.Kube.PodNode(ctx, nvmlMockNamespace, name)
			if err != nil {
				return "", err
			}
			if isWorker[n] {
				ref = kube.PodRef{Namespace: nvmlMockNamespace, Pod: name}
				node = n
				return n, nil
			}
		}
		return "", nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(BeEmpty(), "no running nvml-mock pod on a Kind worker node")
	return ref, node
}
