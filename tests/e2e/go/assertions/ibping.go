//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/ibutil"
)

const (
	// These embed the literal `${MOCK_IB_ROOT:-...}` so they expand pod-side
	// inside `sh -c`, against the pod's env rather than the host runner's.
	ibLIDPath  = `${MOCK_IB_ROOT:-/var/lib/nvml-mock/ib}/sys/class/infiniband/mlx5_0/ports/1/lid`
	ibGUIDPath = `${MOCK_IB_ROOT:-/var/lib/nvml-mock/ib}/sys/class/infiniband/mlx5_0/ports/1/port_guid`
	// ibGIDPath is GID 0, whose interface ID is the port GUID: a kernel, and
	// a node on its NIC slots, has no port_guid file.
	ibGIDPath = `${MOCK_IB_ROOT:-/var/lib/nvml-mock/ib}/sys/class/infiniband/mlx5_0/ports/1/gids/0`
	// mockIBSockExpr resolves the mock-ib socket path pod-side. The chart sets
	// MOCK_IB_PING_SOCKET under the overlay tree
	// (/var/lib/nvml-mock/run/mock-ib.sock) so the NRI plugin
	// can bind-mount it into injected pods; fall back to the daemon's own default
	// (/run/mock-ib.sock) only when the env is unset. Expanded inside `sh -c`
	// against the pod's env, matching the ${MOCK_IB_ROOT:-...} sysfs paths above.
	mockIBSockExpr = `${MOCK_IB_PING_SOCKET:-/run/mock-ib.sock}`
	ibPingRecvRE   = `[0-9]+ packets transmitted, [1-9][0-9]* received`
)

// ibForbidden are the substrings that mark an ibping failure even if the
// command exits zero, which libibmad-based tools routinely do.
var ibForbidden = []string{
	"client_register for mgmt 3 failed",
	"iberror:",
	"can't open UMAD port",
	"ibwarn:",
	"mad_rpc",
	"Resource temporarily unavailable",
	"can't serve class",
	"100% packet loss",
	", 0 received",
}

var ibRecvRE = regexp.MustCompile(ibPingRecvRE)

func ibHasForbidden(out string) (string, bool) {
	p := firstForbidden(out, ibForbidden)
	return p, p != ""
}

// ibSuccess requires at least one received reply (not merely "transmitted").
func ibSuccess(out string) bool {
	if ibRecvRE.MatchString(out) {
		return true
	}
	return strings.Contains(out, "0% packet loss")
}

func readSysfs(ctx context.Context, k *kube.Client, pod kube.PodRef, path string) string {
	res, _ := k.ExecSh(ctx, pod, "tr -d '[:space:]' < "+path)
	return strings.TrimSpace(res.Stdout)
}

// IBPing exercises a cross-node ping: read the server LID/GUID from sysfs, wait
// for both mock-ib sockets, one-shot REGISTER peers (a non-idempotent step run
// ONCE before polling), then exercise both LID and GUID modes with bounded
// retries, asserting the forbidden-pattern allowlist AND a positive-received
// predicate.
func IBPing(ctx context.Context, k *kube.Client, server, client kube.PodRef, mode string, retries int, retrySleep time.Duration) {
	ginkgo.GinkgoHelper()
	if mode == "" {
		mode = "both"
	}
	if retries < 1 {
		retries = 3
	}

	lidRaw := readSysfs(ctx, k, server, ibLIDPath)
	guidRaw := readSysfs(ctx, k, server, ibGUIDPath)
	if guidRaw == "" {
		if gid := strings.Split(readSysfs(ctx, k, server, ibGIDPath), ":"); len(gid) == 8 {
			guidRaw = strings.Join(gid[4:], ":")
		}
	}
	gomega.Expect(lidRaw).NotTo(gomega.BeEmpty(), "empty LID from server sysfs")
	gomega.Expect(guidRaw).NotTo(gomega.BeEmpty(), "empty port_guid from server sysfs")

	lid, err := ibutil.NormalizeLID(lidRaw)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "normalize LID %q", lidRaw)
	guid, err := ibutil.NormalizeGUID(guidRaw)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "normalize GUID %q", guidRaw)
	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "Server LID (sysfs=%s ibping=%s) GUID (sysfs=%s ibping=%s)\n",
		lidRaw, lid, guidRaw, guid)

	waitMockIBSocket(ctx, k, server)
	waitMockIBSocket(ctx, k, client)

	// Let registerWithPeersLoop discover peers through the headless -ibping
	// Service and populate both registries before the first ping.
	sleepCtx(ctx, 5*time.Second)

	switch mode {
	case "lid":
		runIBPingCase(ctx, k, client, "LID", "ibping -c 3 "+lid, retries, retrySleep)
	case "guid":
		runIBPingCase(ctx, k, client, "GUID", "ibping -G -c 3 "+guid, retries, retrySleep)
	default: // both
		runIBPingCase(ctx, k, client, "LID", "ibping -c 3 "+lid, retries, retrySleep)
		runIBPingCase(ctx, k, client, "GUID", "ibping -G -c 3 "+guid, retries, retrySleep)
	}
}

func waitMockIBSocket(ctx context.Context, k *kube.Client, pod kube.PodRef) {
	ginkgo.By("waiting for mock-ib socket on " + pod.Pod)
	gomega.Eventually(func() error {
		_, err := k.ExecSh(ctx, pod, `test -S "`+mockIBSockExpr+`"`)
		return err
	}).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(time.Second).
		Should(gomega.Succeed(), "mock-ib socket not ready on %s", pod.Pod)
}

func runIBPingCase(ctx context.Context, k *kube.Client, client kube.PodRef, label, cmd string, retries int, retrySleep time.Duration) {
	ginkgo.By("ibping case: " + label)
	var last string
	for attempt := 1; attempt <= retries; attempt++ {
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "--- ibping (%s) attempt %d/%d ---\n", label, attempt, retries)
		res, _ := k.ExecSh(ctx, client, cmd+" 2>&1") // tolerate non-zero, like the bash `|| true`
		last = res.Combined()
		if p, bad := ibHasForbidden(last); bad {
			_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "forbidden pattern %q present, retrying\n", p)
		} else if ibSuccess(last) {
			return
		}
		if attempt < retries {
			sleepCtx(ctx, retrySleep)
		}
	}
	ginkgo.Fail(fmt.Sprintf("ibping (%s) did not report success after %d attempts:\n%s", label, retries, last))
}
