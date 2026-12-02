//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"context"
	"fmt"
	"strings"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

// IBLinkInfo asserts cross-pod visibility: the fabric scan from the local pod
// must surface at least one cross-pod (non-local) port GUID. The `fabric ready`
// log line is a soft signal (warning only). Skips for IB-disabled profiles.
func IBLinkInfo(ctx context.Context, k *kube.Client, local, peer kube.PodRef, p profile.Profile) {
	ginkgo.GinkgoHelper()
	if p.ExpectedHCAs() == 0 {
		ginkgo.Skip("IB disabled for profile " + p.Name)
	}

	// Soft: warn (do not fail) if a pod has not logged 'fabric ready' yet.
	for _, pod := range []kube.PodRef{local, peer} {
		logs, _ := k.PodLogs(ctx, pod.Namespace, pod.Pod, "node-agent", 200)
		if !strings.Contains(logs, "fabric ready") {
			_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "WARN: pod %s log does not show 'fabric ready' yet\n", pod.Pod)
		}
	}

	localGUIDs := readLocalGUIDs(ctx, k, local)
	gomega.Expect(localGUIDs).NotTo(gomega.BeEmpty(),
		"could not enumerate local port GUIDs from sysfs on %s", local.Pod)

	ginkgo.By("iblinkinfo fabric scan finds a cross-pod peer")
	out, err := k.ExecSh(ctx, local, "iblinkinfo 2>&1")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "iblinkinfo failed: %s", out.Combined())

	found := guidSet(out.Combined())
	gomega.Expect(found).NotTo(gomega.BeEmpty(), "iblinkinfo on %s printed no port GUIDs", local.Pod)

	cross := firstNonLocalGUID(found, localGUIDs)
	gomega.Expect(cross).NotTo(gomega.BeEmpty(),
		"iblinkinfo on %s found only local GUIDs, no cross-pod peer", local.Pod)
	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "iblinkinfo cross-pod peer GUID: %s\n", cross)
}

func readLocalGUIDs(ctx context.Context, k *kube.Client, pod kube.PodRef) map[string]struct{} {
	// A node on its NIC slots has no port_guid, as a kernel has none: its
	// port GUID is GID 0's interface ID.
	res, _ := k.ExecSh(ctx, pod, `for p in /var/lib/nvml-mock/ib/sys/class/infiniband/*/ports/1; do
  if [ -r "$p/port_guid" ]; then cat "$p/port_guid"; elif [ -r "$p/gids/0" ]; then cut -d: -f5-8 "$p/gids/0"; fi
done 2>/dev/null`)
	set := map[string]struct{}{}
	for line := range strings.SplitSeq(res.Combined(), "\n") {
		g := normGUID(line)
		if g != "" {
			set[g] = struct{}{}
		}
	}
	return set
}
