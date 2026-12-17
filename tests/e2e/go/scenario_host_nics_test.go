//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assets"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/cluster"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/diagnostics"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
)

const (
	// fakeHostNICsDir holds the generated tree and the script on the node.
	// Not /tmp: a Kind node mounts a tmpfs there, which docker cp can't see.
	fakeHostNICsDir    = "/root/mokka-e2e-fake-host-nics"
	fakeHostNICsScript = "/root/mokka-e2e-fake-host-nics.sh"

	// hostNICsCheckPod reads the merged /sys, as dranet and Topograph do.
	hostNICsCheckPod = "host-nics-sys"

	// renderedSysDir is the node agent's rendered PCI tree on the node, the
	// /sys a GPU container reads.
	renderedSysDir = nriOverlayHostPath + "/sys"
)

// A node with ConnectX NICs of its own binds them to its profile's NIC slots
// with nics.hostNICs. Kind nodes have no such NICs, so BeforeAll lays a
// generated sysfs tree (fakehost, synthetic IDs, numa_node -1 as on a VM with
// one NUMA node) over the worker's /sys, binds them, and restarts the node
// agent so it reads them: on gb300, four two-function NICs in nic0..nic3; on
// vrnvl72, eight single-function ConnectX-9 NICs in nic0..nic7. The frontend
// slot stays unbound on both. The checks then read the node the way its
// consumers do: the node agent's record and /readyz, a pod with the merged
// /sys (dranet, Topograph), and dranet's ResourceSlices with a GPU + NIC
// claim aligned on NUMA. Later specs bind a device the host lacks, and host
// NICs that share one V3.
//
// The cluster runs gb300 or vrnvl72 (E2E_PROFILES) with the GPU DRA driver,
// as `tilt ci -- --dra` rolls it out. Cleanup removes dranet, takes the fake NICs off the node and
// puts the release's values back.
var _ = Describe("Host NICs in NIC slots", Label("host-nics"), Ordered, ContinueOnFailure, func() {
	var (
		h      *harness.Harness
		node   cluster.Node
		values []byte
		tc     hostNICsCase
		// host are the fake NICs, at addresses BeforeAll picks free on the
		// node, and missing a device neither the node nor they have.
		host     []fakehost.NIC
		missing  string
		bindings []hostNICBinding
		// declared is the profile's NIC state, before any binding.
		declared nicstate.NICs
		check    kube.PodRef
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "host-nics")
		if !config.NodeNetworkSurfaces() {
			Skip("E2E_NODE_NETWORK_SURFACES is off, so nodes render no NIC slot to bind")
		}
		profiles := config.SelectedProfileNames()
		Expect(profiles).To(HaveLen(1), "the scenario runs one profile; set E2E_PROFILES to gb300 or vrnvl72")
		var ok bool
		tc, ok = hostNICsCaseFor(profiles[0])
		Expect(ok).To(BeTrue(), "the scenario binds NICs to gb300's or vrnvl72's slots; set E2E_PROFILES to one of them")
		AddReportEntry("profile", profiles[0])
		assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
		waitDRAPodsReady(ctx, h)
		node = gpuNICNode(ctx, h)
		AddReportEntry("node", node.Name)

		var err error
		values, err = h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
		Expect(err).NotTo(HaveOccurred(), "read the values of the nvml-mock release")
		// The node's own name: the V3s a slot declares derive from it.
		declared, err = source.ResolveNICs(deployedDocument(ctx, h), node.Name)
		Expect(err).NotTo(HaveOccurred(), "resolve the deployed NIC declaration")

		// Cleanups run last first: the NICs leave the node, then the
		// release's values come back, which restarts the node agent on a
		// node without them.
		DeferCleanup(func(ctx SpecContext) {
			data, err := hostNICValuesFor(values, nil)
			Expect(err).NotTo(HaveOccurred())
			setReleaseValues(ctx, h, data)
			rolloutRestart(ctx, h, nvmlMockNamespace, "nvml-mock")
		})
		DeferCleanup(func(ctx SpecContext) { removeFakeHostNICs(ctx, node.Container) })
		host, missing = installFakeHostNICs(ctx, node.Container, tc.Host)
		bindings = hostNICBindings(host)

		bindHostNICs(ctx, h, values, bindings)

		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Kube.Delete(ctx, hostNICsCheckPodManifest(node.Name))).To(Succeed(), "delete %s", hostNICsCheckPod)
		})
		check = startHostNICsCheckPod(ctx, h, node.Name)
	})

	AfterEach(func(ctx SpecContext) { collectHostNICsOnFailure(ctx, h, node) })

	It("simulates no NIC function in the host's domain and moves no domain", Label("host-nics-render"), func(ctx SpecContext) {
		Expect(movedDomains(ctx, node.Container)).To(BeEmpty(), "PCI domains the node agent moved")

		c := hostNICsComponent(ctx, h, node.Name)
		Expect(c.OK).To(BeTrue())
		for _, want := range hostNICComponentWants(host, bindings, slotNUMANodes(declared)) {
			Expect(c.Reason).To(ContainSubstring(want))
		}
		Expect(c.Reason).NotTo(ContainSubstring("Mokka V3"), "unique host V3s stay the host's")
		Expect(strings.Count(c.Reason, ";")).To(Equal(len(bindings)-1), "every slot binds and nothing is reported")
		AddReportEntry("host-nics", c.Reason)

		// The rendered tree links the node's own pci0000:00 (or the
		// platform device above it) and holds no simulated one.
		res, err := runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c",
			"find "+renderedSysDir+"/devices -maxdepth 1 -name 'pci0000:*' -type d; "+
				"find "+renderedSysDir+"/bus/pci/devices -maxdepth 1 -name '0000:*' ! -type l")
		Expect(err).NotTo(HaveOccurred(), res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(BeEmpty(), "simulated entries in domain 0000 of the rendered tree")
	})

	It("simulates no function of the unbound slots or of the bound slots' network devices", Label("host-nics-unbound"), func(ctx SpecContext) {
		res, err := h.Kube.ExecSh(ctx, check, pciDumpScript("/sys"))
		Expect(err).NotTo(HaveOccurred(), res.Combined())
		dump, err := parsePCIDump(res.Stdout)
		Expect(err).NotTo(HaveOccurred())
		shown := map[string]bool{}
		for _, f := range dump.Functions {
			shown[f.Address] = true
		}
		gone := goneSimulatedFunctions(declared, host, bindings)
		Expect(gone).NotTo(BeEmpty(), "the profile declares a frontend slot the scenario leaves unbound")
		for _, fn := range gone {
			Expect(shown).NotTo(HaveKey(fn), "%s in the merged /sys", fn)
		}
		for _, fn := range declared.Functions {
			if fn.Type == "dataDirect" && slices.ContainsFunc(bindings, func(b hostNICBinding) bool { return b.Slot == fn.Slot }) {
				Expect(shown).To(HaveKey(fn.Address), "bound slot %s's Data Direct function", fn.Slot)
			}
		}
		AddReportEntry("not simulated", gone)
	})

	It("pairs each host port with its slot's GPU through the Data Direct function's V3", Label("host-nics-pairs"), func(ctx SpecContext) {
		if !tc.DataDirect {
			Skip("the profile's slots have no Data Direct function to pair a host NIC with a GPU by V3")
		}
		res, err := h.Kube.ExecSh(ctx, check, pciDumpScript("/sys"))
		Expect(err).NotTo(HaveOccurred(), res.Combined())
		dump, err := parsePCIDump(res.Stdout)
		Expect(err).NotTo(HaveOccurred())
		got := pairNICs(dump)
		want, err := wantNICPairs(declared, host, bindings)
		Expect(err).NotTo(HaveOccurred())
		AddReportEntry("pairs", got)
		Expect(got).To(Equal(want), "the merged /sys pairs %v", got)
	})

	It("leaves the host's RDMA devices as the node has them in the merged /sys", Label("host-nics-rdma"), func(ctx SpecContext) {
		const script = `cd /sys/class && for i in infiniband/* infiniband_verbs/*; do ` +
			`[ -e "$i" ] && echo "$i $(readlink -f "$i/device" 2>/dev/null) $(cat "$i/ibdev" 2>/dev/null) $(cat "$i/dev" 2>/dev/null)"; done; true`
		inPod, err := h.Kube.ExecSh(ctx, check, script)
		Expect(err).NotTo(HaveOccurred(), inPod.Combined())
		onNode, err := runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c", script)
		Expect(err).NotTo(HaveOccurred(), onNode.Combined())
		Expect(inPod.Stdout).To(Equal(onNode.Stdout), "RDMA classes in the merged /sys and on the node")
		var names []string
		for line := range strings.Lines(inPod.Stdout) {
			names = append(names, strings.Fields(line)[0])
		}
		Expect(names).To(Equal(hostNICRDMANames(host)), "only the host's RDMA devices")
	})

	It("shows each host function its slot's NUMA node in the merged /sys only", Label("host-nics-numa"), func(ctx SpecContext) {
		numa := slotNUMANodes(declared)
		for _, b := range bindings {
			nic := host[slices.IndexFunc(host, func(n fakehost.NIC) bool { return n.Address == b.Address })]
			for _, fn := range hostNICFunctions(nic) {
				path := "/sys/bus/pci/devices/" + fn + "/numa_node"
				res, err := h.Kube.ExecSh(ctx, check, "cat "+path)
				Expect(err).NotTo(HaveOccurred(), res.Combined())
				Expect(strings.TrimSpace(res.Stdout)).To(Equal(strconv.Itoa(int(numa[b.Slot]))), "%s in the merged /sys (%s)", path, b.Slot)
				res, err = runner.RunQuiet(ctx, "docker", "exec", node.Container, "cat", path)
				Expect(err).NotTo(HaveOccurred(), res.Combined())
				Expect(strings.TrimSpace(res.Stdout)).To(Equal("-1"), "%s on the node itself", path)
			}
		}
	})

	It("lets dranet publish the slot's NUMA node, and a GPU + NIC claim on it allocate", Label("host-nics-dranet"), func(ctx SpecContext) {
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Helm.Uninstall(ctx, dranetRelease, dranetNamespace)).To(Succeed(), "uninstall dranet")
		})
		installDranet(ctx, h)
		Expect(h.Kube.Apply(ctx, dranetDeviceClassManifest)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Kube.Delete(ctx, dranetDeviceClassManifest)).To(Succeed())
		})

		addrs := make([]string, 0, hostFunctionCount(host))
		for _, nic := range host {
			addrs = append(addrs, hostNICFunctions(nic)...)
		}
		numa := slotNUMANodes(declared)
		var gpus, nics []kube.DRADevice
		Eventually(func(g Gomega) {
			devs := readSliceDevices(ctx, h)
			nics = claimableNICs(devs, node.Name, addrs)
			gpus = devicesOn(devs, draGPUDriver, node.Name)
			g.Expect(nics).To(HaveLen(len(addrs)), "dranet devices at %v: %v", addrs, describeAll(nics))
			g.Expect(gpus).NotTo(BeEmpty())
			for _, d := range nics {
				n, ok := numaNode(d)
				g.Expect(ok).To(BeTrue(), "%s publishes no NUMA node", describeDevice(d))
				g.Expect(n).To(BeEquivalentTo(numa[slotOfFunction(bindings, d.StringAttribute(dranetDriver+"/pciAddress"))]), describeDevice(d))
			}
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
		AddReportEntry("NICs", describeAll(nics))

		pin, err := gpuNUMAPin(gpus, nics)
		Expect(err).NotTo(HaveOccurred())
		claim := gpuNICClaim{
			Name: "host-nic-numa", Namespace: gpuNICNamespace, Node: node.Name,
			Constraint: numaNodeAttribute, GPUNUMA: pin, NICAddresses: addrs,
			GPUClass: draGPUDriver, NICClass: dranetDeviceClass,
		}
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Kube.Delete(ctx, claim.Manifest())).To(Succeed(), "delete %s", claim.Name)
		})
		ref := runGPUNICPod(ctx, h, claim)
		a := allocationOf(ctx, h, ref, gpus, nics)
		AddReportEntry("allocation", fmt.Sprintf("%s ; %s", describeDevice(a.GPU), describeDevice(a.NIC)))
		gpuNUMA, _ := numaNode(a.GPU)
		nicNUMA, _ := numaNode(a.NIC)
		Expect(gpuNUMA).To(Equal(pin))
		Expect(nicNUMA).To(Equal(gpuNUMA), "the NIC %s and the GPU %s", describeDevice(a.NIC), describeDevice(a.GPU))
	})

	It("reports a binding to a device the host lacks and keeps the others", Label("host-nics-invalid"), func(ctx SpecContext) {
		bad := slices.Clone(bindings)
		bad[3].Address = missing
		bindHostNICs(ctx, h, values, bad)

		want := fmt.Sprintf("%s: the host has no PCI device %s; the slot stays empty", bad[3].Slot, missing)
		c := hostNICsComponent(ctx, h, node.Name)
		Expect(c.OK).To(BeTrue(), "a bad binding never fails /readyz")
		Expect(c.Reason).To(ContainSubstring(want))
		for _, w := range hostNICComponentWants(host[:3], bad[:3], slotNUMANodes(declared)) {
			Expect(c.Reason).To(ContainSubstring(w))
		}
		AddReportEntry("host-nics", c.Reason)
		// Only the scenario node's agent, since the restart: the chart binds
		// every node, so the other worker, which has no fake NICs, reports
		// the same message, and an earlier run's Events outlive their pods.
		Eventually(func() (string, error) {
			pod, err := h.Kube.RunningPodOnNode(ctx, nvmlMockNamespace, nvmlMockSelector, node.Name)
			if err != nil {
				return "", err
			}
			return h.Kube.KubectlCombined(ctx, "get", "events", "-n", nvmlMockNamespace,
				"--field-selector", "reason="+hostnic.ReasonInvalid+",involvedObject.name="+pod,
				"-o", `jsonpath={range .items[*]}{.message}{"\n"}{end}`)
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(ContainSubstring(want), "a %s Event from the agent on %s", hostnic.ReasonInvalid, node.Name)
	})

	// Last: it puts another set of fake NICs on the node.
	It("binds host NICs that share a V3 and pairs each GPU with one NIC", Label("host-nics-shared-v3"), func(ctx SpecContext) {
		removeFakeHostNICs(ctx, node.Container)
		shared, _ := installFakeHostNICs(ctx, node.Container, sharedV3HostNICs(tc.Host))
		Expect(hostNICBindings(shared)).To(Equal(bindings), "the shared-V3 NICs take the first set's addresses")
		bindHostNICs(ctx, h, values, bindings)

		if !tc.DataDirect {
			// Nothing pairs by V3: the shared one binds as it is, with no
			// problem, and every host function shows the host's vpd.
			c := hostNICsComponent(ctx, h, node.Name)
			AddReportEntry("host-nics", c.Reason)
			for _, want := range hostNICComponentWants(shared, bindings, slotNUMANodes(declared)) {
				Expect(c.Reason).To(ContainSubstring(want))
			}
			Expect(c.Reason).NotTo(ContainSubstring("V3"), "no Mokka V3 and no V3 problem")
			res, err := runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c",
				"grep -lx vpd "+nriOverlayHostPath+"/"+syslayer.FunctionOverridesRelPath+"/*/"+syslayer.OverrideRecordName+" 2>/dev/null | wc -l")
			Expect(err).NotTo(HaveOccurred(), res.Combined())
			Expect(strings.TrimSpace(res.Stdout)).To(Equal("0"), "staged vpd overrides")
			check = startHostNICsCheckPod(ctx, h, node.Name)
			res, err = h.Kube.ExecSh(ctx, check, pciDumpScript("/sys"))
			Expect(err).NotTo(HaveOccurred(), res.Combined())
			dump, err := parsePCIDump(res.Stdout)
			Expect(err).NotTo(HaveOccurred())
			for _, nic := range shared {
				for _, fn := range hostNICFunctions(nic) {
					i := slices.IndexFunc(dump.Functions, func(f sysPCIFunction) bool { return f.Address == fn })
					Expect(i).To(BeNumerically(">=", 0), "%s in the merged /sys", fn)
					Expect(dump.Functions[i].V3).To(Equal(shared[0].V3), "%s's vpd in the merged /sys", fn)
				}
			}
			return
		}

		want := mokkaV3Want(shared, bindings, tc.DataDirect)
		Eventually(func() string { return hostNICsComponent(ctx, h, node.Name).Reason }).
			WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(ContainSubstring(want))
		AddReportEntry("host-nics", hostNICsComponent(ctx, h, node.Name).Reason)
		Eventually(func() (string, error) {
			return h.Kube.KubectlCombined(ctx, "get", "events", "-n", nvmlMockNamespace,
				"--field-selector", "reason="+hostnic.ReasonBound, "-o", `jsonpath={range .items[*]}{.message}{"\n"}{end}`)
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(ContainSubstring(want), "a %s Event", hostnic.ReasonBound)

		// The plugin binds the vpd overrides when a container starts, so the
		// check pod starts again once the agent has staged them.
		Eventually(func() (string, error) {
			res, err := runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c",
				"grep -lx vpd "+nriOverlayHostPath+"/"+syslayer.FunctionOverridesRelPath+"/*/"+syslayer.OverrideRecordName+" | wc -l")
			return strings.TrimSpace(res.Stdout), err
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(Equal(strconv.Itoa(hostFunctionCount(shared))), "a staged vpd for every host function")
		Expect(h.Kube.Delete(ctx, hostNICsCheckPodManifest(node.Name))).To(Succeed())
		check = startHostNICsCheckPod(ctx, h, node.Name)

		res, err := h.Kube.ExecSh(ctx, check, pciDumpScript("/sys"))
		Expect(err).NotTo(HaveOccurred(), res.Combined())
		dump, err := parsePCIDump(res.Stdout)
		Expect(err).NotTo(HaveOccurred())
		got := pairNICs(dump)
		AddReportEntry("pairs", got)
		wantPairs, err := wantNICPairs(declared, shared, bindings)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(wantPairs), "the merged /sys pairs %v", got)
		byGPU := gpuNICs(got)
		Expect(byGPU).To(HaveLen(len(shared)), "a GPU for each NIC")
		for gpu, nics := range byGPU {
			Expect(nics).To(HaveLen(1), "GPU %s pairs with %v", gpu, nics)
		}

		// The node's own files keep the host's V3.
		res, err = runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c", pciDumpScript("/sys"))
		Expect(err).NotTo(HaveOccurred(), res.Combined())
		onNode, err := parsePCIDump(res.Stdout)
		Expect(err).NotTo(HaveOccurred())
		for _, nic := range shared {
			for _, fn := range hostNICFunctions(nic) {
				i := slices.IndexFunc(onNode.Functions, func(f sysPCIFunction) bool { return f.Address == fn })
				Expect(i).To(BeNumerically(">=", 0), "%s on the node", fn)
				Expect(onNode.Functions[i].V3).To(Equal(shared[0].V3), "%s's vpd on the node", fn)
			}
		}
	})
})

// startHostNICsCheckPod starts the pod that reads the merged /sys on node,
// in place of an earlier one.
func startHostNICsCheckPod(ctx context.Context, h *harness.Harness, node string) kube.PodRef {
	GinkgoHelper()
	check := kube.PodRef{Namespace: gpuNICNamespace, Pod: hostNICsCheckPod}
	manifest := hostNICsCheckPodManifest(node)
	Expect(h.Kube.Delete(ctx, manifest)).To(Succeed(), "delete an earlier %s", check.Pod)
	Expect(h.Kube.Apply(ctx, manifest)).To(Succeed(), "apply %s", check.Pod)
	Eventually(func() (string, error) {
		return h.Kube.PodPhase(ctx, check.Namespace, check.Pod)
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Equal("Running"))
	return check
}

// slotOfFunction is the slot whose binding holds fn, DDDD:BB:DD.F.
func slotOfFunction(bindings []hostNICBinding, fn string) string {
	for _, b := range bindings {
		if strings.HasPrefix(fn, b.Address+".") {
			return b.Slot
		}
	}
	return ""
}

// installFakeHostNICs lays nics over the node's /sys, moved to addresses the
// node doesn't use (freeHostNICs), and returns them as laid, with a device
// address neither the node nor they have.
func installFakeHostNICs(ctx context.Context, container string, nics []fakehost.NIC) ([]fakehost.NIC, string) {
	GinkgoHelper()
	script := filepath.Join(GinkgoT().TempDir(), "fake-host-nics.sh")
	Expect(os.WriteFile(script, assets.FakeHostNICsScript, 0o755)).To(Succeed())
	res, err := runner.Run(ctx, "docker", "cp", script, container+":"+fakeHostNICsScript)
	Expect(err).NotTo(HaveOccurred(), res.Combined())

	res, err = runner.RunQuiet(ctx, "docker", "exec", container, "bash", fakeHostNICsScript, "parent")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	parent := strings.TrimSpace(res.Stdout)
	res, err = runner.RunQuiet(ctx, "docker", "exec", container, "ls", "/sys/bus/pci/devices")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	nics, missing, err := freeHostNICs(nics, strings.Fields(res.Stdout))
	Expect(err).NotTo(HaveOccurred())
	tree := GinkgoT().TempDir()
	Expect(fakehost.WriteAt(filepath.Join(tree, "src"), parent, nics)).To(Succeed())
	res, err = runner.Run(ctx, "docker", "exec", container, "mkdir", "-p", fakeHostNICsDir)
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	res, err = runner.Run(ctx, "docker", "cp", filepath.Join(tree, "src"), container+":"+fakeHostNICsDir+"/src")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	res, err = runner.Run(ctx, "docker", "exec", container, "bash", fakeHostNICsScript, "install", fakeHostNICsDir)
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	AddReportEntry("fake host NICs", fmt.Sprintf("%d at %s.., root complex below /sys/devices/%s", len(nics), nics[0].Address, parent))
	return nics, missing
}

// removeFakeHostNICs takes the fake NICs off the node.
func removeFakeHostNICs(ctx context.Context, container string) {
	GinkgoHelper()
	// The remove step's status, not rm's, is the command's.
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		"test ! -e "+fakeHostNICsScript+" || bash "+fakeHostNICsScript+" remove "+fakeHostNICsDir+"; rc=$?; rm -f "+fakeHostNICsScript+"; exit $rc")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
}

// bindHostNICs sets nics.hostNICs to bindings over values, and restarts the
// node agent: its hostPath /sys holds what the node had when it started, so
// it sees the fake NICs only once it starts again.
func bindHostNICs(ctx context.Context, h *harness.Harness, values []byte, bindings []hostNICBinding) {
	GinkgoHelper()
	data, err := hostNICValuesFor(values, bindings)
	Expect(err).NotTo(HaveOccurred())
	setReleaseValues(ctx, h, data)
	rolloutRestart(ctx, h, nvmlMockNamespace, "nvml-mock")
}

// hostNICsComponent reads the host-nics component of the node agent's
// /readyz on node.
func hostNICsComponent(ctx context.Context, h *harness.Harness, node string) componentProbe {
	GinkgoHelper()
	var c componentProbe
	Eventually(func(g Gomega) {
		pod, err := h.Kube.RunningPodOnNode(ctx, nvmlMockNamespace, nvmlMockSelector, node)
		g.Expect(err).NotTo(HaveOccurred())
		r, err := nodeAgentReadyz(ctx, h, pod)
		g.Expect(err).NotTo(HaveOccurred())
		raw, ok := r.Components[hostnic.Component]
		g.Expect(ok).To(BeTrue(), "/readyz on %s lists no %s component", pod, hostnic.Component)
		g.Expect(json.Unmarshal(raw, &c)).To(Succeed())
		g.Expect(c.Reason).To(HavePrefix("bound "), "the host NICs aren't bound yet")
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
	return c
}

// hostNICsCheckPodManifest is a pod on node with the merged /sys: the
// host-sys label and a hostPath /sys, as dranet's values give it.
func hostNICsCheckPodManifest(node string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    nvml-mock.nvidia.com/host-sys: "true"
spec:
  nodeName: %[3]s
  terminationGracePeriodSeconds: 1
  containers:
    - name: app
      image: %[4]s
      command: ["/bin/sh", "-c", "trap 'exit 0' TERM; sleep 3600 & wait"]
      volumeMounts:
        - {name: sys, mountPath: /sys, readOnly: true}
  volumes:
    - name: sys
      hostPath: {path: /sys}
`, hostNICsCheckPod, gpuNICNamespace, node, gpuNICPodImage))
}

// collectHostNICsOnFailure saves what the node agent, dranet and the claims
// say, and the node's PCI view.
func collectHostNICsOnFailure(ctx context.Context, h *harness.Harness, node cluster.Node) {
	if !CurrentSpecReport().Failed() || h == nil || h.Kube == nil {
		return
	}
	c := diagnostics.New(config.ArtifactsDir(), h.Kube, h.Cluster, "host-nics")
	c.Kubectl(ctx, "resourceslices.yaml", "get", "resourceslices", "-o", "yaml")
	c.Kubectl(ctx, "resourceclaims.yaml", "get", "resourceclaims", "-A", "-o", "yaml")
	c.Kubectl(ctx, "events.txt", "get", "events", "-n", nvmlMockNamespace)
	c.Kubectl(ctx, "nvml-mock-logs.txt", "logs", "-n", nvmlMockNamespace, "-l", nvmlMockSelector,
		"--all-containers", "--prefix", "--timestamps", "--tail=1500")
	c.Kubectl(ctx, "dranet-logs.txt", "logs", "-n", dranetNamespace, "-l", "app.kubernetes.io/name=dranet", "--tail=200")
	if node.Container != "" {
		res, _ := runner.RunQuiet(ctx, "docker", "exec", node.Container, "sh", "-c",
			"ls -l /sys/bus/pci/devices "+renderedSysDir+"/bus/pci/devices "+renderedSysDir+"/devices; ls -lR "+nriOverlayHostPath+"/"+syslayer.FunctionOverridesRelPath)
		AddReportEntry("node PCI view", res.Combined())
	}
}
