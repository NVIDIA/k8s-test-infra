//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"regexp"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

const (
	// vgpuProfile is fixed rather than iterated: the type list is the
	// install's, so the board under it changes nothing the scenario asserts.
	vgpuProfile         = "a100"
	vgpuTypeName        = "NVIDIA A100-4C"
	vgpuInstancesPerGPU = 2
	vgpuHostDriver      = "550.163.01"
	vgpuHostBranch      = "r550_00"
	vgpuLicensedProduct = "NVIDIA Virtual Compute Server"

	// GPU 0's two instances: the first entry declares guest load and turns
	// accounting on, the second is left idle.
	vgpuBusyInstance = "1001"
	vgpuIdleInstance = "1002"
)

var mdevUUIDLine = regexp.MustCompile(`MDEV UUID\s+:\s+[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

const vgpuHostValues = `gpu:
  vgpu:
    mode: host
    hostVgpuMode: sriov
    types:
      - id: 474
        name: "NVIDIA A100-4C"
        framebuffer_mib: 4096
        max_instances: 10
        license: "NVIDIA-Virtual-Compute-Server,9.0"
    instances:
      - type: "NVIDIA A100-4C"
        utilization: {sm: 40, memory: 25, encoder: 10, decoder: 5}
        accounting_mode: enabled
      - type: "NVIDIA A100-4C"
`

// vgpuHeterogeneousValues runs a 10C instance pinned at placement 4 in
// heterogeneous mode, so a 4C instance can still join it.
const vgpuHeterogeneousValues = `gpu:
  vgpu:
    mode: host
    hostVgpuMode: sriov
    heterogeneousMode: true
    types:
      - {id: 474, name: "NVIDIA A100-4C", framebuffer_mib: 4096, max_instances: 8, placement_size: 1, placements: [0, 1, 2, 3, 4, 5, 6, 7]}
      - {id: 476, name: "NVIDIA A100-10C", framebuffer_mib: 10240, max_instances: 4, placement_size: 2, placements: [0, 2, 4, 6]}
    instances:
      - type: "NVIDIA A100-10C"
        placements: [4]
`

const vgpuGuestValues = `gpu:
  vgpu:
    mode: guest
    guest:
      host_driver_version: "550.163.01"
      host_driver_branch: "r550_00"
      license:
        product: "NVIDIA Virtual Compute Server"
        state: licensed
`

// vGPU scenario (#376). Both sides of the hypervisor are asserted through the
// consumers that read them on real hardware: nvidia-smi on the host, and
// nvidia-smi plus the GPU Operator's GPU Feature Discovery in the guest, whose
// vgpu.* labels come from the PCI capability rather than from NVML.
var _ = Describe("nvml-mock vGPU", Label("vgpu"), Ordered, func() {
	var (
		h    *harness.Harness
		p    profile.Profile
		node string
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "vgpu")
		node = migTargetNode(ctx, h)
		p = loadProfile(vgpuProfile)
	})

	AfterAll(func(ctx SpecContext) {
		installNvmlMock(ctx, h, p, "")
	})

	Context("host", Label("vgpu-host"), Ordered, func() {
		BeforeAll(func(ctx SpecContext) {
			installNvmlMock(ctx, h, p, vgpuHostValues)
		})

		It("lists every configured instance under nvidia-smi vgpu", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "vgpu")
			Expect(strings.Count(out, vgpuTypeName)).To(Equal(p.ExpectedGPUs()*vgpuInstancesPerGPU),
				"one row per instance on every GPU:\n%s", out)
		})

		It("reports the GPU as a vGPU host in nvidia-smi -q", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "-q", "-i", "0")
			Expect(out).To(MatchRegexp(`Virtualization Mode\s+:\s+Host VGPU`))
			Expect(out).To(MatchRegexp(`Host VGPU Mode\s+:\s+SR-IOV`))
		})

		It("details each instance under nvidia-smi vgpu -q", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "vgpu", "-q", "-i", "0")
			Expect(out).To(MatchRegexp(`Active vGPUs\s+:\s+` + strconv.Itoa(vgpuInstancesPerGPU)))
			Expect(out).To(MatchRegexp(`vGPU Name\s+:\s+` + regexp.QuoteMeta(vgpuTypeName)))
			Expect(out).To(MatchRegexp(`Guest Driver Version\s+:\s+N/A`))
		})

		It("reports each instance's monitoring detail under nvidia-smi vgpu -q", func(ctx SpecContext) {
			instances := vgpuQueryInstances(nvidiaSMIOnNode(ctx, h, node, "vgpu", "-q", "-i", "0"))
			Expect(instances).To(HaveKey(vgpuBusyInstance))
			Expect(instances).To(HaveKey(vgpuIdleInstance))
			for id, block := range instances {
				Expect(block).To(MatchRegexp(mdevUUIDLine.String()), "vGPU %s: mdev UUID under KVM", id)
				Expect(block).To(MatchRegexp(`Bus Id\s+:\s+00000000:00:00\.0`), "vGPU %s: no guest driver", id)
				Expect(block).To(MatchRegexp(`License Status\s+:\s+Licensed`), "vGPU %s", id)
				Expect(regexp.MustCompile(`Active Sessions\s+:\s+0`).FindAllString(block, -1)).To(HaveLen(2),
					"vGPU %s: no encoder or FBC session", id)
			}

			busy := instances[vgpuBusyInstance]
			Expect(busy).To(MatchRegexp(`Accounting Mode\s+:\s+Enabled`))
			Expect(busy).To(MatchRegexp(`GPU\s+:\s+40 %`))
			Expect(busy).To(MatchRegexp(`Memory\s+:\s+25 %`))
			Expect(busy).To(MatchRegexp(`Encoder\s+:\s+10 %`))
			Expect(busy).To(MatchRegexp(`Decoder\s+:\s+5 %`))

			idle := instances[vgpuIdleInstance]
			Expect(idle).To(MatchRegexp(`Accounting Mode\s+:\s+Disabled`))
			Expect(idle).To(MatchRegexp(`GPU\s+:\s+0 %`))
		})

		It("samples each instance under nvidia-smi vgpu -u", func(ctx SpecContext) {
			rows := vgpuSampleRows(ctx, h, node, "-u")
			Expect(rows).To(HaveKeyWithValue(vgpuBusyInstance, []string{"40", "25", "10", "5", "0", "0"}))
			Expect(rows).To(HaveKeyWithValue(vgpuIdleInstance, []string{"0", "0", "0", "0", "0", "0"}))
		})

		It("lists no guest process or encoder session", func(ctx SpecContext) {
			for _, flag := range []string{"-p", "-es"} {
				rows := vgpuSampleRows(ctx, h, node, flag)
				Expect(rows).NotTo(BeEmpty(), "nvidia-smi vgpu %s printed no rows", flag)
				for id, cols := range rows {
					Expect(cols).To(HaveEach("-"), "nvidia-smi vgpu %s: row %s", flag, id)
				}
			}
		})

		It("reports no mdev UUID once the hypervisor is not KVM", Label("runtime-control"), func(ctx SpecContext) {
			nvmlMockCtlOnNode(ctx, h, node, "set", "--gpu", "0", "virtualization.vgpu.hypervisor=vmware")
			DeferCleanup(func(ctx SpecContext) { resetRuntimeOverridesOnNode(ctx, h, node) })

			target := nvmlPodOnNode(ctx, h, node)
			// An exec that fails while the override propagates is retried, not
			// taken as the spec failing.
			Eventually(func(g Gomega) {
				res, err := h.Kube.ExecQuiet(ctx, target, "nvidia-smi", "vgpu", "-q", "-i", "0")
				g.Expect(err).NotTo(HaveOccurred(), "nvidia-smi vgpu -q in %s: %s", target.Pod, res.Combined())
				g.Expect(res.Combined()).NotTo(ContainSubstring("MDEV UUID"), "only KVM has mediated devices")
			}).WithContext(ctx).WithTimeout(runtimeTTLTimeout).WithPolling(runtimeTTLPoll).Should(Succeed())
			Expect(nvidiaSMIOnNode(ctx, h, node, "vgpu", "-q", "-i", "0")).
				To(MatchRegexp(`Accounting Mode\s+:\s+Enabled`), "the override leaves the instances alone")
		})

		It("lists the supported and creatable types", func(ctx SpecContext) {
			Expect(nvidiaSMIOnNode(ctx, h, node, "vgpu", "-s", "-i", "0")).To(ContainSubstring(vgpuTypeName))
			Expect(nvidiaSMIOnNode(ctx, h, node, "vgpu", "-c", "-i", "0")).To(ContainSubstring(vgpuTypeName),
				"two of ten slots used, so the running type is still creatable")
			verbose := nvidiaSMIOnNode(ctx, h, node, "vgpu", "-s", "-v", "-i", "0")
			Expect(verbose).To(MatchRegexp(`vGPU Type ID\s+:\s+0x1da`))
			Expect(verbose).To(MatchRegexp(`Max Instances\s+:\s+10`))
		})
	})

	Context("heterogeneous host", Label("vgpu-host", "vgpu-heterogeneous"), Ordered, func() {
		BeforeAll(func(ctx SpecContext) {
			installNvmlMock(ctx, h, p, vgpuHeterogeneousValues)
		})

		It("reports the instance's placement under nvidia-smi vgpu -q", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "vgpu", "-q", "-i", "0")
			Expect(out).To(MatchRegexp(`vGPU Name\s+:\s+NVIDIA A100-10C`))
			Expect(out).To(MatchRegexp(`Placement ID\s+:\s+4\b`), "the instance sits where the values pin it:\n%s", out)
		})

		It("lists another type beside the running one under nvidia-smi vgpu -c", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "vgpu", "-c", "-i", "0")
			Expect(out).To(ContainSubstring("NVIDIA A100-4C"), "heterogeneous mode lets a 4C instance join the 10C one:\n%s", out)
			Expect(out).To(ContainSubstring("NVIDIA A100-10C"))
		})
	})

	Context("guest", Label("vgpu-guest"), Ordered, func() {
		BeforeAll(func(ctx SpecContext) {
			installNvmlMock(ctx, h, p, vgpuGuestValues)
		})

		It("reports a licensed vGPU in nvidia-smi -q", func(ctx SpecContext) {
			out := nvidiaSMIOnNode(ctx, h, node, "-q", "-i", "0")
			Expect(out).To(MatchRegexp(`Virtualization Mode\s+:\s+VGPU`))
			Expect(out).To(MatchRegexp(`Product Name\s+:\s+` + regexp.QuoteMeta(vgpuLicensedProduct)))
			Expect(out).To(MatchRegexp(`License Status\s+:\s+Licensed \(Expiry: Permanent\)`))
		})

		It("is labelled a vGPU by the GPU Operator's GPU Feature Discovery", func(ctx SpecContext) {
			// Fails rather than skips without the operator: the job installs it,
			// and a spec that skips in CI asserts nothing.
			gfdPodRef(ctx, h, node)
			assertions.WaitGFDLabels(ctx, h.Kube, node, map[string]string{
				"nvidia.com/vgpu.present":             "true",
				"nvidia.com/vgpu.host-driver-version": vgpuHostDriver,
				"nvidia.com/vgpu.host-driver-branch":  vgpuHostBranch,
			}, config.ReadyTimeout(), config.PollInterval())
		})
	})
})

// vgpuQueryInstances keys each instance's block of `nvidia-smi vgpu -q` by
// its vGPU ID, so an assertion cannot match another instance's values.
func vgpuQueryInstances(out string) map[string]string {
	header := regexp.MustCompile(`(?m)^\s*vGPU ID\s+:\s+(\d+)\s*$`)
	starts := header.FindAllStringSubmatchIndex(out, -1)
	blocks := make(map[string]string, len(starts))
	for i, m := range starts {
		end := len(out)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		blocks[out[m[2]:m[3]]] = out[m[1]:end]
	}
	return blocks
}

// vgpuSampleRows runs a looping `nvidia-smi vgpu <flag>` view on GPU 0 for one
// sampling round. The view never exits on its own, so the round is cut off by
// head, and timeout bounds a view that prints fewer rows than asked for.
func vgpuSampleRows(ctx SpecContext, h *harness.Harness, node, flag string) map[string][]string {
	GinkgoHelper()
	pod := nvmlPodOnNode(ctx, h, node)
	cmd := "timeout 10 nvidia-smi vgpu -i 0 " + flag + " | head -n " + strconv.Itoa(2+vgpuInstancesPerGPU)
	By(cmd)
	res, err := h.Kube.ExecSh(ctx, pod, cmd)
	Expect(err).NotTo(HaveOccurred(), "%s: %s", cmd, res.Combined())
	return parseVgpuSampleRows(res.Stdout)
}

// parseVgpuSampleRows returns the data columns of a `nvidia-smi vgpu` sample
// table after the GPU index and vGPU ID, keyed by vGPU ID. A row whose vGPU ID
// is "-" names no instance, so it is keyed by its line number instead.
func parseVgpuSampleRows(out string) map[string][]string {
	rows := map[string][]string{}
	for i, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		key := fields[1]
		if key == "-" {
			key = "line" + strconv.Itoa(i)
		}
		rows[key] = fields[2:]
	}
	return rows
}
