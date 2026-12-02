//go:build e2e

// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package e2e

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
)

var _ = Describe("KWOK rack binding", Label("kwok"), func() {
	It("runs the data plane on a real worker with an untainted annotation-only KWOK node present", func(ctx SpecContext) {
		h := setupCluster(ctx, "kwok")

		var virtual corev1.Node
		Expect(h.Kube.GetJSON(ctx, &virtual, "node", "kwok-annotation-only")).To(Succeed())
		Expect(virtual.Annotations).To(HaveKey("kwok.x-k8s.io/node"))
		Expect(virtual.Labels).NotTo(HaveKey("mokka.nvidia.com/node-type"))
		Expect(virtual.Spec.Taints).To(BeEmpty())

		var pod corev1.Pod
		Expect(h.Kube.GetJSON(ctx, &pod, "pod", "mokka-kwok-data-plane-0", "-n", nvmlMockNamespace)).To(Succeed())
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue("example.com/mokka-host", "true"))
		Expect(pod.Spec.NodeName).To(Equal(config.ClusterName() + "-worker"))
		Expect(pod.Status.Conditions).To(ContainElement(And(
			HaveField("Type", corev1.PodReady), HaveField("Status", corev1.ConditionTrue))))
	})

	It("binds each node to its rack type and advertises the virtual GPUs to the scheduler", func(ctx SpecContext) {
		h := setupCluster(ctx, "kwok")
		realName := config.ClusterName() + "-worker"
		const virtualName = "kwok-worker"
		var cpuNode, kwokNode corev1.Node
		var virtualRack mokkav1.SGPURack
		Expect(h.Kube.GetJSON(ctx, &cpuNode, "node", realName)).To(Succeed())
		Expect(h.Kube.GetJSON(ctx, &kwokNode, "node", virtualName)).To(Succeed())

		By("checking both rack slots against the exact node instances")
		Eventually(func(g Gomega) {
			var racks mokkav1.SGPURackList
			g.Expect(h.Kube.GetJSON(ctx, &racks, "sgpuracks", "-l", "mokka.nvidia.com/inventory=binding-e2e")).To(Succeed())
			g.Expect(racks.Items).To(HaveLen(2))
			bound := map[mokkav1.NodeType]string{}
			for _, rack := range racks.Items {
				g.Expect(rack.Spec.Nodes).To(HaveLen(1))
				slot := rack.Spec.Nodes[0]
				expected := cpuNode
				if rack.Spec.NodeType == mokkav1.NodeTypeKWOK {
					expected = kwokNode
					virtualRack = rack
				}
				g.Expect(slot.BoundTo(expected.Name, expected.UID)).To(BeTrue(), "rack %s has nodeRef %+v", rack.Name, slot.NodeRef)
				bound[rack.Spec.NodeType] = rack.Spec.Identity.RackGroup
			}
			g.Expect(bound).To(Equal(map[mokkav1.NodeType]string{mokkav1.NodeTypeCPU: "real", mokkav1.NodeTypeKWOK: "virtual"}))
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("reading the whole-GPU hardware labels from the virtual Node")
		Eventually(func(g Gomega) {
			g.Expect(h.Kube.GetJSON(ctx, &kwokNode, "node", virtualName)).To(Succeed())
			g.Expect(kwokNode.Labels).To(HaveKeyWithValue("nvidia.com/gpu.product", "NVIDIA-A100-SXM4-40GB"))
			g.Expect(kwokNode.Labels).To(HaveKeyWithValue("nvidia.com/gpu.count", "8"))
			g.Expect(kwokNode.Labels).To(HaveKeyWithValue("nvidia.com/gpu.memory", "40960"))
			g.Expect(kwokNode.Labels).NotTo(HaveKey("nvidia.com/mig.strategy"))
			g.Expect(kwokNode.Labels).To(HaveKeyWithValue("feature.node.kubernetes.io/pci-10de.present", "true"))
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("scheduling a one-GPU Pod on the virtual node")
		probe := []byte(`apiVersion: v1
kind: Pod
metadata: {name: kwok-capacity-e2e, namespace: default}
spec:
  schedulerName: default-scheduler
  nodeSelector: {mokka.nvidia.com/pool: binding-e2e, mokka.nvidia.com/node-type: KWOK}
  tolerations: [{key: kwok.x-k8s.io/node, operator: Exists, effect: NoSchedule}]
  containers:
    - name: probe
      image: registry.k8s.io/pause:3.10
      resources: {limits: {nvidia.com/gpu: 1}}
`)
		Expect(h.Kube.Apply(ctx, probe)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(h.Kube.Delete(ctx, probe)).To(Succeed()) })
		Eventually(func(g Gomega) {
			var pod corev1.Pod
			g.Expect(h.Kube.GetJSON(ctx, &pod, "pod", "kwok-capacity-e2e", "-n", "default")).To(Succeed())
			g.Expect(pod.Spec.NodeName).To(Equal(virtualName))
			g.Expect(h.Kube.GetJSON(ctx, &kwokNode, "node", virtualName)).To(Succeed())
			for _, resources := range []corev1.ResourceList{kwokNode.Status.Capacity, kwokNode.Status.Allocatable} {
				gpus := resources["nvidia.com/gpu"]
				g.Expect(gpus.Value()).To(Equal(int64(8)))
			}
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("checking the container allocation against the GPUs in its rack slot")
		var scheduled corev1.Pod
		Expect(h.Kube.GetJSON(ctx, &scheduled, "pod", "kwok-capacity-e2e", "-n", "default")).To(Succeed())
		slotGPUs := make([]string, 0, len(virtualRack.Spec.Nodes[0].GPUs))
		for _, gpu := range virtualRack.Spec.Nodes[0].GPUs {
			slotGPUs = append(slotGPUs, gpu.UUID)
		}
		Eventually(func(g Gomega) {
			var allocation mokkav1.SGPURackAllocation
			g.Expect(h.Kube.GetJSON(ctx, &allocation, "sgpurackallocation", virtualRack.Name)).To(Succeed())
			g.Expect(allocation.OwnedByRack(&virtualRack)).To(BeTrue())
			g.Expect(allocation.Nodes).To(HaveLen(1))
			n := allocation.Nodes[0]
			g.Expect(n.Name).To(Equal(virtualName))
			g.Expect(n.Pods).To(HaveLen(1))
			g.Expect(n.Pods[0].UID).To(Equal(scheduled.UID))
			g.Expect(n.Pods[0].Containers).To(HaveLen(1))
			c := n.Pods[0].Containers[0]
			g.Expect(c.Name).To(Equal("probe"))
			g.Expect(c.GPUs).To(HaveLen(1))
			g.Expect(slotGPUs).To(ContainElement(c.GPUs[0]))
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
		Expect(h.Kube.Delete(ctx, probe)).To(Succeed())
		Eventually(func(g Gomega) {
			var allocation mokkav1.SGPURackAllocation
			g.Expect(h.Kube.GetJSON(ctx, &allocation, "sgpurackallocation", virtualRack.Name)).To(Succeed())
			g.Expect(allocation.Nodes).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("checking actual node-daemon Pods after the DaemonSet has converged")
		Eventually(func(g Gomega) {
			var ds appsv1.DaemonSet
			g.Expect(h.Kube.GetJSON(ctx, &ds, "daemonset", "nvml-mock", "-n", nvmlMockNamespace)).To(Succeed())
			g.Expect(ds.Status.ObservedGeneration).To(Equal(ds.Generation))
			g.Expect(ds.Status.DesiredNumberScheduled).To(Equal(int32(1)))
			g.Expect(ds.Status.NumberReady).To(Equal(int32(1)))
			var pods corev1.PodList
			g.Expect(h.Kube.GetJSON(ctx, &pods, "pods", "-n", nvmlMockNamespace, "-l", nvmlMockSelector)).To(Succeed())
			var nodes []string
			for _, pod := range pods.Items {
				if metav1.IsControlledBy(&pod, &ds) {
					nodes = append(nodes, pod.Spec.NodeName)
				}
			}
			g.Expect(nodes).To(ConsistOf(realName))
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("checking GPU publication when the source owns all discovery labels")
		const marker = metadata.PublishedLabel
		const gpu = corev1.ResourceName("nvidia.com/gpu")
		var source corev1.Node
		Eventually(func(g Gomega) {
			g.Expect(h.Kube.GetJSON(ctx, &source, "node", "kwok-prelabeled")).To(Succeed())
			g.Expect(source.Labels).To(HaveKeyWithValue(marker, "true"))
			for _, resources := range []corev1.ResourceList{source.Status.Capacity, source.Status.Allocatable} {
				gpus := resources[gpu]
				g.Expect(gpus.Value()).To(Equal(int64(8)))
			}
			for _, key := range metadata.DiscoveryLabelKeys() {
				if value, exists := kwokNode.Labels[key]; exists {
					g.Expect(source.Labels).To(HaveKeyWithValue(key, value))
				}
			}
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("stopping the KWOK data plane before releasing its Nodes")
		const dataPlane = "mokka-kwok-data-plane"
		scale := func(ctx SpecContext, replicas string) {
			_, err := h.Kube.KubectlCombined(ctx, "scale", "statefulset", dataPlane, "-n", nvmlMockNamespace, "--replicas="+replicas)
			Expect(err).NotTo(HaveOccurred())
		}
		scale(ctx, "0")
		DeferCleanup(func(ctx SpecContext) { scale(ctx, "1") })
		Eventually(func(g Gomega) {
			var pods corev1.PodList
			g.Expect(h.Kube.GetJSON(ctx, &pods, "pods", "-n", nvmlMockNamespace, "--field-selector", "metadata.name="+dataPlane+"-0")).To(Succeed())
			g.Expect(pods.Items).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())

		By("removing both virtual Nodes from their rack placement selectors")
		targets := []*corev1.Node{&kwokNode, &source}
		for _, node := range targets {
			_, err := h.Kube.KubectlCombined(ctx, "label", "node", node.Name, "mokka.nvidia.com/pool-")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx SpecContext) {
				_, err := h.Kube.KubectlCombined(ctx, "label", "node", node.Name, "mokka.nvidia.com/pool="+node.Labels["mokka.nvidia.com/pool"], "--overwrite")
				Expect(err).NotTo(HaveOccurred())
			})
		}

		By("checking that both slots stay bound while the data plane is stopped")
		virtualRacks := func(g Gomega) []mokkav1.SGPURack {
			var racks mokkav1.SGPURackList
			g.Expect(h.Kube.GetJSON(ctx, &racks, "sgpuracks", "-l", "mokka.nvidia.com/inventory in (binding-e2e,prelabeled-e2e)")).To(Succeed())
			virtual := make([]mokkav1.SGPURack, 0, len(targets))
			for _, rack := range racks.Items {
				if rack.Spec.NodeType == mokkav1.NodeTypeKWOK {
					g.Expect(rack.Spec.Nodes).To(HaveLen(1))
					virtual = append(virtual, rack)
				}
			}
			g.Expect(virtual).To(HaveLen(2))
			return virtual
		}
		checkPending := func(g Gomega) {
			pending := make([]string, 0, len(targets))
			for _, rack := range virtualRacks(g) {
				ref := rack.Spec.Nodes[0].NodeRef
				g.Expect(ref).NotTo(BeNil())
				g.Expect(rack.Status.Published.Releasing(ref)).To(BeTrue())
				pending = append(pending, string(ref.UID))
			}
			g.Expect(pending).To(ConsistOf(string(kwokNode.UID), string(source.UID)))
			for _, node := range targets {
				var held corev1.Node
				g.Expect(h.Kube.GetJSON(ctx, &held, "node", node.Name)).To(Succeed())
				g.Expect(held.UID).To(Equal(node.UID))
				g.Expect(held.Labels).To(HaveKeyWithValue(marker, "true"))
				g.Expect(held.Status.Capacity).To(HaveKey(gpu))
				g.Expect(held.Status.Allocatable).To(HaveKey(gpu))
			}
		}
		Eventually(checkPending).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
		Consistently(checkPending).WithContext(ctx).WithTimeout(2 * time.Second).WithPolling(250 * time.Millisecond).Should(Succeed())

		By("starting the replica and waiting for cleanup of both Nodes")
		scale(ctx, "1")

		Eventually(func(g Gomega) {
			for _, rack := range virtualRacks(g) {
				g.Expect(rack.Spec.Nodes[0].NodeRef).To(BeNil())
			}
			for _, node := range targets {
				var released corev1.Node
				g.Expect(h.Kube.GetJSON(ctx, &released, "node", node.Name)).To(Succeed())
				g.Expect(released.UID).To(Equal(node.UID))
				g.Expect(released.Labels).NotTo(HaveKey("mokka.nvidia.com/sgpu-assigned"))
				g.Expect(released.Labels).NotTo(HaveKey(marker))
				g.Expect(released.Status.Capacity).NotTo(HaveKey(gpu))
				g.Expect(released.Status.Allocatable).NotTo(HaveKey(gpu))
				for _, key := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods} {
					g.Expect(released.Status.Capacity).To(HaveKeyWithValue(key, node.Status.Capacity[key]))
					g.Expect(released.Status.Allocatable).To(HaveKeyWithValue(key, node.Status.Allocatable[key]))
				}
				for _, key := range metadata.DiscoveryLabelKeys() {
					value, exists := node.Labels[key]
					if exists && (node.Name == source.Name || key == "nvidia.com/gpu.mode") {
						g.Expect(released.Labels).To(HaveKeyWithValue(key, value))
					} else {
						g.Expect(released.Labels).NotTo(HaveKey(key))
					}
				}
			}
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
	})
})
