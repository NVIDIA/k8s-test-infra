//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/smitopo"
)

// topoCaptures names, for each profile whose NIC slots lay out a captured
// tray, the capture under tests/hardware-captures whose `nvidia-smi topo -m`
// the simulated node must print.
var topoCaptures = map[string]string{"gb300": "gb300-ib", "vrnvl72": "vr-nvl72"}

// topoIgnored are the columns the simulated node does not match. CPU Affinity
// lists the CPUs the node has online, which are the Kind host's. GPU NUMA ID
// is a known gap: the captured trays' driver answers nvmlDeviceGetNumaNodeId
// with NOT_SUPPORTED (N/A), while mock NVML answers the GPU's NUMA node.
// TODO(#1186): answer as the trays do, then compare this column. NUMA
// Affinity comes from the profile and is compared.
var topoIgnored = []string{smitopo.CPUAffinity, smitopo.GPUNUMAID}

// assertTopoMatchesCapture runs `nvidia-smi topo -m` in pod, the node agent's,
// whose preloaded sysfs redirect shows nvidia-smi the rendered PCI tree and
// RDMA devices, and holds its matrix to the captured tray's: every GPU and NIC
// cell, the NIC legend and the legend, and the NUMA affinity.
func assertTopoMatchesCapture(ctx context.Context, h *harness.Harness, pod kube.PodRef, p profile.Profile) {
	GinkgoHelper()
	tray, ok := topoCaptures[p.Name]
	if !ok {
		Skip("no captured tray for profile " + p.Name)
	}
	if !config.NodeNetworkSurfaces() || !p.DeclaresNICSlots() {
		Skip("the node renders the infiniband block's NICs, not the captured tray's: the NodeNetworkSurfaces gate is off or the profile declares no NIC slots")
	}
	out, err := os.ReadFile(filepath.Join(repoRoot(), "tests", "hardware-captures", tray, "node-a", "smi-topo-m.txt"))
	Expect(err).NotTo(HaveOccurred())
	want, err := smitopo.Parse(string(out))
	Expect(err).NotTo(HaveOccurred(), "capture %s", tray)

	Eventually(func() error { return componentsUp(ctx, h, pod, rdmaTopoComponents) }).WithContext(ctx).
		WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
	// The GPU cells read NV# only once the fabric is up.
	assertions.FabricManagerGate(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", pod, config.ReadyTimeout(), config.PollInterval())

	By("nvidia-smi topo -m matches the " + tray + " capture")
	res, err := h.Kube.Exec(ctx, pod, "nvidia-smi", "topo", "-m")
	Expect(err).NotTo(HaveOccurred(), "topo -m: %s", res.Combined())
	got, err := smitopo.Parse(res.Stdout)
	Expect(err).NotTo(HaveOccurred(), "topo -m:\n%s", res.Stdout)
	Expect(smitopo.Diff(want, got, topoIgnored...)).To(BeEmpty(), "topo -m on %s, against %s:\n%s", pod.Pod, tray, res.Stdout)
}
