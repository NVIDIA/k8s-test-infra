//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package assertions

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

var (
	gpuRowRE             = regexp.MustCompile(`^GPU[0-9]`)
	nvTokenRE            = regexp.MustCompile(`^NV[0-9]+$`)
	nvlinkLogOutputLines = 50
)

// nvTokens applies a column-windowed parse to `nvidia-smi topo -m`: in a
// "GPU<n>" row, field 0 is the label and fields 1..count are the GPU data
// columns (diagonal is "X"); NIC and CPU/NUMA columns come after and must be
// excluded to avoid environmental false positives.
func nvTokens(topo string, count int) []string {
	var out []string
	for line := range strings.SplitSeq(topo, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !gpuRowRE.MatchString(f[0]) {
			continue
		}
		for i := 1; i <= count && i < len(f); i++ {
			if nvTokenRE.MatchString(f[i]) {
				out = append(out, f[i])
			}
		}
	}
	return out
}

func distinctSorted(toks []string) []string {
	m := map[string]struct{}{}
	for _, t := range toks {
		m[t] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// NVLink asserts the NVLink topology the mock renders. fabricmanager readiness
// must already be gated by the caller (FabricManagerGate) BEFORE this
// assertion, matching the real HGX/GB200 ordering.
func NVLink(ctx context.Context, k *kube.Client, pod kube.PodRef, p profile.Profile) {
	ginkgo.GinkgoHelper()

	count := p.ExpectedGPUs()
	expectNV := p.ExpectedNV()

	ginkgo.By("nvidia-smi topo -m")
	res, err := k.Exec(ctx, pod, "nvidia-smi", "topo", "-m")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "topo -m exited with error: %s", res.Combined())
	topo := res.Combined()
	gomega.Expect(topo).To(gomega.MatchRegexp(`(?i)Legend|NV# =`), "topo -m did not print a legend")
	gomega.Expect(topo).To(gomega.MatchRegexp(`(?i)CPU Affinity|NUMA Affinity`),
		"topo -m missing CPU/NUMA Affinity columns")

	tokens := nvTokens(topo, count)
	distinct := distinctSorted(tokens)
	offDiag := count * (count - 1)

	if expectNV > 0 {
		want := fmt.Sprintf("NV%d", expectNV)
		gomega.Expect(distinct).To(gomega.Equal([]string{want}),
			"profile %q expected uniform %s between every GPU pair, got %v\n%s",
			p.Name, want, distinct, topo)
		gomega.Expect(tokens).To(gomega.HaveLen(offDiag),
			"profile %q expected %d off-diagonal %s cells (full matrix), got %d",
			p.Name, offDiag, want, len(tokens))

		ginkgo.By("nvidia-smi nvlink -s (status) enumerates links")
		s, err := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-s")
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "nvlink -s exited with error: %s", s.Combined())
		gomega.Expect(s.Combined()).To(gomega.MatchRegexp(`Link[[:space:]]+0`),
			"nvlink -s printed no links for NVLink profile %q", p.Name)
		lastLink := fmt.Sprintf(`Link[[:space:]]+%d:`, expectNV-1)
		gomega.Expect(s.Combined()).To(gomega.MatchRegexp(lastLink),
			"nvlink -s did not list link %d of NVLink profile %q", expectNV-1, p.Name)

		ginkgo.By("nvidia-smi nvlink -c (capabilities) enumerates links")
		c, err := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-c")
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "nvlink -c exited with error: %s", c.Combined())
		gomega.Expect(c.Combined()).To(gomega.MatchRegexp(`Link[[:space:]]+0`),
			"nvlink -c printed no capabilities for NVLink profile %q", p.Name)

		nvlinkCountersTriState(ctx, k, pod)
		nvlinkBwMode(ctx, k, pod, p)
		nvlinkInfo(ctx, k, pod, p)
		return
	}

	// Negative control: no NV# links may leak (b200 standalone, t4, l40s).
	gomega.Expect(distinct).To(gomega.BeEmpty(),
		"non-NVLink profile %q leaked NV# links: %v", p.Name, distinct)

	// Both run here too, as negative controls: the bandwidth-mode gate reads
	// nvlink.bw_mode rather than the fabric, and --info must decline on a
	// board with no links.
	nvlinkBwMode(ctx, k, pod, p)
	nvlinkInfo(ctx, k, pod, p)
}

// nvlinkCountersTriState samples `nvlink -gt d` twice and is tri-state:
// SKIP if no counters are surfaced, PASS if non-decreasing, FAIL if they
// decrease — never silent-pass and never hard-fail on zero.
func nvlinkCountersTriState(ctx context.Context, k *kube.Client, pod kube.PodRef) {
	ginkgo.By("NVLink throughput counters are non-decreasing (tri-state)")
	sum := func() int {
		res, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-gt", "d")
		return sumInts(res.Stdout)
	}
	s1 := sum()
	sleepCtx(ctx, time.Second)
	s2 := sum()
	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "NVLink counter sums: t0=%d t1=%d\n", s1, s2)
	switch {
	case s1 == 0 && s2 == 0:
		_, _ = fmt.Fprintln(ginkgo.GinkgoWriter,
			"SKIP: bundled nvidia-smi did not surface NVLink throughput counters via 'nvlink -gt d'")
	case s2 >= s1:
		// PASS: non-decreasing.
	default:
		ginkgo.Fail(fmt.Sprintf("NVLink counters decreased (%d -> %d) — not monotonic", s1, s2))
	}
}

// nvlinkFirmware asserts the "Firmware Version:" rows of an already-captured
// `nvidia-smi nvlink --info` against what the profile declares. The rows are
// checked per GPU rather than once, because the firmware table is written into
// each caller's own struct: a bridge that filled only the first device would
// still satisfy a whole-output substring match.
func nvlinkFirmware(info string, p profile.Profile) {
	ginkgo.GinkgoHelper()

	rows := p.ExpectedNvlinkFirmware()
	if len(rows) == 0 {
		ginkgo.By("nvidia-smi nvlink --info reports no firmware table")
		gomega.Expect(info).To(gomega.ContainSubstring("Firmware Version: N/A"),
			"profile %q declares no nvlink.firmware, so every GPU must report N/A:\n%s",
			p.Name, info)
		return
	}

	ginkgo.By("nvidia-smi nvlink --info reports the declared firmware versions")
	gpus := p.ExpectedGPUs()
	prev := -1
	for _, r := range rows {
		row := fmt.Sprintf("%s: %s", r.Label, r.Version)
		gomega.Expect(strings.Count(info, row)).To(gomega.Equal(gpus),
			"profile %q expected row %q on each of its %d GPUs:\n%s", p.Name, row, gpus, info)

		// nvidia-smi orders the labels by the ucodeType index the mock sends,
		// so a mis-numbered entry shows up as a row printed out of order
		// rather than as a missing one.
		at := strings.Index(info, row)
		gomega.Expect(at).To(gomega.BeNumerically(">", prev),
			"profile %q printed %q out of order:\n%s", p.Name, row, info)
		prev = at
	}

	gomega.Expect(info).NotTo(gomega.ContainSubstring("Firmware Version: N/A"),
		"profile %q declares nvlink.firmware, so no GPU may report N/A:\n%s", p.Name, info)
}

// bwModeNameRE matches the bundled nvidia-smi's own mode-name table. Matching
// the name set rather than pinning one value keeps the assertion from breaking
// when the default mode changes, while still failing loudly if the mock
// answers NOT_SUPPORTED.
var bwModeNameRE = regexp.MustCompile(`bandwidth mode: (FULL|OFF|MIN|HALF|3QUARTER)`)

// bwModeNames is the whole table. Setting each one pins the name-to-index
// mapping end to end, since nvidia-smi is what resolves a name to the index it
// sends down.
var bwModeNames = []string{"FULL", "OFF", "MIN", "HALF", "3QUARTER"}

// nvlinkBwMode asserts `nvidia-smi nvlink -gBwMode` and -sBwMode. Outside the
// gate it asserts the negative direction, which is what keeps the gate from
// silently degrading into a blanket success.
func nvlinkBwMode(ctx context.Context, k *kube.Client, pod kube.PodRef, p profile.Profile) {
	ginkgo.GinkgoHelper()

	// nvidia-smi exits non-zero after printing "not supported", which is the
	// expected outcome below the gate, so the output is the signal, not err.
	ginkgo.By("nvidia-smi nvlink -gBwMode")
	res, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-gBwMode")
	out := res.Combined()

	if !p.ReportsNvlinkBwMode() {
		gomega.Expect(out).To(gomega.MatchRegexp(`(?i)not supported`),
			"profile %q does not declare nvlink.bw_mode.scope: system, so it must not claim bandwidth-mode support:\n%s",
			p.Name, out)
		return
	}

	gomega.Expect(out).To(gomega.MatchRegexp(bwModeNameRE.String()),
		"profile %q did not report a named bandwidth mode:\n%s", p.Name, out)

	for _, mode := range bwModeNames {
		ginkgo.By("nvidia-smi nvlink -sBwMode " + mode)
		setRes, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-sBwMode", mode)
		gomega.Expect(setRes.Combined()).To(gomega.MatchRegexp(`(?i)Successfully set nvlink bandwidth mode`),
			"profile %q rejected supported bandwidth mode %q:\n%s", p.Name, mode, setRes.Combined())
	}

	// The round trip across two nvidia-smi invocations is the point of
	// persisting the mode: each invocation dlopens its own copy of the mock, so
	// a mode held in process memory would be gone by this next call.
	ginkgo.By("nvidia-smi nvlink -sBwMode survives into a separate process")
	_, _ = k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-sBwMode", "HALF")
	backRes, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-gBwMode")
	gomega.Expect(backRes.Combined()).To(gomega.MatchRegexp(`(?i)bandwidth mode:\s*HALF`),
		"profile %q lost a bandwidth mode set by a previous process:\n%s", p.Name, backRes.Combined())

	// Leave the node on the default, so a later assertion (or a re-run against
	// the same cluster) starts from FULL rather than inheriting HALF.
	_, _ = k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-sBwMode", "FULL")
}

// nvleRow matches the NVLink encryption row of `nvidia-smi nvlink --info`:
// "NVLE:" from a 580 nvidia-smi, "NVLink Encryption:" from a 615 one.
const nvleRow = `NVLE:|NVLink Encryption:`

// nvlinkInfo asserts `nvidia-smi nvlink --info` and, where it answers, the
// low-power threshold. It is independent of the bandwidth mode: the two gates
// barely overlap, since only h100 puts the mode on the node-wide pair while
// --info needs a 580 driver and NVLink links.
func nvlinkInfo(ctx context.Context, k *kube.Client, pod kube.PodRef, p profile.Profile) {
	ginkgo.GinkgoHelper()

	ginkgo.By("nvidia-smi nvlink --info reports NVLE")
	infoRes, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "--info")
	info := infoRes.Combined()
	if !p.ReportsNvlinkEncryption() {
		gomega.Expect(info).NotTo(gomega.MatchRegexp(nvleRow),
			"profile %q (%s, driver %d.x, %d links) must not report NVLE:\n%s",
			p.Name, p.Architecture(), p.DriverMajor(), p.ExpectedNV(), info)
		return
	}
	gomega.Expect(info).To(gomega.MatchRegexp(nvleRow),
		"profile %q did not report the NVLE row:\n%s", p.Name, info)

	nvlinkFirmware(info, p)

	ginkgo.By("nvidia-smi nvlink -sLowPwrThres round trip")
	lowCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lowRes, err := k.ExecTruncated(lowCtx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-sLowPwrThres", "500")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "nvidia-smi nvlink -sLowPwrThres 500 timed out or failed")
	if !p.ReportsNvlinkLowPowerThreshold() {
		gomega.Expect(lowRes.Combined()).To(gomega.MatchRegexp(`(?i)(not supported|unable to set low power threshold)`),
			"profile %q (%s) must refuse the low-power threshold:\n%s", p.Name, p.Architecture(), lowRes.Combined())
		return
	}
	gomega.Expect(lowRes.Combined()).To(gomega.MatchRegexp(`(?i)Low Power Threshold set to`),
		"profile %q rejected an in-range low-power threshold:\n%s", p.Name, lowRes.Combined())

	// `default` sends NVML_NVLINK_LOW_POWER_THRESHOLD_RESET (0xFFFFFFFF), which
	// must clear the override rather than fail range validation.
	resetRes, _ := k.ExecTruncated(ctx, pod, nvlinkLogOutputLines, "nvidia-smi", "nvlink", "-sLowPwrThres", "default")
	gomega.Expect(resetRes.Combined()).To(gomega.MatchRegexp(`(?i)reset successfully`),
		"profile %q did not reset the low-power threshold:\n%s", p.Name, resetRes.Combined())
}
