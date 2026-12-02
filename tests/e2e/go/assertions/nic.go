//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"context"
	"strings"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

// IBClassDir is the sys/class root of the rendered IB tree on a node that
// renders its profile's infiniband block. NICSysfs reads it directly, as a Go
// NIC monitor does: Go issues openat itself, so no LD_PRELOAD redirect stands
// between such a consumer and these files.
const IBClassDir = "/var/lib/nvml-mock/ib/sys/class"

// NICClassDir is the same on a node that renders its NIC slots: the overlay
// root's, where every RDMA device and netdev is a link into its PCI function.
const NICClassDir = "/var/lib/nvml-mock/sys/class"

// classDir is the sys/class root NICSysfs reads for p.
func classDir(p profile.Profile) string {
	if p.HCANames() != nil {
		return NICClassDir
	}
	return IBClassDir
}

// NICSysfs asserts the files a sysfs-based NIC health monitor reads to
// discover, place and watch each HCA, against the profile's PCI layout.
func NICSysfs(ctx context.Context, k *kube.Client, pod kube.PodRef, p profile.Profile) {
	ginkgo.GinkgoHelper()

	ginkgo.By("every HCA carries the PCI identity, locality and counters a NIC monitor reads")
	globs := make([]string, len(hcaFiles))
	for i, f := range hcaFiles {
		globs[i] = "infiniband/*/" + f.path
	}
	// grep exits non-zero when a file is missing; the checks below name which.
	dir := classDir(p)
	files, _ := k.ExecSh(ctx, pod, "cd "+dir+" && grep -H '' "+strings.Join(globs, " "))
	gomega.Expect(nicSysfsProblems(parseHCAFiles(files.Stdout),
		p.ExpectedHCAs(), p.GPUNUMANodes(), p.PCIAddresses())).To(gomega.BeEmpty(), files.Combined())

	ginkgo.By("sys/class/net lists the expected netdevs")
	// Exact, and the directory must exist even when empty: a monitor lists it.
	// From the infiniband block, one per RoCE HCA, since a netdev on an
	// InfiniBand profile would get its HCA treated as RoCE; from NIC slots,
	// every declared netdev, IPoIB included, so a monitor reads link_layer.
	net, err := k.ExecSh(ctx, pod, "ls "+dir+"/net")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "listing %s/net: %s", dir, net.Combined())
	gomega.Expect(strings.Fields(net.Stdout)).To(gomega.HaveLen(p.ExpectedNetdevs()), net.Stdout)
}
