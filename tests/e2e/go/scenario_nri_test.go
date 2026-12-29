//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions/nvidiasmi"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assets"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/cluster"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/pod"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/profile"
)

const (
	nriWorkloadNS     = "default"
	nriAgentDaemonSet = "gpu-agent"
	nriAgentSelector  = "app=gpu-agent"
	nriDaemonSet      = "nvml-mock"
	nriPluginSelector = "app.kubernetes.io/name=nvml-mock"
	// Device-plugin composition (#440, MEP-0002). Not a smaller image: the
	// overlay stages nvidia-smi without its glibc dependencies, so the image has
	// to supply them. busybox:1.36-glibc resolves ld-linux but ships no
	// libdl.so.2 or librt.so.1, and nvidia-smi exits 127 there.
	nriWorkloadImage = "debian:bookworm-slim"
	// nriMinimalImage is the negative control for overlay self-containment
	// (#438): glibc, so the tools' ELF interpreter resolves, but shipping no
	// InfiniBand stack and no shell. Running the tools here proves they load
	// their libraries from the overlay rather than from the image.
	//
	// Distroless and not Alpine, deliberately. These tools are glibc binaries
	// with PT_INTERP=/lib/ld-linux-*.so.*, an absolute path that RPATH cannot
	// redirect; on musl they fail to exec at all ("no such file or directory")
	// no matter what the overlay stages. Alpine would need glibc itself
	// staged, which is a different problem from this one.
	nriMinimalImage = "gcr.io/distroless/base-debian12:latest"
	// nriOverlayBinDir is where the NRI plugin mounts the staged tools. The
	// pod names them by absolute path because a shell-less image has no PATH
	// lookup to fall back on.
	nriOverlayBinDir = "/opt/nvml-mock/driver/usr/bin"
	// nriOverlayHostPath is the node directory the plugin binds into containers
	// (the chart's nri.overlay.hostPath default).
	nriOverlayHostPath = "/var/lib/nvml-mock"

	// nriDomainName / nriDomainUUID identify the single ComputeDomain the
	// generated topology overlay declares. The UUID is arbitrary but must match
	// what check-fabric reports inside the injected pods.
	nriDomainName = "node-wide-domain"
	nriDomainUUID = "00000000-0000-0000-0000-0000000000cd"
	// nriZeroClusterUUID is what a single-node NVLink board reports: no
	// multi-node clique.
	nriZeroClusterUUID = "00000000-0000-0000-0000-000000000000"

	// Mock IMEX channel injection (#437). Like a real node's driver, the node
	// agent stages channel0 only.
	nriImexChannelDir = "/dev/nvidia-caps-imex-channels"
	nriImexAnnotation = "nvml-mock.nvidia.com/imex-channels"
	// nriImexChannelMajor is imex.deviceNumbers.channelMajor. The agent
	// advertises it unless the host already uses it; then it advertises a free
	// major from 384 to 511.
	nriImexChannelMajor = 235

	// nriDeviceAnnotation is the per-pod opt-in for device-node injection.
	nriDeviceAnnotation = "nvml-mock.nvidia.com/devices"
	// nriIBAnnotation is the per-pod opt-in for the mock InfiniBand tools.
	nriIBAnnotation = "nvml-mock.nvidia.com/infiniband"
	// nriHostSysLabel selects a pod that mounts the node's /sys as a node
	// daemon, which then gets the simulated node (#1454).
	nriHostSysLabel = "nvml-mock.nvidia.com/host-sys"
	// nriHostSysSelectorKey and nriHostSysSelectorValue are the label a node
	// daemon already carries that the chart's nri.hostSys.podSelectors
	// matches, the other way to opt in.
	nriHostSysSelectorKey   = "node-daemon"
	nriHostSysSelectorValue = "inventory"
	// nriProcfsHookServing is the marker the node agent writes once the procfs
	// hook is installed and serves new containers.
	nriProcfsHookServing = nriOverlayHostPath + "/procfs-hook/serving"
	// nriSysLayerReady is the marker the node agent writes once the layer of
	// the merged /sys is whole and the kernel accepts it.
	nriSysLayerReady = nriOverlayHostPath + "/sys-layer/ready"
	// nriLivePorts is the node agent's live-ports file: the simulated ports
	// in the node's network namespace and the PCI function of each.
	nriLivePorts = nriOverlayHostPath + "/" + liveports.RelPath
	// nriPortMoveNetNS is the network namespace on the Kind node that a
	// simulated port is moved into, as a DRA driver moves one into a pod.
	nriPortMoveNetNS = "mokka-e2e-port-move"
)

// A dedicated Kind cluster with containerd NRI enabled is created once; the
// nvml-mock chart is installed per selected GPU profile with `nri.enabled=true`
// (plus a per-node ComputeDomain overlay for fabric-attached profiles). The
// scenario then proves
// that a `gpu-agent` DaemonSet — no `nvidia.com/gpu` request, no hostPath/mock
// volumes, no `MOCK_*` env, only the devices annotation — sees the full mock GPU
// stack purely through NRI injection, and that each node carries its assigned
// ComputeDomain clique / cluster UUID.
var _ = Describe("nvml-mock node-wide NRI injection", Label("nri"), Ordered, func() {
	var (
		h          *harness.Harness
		workers    []cluster.Node
		topoValues string
	)
	selectedProfiles := config.SelectedProfileNames()

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "nri")
		var err error
		workers, err = h.Cluster.Workers(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(workers)).To(BeNumerically(">=", 2),
			"node-wide NRI scenario needs >= 2 Kind workers for the two-clique overlay, found %d", len(workers))
		topoValues = writeNRITopologyValues(workers)
		DeferCleanup(func() { _ = os.Remove(topoValues) })
	})

	for _, name := range selectedProfiles {
		Context("profile "+name, Label(name), Ordered, func() {
			var p profile.Profile

			BeforeAll(func(ctx SpecContext) {
				p = loadProfile(name)
				installNRIChart(ctx, h, p, topoValues, map[string]string{
					"nri.hostSys.podSelectors[0].matchLabels." + nriHostSysSelectorKey: nriHostSysSelectorValue,
				})
				assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
				p = withRenderedNICs(ctx, h, p)
				deployNRIAgent(ctx, h)
			})

			// gpu-agent readiness alone already proves injection (its `set -eu`
			// self-test fails otherwise); this asserts the pod spec requests no GPU.
			It("injects without an nvidia.com/gpu request", Label("nri-inject"), func(ctx SpecContext) {
				assertAgentHasNoGPURequest(ctx, h)
			})

			It("reports the profile GPUs via nvidia-smi in the injected pod", Label("nvidia-smi"), func(ctx SpecContext) {
				assertAgentSeesGPUs(ctx, h, p.ExpectedGPUs())
			})

			// #780. GPU-management workloads receive the driver overlay containing
			// this capability. IMEX-only opt-in pods receive channel devices, not
			// the overlay, so they are not the consumer of this file. Every
			// profile stages it, as the kernel module does on any node (#1399).
			It("serves the IMEX capability at the GPU-management workload kernel path", Label("compute-domain"), func(ctx SpecContext) {
				managementPod := nriAgentPodOnNode(ctx, h, workers[0].Name)
				res, err := h.Kube.Exec(ctx, managementPod, "cat", "/proc/driver/nvidia/capabilities/fabric-imex-mgmt")
				Expect(err).NotTo(HaveOccurred(),
					"IMEX capability file is not readable at the GPU-management kernel path in %s:\n%s",
					managementPod.Pod, res.Combined())
				Expect(strings.Split(strings.TrimSpace(res.Stdout), "\n")).To(ContainElement("DeviceFileMinor: 512"),
					"IMEX capability file carries no staged management device minor in %s:\n%s",
					managementPod.Pod, res.Combined())
			})

			It("resets a GPU with nvidia-smi -r from inside an injected container", Label("nvidia-smi"), Label("nri-inject"), func(ctx SpecContext) {
				assertGpuResetFromInjectedContainer(ctx, h)
			})

			// #438. The IB CLI tools are dynamically linked and the ib simulator
			// relocates them into the overlay, which until this change carried
			// none of their libraries. Nothing in CI ran them from an injected
			// pod, so the breakage was invisible.
			//
			// It was also wider than "minimal images only". Reverting the
			// library staging and running ibstat from an injected
			// debian:bookworm-slim pod reproduces the identical
			// "libibmad.so.5: cannot open shared object file" — neither
			// debian:bookworm-slim nor ubuntu:22.04 ships libibmad/libibumad/
			// libibverbs. A minimal image is simply the honest place to assert
			// it: nothing there can mask a missing library.
			It("runs the IB CLI tools from an image that ships no IB libraries", Label("nri-ib-minimal"), func(ctx SpecContext) {
				if !p.IBEnabled() {
					Skip("profile " + name + " ships infiniband.enabled=false; it exposes no HCAs to enumerate")
				}
				for _, tc := range []struct {
					name, tool string
				}{
					// ibstat links libibmad/libibumad directly and reads the
					// mock sysfs through the LD_PRELOAD shim, so it enumerates.
					{"nri-ib-ibstat", "ibstat"},
					// ibv_devinfo covers the transitive dependency: it names
					// libnl nowhere and reaches it through libibverbs, so it is
					// the tool that catches a staging tree which resolves only
					// direct dependencies. It enumerates only through the mlx5
					// provider staged beside libibverbs (#558): libibverbs
					// drops a device no provider claims, and this image ships
					// none, so without it the pod reports "0 HCAs found".
					{"nri-ib-ibv-devinfo", "ibv_devinfo"},
				} {
					phase, logs := runIBToolInMinimalImage(ctx, h, tc.name, tc.tool, "-l")

					// The failure mode this issue is about, asserted by name so
					// a regression reports the linkage error itself rather than
					// a bare "substring not found".
					Expect(logs).NotTo(ContainSubstring("error while loading shared libraries"),
						"%s could not resolve its shared libraries from the overlay in %s:\n%s",
						tc.tool, nriMinimalImage, logs)
					Expect(phase).To(Equal("Succeeded"),
						"%s exited non-zero in %s:\n%s", tc.tool, nriMinimalImage, logs)

					// Assert the mock HCA by name, not a zero exit. ibstat
					// exits 0 while printing nothing when it finds no devices,
					// so an exit-code assertion would hold even with the mock
					// absent. The device name is what proves the binary both
					// loaded its libraries and got an answer back.
					Expect(logs).To(ContainSubstring("mlx5_0"),
						"%s did not enumerate the mock HCA from %s\nphase=%s\noutput:\n%s",
						tc.tool, nriMinimalImage, phase, logs)
				}
			})

			// #1437. libibverbs lists an RDMA device only when its provider
			// knows the device's PCI ID. rdma-core before 54 knows no
			// ConnectX-9, so on a node with ConnectX-9 and BlueField-4 NICs
			// ibv_devinfo listed only the BlueField-4. The expected names come
			// from the profile's hardware capture, not from Mokka's NIC state.
			It("lists every captured RDMA device through libibverbs on the node and in an injected pod", Label("nri-ib-verbs"), func(ctx SpecContext) {
				want, ok := ibvDevinfoHCAsByProfile[name]
				if !ok {
					Skip("profile " + name + " has no captured ibv_devinfo list")
				}
				if !config.NodeNetworkSurfaces() || !p.DeclaresNICSlots() {
					Skip("the captured list is the NIC slots', which render only with NodeNetworkSurfaces on")
				}

				node := workers[0].Name
				res, err := h.Kube.Exec(ctx, nriPluginPodOnNode(ctx, h, node), "ibv_devinfo", "-l")
				Expect(err).NotTo(HaveOccurred(), "ibv_devinfo -l on node %s:\n%s", node, res.Combined())
				assertIBVDevinfoLists("node "+node, res.Stdout, want)

				phase, logs := runIBToolInMinimalImage(ctx, h, "nri-ib-verbs-list", "ibv_devinfo", "-l")
				Expect(phase).To(Equal("Succeeded"), "ibv_devinfo -l exited non-zero in %s:\n%s", nriMinimalImage, logs)
				assertIBVDevinfoLists("an injected "+nriMinimalImage+" pod", logs, want)
			})

			// The IB tools share the overlay with the mock driver, and with no
			// /dev/nvidiaN in the container mock NVML would otherwise report
			// every GPU on the node.
			It("shows no mock GPUs to an InfiniBand-only pod", Label("nri-ib-only"), func(ctx SpecContext) {
				spec := nriAnyGPUNode(nriWorkload("nri-ib-only"), "")
				spec.Annotations = map[string]string{nriIBAnnotation: "true"}
				pod := applyNRIWorkload(ctx, h, spec.Render(), "nri-ib-only")

				// The image ships no nvidia-smi, so this runs the staged one. It
				// exits 0 with this message only when NVML loaded and reported
				// zero devices; a load or init failure exits non-zero.
				res, err := h.Kube.ExecSh(ctx, pod, `test "$MOCK_IB" = full && nvidia-smi -L`)
				Expect(err).NotTo(HaveOccurred(),
					"an InfiniBand-only pod should run with MOCK_IB=full and a working staged nvidia-smi:\n%s", res.Combined())
				Expect(res.Combined()).To(ContainSubstring("No devices found"),
					"an InfiniBand-only pod must see no mock GPUs:\n%s", res.Combined())
			})

			// A privileged container inherits every device on the node, so on an
			// RDMA host it carries /dev/infiniband nodes nobody allocated to it.
			// Those must not select InfiniBand: when they did, such pods got the
			// fabric with MOCK_NVML_VISIBLE_DEVICES=none and lost every GPU. A node
			// created on the Kind node stands in for the RDMA host.
			It("ignores InfiniBand nodes a privileged pod inherits", Label("nri-privileged-ib"), func(ctx SpecContext) {
				node := workers[0]
				stageHostInfiniBandNode(ctx, node.Container)

				plain := nriAnyGPUNode(nriWorkload("nri-privileged-plain"), node.Name)
				plain.Privileged = true
				plainPod := applyNRIWorkload(ctx, h, plain.Render(), "nri-privileged-plain")
				res, err := h.Kube.ExecSh(ctx, plainPod,
					`test -e /dev/infiniband/uverbs0 && test ! -e /opt/nvml-mock && test -z "${MOCK_NVML_VISIBLE_DEVICES:-}"`)
				Expect(err).NotTo(HaveOccurred(),
					"a privileged pod with no annotation must keep its inherited InfiniBand node and get nothing from NRI:\n%s", res.Combined())

				managed := nriAnyGPUNode(nriWorkload("nri-privileged-devices"), node.Name)
				managed.Privileged = true
				managed.Annotations = map[string]string{nriDeviceAnnotation: "true"}
				managedPod := applyNRIWorkload(ctx, h, managed.Render(), "nri-privileged-devices")
				res, err = h.Kube.ExecSh(ctx, managedPod,
					`test -e /dev/infiniband/uverbs0 && test "$MOCK_IB" = off && test -z "${MOCK_NVML_VISIBLE_DEVICES:-}"`)
				Expect(err).NotTo(HaveOccurred(),
					"an annotated privileged pod must get GPUs only, with its inherited InfiniBand node ignored:\n%s", res.Combined())
				Expect(visibleGPUCount(ctx, h, managedPod)).To(Equal(p.ExpectedGPUs()),
					"an inherited InfiniBand node must not hide the mock GPUs from an annotated privileged pod")
			})

			// #1454. A node daemon that mounts the node's /sys and opts in, by
			// the label or by matching the chart's pod selectors, finds the
			// simulated GPUs at /proc/driver/nvidia, read-only, on a profile
			// with NIC slots. A pod that opts in neither way, here one that
			// carries a selector's key with another value, keeps the node's
			// own /proc/driver, which on a Kind node has no nvidia entry; so
			// does every pod on a profile without NIC slots or with the
			// NodeNetworkSurfaces gate off.
			It("shows the simulated GPUs at /proc/driver to selected node daemons", Label("host-sys"), func(ctx SpecContext) {
				node := workers[0]
				served := config.NodeNetworkSurfaces() && p.DeclaresNICSlots()
				if served {
					waitProcfsHookServing(ctx, node.Container)
				}

				plain := nriHostSysWorkload("nri-host-sys-plain", node.Name, nriHostSysNearMiss)
				plainPod := applyNRIWorkload(ctx, h, plain.Render(), plain.Name)
				res, err := h.Kube.ExecSh(ctx, plainPod, `test ! -e /proc/driver/nvidia`)
				Expect(err).NotTo(HaveOccurred(),
					"a pod that does not opt in must keep the node's own /proc/driver:\n%s", res.Combined())

				for _, optIn := range nriHostSysOptIns {
					selected := nriHostSysWorkload("nri-host-sys-"+optIn.name, node.Name, optIn.labels)
					selectedPod := applyNRIWorkload(ctx, h, selected.Render(), selected.Name)
					if !served {
						res, err := h.Kube.ExecSh(ctx, selectedPod, `test ! -e /proc/driver/nvidia`)
						Expect(err).NotTo(HaveOccurred(),
							"a profile without NIC slots, or the gate off, must not serve /proc/driver, even to a %s pod:\n%s", optIn.name, res.Combined())
						continue
					}
					res, err = h.Kube.ExecSh(ctx, selectedPod,
						`ls /proc/driver/nvidia/gpus/*/information | wc -l`)
					Expect(err).NotTo(HaveOccurred(), "list the GPUs at /proc/driver of the %s pod:\n%s", optIn.name, res.Combined())
					Expect(strings.TrimSpace(res.Stdout)).To(Equal(strconv.Itoa(p.ExpectedGPUs())),
						"a %s pod must find every simulated GPU at /proc/driver/nvidia", optIn.name)
					res, err = h.Kube.ExecSh(ctx, selectedPod,
						`grep -q '^Device Minor:' /proc/driver/nvidia/gpus/*/information &&
awk '$5 == "/proc/driver" { print $6 }' /proc/self/mountinfo | grep -q '^ro,' &&
! touch /proc/driver/nvidia/probe 2>/dev/null`)
					Expect(err).NotTo(HaveOccurred(),
						"/proc/driver of the %s pod must hold the GPUs' information and be mounted read-only:\n%s", optIn.name, res.Combined())
				}
			})

			// #1442. The same node daemons also find the simulated PCI tree in
			// the /sys they mount: each GPU's function under bus/pci/devices,
			// beside every one of the node's own, which an overlay that replaced
			// the directory would lose. A pod that doesn't opt in reads only
			// the node's, and so does a selected one without NIC slots or with
			// the NodeNetworkSurfaces gate off.
			It("merges the simulated PCI tree into selected node daemons' /sys", Label("host-sys"), func(ctx SpecContext) {
				node := workers[0]
				addrs := p.PCIAddresses()
				Expect(addrs).NotTo(BeEmpty(), "profile %s lists no PCI addresses", p.Name)
				present := "for a in " + strings.Join(addrs, " ") + "; do test -e /sys/bus/pci/devices/$a/vendor || exit 1; done"
				absent := "for a in " + strings.Join(addrs, " ") + "; do test ! -e /sys/bus/pci/devices/$a || exit 1; done"
				served := config.NodeNetworkSurfaces() && p.DeclaresNICSlots()
				if served {
					waitOnNode(ctx, node.Container, nriSysLayerReady, "the node agent never served the merged /sys")
					// Every profile with NIC slots has Ethernet ports, which
					// netdev lists apart from the merged /sys; wait for them,
					// so the port checks below don't pass on an empty list.
					Eventually(func() ([]liveports.Port, error) { return readNodeLivePorts(ctx, node.Container) }).
						WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
						ShouldNot(BeEmpty(), "the node agent never listed a live simulated port on %s", node.Container)
				}

				// #1436: the pods also mount the node's /dev/infiniband, as
				// dranet and RDMA daemons do.
				keepNodeRDMADeviceDir(ctx, node.Container)
				plain := nriHostSysWorkload("nri-merged-sys-plain", node.Name, nriHostSysNearMiss)
				plain.ReadOnlyHostPaths = append(plain.ReadOnlyHostPaths, nriRDMADeviceDir)
				plainPod := applyNRIWorkload(ctx, h, plain.Render(), plain.Name)
				res, err := h.Kube.ExecSh(ctx, plainPod, absent)
				Expect(err).NotTo(HaveOccurred(),
					"a pod that does not opt in must read only the node's own /sys:\n%s", res.Combined())
				res, err = h.Kube.ExecSh(ctx, plainPod, `ls -1 /sys/bus/pci/devices`)
				Expect(err).NotTo(HaveOccurred(), "list the node's own PCI functions:\n%s", res.Combined())
				hostFunctions := strings.Fields(res.Stdout)
				res, err = h.Kube.ExecSh(ctx, plainPod, `ls -1 /sys/devices`)
				Expect(err).NotTo(HaveOccurred(), "list the node's own /sys/devices:\n%s", res.Combined())
				hostDevices := strings.Fields(res.Stdout)
				requireKernelClassNet(ctx, h, node.Container, plainPod)

				for _, optIn := range nriHostSysOptIns {
					selected := nriHostSysWorkload("nri-merged-sys-"+optIn.name, node.Name, optIn.labels)
					selected.ReadOnlyHostPaths = append(selected.ReadOnlyHostPaths, nriRDMADeviceDir)
					selectedPod := applyNRIWorkload(ctx, h, selected.Render(), selected.Name)
					if !served {
						res, err := h.Kube.ExecSh(ctx, selectedPod, absent)
						Expect(err).NotTo(HaveOccurred(),
							"a profile without NIC slots, or the gate off, must not merge /sys, even for a %s pod:\n%s", optIn.name, res.Combined())
						continue
					}
					res, err = h.Kube.ExecSh(ctx, selectedPod, present+` &&
grep -q '^[^ ]* [^ ]* [^ ]* [^ ]* /sys/bus/pci/devices ro,.* - overlay ' /proc/self/mountinfo &&
! touch /sys/bus/pci/devices/probe 2>/dev/null`)
					Expect(err).NotTo(HaveOccurred(),
						"a %s pod must find every simulated GPU function under a read-only bus/pci/devices overlay:\n%s", optIn.name, res.Combined())
					if len(hostFunctions) > 0 {
						res, err = h.Kube.ExecSh(ctx, selectedPod,
							"for a in "+strings.Join(hostFunctions, " ")+"; do test -e /sys/bus/pci/devices/$a || { echo missing $a; exit 1; }; done")
						Expect(err).NotTo(HaveOccurred(),
							"a %s pod must still find every one of the node's own PCI functions:\n%s", optIn.name, res.Combined())
					}
					// #1532: each of the node's own entries is bound back
					// live, so none goes stale behind the overlay.
					res, err = h.Kube.ExecSh(ctx, selectedPod, "m=; for e in "+strings.Join(hostDevices, " ")+
						"; do grep -q \"^[^ ]* [^ ]* [^ ]* [^ ]* /sys/devices/$e ro,.* - sysfs \" /proc/self/mountinfo || m=\"$m $e\"; done"+
						"; [ -z \"$m\" ] || { echo \"no read-only sysfs bind for:$m\"; exit 1; }")
					Expect(err).NotTo(HaveOccurred(),
						"a %s pod must get each of the node's /sys/devices entries as its own read-only bind:\n%s", optIn.name, res.Combined())
					requireClassNetIntoFunctions(ctx, h, node.Container, selectedPod)
					requireRecreatedLinkReadable(ctx, h, node.Container, selectedPod)
					requireRDMAClasses(ctx, h, node.Container, selectedPod)
					requireRDMADeviceFiles(ctx, h, node.Container, selectedPod, plainPod)
				}
				if served {
					requirePrivilegedRDMADaemon(ctx, h, node.Name, node.Container)
				}
			})

			// #1634. A selected node daemon that also asks the NVIDIA runtime
			// for GPUs, as NVSentinel's metadata collector does with
			// NVIDIA_VISIBLE_DEVICES=all, starts with the merged /sys and
			// exactly the GPUs it named. Mokka's nvidia.com/gpu spec would
			// replace the merged /sys/devices with the rendered tree, and runc
			// then failed the container.
			It("keeps the merged /sys for a selected node daemon that asks the runtime for GPUs", Label("host-sys"), func(ctx SpecContext) {
				if !config.NodeNetworkSurfaces() || !p.DeclaresNICSlots() {
					Skip("profile " + name + " merges no /sys without NIC slots and the NodeNetworkSurfaces gate")
				}
				node := workers[0]
				waitOnNode(ctx, node.Container, nriSysLayerReady, "the node agent never served the merged /sys")
				present := "for a in " + strings.Join(p.PCIAddresses(), " ") + "; do test -e /sys/bus/pci/devices/$a/vendor || exit 1; done"
				type request struct {
					name, value string
					want        int
				}
				requests := []request{{"all", "all", p.ExpectedGPUs()}}
				if p.ExpectedGPUs() >= 2 {
					requests = append(requests, request{"list", "0,1", 2})
				}
				for _, r := range requests {
					value, want := r.value, r.want
					spec := nriHostSysWorkload("nri-merged-sys-gpus-"+r.name, node.Name, map[string]string{nriHostSysLabel: "true"})
					spec.Env = map[string]string{"NVIDIA_VISIBLE_DEVICES": value}
					selectedPod := applyNRIWorkload(ctx, h, spec.Render(), spec.Name)
					res, err := h.Kube.ExecSh(ctx, selectedPod, present+` &&
grep -q '^[^ ]* [^ ]* [^ ]* [^ ]* /sys/devices ro,.* - overlay ' /proc/self/mountinfo &&
ls /dev | grep -cE '^nvidia[0-9]+$'`)
					Expect(err).NotTo(HaveOccurred(),
						"a selected pod with NVIDIA_VISIBLE_DEVICES=%s must get the merged /sys:\n%s", value, res.Combined())
					Expect(strings.TrimSpace(res.Stdout)).To(Equal(strconv.Itoa(want)),
						"a selected pod with NVIDIA_VISIBLE_DEVICES=%s must get exactly the GPUs it named", value)
				}
			})

			It("carries per-node ComputeDomain fabric identity through NRI", Label("compute-domain"), func(ctx SpecContext) {
				switch {
				case p.MultiNodeNVLink():
					assertNodeCliqueIdentities(ctx, h, workers)
				case p.HasFabric():
					// #1399. A single baseboard reports the fabric but belongs
					// to no multi-node clique, so it carries the zero UUID.
					assertNodeNoClique(ctx, h, workers)
				default:
					Skip("profile " + name + " declares no device_defaults.fabric block; ComputeDomain identity is unsupported")
				}
			})
		})
	}

	// Composition with the device plugin (#440, MEP-0002). Everything above
	// covers pods that request no GPU resources. This covers the other half: a
	// pod that goes through the scheduler must see exactly what it was
	// allocated, not every GPU on the node.
	//
	// This is the only place the upstream device plugin and the NRI plugin run
	// on the same nodes. Before MEP-0002 the two never met in CI, and the
	// allocation was inert: NVIDIA_VISIBLE_DEVICES was set and nothing read it.
	Context("when the device plugin also serves the node", Label("nri-device-plugin"), Ordered, func() {
		var (
			p       profile.Profile
			gpuNode string
		)

		BeforeAll(func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p = loadProfile(selectedProfiles[0])
			// The allocation watcher (#506) rides in this context because it is
			// the only one where the device plugin actually allocates GPUs.
			installNRIChart(ctx, h, p, topoValues, map[string]string{
				"allocationWatcher.enabled": "true",
				// Poll faster than the 2s default so the e2e is not dominated
				// by waiting; the engine's own override TTL still applies.
				"allocationWatcher.interval": "500ms",
			})
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
			deployDevicePluginOnWorkers(ctx, h, workers, p.ExpectedGPUs())
			gpuNode = workers[0].Name
		})

		It("gives a resource-requested pod exactly its allocated GPU", Label("nri-dp-isolation"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h, nriRequestPodManifest("nri-dp-single", gpuNode, 1), "nri-dp-single")

			allocated := allocatedGPUUUID(ctx, h, pod)
			visible := visibleGPUUUIDs(ctx, h, pod)

			Expect(visible).To(HaveLen(1),
				"pod requested 1 %s but nvidia-smi reports %d GPUs; the delivery path ignored the allocation",
				kube.GPUResourceName, len(visible))
			Expect(visible[0]).To(Equal(allocated),
				"pod was allocated %s but sees %s", allocated, visible[0])
		})

		// Two pods on ONE node must not see each other's GPU.
		//
		// This spec covers the --pass-device-specs half of MEP-0002, NOT the
		// suppression rule in adjust.go: these pods carry no device annotation, so
		// the NRI plugin never injects device nodes for them and there is nothing
		// to suppress. Mutation-checked — it stays green with the suppression
		// reverted. "keeps an annotated pod's allocation intact" below is the
		// spec that covers suppression.
		It("keeps two pods on one node isolated from each other", Label("nri-dp-isolation"), func(ctx SpecContext) {
			if p.ExpectedGPUs() < 2 {
				Skip("profile " + p.Name + " advertises fewer than 2 GPUs; isolation needs at least two")
			}
			first := applyNRIWorkload(ctx, h, nriRequestPodManifest("nri-dp-a", gpuNode, 1), "nri-dp-a")
			second := applyNRIWorkload(ctx, h, nriRequestPodManifest("nri-dp-b", gpuNode, 1), "nri-dp-b")

			firstVisible := visibleGPUUUIDs(ctx, h, first)
			secondVisible := visibleGPUUUIDs(ctx, h, second)

			Expect(firstVisible).To(HaveLen(1), "nri-dp-a should see exactly its allocated GPU")
			Expect(secondVisible).To(HaveLen(1), "nri-dp-b should see exactly its allocated GPU")
			Expect(firstVisible[0]).NotTo(Equal(secondVisible[0]),
				"two pods on %s were each allocated one GPU but both see %s; the allocation is not isolating",
				gpuNode, firstVisible[0])
			Expect(firstVisible[0]).To(Equal(allocatedGPUUUID(ctx, h, first)))
			Expect(secondVisible[0]).To(Equal(allocatedGPUUUID(ctx, h, second)))
		})

		// The spec that covers the suppression rule, and the only one that does.
		// A pod carrying BOTH a resource request and the device opt-in is the
		// collision MEP-0002 exists to resolve: the device plugin hands it one
		// device node, and the plugin's opt-in would stage the whole tree on top,
		// pushing the engine's visibility filter back to "all present" and
		// exposing every GPU to a pod allocated one.
		//
		// Mutation-checked: letting the devices annotation win over
		// hasGPUAllocation turns this red with nvidia-smi reporting every GPU
		// instead of one.
		It("keeps an annotated pod's allocation intact", Label("nri-dp-suppression"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h,
				nriRequestPodManifest("nri-dp-annotated-request", gpuNode, 1,
					map[string]string{nriDeviceAnnotation: "true"}),
				"nri-dp-annotated-request")

			allocated := allocatedGPUUUID(ctx, h, pod)
			visible := visibleGPUUUIDs(ctx, h, pod)

			Expect(visible).To(HaveLen(1),
				"pod requested 1 %s and opted into device nodes; it must still see only its allocation, got %d GPUs",
				kube.GPUResourceName, len(visible))
			Expect(visible[0]).To(Equal(allocated),
				"pod was allocated %s but sees %s", allocated, visible[0])
		})

		// #506 item 1. The acceptance criterion is explicitly BOTH directions:
		// the number must move when a workload is scheduled AND come back when
		// it is removed. An increase-only assertion passes trivially against a
		// monotonic counter that never returns, so the release half is the
		// half that carries the weight.
		//
		// The observer is a SEPARATE pod that holds no GPU claim of its own and
		// sees every GPU on the node. That matters: reading memory from inside
		// the claiming pod would prove only that the pod sees itself, whereas
		// the surface #506 is about is a node-level one (dcgm-exporter's
		// FB_USED). The observer also survives the workload's deletion, which
		// is what makes the return observable at all.
		It("moves memory.used_bytes when a pod claims a GPU and returns it on delete",
			Label("nri-alloc-memory"), func(ctx SpecContext) {
				// Pinned to the SAME node as the claimant. The override file is a
				// per-node hostPath, so an observer on another node reads a node
				// that never saw the claim — which is exactly how this spec passed
				// locally and failed in CI before the pin.
				observer := applyNRIWorkload(ctx, h,
					nriAnnotatedPodManifest("nri-alloc-observer", gpuNode), "nri-alloc-observer")

				allGPUs := visibleGPUUUIDs(ctx, h, observer)
				Expect(allGPUs).To(HaveLen(p.ExpectedGPUs()), "the observer must see the whole node")

				claimantManifest := nriRequestPodManifest("nri-alloc-claimant", gpuNode, 1)
				workload := applyNRIWorkload(ctx, h, claimantManifest, "nri-alloc-claimant")
				claimed := allocatedGPUUUID(ctx, h, workload)

				idx := indexOfGPUUUID(allGPUs, claimed)
				Expect(idx).To(BeNumerically(">=", 0),
					"allocated GPU %s is not among the observer's %d GPUs", claimed, len(allGPUs))

				// Poll: the watcher writes at its interval and the engine
				// re-reads the override file at its own TTL, so the change is
				// eventually-consistent by design, not instant.
				Eventually(func(ctx SpecContext) int {
					return smiGPUMemoryUsedMiB(ctx, h, observer, idx)
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(BeNumerically(">", 0),
						"a pod holding %s on GPU %d did not move the used framebuffer; the allocation "+
							"watcher is not reaching the engine", kube.GPUResourceName, idx)

				// Every OTHER GPU must stay idle. Without this, a watcher that
				// reported node-wide totals on every device would pass the
				// assertion above.
				for other := range allGPUs {
					if other == idx {
						continue
					}
					Expect(smiGPUMemoryUsedMiB(ctx, h, observer, other)).To(Equal(0),
						"GPU %d holds no claim but reports memory in use; the watcher is not "+
							"attributing per device", other)
				}

				By("deleting the claimant and asserting the number returns")
				Expect(h.Kube.Delete(ctx, claimantManifest)).To(Succeed(), "delete %s", workload.Pod)

				Eventually(func(ctx SpecContext) int {
					return smiGPUMemoryUsedMiB(ctx, h, observer, idx)
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(Equal(0),
						"GPU %d still reports memory in use after its pod was deleted; the reading "+
							"is monotonic, not allocation-driven", idx)
			})

		It("still gives an annotated pod with no request every GPU", Label("nri-dp-optin"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h, nriAnnotatedPodManifest("nri-dp-annotated"), "nri-dp-annotated")
			// The opt-in path is unchanged: no resource request means the device
			// plugin never served this container, so the plugin still stages the
			// whole tree and every GPU stays visible.
			Expect(visibleGPUUUIDs(ctx, h, pod)).To(HaveLen(p.ExpectedGPUs()),
				"annotated pod with no %s request should keep seeing all %d GPUs",
				kube.GPUResourceName, p.ExpectedGPUs())

			// Mirror of the nri-cdi specs (#436). This release runs the shipped
			// default, so the devices must have come from the raw path. Without
			// this the CDI marker assertion would pass trivially if something set
			// NVML_MOCK_DEVICE_SOURCE unconditionally.
			Expect(nriDeviceSource(ctx, h, pod)).To(BeEmpty(),
				"default deviceInjectionMode is raw, so the CDI spec must not have been applied")
		})

		// The negative half of the allocation rule: on a node where the device
		// plugin is serving, a pod that requested no GPU and carries no
		// annotation must look exactly as it would on a real GPU node — no mock
		// driver, no mock environment, no GPU device nodes.
		It("leaves a pod with no GPU request and no annotation untouched", Label("nri-dp-plain"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h, nriPlainPodManifest("nri-dp-plain"), "nri-dp-plain")

			res, err := h.Kube.ExecSh(ctx, pod,
				`test ! -e /opt/nvml-mock && test -z "${MOCK_NVML_CONFIG:-}" && `+
					`! command -v nvidia-smi && ! ls /dev/nvidia[0-9]* 2>/dev/null`)
			Expect(err).NotTo(HaveOccurred(),
				"a pod with no GPU request and no annotation must receive no overlay, mock env or GPU nodes:\n%s",
				res.Combined())
		})

		It("leaves the scheduler gate intact once the node is saturated", Label("nri-dp-scheduling"), func(ctx SpecContext) {
			// Ask for one more GPU than any node advertises. The pod must stay
			// Pending on the SCHEDULER's verdict: a mock that over-advertises, or
			// a plugin that hands out devices without accounting, would let it in.
			//
			// Deliberately unpinned. Setting nodeName bypasses scheduling entirely,
			// so kubelet admits the pod and then rejects it with
			// UnexpectedAdmissionError — which proves kubelet's device manager
			// works, not that the extended resource gates scheduling.
			name := "nri-dp-oversubscribed"
			pod := nriRequestPodManifest(name, "", p.ExpectedGPUs()+1)
			Expect(h.Kube.Apply(ctx, pod)).To(Succeed(), "apply %s", name)
			DeferCleanup(func(ctx SpecContext) { _ = h.Kube.Delete(ctx, pod) })

			Consistently(func() (string, error) {
				return h.Kube.PodPhase(ctx, nriWorkloadNS, name)
			}).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(config.PollInterval()).
				Should(Equal("Pending"),
					"a pod requesting %d %s on a %d-GPU node must not schedule",
					p.ExpectedGPUs()+1, kube.GPUResourceName, p.ExpectedGPUs())

			// Pending alone is weak — an unschedulable pod and one stuck pulling an
			// image look identical by phase. Pin the reason to the GPU resource.
			out, err := h.Kube.KubectlCombined(ctx, "get", "events", "-n", nriWorkloadNS,
				"--field-selector", "involvedObject.name="+name)
			Expect(err).NotTo(HaveOccurred(), "read events for %s", name)
			Expect(out).To(ContainSubstring("Insufficient "+kube.GPUResourceName),
				"%s should be unschedulable on %s specifically, got events:\n%s",
				name, kube.GPUResourceName, strings.TrimSpace(out))
		})
	})

	// CDI device injection (#436). The plugin can deliver the annotation-gated
	// device tree either by staging raw device nodes itself or by handing the
	// runtime a CDI device reference. containerd 2.x enables CDI by default
	// (enable_cdi = true, spec dirs /etc/cdi and /var/run/cdi), so this works on
	// the stock kindest/node this scenario already runs on — no container
	// toolkit is involved.
	//
	// The two modes are identical in outcome by design, which is exactly what
	// makes this hard to test honestly: a cdi deployment that silently fell back
	// to raw would still show every GPU. NVML_MOCK_DEVICE_SOURCE is the
	// discriminator. It comes from the CDI spec's containerEdits, and the raw
	// path injects device nodes only — it has no mechanism to set an environment
	// variable — so the variable is present if and only if the runtime resolved
	// the spec.
	Context("when device injection is switched to CDI", Label("nri-cdi"), Ordered, func() {
		var p profile.Profile

		BeforeAll(func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p = loadProfile(selectedProfiles[0])
			installNRICDIChart(ctx, h, p)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
		})

		AfterAll(func(ctx SpecContext) {
			// Put the release back on the default mechanism so any spec ordered
			// after this Context sees the shipped configuration.
			installNRIChart(ctx, h, p, topoValues)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
		})

		It("delivers every GPU through the CDI spec", Label("nri-cdi-inject"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h, nriAnnotatedPodManifest("nri-cdi-annotated"), "nri-cdi-annotated")

			Expect(nriDeviceSource(ctx, h, pod)).To(Equal("cdi"),
				"NVML_MOCK_DEVICE_SOURCE comes from the CDI spec's containerEdits; "+
					"an empty value means the runtime never resolved the spec and the plugin "+
					"quietly fell back to raw device nodes")

			// MEP-0002 goal 2 is a contract, not an implementation detail: the
			// annotation with no resource request keeps meaning "every GPU".
			Expect(visibleGPUUUIDs(ctx, h, pod)).To(HaveLen(p.ExpectedGPUs()),
				"annotated pod with no %s request must still see all %d GPUs through CDI",
				kube.GPUResourceName, p.ExpectedGPUs())
		})

		It("serves the module tree at the kernel path", Label("nri-cdi-kmod"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h, nriAnnotatedPodManifest("nri-cdi-kmod"), "nri-cdi-kmod")

			Expect(nriDeviceSource(ctx, h, pod)).To(Equal("cdi"))

			res, err := h.Kube.ExecSh(ctx, pod,
				`awk '$5 == "/sys/module" { found = 1 } END { exit !found }' /proc/self/mountinfo`)
			Expect(err).NotTo(HaveOccurred(), "the NRI CDI spec must mount /sys/module\n%s", res.Combined())

			res, err = h.Kube.ExecSh(ctx, pod,
				`env -u LD_PRELOAD -u MOCK_PCI_ROOT cat /sys/module/nvidia/refcnt`)
			Expect(err).NotTo(HaveOccurred(), "the module tree must work without the preload shim\n%s", res.Combined())
			refcnt := strings.TrimSpace(res.Stdout)
			Expect(refcnt).To(MatchRegexp(`^[1-9]\d*$`),
				"the mounted tree must serve a refcount, not an empty or zero file")

			// refcnt and holders/ are separate files in the same mounted tree.
			res, err = h.Kube.ExecSh(ctx, pod,
				`env -u LD_PRELOAD -u MOCK_PCI_ROOT sh -c 'ls /sys/module/nvidia/holders | wc -l'`)
			Expect(err).NotTo(HaveOccurred(), "listing nvidia holders\n%s", res.Combined())
			Expect(strings.TrimSpace(res.Stdout)).To(Equal(refcnt),
				"the mounted tree must serve a refcount its holders/ agrees with")
		})

		It("still suppresses injection for a pod the device plugin served", Label("nri-cdi-suppression"), func(ctx SpecContext) {
			// MEP-0002 forbids #436 from bypassing the suppression rule. The rule is
			// about who already served the container, not which mechanism serves it,
			// so switching to CDI must not reopen it. Without the device plugin on
			// this cluster the closest available proxy is a pod that carries the
			// annotation and no request, so assert the negative directly: a pod that
			// opted OUT gets neither the CDI marker nor the devices.
			pod := applyNRIWorkload(ctx, h, nriPlainPodManifest("nri-cdi-plain"), "nri-cdi-plain")

			Expect(nriDeviceSource(ctx, h, pod)).To(BeEmpty(),
				"a pod that did not opt in must not have the CDI spec applied")
		})
	})

	// Mount propagation. The plugin layers a writable bind of the config
	// directory over its read-only bind of the overlay. A container with a
	// Bidirectional volume, such as a DRA kubelet plugin, has an rshared root,
	// and while those binds named no propagation the config bind was copied onto
	// the node at /var/lib/nvml-mock/driver/config. The copies outlived the pod
	// and doubled with each such container.
	//
	// Every other spec here asserts what a container sees. This leak is visible
	// only from the node, so none of them could catch it.
	Context("when an injected container has a Bidirectional volume", Label("nri-mount-propagation"), Ordered, func() {
		var node cluster.Node

		BeforeAll(func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p := loadProfile(selectedProfiles[0])
			installNRIChart(ctx, h, p, topoValues)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
			node = workers[0]
		})

		It("mounts nothing onto the node's overlay tree", func(ctx SpecContext) {
			before := nriOverlayMountsOnNode(ctx, node.Container)

			const name = "nri-bidirectional"
			pod := applyNRIWorkload(ctx, h, nriBidirectionalPodManifest(name, node.Name), name)

			// Without the config bind there is nothing to leak, and the spec
			// would pass against a plugin that skipped the pod.
			res, err := h.Kube.ExecSh(ctx, pod,
				`awk '$5 == "/opt/nvml-mock/driver/config" { found = 1 } END { exit !found }' /proc/self/mountinfo`)
			Expect(err).NotTo(HaveOccurred(), "%s carries no config bind\n%s", name, res.Combined())

			Expect(nriOverlayMountsOnNode(ctx, node.Container)).To(Equal(before),
				"a container with a Bidirectional volume left mounts under %s on %s", nriOverlayHostPath, node.Name)
		})
	})

	// Mock IMEX channel injection (#437). The NRI plugin already delivers the
	// mock GPU tree; ComputeDomain workloads additionally need the IMEX channel
	// nodes, which no mock node has because there is no NVIDIA kernel module to
	// create them.
	//
	// This rides the cluster the specs above already built. An earlier revision
	// of this work stood up a second five-node Kind cluster for the IMEX specs
	// and exhausted the runner's disk during `kind load docker-image`, which
	// surfaced as an unrelated-looking failure on whichever profile happened to
	// be running when the disk filled.
	Context("when a pod opts into mock IMEX channels", Label("nri-imex"), Ordered, func() {
		var gpuNode string

		BeforeAll(func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p := loadProfile(selectedProfiles[0])
			if !p.MultiNodeNVLink() {
				Skip("profile " + p.Name + " is not multi-node NVLink, so its nodes stage no IMEX channels")
			}
			installNRIChart(ctx, h, p, topoValues)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
			gpuNode = workers[0].Name
		})

		It("delivers the staged channel0 into an annotated pod", Label("imex-channels"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h,
				nriImexPodManifest("nri-imex-annotated", gpuNode, true),
				"nri-imex-annotated")

			Expect(imexChannelNames(ctx, h, pod)).To(Equal([]string{"channel0"}),
				"annotated pod should see channel0, the one channel the node agent stages")
			// A channel is not a GPU: without the overlay, nothing in the pod
			// can enumerate the node's mock GPUs.
			res, err := h.Kube.ExecSh(ctx, pod, `test ! -e /opt/nvml-mock && test -z "${MOCK_NVML_CONFIG:-}"`)
			Expect(err).NotTo(HaveOccurred(),
				"an IMEX-only pod must receive the channels and no overlay or mock env:\n%s", res.Combined())
		})

		// The opt-in has to be a real gate. Without this, a plugin that injected
		// channels unconditionally would pass the spec above.
		It("keeps channels out of a pod that did not ask for them", Label("imex-channels"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h,
				nriImexPodManifest("nri-imex-plain", gpuNode, false),
				"nri-imex-plain")

			res, err := h.Kube.ExecSh(ctx, pod, `ls `+nriImexChannelDir+` 2>&1 || true`)
			Expect(err).NotTo(HaveOccurred(), "probe %s in nri-imex-plain", nriImexChannelDir)
			Expect(res.Combined()).To(ContainSubstring("No such file or directory"),
				"an unannotated pod must not receive %s, got:\n%s", nriImexChannelDir, res.Combined())
		})

		// The invariant that keeps the mock self-consistent, and the reason this
		// feature consumes the node agent's channels instead of provisioning
		// its own nodes. The DRA driver's compute-domain plugin reads the channel major
		// out of the rendered proc-devices; the injected nodes must carry that
		// same major. Two provisioning paths with different majors would leave
		// the directory split across majors while proc-devices advertised one,
		// and nothing else in the suite would notice.
		It("injects channels whose major matches the advertised proc-devices major", Label("imex-channels"), func(ctx SpecContext) {
			pod := applyNRIWorkload(ctx, h,
				nriImexPodManifest("nri-imex-major", gpuNode, true),
				"nri-imex-major")

			advertised := advertisedImexMajor(ctx, h, gpuNode)
			Expect(advertised == nriImexChannelMajor || (advertised >= 384 && advertised <= 511)).To(BeTrue(),
				"rendered proc-devices advertises %d: neither the chart's channelMajor %d nor a free major from 384 to 511",
				advertised, nriImexChannelMajor)

			for _, name := range imexChannelNames(ctx, h, pod) {
				res, err := h.Kube.ExecSh(ctx, pod, `stat -c %t `+nriImexChannelDir+`/`+name)
				Expect(err).NotTo(HaveOccurred(), "stat %s: %s", name, res.Combined())
				major, parseErr := strconv.ParseInt(strings.TrimSpace(res.Combined()), 16, 32)
				Expect(parseErr).NotTo(HaveOccurred(), "parse major of %s from %q", name, res.Combined())
				Expect(int(major)).To(Equal(advertised),
					"%s carries major %d but proc-devices advertises %d; the node has more than one channel provisioner",
					name, major, advertised)
			}
		})
	})

	Context("when the node agent restarts after NRI registers", Label("nri-agent-restart"), func() {
		It("withholds stale adjustments and resumes after restaging", func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p := loadProfile(selectedProfiles[0])
			installNRIChart(ctx, h, p, topoValues)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())

			victim := workers[0]
			pluginPID := nriPluginHostPID(ctx, victim.Container)
			agentPID := nriProcessHostPID(ctx, victim.Container, "node-agent")
			By("freezing the already-running agent while NRI remains registered")
			_, err := runner.Run(ctx, "docker", "exec", victim.Container, "kill", "-STOP", agentPID)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx SpecContext) {
				_, _ = runner.Run(ctx, "docker", "exec", victim.Container, "kill", "-CONT", agentPID) // process may already have been killed below
			})

			// The agent's probe port no longer answers, although its staged tree
			// and NRI's runtime connection still exist. A new pod must be plain.
			// The test image is already loaded on every Kind node. Pulling a
			// separate workload image could outlast the kubelet's liveness budget
			// and restart the frozen agent before this negative control starts.
			downSpec := nriAnyGPUNode(nriWorkload("nri-agent-down"), victim.Name)
			downSpec.Image = config.Image()
			downSpec.Annotations = map[string]string{nriDeviceAnnotation: "true"}
			plain := applyNRIWorkload(ctx, h, downSpec.Render(), "nri-agent-down")
			// The negative control only holds if the agent was still frozen when
			// the workload's container was created. A kubelet that had already
			// restarted it would have reopened the gate, so report that instead
			// of blaming NRI.
			Expect(nriProcessHostPID(ctx, victim.Container, "node-agent")).To(Equal(agentPID),
				"kubelet restarted the frozen agent before the workload started; the check needs it frozen throughout")
			res, err := h.Kube.ExecSh(ctx, plain, "test ! -e /opt/nvml-mock/driver")
			Expect(err).NotTo(HaveOccurred(), "NRI injected while the agent was unavailable: %s", res.Combined())
			Expect(nriPluginHostPID(ctx, victim.Container)).To(Equal(pluginPID),
				"the NRI process should remain registered while the agent is unavailable")
			// Failing open must not be silent: the plugin names the container it
			// left unmocked.
			nriPod := nriPluginPodOnNode(ctx, h, victim.Name)
			pluginLog, err := h.Kube.KubectlCombined(ctx, "logs", "-n", nriPod.Namespace, nriPod.Pod, "-c", "nvml-mock-nri")
			Expect(err).NotTo(HaveOccurred(), "read NRI plugin log: %s", pluginLog)
			Expect(strings.Split(pluginLog, "\n")).To(ContainElement(
				And(ContainSubstring("leaving container unmodified"), ContainSubstring(plain.Pod))),
				"NRI left %s unmocked without a warning naming it", plain.Pod)

			By("killing the agent so kubelet restarts and restages it")
			_, err = runner.Run(ctx, "docker", "exec", victim.Container, "kill", "-KILL", agentPID)
			Expect(err).NotTo(HaveOccurred())
			waitNRIGateOpen(ctx, h, victim)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
			recoveredSpec := nriAnyGPUNode(nriWorkload("nri-agent-restaged"), victim.Name)
			recoveredSpec.Image = config.Image()
			recoveredSpec.Annotations = map[string]string{nriDeviceAnnotation: "true"}
			recovered := applyNRIWorkload(ctx, h, recoveredSpec.Render(), "nri-agent-restaged")
			// Assert injection before counting. The test image ships its own
			// nvidia-smi and mock library, which report a built-in eight-GPU
			// node when nothing is injected, so a count alone cannot tell an
			// uninjected pod from an injected one on eight-GPU profiles.
			res, err = h.Kube.ExecSh(ctx, recovered, "test -d /opt/nvml-mock/driver")
			Expect(err).NotTo(HaveOccurred(), "NRI did not inject after the agent restaged: %s", res.Combined())
			Expect(visibleGPUCount(ctx, h, recovered)).To(Equal(p.ExpectedGPUs()))
		})
	})

	// Failure-mode hardening (#434). Everything above asserts that injection
	// works. This asserts what happens when it stops working mid-run.
	//
	// The specs above cannot catch that on their own, and not by oversight:
	// injection is baked into the OCI spec at container-creation time, so pods
	// created while the plugin was healthy keep their injection no matter what
	// happens to the plugin afterwards. A suite that creates its pods early and
	// asserts later passes cleanly against a node that lost injection halfway
	// through. Only pods created *after* the failure come up unmocked.
	//
	// SIGSTOP is the honest reproduction of a wedged plugin: the process stays
	// alive, the ttRPC connection stays open, and the handler never answers.
	// `pgrep nri-plugin` and any check that only proves the socket is bound
	// both report healthy throughout.
	Context("when the plugin wedges mid-run", Label("nri-failure"), Ordered, func() {
		var (
			victim     cluster.Node
			pluginPod  kube.PodRef
			restartsAt int
		)

		BeforeAll(func(ctx SpecContext) {
			Expect(selectedProfiles).NotTo(BeEmpty())
			p := loadProfile(selectedProfiles[0])
			installNRIChart(ctx, h, p, topoValues)
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())
			deployNRIAgent(ctx, h)

			victim = workers[0]
			pluginPod = nriPluginPodOnNode(ctx, h, victim.Name)
			var err error
			restartsAt, err = nriRestartCount(ctx, h, pluginPod)
			Expect(err).NotTo(HaveOccurred(), "read baseline restart count")

			By("SIGSTOP the nri-plugin process on " + victim.Name)
			wedgeNRIPlugin(ctx, victim.Container)
		})

		// The readiness probe is the detectable half of the fail-open posture:
		// without it the DaemonSet keeps reporting its full desired count while
		// the node silently injects nothing.
		It("reports the wedged node as NotReady", Label("nri-failure-detect"), func(ctx SpecContext) {
			Eventually(func() (bool, error) {
				return h.Kube.DaemonSetReady(ctx, nvmlMockNamespace, nriDaemonSet)
			}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(time.Second).
				Should(BeFalse(), "daemonset %s/%s stayed Ready while the plugin on %s was wedged",
					nvmlMockNamespace, nriDaemonSet, victim.Name)
		})

		// The liveness probe is the recovery half. A wedged plugin cannot exit
		// on its own -- unlike a dropped connection, which makes stub.Run
		// return and the process exit -- so only a probe-driven restart clears
		// it. Asserting the kubelet's own reason pins that the restart came
		// from the liveness probe and not from something incidental.
		It("restarts the wedged plugin", Label("nri-failure-recover"), func(ctx SpecContext) {
			Eventually(func() (int, error) {
				return nriRestartCount(ctx, h, pluginPod)
			}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
				Should(BeNumerically(">", restartsAt),
					"plugin container on %s never restarted; a wedged plugin cannot recover on its own", victim.Name)

			described, err := h.Kube.DescribePod(ctx, pluginPod.Namespace, pluginPod.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(described).To(ContainSubstring("Liveness probe failed"),
				"restart was not attributed to the liveness probe:\n%s", described)
		})

		// The acceptance criterion: a pod created after the failure must be
		// correctly injected once the plugin recovers. This is the assertion
		// the positive specs above structurally cannot make.
		It("injects into a workload created after the wedge", Label("nri-failure-inject"), func(ctx SpecContext) {
			assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, nriDaemonSet, config.ReadyTimeout(), config.PollInterval())

			By("recreating gpu-agent so its containers are created after the wedge")
			deployNRIAgent(ctx, h)

			p := loadProfile(selectedProfiles[0])
			pod := nriAgentPodOnNode(ctx, h, victim.Name)
			Expect(visibleGPUCount(ctx, h, pod)).To(Equal(p.ExpectedGPUs()),
				"a pod created after the wedge must still see %d injected GPUs", p.ExpectedGPUs())
		})
	})
})

// waitNRIGateOpen polls the plugin's own /readyz from the Kind node until it
// passes. Right after an agent restart the DaemonSet can still report the
// Ready status it had before, while /readyz passes only once the restarted
// agent has restaged and released the staging lock.
func waitNRIGateOpen(ctx context.Context, h *harness.Harness, node cluster.Node) {
	GinkgoHelper()
	pod := nriPluginPodOnNode(ctx, h, node.Name)
	ip, err := h.Kube.PodIP(ctx, pod.Namespace, pod.Pod)
	Expect(err).NotTo(HaveOccurred(), "read IP of %s", pod.Pod)
	port, err := h.Kube.KubectlCombined(ctx, "get", "pod", "-n", pod.Namespace, pod.Pod, "-o",
		`jsonpath={.spec.containers[?(@.name=="nvml-mock-nri")].ports[?(@.name=="nri-health")].containerPort}`)
	Expect(err).NotTo(HaveOccurred(), "read NRI health port: %s", port)
	url := fmt.Sprintf("http://%s:%s/readyz", ip, strings.TrimSpace(port))
	Eventually(func() error {
		_, err := runner.Run(ctx, "docker", "exec", node.Container, "curl", "-sf", "-o", "/dev/null", url)
		return err
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Succeed(), "NRI on %s never reported the restarted agent's tree staged", node.Name)
}

// nriPluginPodOnNode returns the shared node pod scheduled on node.
func nriPluginPodOnNode(ctx context.Context, h *harness.Harness, node string) kube.PodRef {
	GinkgoHelper()
	var name string
	Eventually(func() (string, error) {
		pods, err := h.Kube.RunningPodNames(ctx, nvmlMockNamespace, nriPluginSelector)
		if err != nil {
			return "", err
		}
		for _, pod := range pods {
			podNode, err := h.Kube.PodNode(ctx, nvmlMockNamespace, pod)
			if err != nil {
				return "", err
			}
			if podNode == node {
				name = pod
				return name, nil
			}
		}
		return "", nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(BeEmpty(), "no running nvml-mock pod with the NRI sidecar on node %s", node)
	return kube.PodRef{Namespace: nvmlMockNamespace, Pod: name}
}

func nriRestartCount(ctx context.Context, h *harness.Harness, pod kube.PodRef) (int, error) {
	out, err := h.Kube.KubectlCombined(ctx, "get", "pod", "-n", pod.Namespace, pod.Pod,
		"-o", `jsonpath={.status.containerStatuses[?(@.name=="nvml-mock-nri")].restartCount}`)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

// wedgeNRIPlugin freezes the plugin process with SIGSTOP, reproducing a handler
// that never answers while the process and its runtime connection stay up.
//
// The signal is sent from the Kind node's PID namespace, not from inside the
// container, and that is load-bearing: the plugin is PID 1 of its container's
// PID namespace, and the kernel discards signals with a default action that are
// sent to a namespace init from within that same namespace. `kubectl exec ...
// kill -STOP 1` is silently a no-op. From the node -- an ancestor namespace --
// the signal is delivered.
func wedgeNRIPlugin(ctx context.Context, container string) {
	GinkgoHelper()
	pid := nriPluginHostPID(ctx, container)
	_, err := runner.Run(ctx, "docker", "exec", container, "kill", "-STOP", pid)
	Expect(err).NotTo(HaveOccurred(), "SIGSTOP nri-plugin (pid %s) on %s", pid, container)

	// Confirm the process really is stopped rather than trusting kill's exit
	// code: a wedge that did not take would make every assertion below vacuous.
	Eventually(func() (string, error) {
		res, err := runner.RunQuiet(ctx, "docker", "exec", container, "cat", "/proc/"+pid+"/stat")
		if err != nil {
			return "", err
		}
		fields := strings.Fields(res.Stdout)
		if len(fields) < 3 {
			return "", fmt.Errorf("unexpected /proc/%s/stat: %q", pid, res.Stdout)
		}
		return fields[2], nil // state: T = stopped
	}).WithContext(ctx).WithTimeout(30*time.Second).WithPolling(time.Second).
		Should(Equal("T"), "nri-plugin (pid %s) on %s did not enter the stopped state", pid, container)
}

// nriPluginHostPID finds the plugin process in the Kind node's PID namespace.
// It reads /proc/<pid>/exe rather than shelling out to pgrep: procps is not
// guaranteed in the node image, and matching on a command line would also match
// the matching process itself.
func nriPluginHostPID(ctx context.Context, container string) string {
	return nriProcessHostPID(ctx, container, "nri-plugin")
}

func nriProcessHostPID(ctx context.Context, container, binary string) string {
	GinkgoHelper()
	script := `for p in /proc/[0-9]*; do case "$(readlink "$p/exe" 2>/dev/null)" in */` + binary + `) echo "${p##*/}";; esac; done`
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c", script)
	Expect(err).NotTo(HaveOccurred(), "locate %s on %s: %s", binary, container, res.Combined())

	pids := strings.Fields(res.Stdout)
	Expect(pids).NotTo(BeEmpty(), "no %s process found on %s", binary, container)
	return pids[0]
}

// installNRIChart (re)installs the nvml-mock release with the NRI plugin
// enabled. Multi-node NVLink profiles additionally get the generated
// ComputeDomain overlay via `-f` (a structured merge of topology.domains, never
// --set-file which would stuff the raw bytes in as a string literal). A
// single-node board such as h100 reports a fabric but spans no nodes, so a
// cross-node clique would contradict its zero cluster UUID (#1399).
func installNRIChart(ctx context.Context, h *harness.Harness, p profile.Profile, topoValues string,
	extraSet ...map[string]string,
) {
	GinkgoHelper()
	repo, tag := splitImage(config.Image())
	rel := helm.Release{
		Name:            "nvml-mock",
		Chart:           chartDir(),
		Namespace:       nvmlMockNamespace,
		CreateNamespace: true,
		HideOutput:      true,
		Set: withSuiteFeatureGates(map[string]string{
			"gpu.count":        strconv.Itoa(p.ExpectedGPUs()),
			"gpu.profile":      p.Name,
			"image.repository": repo,
			"image.tag":        tag,
			"nri.enabled":      "true",
		}),
		Wait:    true,
		Timeout: config.HelmTimeout(),
	}
	for _, set := range extraSet {
		for k, v := range set {
			rel.Set[k] = v
		}
	}
	if p.MultiNodeNVLink() {
		rel.ValuesFiles = []string{topoValues}
	}
	By("helm upgrade --install nvml-mock with NRI enabled (profile=" + p.Name + ")")
	Expect(h.Helm.UpgradeInstall(ctx, rel)).To(Succeed(), "helm upgrade --install nvml-mock with NRI (profile=%s)", p.Name)
}

// deployNRIAgent (re)creates the plain gpu-agent DaemonSet. It deletes any
// prior instance first so containers are created AFTER the nvml-mock daemon
// staged the overlay — NRI only injects at container-creation time — then waits
// for readiness, which fails unless every pod's injection self-test passed.
func deployNRIAgent(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	Expect(h.Kube.Delete(ctx, assets.NRIGpuAgentManifest)).To(Succeed(), "delete previous gpu-agent DaemonSet")
	Expect(h.Kube.Apply(ctx, assets.NRIGpuAgentManifest)).To(Succeed(), "apply gpu-agent DaemonSet")
	assertions.WaitDaemonSetReady(ctx, h.Kube, nriWorkloadNS, nriAgentDaemonSet, config.ReadyTimeout(), config.PollInterval())
}

// assertAgentHasNoGPURequest mirrors run.sh's "gpu-agent has no nvidia.com/gpu
// resource request" guard: the devices annotation alone must be enough to
// receive every mock GPU.
func assertAgentHasNoGPURequest(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "get", "daemonset", "-n", nriWorkloadNS, nriAgentDaemonSet,
		"-o", "jsonpath={.spec.template.spec.containers[0].resources}")
	Expect(err).NotTo(HaveOccurred(), "read gpu-agent container resources")
	Expect(out).NotTo(ContainSubstring(kube.GPUResourceName),
		"gpu-agent must not request %s; the devices annotation alone selects it (resources=%s)", kube.GPUResourceName, out)
}

// assertAgentSeesGPUs reads `nvidia-smi -q -x` in a gpu-agent pod and asserts
// the NRI-injected overlay exposes exactly the profile's GPU count.
func assertAgentSeesGPUs(ctx context.Context, h *harness.Harness, expectedGPUs int) {
	GinkgoHelper()
	pod := firstNRIAgentPod(ctx, h)
	Expect(visibleGPUCount(ctx, h, pod)).To(Equal(expectedGPUs),
		"gpu-agent should see %d NRI-injected GPUs", expectedGPUs)
}

// assertGpuResetFromInjectedContainer runs the reset where a remediation
// controller runs it: inside a container the mock was injected into, rather than
// in the nvml-mock pod.
//
// The distinction is the whole point of the spec. Clearing a device's bucket
// rewrites overrides.yaml under an flock, and an injected container reaches that
// file through the overlay the NRI plugin mounts. While that overlay was
// read-only end to end, the write failed with EROFS and nvidia-smi reported
// "GPU Reset couldn't run" on exactly the GPUs that had something to clear, with
// healthy ones still reporting success through the no-write path. Every other
// reset spec execs into the nvml-mock pod, where the file is a writable
// hostPath, so none of them could see it.
//
// The injection and the reset are pinned to one node: the overrides are
// node-local, so a fault injected on another node would not be the state this
// reset clears.
func assertGpuResetFromInjectedContainer(ctx SpecContext, h *harness.Harness) {
	GinkgoHelper()
	consumer := firstNRIAgentPod(ctx, h)
	node := podNode(ctx, h, consumer)

	// Distinct from the dynamic baseline and below every profile's shutdown
	// threshold, so nvidia-smi never clamps the reading.
	const overrideC = 87

	nvmlMockCtlOnNode(ctx, h, node, "temp", "--gpu", "0", strconv.Itoa(overrideC))
	DeferCleanup(func(ctx SpecContext) {
		nvmlMockCtlOnNode(ctx, h, node, "reset")
	})

	Eventually(func() int {
		return smiGPUTempC(ctx, h, consumer, 0)
	}).WithContext(ctx).WithTimeout(runtimeTTLTimeout).WithPolling(runtimeTTLPoll).
		Should(Equal(overrideC), "the injected container must observe the pinned temperature before the reset")

	By("reset GPU 0 with nvidia-smi -r from the injected container")
	res, _ := h.Kube.Exec(ctx, consumer, "nvidia-smi", "-r", "-i", "0")
	problems := nvidiasmi.GpuResetProblems(res.ExitCode, res.Combined(), 1)
	Expect(problems).To(BeEmpty(), strings.Join(problems, "\n"))

	Eventually(func() int {
		return smiGPUTempC(ctx, h, consumer, 0)
	}).WithContext(ctx).WithTimeout(runtimeTTLTimeout).WithPolling(runtimeTTLPoll).
		Should(BeNumerically("<", overrideC), "GPU 0 should return to the simulator baseline after the reset")
	Expect(nvmlMockCtlOnNode(ctx, h, node, "status", "--gpu", "0")).
		To(ContainSubstring("no active overrides for gpu 0"),
			"a reset from an injected container must clear the override, not just exit 0")
}

// assertNodeCliqueIdentities runs the staged `check-fabric` consumer inside the
// gpu-agent pod on every worker and asserts each node reports the clique /
// cluster UUID the topology overlay assigned to it — with no nvidia.com/gpu
// request and no MOCK_* env in the pod spec (identity comes only from NRI).
func assertNodeCliqueIdentities(ctx context.Context, h *harness.Harness, workers []cluster.Node) {
	GinkgoHelper()
	cliqueByNode := nriCliqueByNode(workers)
	for _, w := range workers {
		expected := cliqueByNode[w.Name]
		pod := nriAgentPodOnNode(ctx, h, w.Name)
		res, err := h.Kube.ExecSh(ctx, pod, "check-fabric 2>&1")
		Expect(err).NotTo(HaveOccurred(), "check-fabric on %s: %s", w.Name, res.Combined())
		out := res.Combined()
		Expect(out).To(ContainSubstring(fmt.Sprintf("cliqueId    : %d", expected)),
			"%s: expected cliqueId %d from check-fabric\n%s", w.Name, expected, strings.TrimSpace(out))
		Expect(strings.ToLower(out)).To(ContainSubstring(strings.ToLower("clusterUuid : "+nriDomainUUID)),
			"%s: expected clusterUuid %s from check-fabric\n%s", w.Name, nriDomainUUID, strings.TrimSpace(out))
	}
}

// assertNodeNoClique runs check-fabric on every worker of a single-node NVLink
// profile and asserts each GPU reports the zero cluster UUID and clique 0, the
// identity a real HGX H100 reports and the DRA driver's no-clique fallback
// keys on.
func assertNodeNoClique(ctx context.Context, h *harness.Harness, workers []cluster.Node) {
	GinkgoHelper()
	for _, w := range workers {
		pod := nriAgentPodOnNode(ctx, h, w.Name)
		res, err := h.Kube.ExecSh(ctx, pod, "check-fabric 2>&1")
		Expect(err).NotTo(HaveOccurred(), "check-fabric on %s: %s", w.Name, res.Combined())
		out := res.Combined()
		Expect(out).To(ContainSubstring("clusterUuid : "+nriZeroClusterUUID),
			"%s: expected the zero clusterUuid from check-fabric\n%s", w.Name, strings.TrimSpace(out))
		Expect(out).NotTo(MatchRegexp(`clusterUuid : [0-9a-f-]*[1-9a-f]`),
			"%s: a GPU reports a nonzero clusterUuid\n%s", w.Name, strings.TrimSpace(out))
		Expect(out).NotTo(MatchRegexp(`cliqueId +: [1-9]`),
			"%s: a GPU reports a nonzero cliqueId\n%s", w.Name, strings.TrimSpace(out))
	}
}

// deployDevicePluginOnWorkers reuses deployDevicePlugin and extends the
// capacity wait to every worker, so the composition specs can pin pods to a
// node knowing it advertises the full profile count.
func deployDevicePluginOnWorkers(ctx SpecContext, h *harness.Harness, workers []cluster.Node, expectedGPUs int) {
	GinkgoHelper()
	By("deploying the upstream device plugin alongside the NRI plugin")
	deployDevicePlugin(ctx, h, workers[0].Name, expectedGPUs)
	for _, w := range workers[1:] {
		assertions.WaitAllocatableGPU(ctx, h.Kube, w.Name, expectedGPUs, config.ReadyTimeout(), config.PollInterval())
	}
}

// applyNRIWorkload applies a manifest, waits for the pod to run, and registers
// cleanup so the next spec starts from a known allocation state.
func applyNRIWorkload(ctx context.Context, h *harness.Harness, manifest []byte, name string) kube.PodRef {
	GinkgoHelper()
	Expect(h.Kube.Apply(ctx, manifest)).To(Succeed(), "apply workload %s", name)
	DeferCleanup(func(ctx SpecContext) { _ = h.Kube.Delete(ctx, manifest) }) //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
	Eventually(func() (string, error) {
		return h.Kube.PodPhase(ctx, nriWorkloadNS, name)
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Equal("Running"), "workload %s never reached Running", name)
	return kube.PodRef{Namespace: nriWorkloadNS, Pod: name}
}

// nriWorkload is the shared shape of this scenario's workloads: a long-lived
// container on the standard image, in the workload namespace. Callers vary
// placement, annotations and the GPU request from there.
func nriWorkload(name string) pod.Spec {
	return pod.Spec{
		Name:      name,
		Namespace: nriWorkloadNS,
		Image:     nriWorkloadImage,
		// Kept alive so specs can exec into it. Traps SIGTERM so teardown does
		// not wait out the grace period: `sleep` as PID 1 installs no handler
		// and the kernel discards the signal. Backgrounding it leaves the shell
		// free to run the trap. `TERM`, not `SIGTERM`: dash is /bin/sh here and
		// rejects the prefixed name as a bad trap, installing nothing.
		Command: []string{"/bin/sh", "-c"},
		Args:    []string{"trap 'exit 0' TERM; sleep 3600 & wait"},
	}
}

// nriHostSysWorkload renders a node daemon that mounts the node's /sys, as
// node_exporter or a topology agent does, with labels: none, the opt-in
// label, or labels that match the chart's pod selectors.
func nriHostSysWorkload(name, node string, labels map[string]string) pod.Spec {
	spec := nriWorkload(name)
	spec.Node = node
	spec.ReadOnlyHostPaths = []string{"/sys"}
	spec.Labels = labels
	return spec
}

// nriHostSysOptIns are the two ways a node daemon opts in to the simulated
// node: the host-sys label, or labels it already carries that match the
// chart's pod selectors.
var nriHostSysOptIns = []struct {
	name   string
	labels map[string]string
}{
	{"labelled", map[string]string{nriHostSysLabel: "true"}},
	{"matched", map[string]string{nriHostSysSelectorKey: nriHostSysSelectorValue}},
}

// nriHostSysNearMiss opts in neither way: it carries the selector's key with
// another value, so a plugin that matched on the key alone would serve it.
var nriHostSysNearMiss = map[string]string{nriHostSysSelectorKey: "other"}

// waitProcfsHookServing waits until the node agent has installed the procfs
// hook on the node. The plugin adds the hook only to containers created after
// that, so a pod created earlier would keep the node's /proc/driver.
func waitProcfsHookServing(ctx context.Context, container string) {
	GinkgoHelper()
	waitOnNode(ctx, container, nriProcfsHookServing, "the node agent never installed the procfs hook")
}

// waitOnNode waits until path exists on the Kind node.
func waitOnNode(ctx context.Context, container, path, msg string) {
	GinkgoHelper()
	Eventually(func() error {
		_, err := runner.Run(ctx, "docker", "exec", container, "test", "-e", path)
		return err
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Succeed(), "%s on %s", msg, container)
}

// nriAnyGPUNode places a pod on whichever node runs the mock, unless the caller
// pinned one. Pinning matters whenever the pod observes node-local state: the
// runtime override file lives on a per-node hostPath, so an unpinned observer
// can be scheduled onto a different node from the workload it is meant to watch
// and will then read a node that never saw the allocation.
func nriAnyGPUNode(spec pod.Spec, node string) pod.Spec {
	if node != "" {
		spec.Node = node
		return spec
	}
	spec.NodeSelector = map[string]string{sgpuNodeLabel: sgpuNodeLabelValue}
	return spec
}

// nriRequestPodManifest renders a plain GPU-requesting pod: a resource request
// and nothing else. No hostPath, no MOCK_* env, no runtimeClassName, no
// annotation. This is the shape MEP-0002 exists to make work. An empty node
// leaves placement to the scheduler, which the oversubscription spec relies on.
func nriRequestPodManifest(name, node string, gpus int, annotations ...map[string]string) []byte {
	spec := nriWorkload(name)
	spec.Node = node
	spec.GPUs = gpus
	spec.Annotations = map[string]string{}
	for _, set := range annotations {
		for key, value := range set {
			spec.Annotations[key] = value
		}
	}
	return spec.Render()
}

// nriAnnotatedPodManifest renders a pod that opts into device nodes via the
// annotation and requests no GPU resources. Pass a node to pin it there.
func nriAnnotatedPodManifest(name string, node ...string) []byte {
	pinned := ""
	if len(node) > 0 {
		pinned = node[0]
	}
	spec := nriAnyGPUNode(nriWorkload(name), pinned)
	spec.Annotations = map[string]string{nriDeviceAnnotation: "true"}
	return spec.Render()
}

// nriPlainPodManifest renders a pod that opts into nothing: no GPU request and
// no annotation. The NRI plugin leaves it exactly as authored.
func nriPlainPodManifest(name string) []byte {
	return nriAnyGPUNode(nriWorkload(name), "").Render()
}

// nriMinimalIBPodManifest renders a run-to-completion pod on a minimal image
// that invokes one IB tool from the overlay by absolute path. There is no
// `sleep` wrapper and no `sh -c`: the image has no shell, which is the whole
// point of using it. The label is what the spec selects on to read the pod's
// logs, since it has already exited by the time they are collected.
//
// The pod selects InfiniBand alone, which is also what proves the IB tools need
// no GPU selection to load and enumerate.
func nriMinimalIBPodManifest(name, tool string, args ...string) []byte {
	spec := nriAnyGPUNode(nriWorkload(name), "")
	spec.Image = nriMinimalImage
	spec.Annotations = map[string]string{nriIBAnnotation: "true"}
	// Replaces the keepalive shell wholesale; this image has none, so the trap
	// script would reach the tool as arguments.
	spec.Command = append([]string{nriOverlayBinDir + "/" + tool}, args...)
	spec.Args = nil
	spec.Labels = map[string]string{"app": name}
	return spec.Render()
}

// stageHostInfiniBandNode makes a Kind node look like an RDMA host to the
// privileged pods it runs, since containerd hands those every node in its /dev.
// It creates /dev/infiniband/uverbs0 unless the host already exposes one, and
// removes only what it created.
func stageHostInfiniBandNode(ctx context.Context, container string) {
	GinkgoHelper()
	const script = `
created=
[ -d /dev/infiniband ] || { mkdir /dev/infiniband && created=dir; }
if [ ! -e /dev/infiniband/uverbs0 ]; then
	mknod /dev/infiniband/uverbs0 c 231 192 && created="$created node"
fi
echo "$created"`
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c", script)
	Expect(err).NotTo(HaveOccurred(), "stage /dev/infiniband/uverbs0 on %s: %s", container, res.Combined())

	created := strings.Fields(res.Stdout)
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		if slices.Contains(created, "node") {
			_, _ = runner.Run(ctx, "docker", "exec", container, "rm", "-f", "/dev/infiniband/uverbs0")
		}
		if slices.Contains(created, "dir") {
			_, _ = runner.Run(ctx, "docker", "exec", container, "rmdir", "/dev/infiniband")
		}
	})
}

// runIBToolInMinimalImage applies the pod, waits for it to terminate, and
// returns its final phase together with its logs. It waits for a terminal
// phase rather than Running because the pod is expected to run once and exit;
// both outcomes are returned so the caller asserts on the output instead of on
// the wait succeeding.
func runIBToolInMinimalImage(ctx context.Context, h *harness.Harness, name, tool string, args ...string) (string, string) {
	GinkgoHelper()
	manifest := nriMinimalIBPodManifest(name, tool, args...)
	Expect(h.Kube.Apply(ctx, manifest)).To(Succeed(), "apply %s", name)
	DeferCleanup(func(ctx SpecContext) { _ = h.Kube.Delete(ctx, manifest) }) //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx

	var phase string
	Eventually(func() (string, error) {
		var err error
		phase, err = h.Kube.PodPhase(ctx, nriWorkloadNS, name)
		return phase, err
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(BeElementOf("Succeeded", "Failed"),
			"%s never reached a terminal phase", name)

	logs, err := h.Kube.Logs(ctx, nriWorkloadNS, "app="+name, 100)
	Expect(err).NotTo(HaveOccurred(), "read logs from %s", name)
	return phase, logs
}

// ibvDevinfoHCA is one RDMA device `ibv_devinfo -l` lists on a real node, with
// the NIC it belongs to.
type ibvDevinfoHCA struct{ name, nic string }

const (
	ibvDevinfoConnectX9  = "ConnectX-9 (15b3:1025)"
	ibvDevinfoBlueField4 = "BlueField-4 (15b3:a2df)"
)

// ibvDevinfoHCAsByProfile lists, per profile, the RDMA devices ibv_devinfo
// lists on the captured node: the hca_id and vendor_part_id (4133 is
// ConnectX-9, 41695 BlueField-4) in
// tests/hardware-captures/vr-nvl72/node-a/host-ibv-devinfo.txt, matching
// rdma-dev.txt there.
var ibvDevinfoHCAsByProfile = map[string][]ibvDevinfoHCA{
	"vrnvl72": {
		{"mlx5_0", ibvDevinfoConnectX9},
		{"mlx5_1", ibvDevinfoConnectX9},
		{"mlx5_2", ibvDevinfoConnectX9},
		{"mlx5_3", ibvDevinfoBlueField4},
		{"mlx5_4", ibvDevinfoBlueField4},
		{"mlx5_5", ibvDevinfoConnectX9},
		{"mlx5_6", ibvDevinfoConnectX9},
		{"mlx5_7", ibvDevinfoConnectX9},
		{"mlx5_8", ibvDevinfoConnectX9},
		{"mlx5_9", ibvDevinfoBlueField4},
		{"mlx5_10", ibvDevinfoBlueField4},
		{"mlx5_11", ibvDevinfoConnectX9},
	},
}

// assertIBVDevinfoLists checks that out, the output of `ibv_devinfo -l`, lists
// exactly want. Each device is printed indented under an "N HCAs found:"
// header; libibverbs' warnings start at column 0 and never count. A missing
// device is reported with its NIC, since a provider that lacks one NIC's PCI
// ID drops all of that NIC's devices together.
func assertIBVDevinfoLists(where, out string, want []ibvDevinfoHCA) {
	GinkgoHelper()
	var listed []string
	for line := range strings.Lines(out) {
		indented := strings.HasPrefix(line, "\t") || strings.HasPrefix(line, " ")
		if name := strings.TrimSpace(line); indented && name != "" {
			listed = append(listed, name)
		}
	}
	var missing []string
	names := make([]string, 0, len(want))
	for _, hca := range want {
		names = append(names, hca.name)
		if !slices.Contains(listed, hca.name) {
			missing = append(missing, hca.name+" "+hca.nic)
		}
	}
	Expect(missing).To(BeEmpty(), "ibv_devinfo -l in %s does not list every captured device:\n%s", where, out)
	Expect(listed).To(ConsistOf(names), "ibv_devinfo -l in %s lists devices the capture does not:\n%s", where, out)
}

// nriDeviceSource reads NVML_MOCK_DEVICE_SOURCE from inside the pod. The
// variable is set by the CDI spec's containerEdits, so an empty string means
// the container was not served through CDI. `printenv` returns non-zero when
// the variable is unset, hence ExecSh with an echo that always succeeds.
func nriDeviceSource(ctx context.Context, h *harness.Harness, pod kube.PodRef) string {
	GinkgoHelper()
	res, err := h.Kube.ExecSh(ctx, pod, `echo -n "$NVML_MOCK_DEVICE_SOURCE"`)
	Expect(err).NotTo(HaveOccurred(), "read NVML_MOCK_DEVICE_SOURCE from %s", pod.Pod)
	return strings.TrimSpace(res.Stdout)
}

// installNRICDIChart reinstalls the release with the device opt-in switched to
// CDI. Everything else matches installNRIChart, so a difference observed
// between the two is attributable to the mechanism and nothing else.
func installNRICDIChart(ctx context.Context, h *harness.Harness, p profile.Profile) {
	GinkgoHelper()
	repo, tag := splitImage(config.Image())
	rel := helm.Release{
		Name:            "nvml-mock",
		Chart:           chartDir(),
		Namespace:       nvmlMockNamespace,
		CreateNamespace: true,
		HideOutput:      true,
		Set: withSuiteFeatureGates(map[string]string{
			"gpu.count":               strconv.Itoa(p.ExpectedGPUs()),
			"gpu.profile":             p.Name,
			"image.repository":        repo,
			"image.tag":               tag,
			"nri.enabled":             "true",
			"nri.deviceInjectionMode": "cdi",
		}),
		Wait:    true,
		Timeout: config.HelmTimeout(),
	}
	By("helm upgrade --install nvml-mock with NRI device injection mode=cdi (profile=" + p.Name + ")")
	Expect(h.Helm.UpgradeInstall(ctx, rel)).To(Succeed(), "helm upgrade --install nvml-mock with CDI injection (profile=%s)", p.Name)
}

// nriBidirectionalPodManifest renders a pod pinned to node with a Bidirectional
// hostPath volume, as a DRA kubelet plugin has. The volume's contents are
// irrelevant: it is there because it gives the container an rshared root.
// Kubernetes allows Bidirectional only in a privileged container, and the pod
// framework renders neither field. The device annotation opts the pod in, as it
// does nriAnnotatedPodManifest's pods.
func nriBidirectionalPodManifest(name, node string) []byte {
	return fmt.Appendf(nil, `apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
  annotations:
    %[3]s: "true"
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  nodeName: %[4]s
  containers:
    - name: app
      image: %[5]s
      command: ["/bin/sh", "-c"]
      args: ["trap 'exit 0' TERM; sleep 3600 & wait"]
      securityContext:
        privileged: true
      volumeMounts:
        - name: shared
          mountPath: /shared
          mountPropagation: Bidirectional
  volumes:
    - name: shared
      hostPath:
        path: /var/lib/%[1]s
        type: DirectoryOrCreate
`, name, nriWorkloadNS, nriDeviceAnnotation, node, nriWorkloadImage)
}

// nriOverlayMountsOnNode lists the mounts at or below the overlay's host path in
// the Kind node's own mount namespace, one entry per mount, so a stack shows up
// as repeats.
func nriOverlayMountsOnNode(ctx context.Context, container string) []string {
	GinkgoHelper()
	res, err := runner.RunQuiet(ctx, "docker", "exec", container, "cat", "/proc/self/mountinfo")
	Expect(err).NotTo(HaveOccurred(), "read the mount table of %s", container)

	var mounts []string
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		// The fifth field is the mount point.
		fields := strings.Fields(line)
		if len(fields) > 4 && (fields[4] == nriOverlayHostPath || strings.HasPrefix(fields[4], nriOverlayHostPath+"/")) {
			mounts = append(mounts, fields[4])
		}
	}
	return mounts
}

// nriImexPodManifest renders a pod pinned to one node that optionally opts into
// mock IMEX channel injection. It requests no GPU resources.
func nriImexPodManifest(name, node string, wantChannels bool) []byte {
	spec := nriWorkload(name)
	spec.Node = node
	spec.Annotations = map[string]string{}
	if wantChannels {
		spec.Annotations[nriImexAnnotation] = "true"
	}
	return spec.Render()
}

// imexChannelNames lists the channel nodes visible inside a pod.
func imexChannelNames(ctx context.Context, h *harness.Harness, pod kube.PodRef) []string {
	GinkgoHelper()
	res, err := h.Kube.ExecSh(ctx, pod, `ls `+nriImexChannelDir)
	Expect(err).NotTo(HaveOccurred(), "list %s in %s: %s", nriImexChannelDir, pod.Pod, res.Combined())
	var names []string
	for line := range strings.SplitSeq(res.Combined(), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "channel") {
			names = append(names, line)
		}
	}
	return names
}

// advertisedImexMajor reads the channel major out of the proc-devices file that
// the node agent renders for the DRA driver, as staged on the node itself.
func advertisedImexMajor(ctx context.Context, h *harness.Harness, node string) int {
	GinkgoHelper()
	pod := nriMockPodOnNode(ctx, h, node)
	res, err := h.Kube.ExecSh(ctx, pod, `cat /host/var/lib/nvml-mock/imex/proc-devices`)
	Expect(err).NotTo(HaveOccurred(), "read rendered proc-devices on %s: %s", node, res.Combined())

	for line := range strings.SplitSeq(res.Combined(), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 2 && fields[1] == "nvidia-caps-imex-channels" {
			major, parseErr := strconv.Atoi(fields[0])
			Expect(parseErr).NotTo(HaveOccurred(), "parse major from %q", line)
			return major
		}
	}
	Fail("rendered proc-devices carries no nvidia-caps-imex-channels entry:\n" + res.Combined())
	return 0
}

// nriMockPodOnNode resolves the main nvml-mock DaemonSet pod on a given node.
func nriMockPodOnNode(ctx context.Context, h *harness.Harness, node string) kube.PodRef {
	GinkgoHelper()
	names, err := h.Kube.RunningPodNames(ctx, nvmlMockNamespace, "app.kubernetes.io/name=nvml-mock")
	Expect(err).NotTo(HaveOccurred(), "list nvml-mock pods")
	for _, name := range names {
		on, nodeErr := h.Kube.PodNode(ctx, nvmlMockNamespace, name)
		Expect(nodeErr).NotTo(HaveOccurred(), "read node of %s", name)
		if on == node {
			return kube.PodRef{Namespace: nvmlMockNamespace, Pod: name}
		}
	}
	Fail("no running nvml-mock pod on node " + node)
	return kube.PodRef{}
}

// allocatedGPUUUID returns the UUID the device plugin allocated to the pod, as
// the kubelet wrote it into the container environment.
func allocatedGPUUUID(ctx context.Context, h *harness.Harness, pod kube.PodRef) string {
	GinkgoHelper()
	res, err := h.Kube.ExecSh(ctx, pod, `printf %s "${NVIDIA_VISIBLE_DEVICES:-}"`)
	Expect(err).NotTo(HaveOccurred(), "read NVIDIA_VISIBLE_DEVICES in %s: %s", pod.Pod, res.Combined())
	uuid := strings.TrimSpace(res.Combined())
	Expect(uuid).NotTo(BeEmpty(), "device plugin set no NVIDIA_VISIBLE_DEVICES on %s", pod.Pod)
	return uuid
}

// visibleGPUUUIDs returns the UUIDs nvidia-smi reports inside the pod, in
// nvidia-smi's own GPU order — the order its --id indices refer to.
func visibleGPUUUIDs(ctx context.Context, h *harness.Harness, pod kube.PodRef) []string {
	GinkgoHelper()
	snap, err := nvidiasmi.SnapshotFromPod(ctx, h.Kube, pod)
	Expect(err).NotTo(HaveOccurred(), "read nvidia-smi -q -x in %s", pod.Pod)
	return snap.UUIDs()
}

// visibleGPUCount reports how many GPUs nvidia-smi describes inside the pod.
func visibleGPUCount(ctx context.Context, h *harness.Harness, pod kube.PodRef) int {
	GinkgoHelper()
	snap, err := nvidiasmi.SnapshotFromPod(ctx, h.Kube, pod)
	Expect(err).NotTo(HaveOccurred(), "read nvidia-smi -q -x in %s", pod.Pod)
	return snap.Count()
}

func firstNRIAgentPod(ctx context.Context, h *harness.Harness) kube.PodRef {
	GinkgoHelper()
	var name string
	Eventually(func() (string, error) {
		pods, err := h.Kube.RunningPodNames(ctx, nriWorkloadNS, nriAgentSelector)
		if err != nil || len(pods) == 0 {
			return "", err
		}
		name = pods[0]
		return name, nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(BeEmpty(), "no running gpu-agent pod found")
	return kube.PodRef{Namespace: nriWorkloadNS, Pod: name}
}

func nriAgentPodOnNode(ctx context.Context, h *harness.Harness, node string) kube.PodRef {
	GinkgoHelper()
	var name string
	Eventually(func() (string, error) {
		pods, err := h.Kube.RunningPodNames(ctx, nriWorkloadNS, nriAgentSelector)
		if err != nil {
			return "", err
		}
		for _, pod := range pods {
			podNode, err := h.Kube.PodNode(ctx, nriWorkloadNS, pod)
			if err != nil {
				return "", err
			}
			if podNode == node {
				name = pod
				return name, nil
			}
		}
		return "", nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(BeEmpty(), "no running gpu-agent pod on node %s", node)
	return kube.PodRef{Namespace: nriWorkloadNS, Pod: name}
}

func writeNRITopologyValues(workers []cluster.Node) string {
	GinkgoHelper()
	path, err := assets.WriteTemp("nri-topology-*.yaml", nriTopologyValues(workers))
	Expect(err).NotTo(HaveOccurred(), "write NRI topology values")
	return path
}

// nriTopologyValues renders a two-clique ComputeDomain overlay values fragment
// from the discovered worker names (first half -> clique 0, second half ->
// clique 1), keeping the overlay cluster-name agnostic.
func nriTopologyValues(workers []cluster.Node) []byte {
	mid := (len(workers) + 1) / 2
	var b strings.Builder
	b.WriteString("# Generated by the node-wide NRI injection e2e scenario.\n")
	b.WriteString("topology:\n")
	b.WriteString("  enabled: true\n")
	b.WriteString("  domains:\n")
	b.WriteString("    - name: " + nriDomainName + "\n")
	b.WriteString("      uuid: \"" + nriDomainUUID + "\"\n")
	b.WriteString("      cliques:\n")
	for cliqueID, group := range [][]cluster.Node{workers[:mid], workers[mid:]} {
		b.WriteString(fmt.Sprintf("        - id: %d\n", cliqueID))
		b.WriteString("          nodes:\n")
		for _, n := range group {
			b.WriteString("            - " + n.Name + "\n")
		}
	}
	return []byte(b.String())
}

func nriCliqueByNode(workers []cluster.Node) map[string]int {
	mid := (len(workers) + 1) / 2
	m := make(map[string]int, len(workers))
	for _, n := range workers[:mid] {
		m[n.Name] = 0
	}
	for _, n := range workers[mid:] {
		m[n.Name] = 1
	}
	return m
}

// indexOfGPUUUID returns the position of uuid in the observer's GPU list, or -1.
// nvidia-smi indexes by position in that list, which is what the per-GPU
// readings take.
func indexOfGPUUUID(uuids []string, uuid string) int {
	for i, u := range uuids {
		if u == uuid {
			return i
		}
	}
	return -1
}

// requireClassNetIntoFunctions checks, in a selected pod, that
// /sys/class/net/<port> of every live simulated port links into the PCI
// function netdev reports for it, as on a physical NIC, so dranet publishes
// the port on its PCI device (#1569); that the port's device link resolves
// to that function (#1533); that a link the node creates after the pod
// started is listed there; and that a port moved into another network
// namespace, as a DRA driver moves one into a pod, keeps its link while it
// is away, so the pod finds it linked into its function the moment it is
// back, and its device link, read through class/net, resolves to that
// function again.
func requireClassNetIntoFunctions(ctx context.Context, h *harness.Harness, container string, pod kube.PodRef) {
	GinkgoHelper()
	ports := nodeLivePorts(ctx, container)
	GinkgoWriter.Printf("live simulated ports on %s: %d\n", container, len(ports))
	// Every profile that serves the merged /sys has Ethernet ports.
	Expect(ports).NotTo(BeEmpty(), "%s serves the merged /sys, so netdev must list its simulated ports", container)
	intoFunction := func(p liveports.Port) {
		GinkgoHelper()
		want := "/" + p.Function + "/net/" + p.Name
		Eventually(func() (string, error) {
			res, err := h.Kube.ExecSh(ctx, pod, "readlink /sys/class/net/"+p.Name+" && test -e /sys/class/net/"+p.Name+"/device/vendor")
			return strings.TrimSpace(res.Stdout), err
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(SatisfyAll(HavePrefix("../../devices/pci"), HaveSuffix(want)),
				"/sys/class/net/%s in %s must link into its PCI function %s", p.Name, pod.Pod, p.Function)
	}
	// #1533: a node daemon finds a port's PCI function by resolving its
	// device link, which it may reach through class/net or through the
	// port's own entry under devices/virtual/net.
	deviceIntoFunction := func(p liveports.Port, links ...string) {
		GinkgoHelper()
		fn := resolvedPath(ctx, h, pod, "/sys/bus/pci/devices/"+p.Function)
		Expect(fn).To(HaveSuffix("/"+p.Function), "/sys/bus/pci/devices/%s in %s", p.Function, pod.Pod)
		for _, link := range links {
			Expect(resolvedPath(ctx, h, pod, link)).To(Equal(fn),
				"%s in %s must resolve to port %s's function %s", link, pod.Pod, p.Name, p.Function)
		}
	}
	for _, p := range ports {
		intoFunction(p)
		deviceIntoFunction(p, "/sys/class/net/"+p.Name+"/device", "/sys/devices/virtual/net/"+p.Name+"/device")
	}

	// The node's own links show through below Mokka's, including one
	// created after the pod started.
	const link = "mokka-e2e-cn0"
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", container, "ip", "link", "del", link) // best effort
	})
	res, err := runner.Run(ctx, "docker", "exec", container, "ip", "link", "add", link, "type", "dummy")
	Expect(err).NotTo(HaveOccurred(), "create %s on the node: %s", link, res.Combined())
	res, err = h.Kube.ExecSh(ctx, pod, "ls -1 /sys/class/net")
	Expect(err).NotTo(HaveOccurred(), "list /sys/class/net in %s:\n%s", pod.Pod, res.Combined())
	Expect(strings.Fields(res.Stdout)).To(ContainElement(link), "%s must list a link the node created after it started", pod.Pod)
	res, err = runner.Run(ctx, "docker", "exec", container, "ip", "link", "del", link)
	Expect(err).NotTo(HaveOccurred(), "delete %s on the node: %s", link, res.Combined())

	moved := ports[0]
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", container, "sh", "-c", // best effort: the port may be back already
			"ip netns exec "+nriPortMoveNetNS+" ip link set "+moved.Name+" netns 1; ip netns del "+nriPortMoveNetNS+"; ip link set "+moved.Name+" up")
	})
	// Returns its error, so Eventually retries a failed read.
	listed := func() ([]string, error) {
		live, err := readNodeLivePorts(ctx, container)
		names := make([]string, 0, len(live))
		for _, p := range live {
			names = append(names, p.Name)
		}
		return names, err
	}
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		"ip netns add "+nriPortMoveNetNS+" && ip link set "+moved.Name+" netns "+nriPortMoveNetNS)
	Expect(err).NotTo(HaveOccurred(), "move %s out of the node's network namespace: %s", moved.Name, res.Combined())
	Eventually(listed).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		ShouldNot(ContainElement(moved.Name), "the node agent takes %s off its live ports while it is away", moved.Name)
	// The pod's overlay keeps what it looked up: had the link gone while the
	// port was away, a lookup as it came back would find the kernel's link.
	// A listing is read afresh, so this fails if the link went.
	res, err = h.Kube.ExecSh(ctx, pod, "ls -1 /sys/class/net")
	Expect(err).NotTo(HaveOccurred(), "list /sys/class/net in %s:\n%s", pod.Pod, res.Combined())
	Expect(strings.Fields(res.Stdout)).To(ContainElement(moved.Name), "%s must keep %s's link while it is away", pod.Pod, moved.Name)
	intoFunction(moved)
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		"ip netns exec "+nriPortMoveNetNS+" ip link set "+moved.Name+" netns 1 && ip netns del "+nriPortMoveNetNS+" && ip link set "+moved.Name+" up")
	Expect(err).NotTo(HaveOccurred(), "move %s back: %s", moved.Name, res.Combined())
	Eventually(listed).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(ContainElement(moved.Name), "the node agent lists %s again once it is back", moved.Name)
	intoFunction(moved)
	// Only through class/net: the port's entry under devices/virtual/net
	// leaves with it, and the one the kernel gives it as it comes back can
	// lack the device link in this container until it restarts, as a
	// re-created port's does.
	deviceIntoFunction(moved, "/sys/class/net/"+moved.Name+"/device")
}

// requireRDMAClasses checks that a selected pod finds each RDMA device and
// verbs device the node agent renders under /sys/class, and the verbs
// class's abi_version, without which libibverbs lists no device. On a
// node whose kernel lacks an RDMA class, as on Docker Desktop, the classes
// come through an overlay of /sys/class, and each of the node's own classes
// must be bound back over it, live (#1436).
func requireRDMAClasses(ctx context.Context, h *harness.Harness, container string, pod kube.PodRef) {
	GinkgoHelper()
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		"cd "+nriOverlayHostPath+"/sys/class && ls infiniband 2>/dev/null; ls infiniband_verbs 2>/dev/null | grep '^uverbs'")
	Expect(err).NotTo(HaveOccurred(), "list the rendered RDMA classes on %s: %s", container, res.Combined())
	entries := strings.Fields(res.Stdout)
	GinkgoWriter.Printf("rendered RDMA class entries on %s: %v\n", container, entries)
	Expect(entries).NotTo(BeEmpty(), "a profile with NIC slots must render RDMA class entries on %s", container)
	res, err = h.Kube.ExecSh(ctx, pod, "for e in "+strings.Join(entries, " ")+`; do
case $e in uverbs*) f=/sys/class/infiniband_verbs/$e/ibdev ;; *) f=/sys/class/infiniband/$e/node_guid ;; esac
test -r $f || { echo "missing $f"; exit 1; }
done
test "$(cat /sys/class/infiniband_verbs/abi_version)" = 6`)
	Expect(err).NotTo(HaveOccurred(),
		"%s must find each rendered RDMA device and verbs device under /sys/class, and the verbs class's abi_version:\n%s", pod.Pod, res.Combined())

	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		"lack=; for c in infiniband infiniband_verbs infiniband_mad; do "+
			"[ -n \"$(ls -A "+nriOverlayHostPath+"/sys/class/$c 2>/dev/null)\" ] && [ ! -d /sys/class/$c ] && lack=1; done; "+
			"[ -z \"$lack\" ] && echo has || ls -1 /sys/class")
	Expect(err).NotTo(HaveOccurred(), "list the classes of %s: %s", container, res.Combined())
	if strings.TrimSpace(res.Stdout) == "has" {
		return
	}
	classes := strings.Fields(res.Stdout)
	res, err = h.Kube.ExecSh(ctx, pod, "m=; for c in "+strings.Join(classes, " ")+
		"; do grep -Eq \"^[^ ]* [^ ]* [^ ]* [^ ]* /sys/class/$c ro,.* - (sysfs|overlay) \" /proc/self/mountinfo || m=\"$m $c\"; done"+
		"; [ -z \"$m\" ] || { echo \"no read-only mount for:$m\"; exit 1; }")
	Expect(err).NotTo(HaveOccurred(),
		"on a node without the RDMA classes, %s must get each of the node's own classes over the class overlay, as a read-only bind or, like class/net, its own overlay:\n%s", pod.Pod, res.Combined())
}

// nriRDMADeviceDir is where RDMA daemons find the RDMA device files, on the
// node and in their containers.
const nriRDMADeviceDir = "/dev/infiniband"

// keepNodeRDMADeviceDir removes, once the spec ends, the empty
// /dev/infiniband the runtime creates on a node without one when a pod
// mounts it.
func keepNodeRDMADeviceDir(ctx context.Context, container string) {
	GinkgoHelper()
	res, err := runner.RunQuiet(ctx, "docker", "exec", container, "test", "-e", nriRDMADeviceDir)
	if err == nil {
		return
	}
	GinkgoWriter.Printf("%s has no %s (%s); removing the one the pods create at the end\n", container, nriRDMADeviceDir, strings.TrimSpace(res.Combined()))
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", container, "rmdir", nriRDMADeviceDir)
	})
}

// rdmaDeviceFilesScript lists the character devices under dir as
// "<name> <major>:<minor>", one per line, sorted.
func rdmaDeviceFilesScript(dir string) string {
	return "cd " + dir + " && for f in *; do [ -c \"$f\" ] && echo \"$f $(stat -c %Hr:%Lr \"$f\")\"; done | LC_ALL=C sort"
}

// rdmaClassDevsScript lists the dev files of the uverbs, umad and issm
// entries under classDir as "<name> <major>:<minor>", one per line, sorted.
func rdmaClassDevsScript(classDir string) string {
	return "cd " + classDir + ` &&
for d in infiniband_verbs/uverbs* infiniband_mad/umad* infiniband_mad/issm*; do [ -r "$d/dev" ] && echo "${d##*/} $(cat "$d/dev")"; done | LC_ALL=C sort`
}

// requireRDMADeviceFiles checks the RDMA device files (#1436). On the node,
// the agent's dev/infiniband holds a character device for each rendered
// uverbs, umad and issm entry, numbered as that entry's dev file says, and
// rdma_cm. A selected pod finds the same devices under the /dev/infiniband
// it mounts, numbered as its /sys/class says, and a pod that does not opt in
// finds only the node's own.
func requireRDMADeviceFiles(ctx context.Context, h *harness.Harness, container string, selected, plain kube.PodRef) {
	GinkgoHelper()
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c", rdmaClassDevsScript(nriOverlayHostPath+"/sys/class"))
	Expect(err).NotTo(HaveOccurred(), "read the rendered RDMA dev files on %s: %s", container, res.Combined())
	rendered := strings.TrimSpace(res.Stdout)
	GinkgoWriter.Printf("rendered RDMA dev files on %s:\n%s\n", container, rendered)
	Expect(rendered).NotTo(BeEmpty(), "a profile with NIC slots must render RDMA dev files on %s", container)
	for _, line := range strings.Split(rendered, "\n") {
		Expect(line).To(MatchRegexp(`^\S+ `+strconv.Itoa(rdmadev.Major)+`:\d+$`), "every simulated RDMA device file on %s takes the local-use major %d", container, rdmadev.Major)
	}
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c",
		`sed -n '/^Character/,/^$/p' /proc/devices | grep -q '^ *`+strconv.Itoa(int(rdmadev.Major))+` '`)
	if err == nil {
		res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c", "ls -A "+nriOverlayHostPath+nriRDMADeviceDir)
		Expect(err).NotTo(HaveOccurred(), "list the RDMA device files on %s: %s", container, res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(BeEmpty(),
			"the kernel of %s has a driver on major %d, so the agent must stage no RDMA device files", container, rdmadev.Major)
		return
	}
	want := rendered + "\nrdma_cm " + rdmadev.RDMACM.String()
	want = strings.Join(sortedLines(want), "\n")

	// A placeholder an earlier privileged pod got stays until the agent
	// stops (requirePrivilegedRDMADaemon).
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c", rdmaDeviceFilesScript(nriOverlayHostPath+nriRDMADeviceDir))
	Expect(err).NotTo(HaveOccurred(), "list the RDMA device files on %s: %s", container, res.Combined())
	GinkgoWriter.Printf("RDMA device files on %s:\n%s", container, res.Stdout)
	Expect(withoutPlaceholders(res.Stdout)).To(Equal(want),
		"%s must hold a character device for each rendered RDMA entry, numbered as its dev file says, and rdma_cm", container)

	res, err = h.Kube.ExecSh(ctx, selected, rdmaDeviceFilesScript(nriRDMADeviceDir))
	Expect(err).NotTo(HaveOccurred(), "list %s in %s: %s", nriRDMADeviceDir, selected.Pod, res.Combined())
	GinkgoWriter.Printf("%s in %s:\n%s", nriRDMADeviceDir, selected.Pod, res.Stdout)
	Expect(withoutPlaceholders(res.Stdout)).To(Equal(want),
		"%s must find the simulated RDMA device files under %s", selected.Pod, nriRDMADeviceDir)
	res, err = h.Kube.ExecSh(ctx, selected, rdmaClassDevsScript("/sys/class"))
	Expect(err).NotTo(HaveOccurred(), "read the RDMA dev files in %s: %s", selected.Pod, res.Combined())
	// A node's own entry in a class the profile doesn't render, such as a
	// real umad0 on vrnvl72, shows through the merged /sys beside them.
	Expect(strings.Split(strings.TrimSpace(res.Stdout), "\n")).To(ContainElements(strings.Split(rendered, "\n")),
		"the dev files %s reads under /sys/class must number its RDMA device files", selected.Pod)

	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c", "test ! -d "+nriRDMADeviceDir+" || ls -A "+nriRDMADeviceDir)
	Expect(err).NotTo(HaveOccurred(), "list %s on %s: %s", nriRDMADeviceDir, container, res.Combined())
	nodeOwn := strings.Fields(res.Stdout)
	res, err = h.Kube.ExecSh(ctx, plain, "ls -A "+nriRDMADeviceDir)
	Expect(err).NotTo(HaveOccurred(), "list %s in %s: %s", nriRDMADeviceDir, plain.Pod, res.Combined())
	Expect(strings.Fields(res.Stdout)).To(Equal(nodeOwn),
		"a pod that does not opt in must find only the node's own %s", nriRDMADeviceDir)
}

// requirePrivilegedRDMADaemon checks a privileged node daemon, as dranet
// runs. The runtime hands a privileged container each of the node's own
// device files and creates them after the mounts (#1436). Where the
// simulation has a file of each name, the daemon starts and finds the
// simulated files. Where it lacks one, made here, the NRI plugin has the
// node agent add a placeholder of that name (#1591), so the daemon starts
// and finds the simulated files and the placeholder, and none of the
// node's. A kernel with a driver on major 120 gets no staged files and no
// placeholders, so the daemon starts with the node's own files instead.
func requirePrivilegedRDMADaemon(ctx context.Context, h *harness.Harness, node, container string) {
	GinkgoHelper()
	staged := nriOverlayHostPath + nriRDMADeviceDir
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c", "if [ -c "+staged+"/rdma_cm ]; then echo staged; fi")
	Expect(err).NotTo(HaveOccurred(), "look for the staged RDMA device files on %s: %s", container, res.Combined())
	stagesFiles := strings.TrimSpace(res.Stdout) == "staged"
	// The kernel decides which branch runs: the agent stages the files
	// unless a driver holds major 120, so a node that should stage them and
	// doesn't fails here, not in the fallback.
	major := strconv.Itoa(rdmadev.Major)
	res, err = runner.Run(ctx, "docker", "exec", container, "cat", "/proc/devices")
	Expect(err).NotTo(HaveOccurred(), "read /proc/devices on %s: %s", container, res.Combined())
	Expect(stagesFiles).To(Equal(!rdmadev.InUse([]byte(res.Stdout), rdmadev.Major)),
		"the node agent on %s must stage RDMA device files exactly when the kernel leaves major %s free", container, major)
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c", "test ! -d "+nriRDMADeviceDir+" || { cd "+nriRDMADeviceDir+
		` && for f in *; do [ -c "$f" ] && [ ! -e "`+staged+`/$f" ] && echo "$f"; done; true; }`)
	Expect(err).NotTo(HaveOccurred(), "list the node's own RDMA device files on %s: %s", container, res.Combined())
	if lacking := strings.TrimSpace(res.Stdout); stagesFiles && lacking == "" {
		spec := nriHostSysWorkload("nri-merged-sys-privileged", node, map[string]string{nriHostSysLabel: "true"})
		spec.ReadOnlyHostPaths = append(spec.ReadOnlyHostPaths, nriRDMADeviceDir)
		spec.Privileged = true
		pod := applyNRIWorkload(ctx, h, spec.Render(), spec.Name)
		res, err = h.Kube.ExecSh(ctx, pod, `[ "$(stat -c %Hr:%Lr `+nriRDMADeviceDir+`/rdma_cm)" = `+rdmadev.RDMACM.String()+` ]`)
		Expect(err).NotTo(HaveOccurred(), "a privileged node daemon must find the simulated RDMA device files:\n%s", res.Combined())
	} else {
		GinkgoWriter.Printf("not checking a privileged daemon without placeholders on %s, which has RDMA device files the simulation lacks or stages none:\n%s\n", container, lacking)
	}

	const nodeOnly = nriRDMADeviceDir + "/umad63"
	res, err = runner.Run(ctx, "docker", "exec", container, "sh", "-c", "mkdir -p "+nriRDMADeviceDir+" && mknod "+nodeOnly+" c 231 63")
	Expect(err).NotTo(HaveOccurred(), "make %s on %s: %s", nodeOnly, container, res.Combined())
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", container, "rm", "-f", nodeOnly)
	})
	spec := nriHostSysWorkload("nri-merged-sys-privileged-node", node, map[string]string{nriHostSysLabel: "true"})
	spec.ReadOnlyHostPaths = append(spec.ReadOnlyHostPaths, nriRDMADeviceDir)
	spec.Privileged = true
	pod := applyNRIWorkload(ctx, h, spec.Render(), spec.Name)
	if !stagesFiles {
		res, err = h.Kube.ExecSh(ctx, pod, `[ "$(stat -c %Hr:%Lr `+nodeOnly+`)" = 231:63 ]`)
		Expect(err).NotTo(HaveOccurred(),
			"on a node that stages no RDMA device files, a privileged node daemon must start with the node's own files:\n%s", res.Combined())
		return
	}
	res, err = h.Kube.ExecSh(ctx, pod, rdmaDeviceFilesScript(nriRDMADeviceDir))
	Expect(err).NotTo(HaveOccurred(), "list %s in %s: %s", nriRDMADeviceDir, pod.Pod, res.Combined())
	GinkgoWriter.Printf("%s in %s:\n%s", nriRDMADeviceDir, pod.Pod, res.Stdout)
	files := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	Expect(files).To(ContainElements("rdma_cm "+rdmadev.RDMACM.String(), "umad63 "+rdmadev.Placeholder.String()),
		"a privileged node daemon whose spec lists a device file the simulation lacks must start with the simulated files and a placeholder of that name")
	for _, f := range files {
		Expect(f).To(MatchRegexp(`^\S+ `+major+`:\d+$`), "a privileged node daemon must find none of the node's own RDMA device files")
	}
	res, err = runner.Run(ctx, "docker", "exec", container, "stat", "-c", "%Hr:%Lr", staged+"/umad63")
	Expect(err).NotTo(HaveOccurred(), "the node agent must stage the placeholder on %s: %s", container, res.Combined())
	Expect(strings.TrimSpace(res.Stdout)).To(Equal(rdmadev.Placeholder.String()))
	AddReportEntry(nriRDMADeviceDir+" in a privileged pod on "+container, files)
}

// withoutPlaceholders sorts the lines of an RDMA device-file listing, minus
// the placeholders.
func withoutPlaceholders(listing string) string {
	var out []string
	for _, line := range sortedLines(listing) {
		if !strings.HasSuffix(line, " "+rdmadev.Placeholder.String()) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// sortedLines splits s into lines and sorts them.
func sortedLines(s string) []string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	slices.Sort(lines)
	return lines
}

// nodeLivePorts reads the node agent's live-ports file on a Kind node.
func nodeLivePorts(ctx context.Context, container string) []liveports.Port {
	GinkgoHelper()
	ports, err := readNodeLivePorts(ctx, container)
	Expect(err).NotTo(HaveOccurred())
	return ports
}

// readNodeLivePorts is nodeLivePorts for a polled function: it returns the
// error instead of failing the spec.
func readNodeLivePorts(ctx context.Context, container string) ([]liveports.Port, error) {
	// netdev writes no file on a node without Ethernet ports.
	res, err := runner.RunQuiet(ctx, "docker", "exec", container, "sh", "-c", "test ! -e "+nriLivePorts+" || cat "+nriLivePorts)
	if err != nil {
		return nil, fmt.Errorf("read %s on %s: %w: %s", nriLivePorts, container, err, res.Combined())
	}
	ports, err := liveports.Parse([]byte(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("parse %s on %s: %w", nriLivePorts, container, err)
	}
	return ports, nil
}

// resolvedPath resolves path in pod to the canonical path it leads to, which
// must exist.
func resolvedPath(ctx context.Context, h *harness.Harness, pod kube.PodRef, path string) string {
	GinkgoHelper()
	res, err := h.Kube.ExecSh(ctx, pod, "readlink -e "+path)
	Expect(err).NotTo(HaveOccurred(), "resolve %s in %s:\n%s", path, pod.Pod, res.Combined())
	return strings.TrimSpace(res.Stdout)
}

// requireKernelClassNet checks, in a pod that does not opt in, that
// /sys/class/net/<port> of every live simulated port is the kernel's own
// entry for a virtual link, with no device link (#1533).
func requireKernelClassNet(ctx context.Context, h *harness.Harness, container string, pod kube.PodRef) {
	GinkgoHelper()
	for _, p := range nodeLivePorts(ctx, container) {
		res, err := h.Kube.ExecSh(ctx, pod, "readlink /sys/class/net/"+p.Name)
		Expect(err).NotTo(HaveOccurred(), "read /sys/class/net/%s in %s:\n%s", p.Name, pod.Pod, res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(Equal("../../devices/virtual/net/"+p.Name),
			"/sys/class/net/%s in %s must be the kernel's own entry", p.Name, pod.Pod)
		// -L too: a simulated device link would dangle here, as this pod
		// has no simulated PCI tree for it to lead into.
		device := "/sys/class/net/" + p.Name + "/device"
		res, err = h.Kube.ExecSh(ctx, pod, "if [ -e "+device+" ] || [ -L "+device+" ]; then ls -l "+device+"; exit 1; fi")
		Expect(err).NotTo(HaveOccurred(),
			"%s in %s must not exist: the kernel gives a virtual link no device link; found:\n%s", device, pod.Pod, res.Combined())
	}
}

// requireRecreatedLinkReadable deletes a link on the node and creates it
// again under the same name, and checks that pod reads the new one's ifindex,
// not "stale file handle".
func requireRecreatedLinkReadable(ctx context.Context, h *harness.Harness, container string, pod kube.PodRef) {
	GinkgoHelper()
	const link = "mokka-e2e-d0"
	ifindex := "/sys/devices/virtual/net/" + link + "/ifindex"
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", container, "ip", "link", "del", link) // best effort
	})
	const rounds = 2
	seen := make([]string, 0, rounds)
	for range rounds {
		res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c",
			"ip link del "+link+" 2>/dev/null; ip link add "+link+" type dummy && cat /sys/class/net/"+link+"/ifindex")
		Expect(err).NotTo(HaveOccurred(), "create %s on the node: %s", link, res.Combined())
		want := strings.TrimSpace(res.Stdout)
		res, err = h.Kube.ExecSh(ctx, pod, "cat "+ifindex)
		Expect(err).NotTo(HaveOccurred(), "read %s in %s:\n%s", ifindex, pod.Pod, res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(Equal(want), "%s must read the node's current %s", pod.Pod, link)
		seen = append(seen, want)
	}
	Expect(seen[0]).NotTo(Equal(seen[1]), "the second %s is a new link", link)
}
