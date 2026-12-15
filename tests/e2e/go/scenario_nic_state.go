//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/declaration"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

// agentReadyz is the node agent's /readyz body.
type agentReadyz struct {
	OK         bool                       `json:"ok"`
	Components map[string]json.RawMessage `json:"components"`
}

// nodeAgentReadyz reads the node agent's /readyz on pod through the API
// server's pod proxy. An ignored NIC declaration doesn't fail the probe; it
// shows as a "nics" component.
func nodeAgentReadyz(ctx context.Context, h *harness.Harness, pod string) (agentReadyz, error) {
	port, err := h.Kube.KubectlCombined(ctx, "get", "pod", "-n", nvmlMockNamespace, pod, "-o",
		`jsonpath={.spec.initContainers[?(@.name=="node-agent")].ports[?(@.name=="health")].containerPort}`+
			`{.spec.containers[?(@.name=="node-agent")].ports[?(@.name=="health")].containerPort}`)
	if err != nil {
		return agentReadyz{}, fmt.Errorf("read the node agent's health port on %s: %w: %s", pod, err, port)
	}
	body, err := h.Kube.KubectlCombined(ctx, "get", "--raw",
		fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%s/proxy/readyz", nvmlMockNamespace, pod, strings.TrimSpace(port)))
	if err != nil {
		return agentReadyz{}, fmt.Errorf("read /readyz on %s: %w: %s", pod, err, body)
	}
	var r agentReadyz
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return agentReadyz{}, fmt.Errorf("parse /readyz on %s: %w: %s", pod, err, body)
	}
	return r, nil
}

// nicFunctionsByProfile pins how many NIC functions each slotted profile's
// default configuration renders, as its capture shows, so a resolver bug
// can't move the expectation with it.
var nicFunctionsByProfile = map[string]int{"gb300": 11, "vrnvl72": 12}

// renderedNICs is the NIC state node agents render for profile: what the
// deployed config document resolves to, or none with the NodeNetworkSurfaces
// gate off. Addresses and counts don't depend on the node, so any name serves.
func renderedNICs(ctx context.Context, h *harness.Harness, profile string) nicstate.NICs {
	GinkgoHelper()
	if !config.NodeNetworkSurfaces() {
		return nicstate.NICs{}
	}
	nics, err := source.ResolveNICs(deployedDocument(ctx, h), "e2e")
	Expect(err).NotTo(HaveOccurred(), "resolve the deployed NIC declaration")
	if want, ok := nicFunctionsByProfile[profile]; ok {
		Expect(nics.Functions).To(HaveLen(want), "NIC functions of profile %s", profile)
	}
	return nics
}

// deployedDocument is the nvml-mock config document node agents read.
func deployedDocument(ctx context.Context, h *harness.Harness) []byte {
	GinkgoHelper()
	doc, err := h.Kube.ConfigMapData(ctx, nvmlMockNamespace, "nvml-mock-config", "config.yaml")
	Expect(err).NotTo(HaveOccurred(), "read the nvml-mock config document")
	return []byte(doc)
}

// nicPCI is what the NIC tree adds to the rendered PCI tree: how many
// functions (root ports, NIC switch ports and NIC functions), and how many
// root complexes they are in that no GPU is.
func nicPCI(nics nicstate.NICs) (functions, roots int) {
	gpuRoots := map[string]bool{}
	for _, g := range nics.GPUs {
		gpuRoots[g.RootComplex] = true
	}
	nicRoots := map[string]bool{}
	add := func(rc string) {
		if !gpuRoots[rc] {
			nicRoots[rc] = true
		}
	}
	for _, rp := range nics.RootPorts {
		add(rp.RootComplex)
	}
	for _, b := range nics.Bridges {
		add(b.RootComplex)
	}
	for _, f := range nics.Functions {
		add(f.RootComplex)
	}
	return len(nics.RootPorts) + len(nics.Bridges) + len(nics.Functions), len(nicRoots)
}

// waitNoNICError waits until every node agent's /readyz is OK and names no
// ignored NIC declaration. A profile without NIC slots has none to ignore.
//
// A hand-edited ConfigMap isn't tested here: Helm applies the ConfigMap
// server-side, so the edit would own the field and fail every later helm
// upgrade in the cluster. internal/agent/source covers a bad edit through
// the file source, Events included.
func waitNoNICError(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	Eventually(func() error {
		pods, err := h.Kube.RunningPodNames(ctx, nvmlMockNamespace, nvmlMockSelector)
		if err != nil {
			return err
		}
		if len(pods) == 0 {
			return errors.New("no running nvml-mock pods")
		}
		for _, pod := range pods {
			r, err := nodeAgentReadyz(ctx, h, pod)
			if err != nil {
				return err
			}
			if !r.OK {
				return fmt.Errorf("%s: /readyz is not OK: %v", pod, r.Components)
			}
			if nics, has := r.Components["nics"]; has {
				return fmt.Errorf("%s: /readyz names an ignored NIC declaration: %s", pod, nics)
			}
		}
		return nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
}

// recordPath is where the node agent records the PCI domains it moved.
var recordPath = "/var/lib/nvml-mock/" + pcidomain.RecordFile

// remapMessage matches one move in the pci-domains reason, as
// agent.PCIDomainRemap.Message words it.
var remapMessage = regexp.MustCompile(`PCI domain [0-9a-f]{4} renders as [0-9a-f]{4}: `)

// componentProbe is one /readyz component.
type componentProbe struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

// requirePCIDomainsMoved checks what the node agent on pod's node did about
// the PCI domains its profile declares and its host uses. Its pci-domains
// component is OK, or off with the reason the gate or the profile gives; a
// host Mellanox NIC in a declared domain only shows in the reason, since no
// move can hide it. On a node that moved a domain, the record names every
// move /readyz reports, the agent's pod has an Event for it, no rendered
// function is left in it, and every NIC function the deployed document
// resolves is rendered at its moved address.
func requirePCIDomainsMoved(ctx context.Context, h *harness.Harness, pod kube.PodRef) {
	GinkgoHelper()
	node, err := h.Kube.PodNode(ctx, pod.Namespace, pod.Pod)
	Expect(err).NotTo(HaveOccurred())
	agentPod, err := h.Kube.RunningPodOnNode(ctx, nvmlMockNamespace, nvmlMockSelector, node)
	Expect(err).NotTo(HaveOccurred())
	r, err := nodeAgentReadyz(ctx, h, agentPod)
	Expect(err).NotTo(HaveOccurred())
	raw, listed := r.Components[agent.PCIDomainsComponent]
	Expect(listed).To(BeTrue(), "/readyz on %s lists no %s component: %v", agentPod, agent.PCIDomainsComponent, r.Components)
	var component componentProbe
	Expect(json.Unmarshal(raw, &component)).To(Succeed())
	Expect(component.OK).To(BeTrue(), "%s degraded on %s: %s", agent.PCIDomainsComponent, agentPod, component.Reason)

	// A configured discovery selector enables remapping before any pod matches.
	args, err := h.Kube.KubectlCombined(ctx, "get", "pod", agentPod, "-n", nvmlMockNamespace, "-o",
		`jsonpath={.spec.initContainers[?(@.name=="node-agent")].command}{.spec.containers[?(@.name=="node-agent")].command}`)
	Expect(err).NotTo(HaveOccurred())
	if !strings.Contains(args, "--pci-discovery") {
		if !config.NodeNetworkSurfaces() {
			Expect(component.Reason).To(Equal("off: "+pcidomain.OffGate), agentPod)
			return
		}
		if !declaration.DeclaresSlots(deployedDocument(ctx, h)) {
			Expect(component.Reason).To(Equal("off: "+pcidomain.OffNoSlots), agentPod)
			return
		}
	}

	Expect(component.Reason).NotTo(HavePrefix("off:"), agentPod)
	record := pciDomainRecord(ctx, h, pod)
	moved := pcidomain.MapOf(agent.PCIDomainState{Remaps: record.Remaps})
	AddReportEntry("PCI domains moved on "+node, record.Remaps)
	for _, remap := range record.Remaps {
		Expect(component.Reason).To(ContainSubstring(remap.Message()), agentPod)
	}
	// And the other way: every move /readyz reports is in the record, so a
	// missing or partial record fails on a host that moves a domain.
	Expect(remapMessage.FindAllString(component.Reason, -1)).To(HaveLen(len(record.Remaps)),
		"moves in %s's reason on %s, against the record %v", agent.PCIDomainsComponent, agentPod, record.Remaps)
	if len(moved) > 0 {
		events, err := h.Kube.KubectlCombined(ctx, "get", "events", "-n", nvmlMockNamespace, "-o", "name",
			"--field-selector", "involvedObject.name="+agentPod+",reason="+agent.ReasonPCIDomainRemapped)
		Expect(err).NotTo(HaveOccurred(), events)
		Expect(strings.TrimSpace(events)).NotTo(BeEmpty(), "no %s Event on %s", agent.ReasonPCIDomainRemapped, agentPod)
	}

	ls, err := h.Kube.ExecSh(ctx, pod, "ls "+assertions.PCIDevicesDir)
	Expect(err).NotTo(HaveOccurred(), ls.Combined())
	rendered := strings.Fields(ls.Stdout)
	for _, addr := range rendered {
		d, ok := pcidomain.Domain(addr)
		Expect(ok).To(BeTrue(), addr)
		Expect(moved).NotTo(HaveKey(d), "%s is rendered in a domain the node moved", addr)
	}
	for _, f := range renderedNICs(ctx, h, "").Functions {
		Expect(rendered).To(ContainElement(moved.Addr(f.Address)), "NIC function declared at %s", f.Address)
	}
}

// pciDomainRecord is the record of the PCI domains the node agent on pod's
// node moved; empty when it moved none.
func pciDomainRecord(ctx context.Context, h *harness.Harness, pod kube.PodRef) pcidomain.Record {
	GinkgoHelper()
	// A node that moved nothing has no record.
	res, err := h.Kube.ExecSh(ctx, pod, "cat "+recordPath+" 2>/dev/null || true")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	var record pcidomain.Record
	Expect(yaml.Unmarshal([]byte(res.Stdout), &record)).To(Succeed(), res.Stdout)
	return record
}

// requireNICsBelowTheirParents checks the NIC tree pod sees: every NIC
// function, switch port and rendered GPU sits below the port the deployed
// document puts it under, so a consumer that walks up from a NIC finds the
// switch it shares with a GPU, and a function with VPD has a vpd file only
// root can read. The unit tests decode the VPD; the pod may not read it.
func requireNICsBelowTheirParents(ctx context.Context, h *harness.Harness, pod kube.PodRef) {
	GinkgoHelper()
	nics := renderedNICs(ctx, h, "")
	if len(nics.Functions) == 0 {
		Skip("the node renders no NIC functions")
	}
	moved := pcidomain.MapOf(agent.PCIDomainState{Remaps: pciDomainRecord(ctx, h, pod).Remaps})

	res, err := h.Kube.ExecSh(ctx, pod, "for d in "+assertions.PCIDevicesDir+"/*; do "+
		`p=$(readlink -f "$d"); p=${p%/*}; echo "${d##*/} ${p##*/}"; done`)
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	parents := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			parents[f[0]] = f[1]
		}
	}
	for addr, parent := range wantParents(&nics, moved, parents) {
		Expect(parents).To(HaveKeyWithValue(addr, parent), "%s sits below %s", addr, parent)
	}
	for _, f := range nics.Functions {
		if len(f.VPD) > 0 {
			requireRootOnlyVPD(ctx, h, pod, moved.Addr(f.Address))
		}
	}
}

// wantParents is the parent the deployed document gives each NIC function,
// switch port and rendered GPU, at its rendered address.
func wantParents(nics *nicstate.NICs, moved pcidomain.Map, rendered map[string]string) map[string]string {
	want := map[string]string{}
	for _, b := range nics.Bridges {
		want[moved.Addr(b.Address)] = moved.Addr(b.Parent)
	}
	for _, f := range nics.Functions {
		if f.Parent != "" {
			want[moved.Addr(f.Address)] = moved.Addr(f.Parent)
		}
	}
	for _, g := range nics.GPUs {
		// A GPU GPU_COUNT leaves out isn't rendered.
		if addr := strings.ToLower(moved.Addr(g.Address)); g.Parent != "" && rendered[addr] != "" {
			want[addr] = strings.ToLower(moved.Addr(g.Parent))
		}
	}
	return want
}

// requireRootOnlyVPD checks that the function at addr has a vpd file only root
// can read, and that it isn't empty.
func requireRootOnlyVPD(ctx context.Context, h *harness.Harness, pod kube.PodRef, addr string) {
	GinkgoHelper()
	st, err := h.Kube.ExecSh(ctx, pod, "stat -c '%a %s' "+assertions.PCIDevicesDir+"/"+addr+"/vpd")
	Expect(err).NotTo(HaveOccurred(), st.Combined())
	fields := strings.Fields(st.Stdout)
	Expect(fields).To(HaveLen(2), st.Stdout)
	Expect(fields[0]).To(Equal("600"), "%s/vpd mode", addr)
	Expect(fields[1]).NotTo(Equal("0"), "%s/vpd is empty", addr)
}

// rdmaDevicesByProfile pins the RDMA devices a slotted profile's default
// configuration renders, as its capture names them, so a resolver bug can't
// move the expectation with it.
var rdmaDevicesByProfile = map[string][]string{
	"gb300":   {"mlx5_0", "mlx5_1", "mlx5_2", "mlx5_3", "mlx5_4", "mlx5_5"},
	"vrnvl72": vrnvl72.NICRDMADevices(),
}

// withRenderedNICs returns p as the nodes render it. A node whose profile
// declares NIC slots, with the NodeNetworkSurfaces gate on, renders the RDMA
// devices and netdevs its NIC declaration resolves in place of the profile's
// infiniband block; every other node renders the block as before.
func withRenderedNICs(ctx context.Context, h *harness.Harness, p profile.Profile) profile.Profile {
	GinkgoHelper()
	if !config.NodeNetworkSurfaces() || !declaration.DeclaresSlots(deployedDocument(ctx, h)) {
		return p
	}
	nics := renderedNICs(ctx, h, p.Name)
	if names, ok := rdmaDevicesByProfile[p.Name]; ok {
		got := make([]string, 0, len(nics.Devices))
		for _, d := range nics.Devices {
			got = append(got, d.Name)
		}
		Expect(got).To(Equal(names), "RDMA devices of profile %s", p.Name)
	}
	want := profile.NICs{Netdevs: len(nics.Netdevs)}
	for _, d := range nics.Devices {
		want.HCAs = append(want.HCAs, d.Name)
		for _, port := range d.Ports {
			want.Ports++
			if port.Technology == v1alpha1.NICTechnologyIB {
				want.IBPorts++
			}
		}
	}
	AddReportEntry("RDMA devices from NIC slots", want)
	return p.WithNICs(want)
}
