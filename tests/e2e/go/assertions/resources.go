//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"context"
	"fmt"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
)

// WaitDaemonSetReady polls until the DaemonSet has all desired pods ready.
func WaitDaemonSetReady(ctx context.Context, k *kube.Client, ns, name string, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for daemonset %s/%s ready", ns, name))
	gomega.Eventually(func() (bool, error) {
		return k.DaemonSetReady(ctx, ns, name)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.BeTrue(), "daemonset %s/%s not ready", ns, name)
}

// WaitNodeReady polls until a node's Ready condition is True (used after a
// containerd restart, replacing the bare `sleep 5`).
func WaitNodeReady(ctx context.Context, k *kube.Client, node string, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By("waiting for node " + node + " Ready")
	gomega.Eventually(func() (bool, error) {
		return k.NodeReady(ctx, node)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.BeTrue(), "node %s not Ready", node)
}

// WaitAllocatableGPU polls until a node reports exactly want allocatable GPUs.
func WaitAllocatableGPU(ctx context.Context, k *kube.Client, node string, want int, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for allocatable %s=%d on %s", kube.GPUResourceName, want, node))
	gomega.Eventually(func() (int, error) {
		return k.AllocatableGPU(ctx, node)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.Equal(want), "node %s allocatable GPUs", node)
}

// WaitNodeLabelsPresent polls until every requested node label is set to a
// non-empty value.
func WaitNodeLabelsPresent(ctx context.Context, k *kube.Client, node string, labels []string, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for node %s labels %s", node, strings.Join(labels, ", ")))
	gomega.Eventually(func() ([]string, error) {
		var missing []string
		for _, label := range labels {
			v, ok, err := k.NodeLabel(ctx, node, label)
			if err != nil {
				return nil, err
			}
			if !ok || v == "" {
				missing = append(missing, label)
			}
		}
		return missing, nil
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.BeEmpty(), "node %s missing labels", node)
}

// WaitResourceSlicePerNode polls until driver has published at least one
// ResourceSlice and every one of them reports exactly want devices. A DRA
// driver publishes one ResourceSlice per node, so per-slice equality is the
// invariant that survives any cluster shape: summing across slices would blend
// node cardinality with per-node accuracy and pass silently when one node's
// mock is broken but the grand total still happens to match.
func WaitResourceSlicePerNode(ctx context.Context, k *kube.Client, driver string, want int, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for every %s ResourceSlice to publish %d devices", driver, want))
	gomega.Eventually(func() ([]int, error) {
		return k.ResourceSliceDeviceCounts(ctx, driver)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.SatisfyAll(
			gomega.Not(gomega.BeEmpty()),
			gomega.HaveEach(gomega.Equal(want)),
		), "per-node %s ResourceSlice device count", driver)
}

// WaitResourceSliceTopology polls until every device driver publishes carries
// resource.kubernetes.io/pcieRoot and numaNode, and each node's devices sit on
// exactly wantNUMA. The driver resolves both from the PCI tree the node agent
// renders under the driver root, so a missing attribute means that tree did
// not reach the driver (#1373).
func WaitResourceSliceTopology(ctx context.Context, k *kube.Client, driver string, wantNUMA []int, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for every %s device to publish pcieRoot and numaNode on NUMA nodes %v", driver, wantNUMA))
	gomega.Eventually(func() ([]string, error) {
		published, err := k.ResourceSliceGPUTopology(ctx, driver)
		if err != nil {
			return nil, err
		}
		devices := make([]DRADevice, 0, len(published))
		for _, d := range published {
			devices = append(devices, DRADevice{Node: d.Node, Device: d.Device, PCIeRoot: d.PCIeRoot, NUMANode: d.NUMANode})
		}
		return DRATopologyProblems(devices, wantNUMA), nil
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.BeEmpty(), "%s ResourceSlice topology attributes", driver)
}

// WaitPodPhase polls until a pod reaches the given phase.
func WaitPodPhase(ctx context.Context, k *kube.Client, ns, name, phase string, timeout, poll time.Duration) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("waiting for pod %s/%s phase=%s", ns, name, phase))
	gomega.Eventually(func() (string, error) {
		return k.PodPhase(ctx, ns, name)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(poll).
		Should(gomega.Equal(phase), "pod %s/%s phase", ns, name)
}

// NodeLabelEquals asserts a node label has an exact value (HARD check, e.g.
// nvidia.com/gpu.present=true in the device-plugin job).
func NodeLabelEquals(ctx context.Context, k *kube.Client, node, key, want string) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("node %s label %s=%s", node, key, want))
	v, ok, err := k.NodeLabel(ctx, node, key)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(ok).To(gomega.BeTrue(), "node %s missing label %s", node, key)
	gomega.Expect(v).To(gomega.Equal(want), "node %s label %s", node, key)
}

// NodeLabelSoft reports (warning-only) whether a GFD/operator label is present.
// Kept soft to preserve current strictness (the operator job only WARNs).
func NodeLabelSoft(ctx context.Context, k *kube.Client, node, key string) {
	v, ok, err := k.NodeLabel(ctx, node, key)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "WARN: reading label %s on %s: %v\n", key, node, err)
	case !ok || v == "":
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "WARNING: label %s not set on %s (soft)\n", key, node)
	default:
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "  %s=%s\n", key, v)
	}
}

// NodeLabelAbsent asserts a node label is not set at all. This is the guard
// that proves provenance: with NFD absent, nothing in nvml-mock may create
// feature.node.kubernetes.io/pci-10de.present. Reinstating a direct
// `kubectl label` for that key turns this red.
func NodeLabelAbsent(ctx context.Context, k *kube.Client, node, key string) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("node %s has no label %s", node, key))
	v, ok, err := k.NodeLabel(ctx, node, key)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(ok).To(gomega.BeFalse(),
		"node %s unexpectedly carries %s=%s — nvml-mock must not write this label", node, key, v)
}

// NodeAnnotationListContains asserts a node annotation holds a comma-separated
// list with item as one of its ELEMENTS. This is the ownership half of the
// provenance guard: NFD records every label it owns in
// nfd.node.kubernetes.io/feature-labels, and a label written by anything else
// (a hand-applied `kubectl label`, say) never appears there — so presence of the
// label plus membership here is the direct discriminator, independent of any
// ordering argument.
//
// Membership, never strings.Contains on the raw value: a substring match would
// also accept a neighbouring entry that merely contains item (`xpci-10de.presentx`).
func NodeAnnotationListContains(ctx context.Context, k *kube.Client, node, key, item string) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf("node %s annotation %s lists %s", node, key, item))
	v, ok, err := k.NodeAnnotation(ctx, node, key)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(ok).To(gomega.BeTrue(), "node %s missing annotation %s", node, key)
	items := strings.Split(v, ",")
	for i := range items {
		items[i] = strings.TrimSpace(items[i])
	}
	gomega.Expect(items).To(gomega.ContainElement(item),
		"node %s annotation %s=%q does not list %s", node, key, v, item)
}

// DRAEmptyDeviceEdits classifies a stuck gpu-test-pod: if the pod events show
// the "empty device edits" string the failure is the dev-node layout
// regression (preserved from the bash diagnosis). Returns true if seen.
func DRAEmptyDeviceEdits(ctx context.Context, k *kube.Client, ns, pod string) bool {
	out, _ := k.DescribePod(ctx, ns, pod)
	return strings.Contains(out, "empty device edits")
}
