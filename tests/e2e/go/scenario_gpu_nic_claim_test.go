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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assets"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/cluster"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/diagnostics"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
)

const (
	// dranet is installed unchanged from its released chart. Keep it pinned
	// so upstream changes are tested deliberately.
	dranetChart     = "oci://registry.k8s.io/networking/charts/dranet"
	dranetVersion   = "v1.5.0"
	dranetRelease   = "dranet"
	dranetNamespace = "dranet"
	// dranetDaemonSet is the chart's DaemonSet, named after the release.
	dranetDaemonSet = dranetRelease
	// dranetDeviceClass selects every dranet device. The chart ships no
	// DeviceClass; this is the one dranet's own examples create.
	dranetDeviceClass = "dranet"

	// gpuNICNamespace holds the claim templates and their pods.
	gpuNICNamespace = "default"

	// netdevComponent is the node agent's /readyz component for the
	// simulated Ethernet ports.
	netdevComponent = "netdev"

	// renderedClassDir is the node agent's rendered /sys/class on the node.
	renderedClassDir = nriOverlayHostPath + "/sys/class"

	// unsatisfiableSettle is how long the pcieRoot claim's pod must stay
	// pending once the scheduler has given up on it.
	unsatisfiableSettle = 15 * time.Second
)

// dranetDeviceClassManifest is the DeviceClass the claims' NIC requests name.
var dranetDeviceClassManifest = []byte(`apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: ` + dranetDeviceClass + `
spec:
  selectors:
    - cel:
        expression: device.driver == "` + dranetDriver + `"
`)

// gpuDevicePattern matches the GPU device nodes a container gets, not
// nvidiactl or nvidia-uvm.
var gpuDevicePattern = regexp.MustCompile(`^nvidia[0-9]+$`)

// One DRA claim takes a GPU from the NVIDIA GPU DRA driver and a NIC from
// dranet, installed unchanged from its released chart, and constrains both to
// one NUMA node with matchAttribute resource.kubernetes.io/numaNode. On the
// captured GB300 and VR trays no GPU shares a PCIe root with a NIC: the real
// pairing goes through Data Direct functions that no DRA driver publishes, so
// NUMA is what a released driver can express there, and the same claim on
// resource.kubernetes.io/pcieRoot stays pending (#1449).
//
// The cluster runs the profile under test with the GPU DRA driver, as
// `tilt ci -- --dra` rolls it out. BeforeAll installs dranet in its own
// namespace with the merged /sys, and a DeviceClass for it. Each leg then runs
// the profile's NICs one way: InfiniBand, where the pod gets the HCA's device
// files, and Ethernet, where dranet moves the port into the pod. A leg the
// profile's NIC profiles can't run is skipped and says so. The NIC request is
// limited to the PCI addresses Mokka renders for that leg, so a node with its
// own NIC, as GitHub's hosted runners have, never hands a pod that one.
// Cleanup removes dranet and its DeviceClass, and puts the release's NIC
// configuration back.
//
// The legs share one Ordered container, so a leg whose BeforeAll fails skips
// the legs after it.
var _ = Describe("GPU and nearest NIC in one DRA claim", Label("gpu-nic"), Ordered, ContinueOnFailure, func() {
	var (
		h       *harness.Harness
		profile string
		node    cluster.Node
		// values are the nvml-mock release's user values as the scenario
		// found them, which each leg starts from and the cleanup restores.
		values []byte
	)

	BeforeAll(func(ctx SpecContext) {
		h = setupCluster(ctx, "gpu-nic")
		if !config.NodeNetworkSurfaces() {
			Skip("E2E_NODE_NETWORK_SURFACES is off, so nodes render no NIC to claim")
		}
		profiles := config.SelectedProfileNames()
		Expect(profiles).To(HaveLen(1), "the scenario checks the profile the cluster runs; set E2E_PROFILES to it")
		profile = profiles[0]
		if _, ok := gpuNICLegValues[profile]; !ok {
			Skip(fmt.Sprintf("profile %s has no NIC slots; run gb300 or vrnvl72", profile))
		}
		assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
		// The GPU DRA driver comes with the cluster (tilt ci -- --dra).
		waitDRAPodsReady(ctx, h)
		node = gpuNICNode(ctx, h)
		AddReportEntry("node", fmt.Sprintf("%s (%s)", node.Name, profile))

		var err error
		values, err = h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
		Expect(err).NotTo(HaveOccurred(), "read the values of the nvml-mock release")
		DeferCleanup(func(ctx SpecContext) {
			setNICValues(ctx, h, values, nil)
		})

		// Registered first, so an install that fails after Helm made the
		// release still takes it away. Runs before the restore above: dranet
		// holds the /sys of the last leg, so it goes rather than serve a
		// stale one.
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Helm.Uninstall(ctx, dranetRelease, dranetNamespace)).To(Succeed(), "uninstall dranet")
		})
		installDranet(ctx, h)
		Expect(h.Kube.Apply(ctx, dranetDeviceClassManifest)).To(Succeed(), "apply the %s DeviceClass", dranetDeviceClass)
		DeferCleanup(func(ctx SpecContext) {
			Expect(h.Kube.Delete(ctx, dranetDeviceClassManifest)).To(Succeed(), "delete the %s DeviceClass", dranetDeviceClass)
		})
	})

	// Per spec, before any cleanup: the leg's slices, claims and dranet are
	// still there to save.
	AfterEach(func(ctx SpecContext) { collectGPUNICOnFailure(ctx, h) })

	for _, leg := range gpuNICLegs {
		Context("with NICs on "+leg.Name, Label("gpu-nic-"+leg.Name), Ordered, func() {
			var (
				addrs []string
				gpus  []kube.DRADevice
				nics  []kube.DRADevice
				pin   int64

				// allocated is set once the NUMA claim got its devices, and
				// claimed once its pod passed every check.
				allocated bool
				claimed   *gpuNICAllocation
			)

			claimFor := func(suffix, constraint string) gpuNICClaim {
				return gpuNICClaim{
					Name: "gpu-nic-" + leg.Name + suffix, Namespace: gpuNICNamespace, Node: node.Name,
					Constraint: constraint, GPUNUMA: pin, NICAddresses: addrs,
					GPUClass: draGPUDriver, NICClass: dranetDeviceClass,
				}
			}

			BeforeAll(func(ctx SpecContext) {
				legValues, ok := gpuNICLegValues[profile][leg.Name]
				if !ok {
					Skip(fmt.Sprintf("profile %s's NIC profiles declare no configuration whose ports run %s", profile, leg.Technology))
				}
				By("running " + profile + "'s NICs on " + leg.Name)
				setNICValues(ctx, h, values, &legValues)
				waitOnNode(ctx, node.Container, nriSysLayerReady, "the node agent never served the merged /sys")
				// dranet's container gets the merged /sys, and the RDMA device
				// files, as it is created: after any Mokka rollout it must be
				// created again.
				rolloutRestart(ctx, h, dranetNamespace, dranetDaemonSet)

				// Not renderedNICs: it pins the function count of the default
				// configuration, and gb300's Ethernet one renders more.
				rendered, err := source.ResolveNICs(deployedDocument(ctx, h), "e2e")
				Expect(err).NotTo(HaveOccurred(), "resolve the deployed NIC declaration")
				addrs = simulatedNICAddresses(rendered, leg.Technology, movedDomains(ctx, node.Container))
				Expect(addrs).NotTo(BeEmpty(), "profile %s renders no NIC function whose RDMA device runs %s", profile, leg.Technology)
				AddReportEntry("claimable NIC functions", addrs)

				// dranet publishes each simulated function with its NUMA node
				// and pcieRoot, and on Ethernet its port's name and MAC; the GPU
				// driver reads PCI topology through its own /sys.
				Eventually(func(g Gomega) {
					devs := readSliceDevices(ctx, h)
					nics = claimableNICs(devs, node.Name, addrs)
					gpus = devicesOn(devs, draGPUDriver, node.Name)
					g.Expect(nics).To(HaveLen(len(addrs)), "dranet devices of %s at %v: %v", node.Name, addrs, describeAll(nics))
					g.Expect(gpus).NotTo(BeEmpty(), "no %s device on %s", draGPUDriver, node.Name)
					g.Expect(missingTopology(nics)).To(BeEmpty(), "NICs without NUMA node or pcieRoot")
					g.Expect(missingTopology(gpus)).To(BeEmpty(), "GPUs without NUMA node or pcieRoot")
					if leg.Name != "ib" {
						for _, n := range nics {
							g.Expect(n.StringAttribute(dranetDriver+"/ifName")).NotTo(BeEmpty(), "%s publishes no port", n.Name)
						}
					}
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).Should(Succeed())
				AddReportEntry("GPUs", describeAll(gpus))
				AddReportEntry("NICs", describeAll(nics))

				pin, err = gpuNUMAPin(gpus, nics)
				Expect(err).NotTo(HaveOccurred(), "pick the GPU's NUMA node")
				AddReportEntry("GPU request pinned to NUMA node", pin)
				// The release spec deletes the NUMA claim's pod; this covers a
				// run that stops before it, so the next leg starts clean.
				DeferCleanup(func(ctx SpecContext) {
					for _, c := range []gpuNICClaim{claimFor("", numaNodeAttribute), claimFor("-pcieroot", pcieRootAttribute)} {
						Expect(h.Kube.Delete(ctx, c.Manifest())).To(Succeed(), "delete %s", c.Name)
					}
				})
			})

			It("gives one pod a GPU and only a NIC on that GPU's NUMA node", Label("gpu-nic-numa"), func(ctx SpecContext) {
				claim := claimFor("", numaNodeAttribute)
				ref := runGPUNICPod(ctx, h, claim)
				a := allocationOf(ctx, h, ref, gpus, nics)
				allocated = true
				AddReportEntry("allocation", fmt.Sprintf("%s ; %s", describeDevice(a.GPU), describeDevice(a.NIC)))

				// Both are there: BeforeAll's missingTopology check passed.
				gpuNUMA, _ := numaNode(a.GPU)
				nicNUMA, _ := numaNode(a.NIC)
				Expect(nicNUMA).To(Equal(gpuNUMA), "the NIC %s is on another NUMA node than the GPU %s", describeDevice(a.NIC), describeDevice(a.GPU))
				Expect(gpuNUMA).To(Equal(pin), "the GPU request selects NUMA node %d", pin)

				requireOneGPU(ctx, h, ref, a.GPU)
				requireNVIDIASMIShows(ctx, h, ref, a.GPU)
				requireRDMAFilesOf(ctx, h, ref, node.Container, a.NIC.StringAttribute(dranetDriver+"/rdmaDevice"), leg.Technology)
				if leg.Name != "ib" {
					requirePortInPod(ctx, h, ref, node, a.NIC, nics)
				}
				claimed = &a
			})

			It("leaves the same claim matched on pcieRoot pending", Label("gpu-nic-pcieroot"), func(ctx SpecContext) {
				if !allocated {
					Skip("the NUMA claim got no devices, so a pending pcieRoot claim would prove nothing")
				}
				Expect(sharedPCIeRoots(gpus, nics)).To(BeEmpty(),
					"a GPU and a NIC share a pcieRoot, so a pending claim would prove nothing")
				claim := claimFor("-pcieroot", pcieRootAttribute)
				manifest := claim.Manifest()
				Expect(h.Kube.Delete(ctx, manifest)).To(Succeed(), "delete an earlier %s", claim.Name)
				DeferCleanup(func(ctx SpecContext) {
					Expect(h.Kube.Delete(ctx, manifest)).To(Succeed(), "delete %s", claim.Name)
				})
				Expect(h.Kube.Apply(ctx, manifest)).To(Succeed(), "apply %s", claim.Name)
				ref := kube.PodRef{Namespace: claim.Namespace, Pod: claim.Name}
				collectPodOnFailure(h, "gpu-nic", ref)

				var msg string
				Eventually(func() (string, error) {
					var err error
					msg, err = failedScheduling(ctx, h, ref)
					return msg, err
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(ContainSubstring("cannot allocate all claims"), "the scheduler's reason for %s", claim.Name)
				AddReportEntry("pcieRoot claim", msg)
				Consistently(func() (string, error) {
					return h.Kube.PodPhase(ctx, ref.Namespace, ref.Pod)
				}).WithContext(ctx).WithTimeout(unsatisfiableSettle).WithPolling(config.PollInterval()).
					Should(Equal("Pending"), "%s must not start", claim.Name)
				Expect(podClaim(ctx, h, ref).Allocated).To(BeFalse(), "the pcieRoot claim of %s was allocated", claim.Name)
			})

			It("gives the NIC back to the node when the pod goes", Label("gpu-nic-release"), func(ctx SpecContext) {
				if claimed == nil {
					Skip("needs the pod of the NUMA claim, which did not run")
				}
				claim := claimFor("", numaNodeAttribute)
				ref := kube.PodRef{Namespace: claim.Namespace, Pod: claim.Name}
				Expect(h.Kube.Delete(ctx, claim.Manifest())).To(Succeed(), "delete %s", claim.Name)
				Eventually(func() (string, error) {
					return h.Kube.KubectlCombined(ctx, "get", "resourceclaims.resource.k8s.io", "-n", ref.Namespace,
						claimed.Claim, "--ignore-not-found", "-o", "name")
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(BeEmpty(), "the ResourceClaim %s outlived its pod", claimed.Claim)
				if leg.Name == "ib" {
					return
				}
				ifName := claimed.NIC.StringAttribute(dranetDriver + "/ifName")
				mac := claimed.NIC.StringAttribute(dranetDriver + "/mac")
				Eventually(func() (string, error) {
					return nodePortMAC(ctx, node.Container, ifName)
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(Equal(mac), "%s on %s after the pod went", ifName, node.Name)
				Eventually(func() (int, error) {
					return netdevPortsAway(ctx, h, node.Name)
				}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
					Should(BeZero(), "ports the node agent on %s reports in another network namespace", node.Name)
			})
		})
	}
})

// gpuNICAllocation is what the NUMA claim got.
type gpuNICAllocation struct {
	// Claim is the ResourceClaim generated for the pod.
	Claim    string
	GPU, NIC kube.DRADevice
}

// installDranet installs dranet's pinned chart into its own namespace with the
// merged /sys, and waits for its DaemonSet.
func installDranet(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	values := filepath.Join(GinkgoT().TempDir(), "dranet.values.yaml")
	Expect(os.WriteFile(values, assets.DranetValues, 0o600)).To(Succeed())
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            dranetRelease,
		Chart:           dranetChart,
		Version:         dranetVersion,
		Namespace:       dranetNamespace,
		CreateNamespace: true,
		ValuesFiles:     []string{values},
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install dranet %s", dranetVersion)
	assertions.WaitDaemonSetReady(ctx, h.Kube, dranetNamespace, dranetDaemonSet, config.ReadyTimeout(), config.PollInterval())
}

// setNICValues upgrades the nvml-mock release to orig, its user values as
// the scenario found them, with leg's NIC values over them (none for nil),
// and waits for the rollout. The upgrade resets the release's values rather
// than reusing them, so nothing a leg set outlives it. Helm leaves the
// DaemonSet alone when the values don't change it.
func setNICValues(ctx context.Context, h *harness.Harness, orig []byte, leg *nicValues) {
	GinkgoHelper()
	data, err := releaseValuesFor(orig, leg)
	Expect(err).NotTo(HaveOccurred(), "build the values of nvml-mock")
	setReleaseValues(ctx, h, data)
}

// setReleaseValues upgrades the nvml-mock release to exactly data, its user
// values as JSON, resetting what it held before, and waits for the rollout.
func setReleaseValues(ctx context.Context, h *harness.Harness, data []byte) {
	GinkgoHelper()
	// Not GinkgoT().TempDir(): this also runs as a cleanup, which can't
	// register one.
	dir, err := os.MkdirTemp("", "gpu-nic-")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = os.RemoveAll(dir) }()
	values := filepath.Join(dir, "nvml-mock.values.json")
	Expect(os.WriteFile(values, data, 0o600)).To(Succeed())
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ResetValues: true,
		ValuesFiles: []string{values},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "set the values of nvml-mock: %s", data)
	got, err := h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
	Expect(err).NotTo(HaveOccurred(), "read the values of the nvml-mock release")
	same, err := sameValues(got, data)
	Expect(err).NotTo(HaveOccurred(), "compare the values of the nvml-mock release")
	Expect(same).To(BeTrue(), "the values of nvml-mock after the upgrade, which must keep nothing an earlier step set:\n%s\nwant:\n%s", got, data)
	assertions.WaitDaemonSetReady(ctx, h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
}

// gpuNICNode is the first Kind worker the nvml-mock release runs on.
func gpuNICNode(ctx context.Context, h *harness.Harness) cluster.Node {
	GinkgoHelper()
	workers, err := h.Cluster.Workers(ctx)
	Expect(err).NotTo(HaveOccurred(), "list Kind worker nodes")
	nodes, err := daemonSetPodNodes(ctx, h, nvmlMockNamespace, "nvml-mock")
	Expect(err).NotTo(HaveOccurred())
	for _, w := range workers {
		if slices.Contains(nodes, w.Name) {
			return w
		}
	}
	Fail(fmt.Sprintf("no nvml-mock pod on a Kind worker (pods on %v)", nodes))
	return cluster.Node{}
}

// movedDomains reads the PCI domains the node agent on a Kind node moved; none
// when it moved none.
func movedDomains(ctx context.Context, container string) pcidomain.Map {
	GinkgoHelper()
	res, err := runner.RunQuiet(ctx, "docker", "exec", container, "sh", "-c", "test ! -e "+recordPath+" || cat "+recordPath)
	Expect(err).NotTo(HaveOccurred(), "read %s on %s: %s", recordPath, container, res.Combined())
	var record pcidomain.Record
	Expect(yaml.Unmarshal([]byte(res.Stdout), &record)).To(Succeed(), res.Stdout)
	if len(record.Remaps) > 0 {
		AddReportEntry("PCI domains moved on "+container, record.Remaps)
	}
	return pcidomain.MapOf(agent.PCIDomainState{Remaps: record.Remaps})
}

func readSliceDevices(ctx context.Context, h *harness.Harness) []kube.DRADevice {
	GinkgoHelper()
	devs, err := h.Kube.ResourceSliceDevices(ctx)
	Expect(err).NotTo(HaveOccurred(), "list the ResourceSlices")
	return devs
}

func describeAll(devs []kube.DRADevice) []string {
	out := make([]string, 0, len(devs))
	for _, d := range devs {
		out = append(out, describeDevice(d))
	}
	return out
}

// runGPUNICPod applies the claim's template and pod, after deleting any an
// earlier run left, and waits for the pod to run. The pod stays until its
// context ends.
func runGPUNICPod(ctx context.Context, h *harness.Harness, claim gpuNICClaim) kube.PodRef {
	GinkgoHelper()
	manifest := claim.Manifest()
	Expect(h.Kube.Delete(ctx, manifest)).To(Succeed(), "delete an earlier %s", claim.Name)
	Expect(h.Kube.Apply(ctx, manifest)).To(Succeed(), "apply %s", claim.Name)
	ref := kube.PodRef{Namespace: claim.Namespace, Pod: claim.Name}
	collectPodOnFailure(h, "gpu-nic", ref) //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx

	Eventually(func() (string, error) {
		return h.Kube.PodPhase(ctx, ref.Namespace, ref.Pod)
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Equal("Running"), func() string {
			// Best effort: they only add detail to the failure.
			reason, _ := failedScheduling(ctx, h, ref)
			describe, _ := h.Kube.DescribePod(ctx, ref.Namespace, ref.Pod)
			return fmt.Sprintf("%s did not start; the scheduler says: %s\nclaim: GPU on NUMA node %d, NIC at %v, both matching %s\n%s",
				ref.Pod, strings.TrimSpace(reason), claim.GPUNUMA, claim.NICAddresses, claim.Constraint, describe)
		})
	return ref
}

// failedScheduling returns the messages of the pod's FailedScheduling events,
// one per line. An empty result doesn't mean the pod schedules: the scheduler
// may not have tried it yet, so a caller polls for a message, never for none.
func failedScheduling(ctx context.Context, h *harness.Harness, ref kube.PodRef) (string, error) {
	return h.Kube.KubectlCombined(ctx, "get", "events", "-n", ref.Namespace,
		"--field-selector", "involvedObject.kind=Pod,involvedObject.name="+ref.Pod+",reason=FailedScheduling",
		"-o", `jsonpath={range .items[*]}{.message}{"\n"}{end}`)
}

// podClaim is the pod's only ResourceClaim, once it has been generated.
func podClaim(ctx context.Context, h *harness.Harness, ref kube.PodRef) kube.DRAClaim {
	GinkgoHelper()
	var claims []kube.DRAClaim
	Eventually(func() error {
		var err error
		claims, err = h.Kube.DRAPodClaims(ctx, ref)
		return err
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Succeed(), "the ResourceClaim of %s", ref.Pod)
	Expect(claims).To(HaveLen(1), "ResourceClaims of %s", ref.Pod)
	return claims[0]
}

// allocationOf reads the pod's claim and checks it holds one GPU and one of
// the claimable NICs.
func allocationOf(ctx context.Context, h *harness.Harness, ref kube.PodRef, gpus, nics []kube.DRADevice) gpuNICAllocation {
	GinkgoHelper()
	c := podClaim(ctx, h, ref)
	Expect(c.Allocated).To(BeTrue(), "the ResourceClaim %s of running pod %s is not allocated", c.Name, ref.Pod)
	byRequest := map[string][]kube.DRAAllocatedDevice{}
	for _, d := range c.Devices {
		byRequest[d.Request] = append(byRequest[d.Request], d)
	}
	Expect(byRequest["gpu"]).To(HaveLen(1), "GPUs allocated to %s", c.Name)
	Expect(byRequest["nic"]).To(HaveLen(1), "NICs allocated to %s", c.Name)
	gpu, ok := allocatedFrom(gpus, byRequest["gpu"][0])
	Expect(ok).To(BeTrue(), "%s got %v, not a GPU of the node", c.Name, byRequest["gpu"][0])
	nic, ok := allocatedFrom(nics, byRequest["nic"][0])
	Expect(ok).To(BeTrue(), "%s got %v, not one of Mokka's NICs", c.Name, byRequest["nic"][0])
	return gpuNICAllocation{Claim: c.Name, GPU: gpu, NIC: nic}
}

// requireOneGPU checks the pod has one GPU device node. Not which one: the
// pinned GPU DRA driver publishes no minor number to compare with.
func requireOneGPU(ctx context.Context, h *harness.Harness, ref kube.PodRef, gpu kube.DRADevice) {
	GinkgoHelper()
	res, err := h.Kube.ExecSh(ctx, ref, "ls /dev")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	var got []string
	for _, f := range strings.Fields(res.Stdout) {
		if gpuDevicePattern.MatchString(f) {
			got = append(got, f)
		}
	}
	Expect(got).To(HaveLen(1), "GPU device nodes in %s, allocated %s", ref.Pod, describeDevice(gpu))
	AddReportEntry("GPU device nodes in "+ref.Pod, got)
}

// requireNVIDIASMIShows checks nvidia-smi -L in the pod lists the claimed GPU
// and no other. It fails when NRI left the container unmodified: the GPU
// driver's CDI spec still mounts the mock library and nvidia-smi, which then
// list the library's built-in GPUs, not the node's.
func requireNVIDIASMIShows(ctx context.Context, h *harness.Harness, ref kube.PodRef, gpu kube.DRADevice) {
	GinkgoHelper()
	uuid := gpu.StringAttribute(draGPUDriver + "/uuid")
	Expect(uuid).NotTo(BeEmpty(), "%s publishes no uuid", describeDevice(gpu))
	res, err := h.Kube.ExecSh(ctx, ref, "nvidia-smi -L")
	Expect(err).NotTo(HaveOccurred(), "nvidia-smi -L in %s: %s", ref.Pod, res.Combined())
	listed := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	Expect(listed).To(HaveLen(1), "nvidia-smi -L in %s, which claimed %s", ref.Pod, describeDevice(gpu))
	Expect(listed[0]).To(HaveSuffix("(UUID: "+uuid+")"), "nvidia-smi -L in %s, which claimed %s", ref.Pod, describeDevice(gpu))
	AddReportEntry("nvidia-smi -L in "+ref.Pod, listed[0])
}

// requireRDMAFilesOf checks the pod's /dev/infiniband holds the device files
// of the RDMA device ibdev and rdma_cm, numbered as the node renders them,
// and nothing else.
func requireRDMAFilesOf(ctx context.Context, h *harness.Harness, ref kube.PodRef, container, ibdev string, technology v1alpha1.NICTechnology) {
	GinkgoHelper()
	Expect(ibdev).NotTo(BeEmpty(), "the claimed NIC publishes no rdmaDevice")
	res, err := runner.Run(ctx, "docker", "exec", container, "sh", "-c", rdmaFilesScript(renderedClassDir, ibdev))
	Expect(err).NotTo(HaveOccurred(), "read the rendered dev files of %s on %s: %s", ibdev, container, res.Combined())
	rendered := strings.TrimSpace(res.Stdout)
	// Without this, a renderer that lost the device's ibdev files would leave
	// rdma_cm alone on both sides, and the check would pass.
	major := strconv.Itoa(rdmadev.Major)
	Expect(rendered).To(MatchRegexp(`(?m)^uverbs\d+ `+major+`:\d+$`), "%s on %s renders no uverbs entry", ibdev, container)
	// A RoCE port has no subnet-management interface, and an InfiniBand port
	// with planes has none of its own; both profiles' InfiniBand ports have
	// planes, so no leg renders an issm.
	Expect(rendered).NotTo(MatchRegexp(`(?m)^issm\d+ `), "%s on %s renders an issm entry", ibdev, container)
	if technology == v1alpha1.NICTechnologyIB {
		// The node runs the leg's configuration and RDMA software, not the
		// Ethernet one at the same addresses.
		res, err := runner.Run(ctx, "docker", "exec", container, "cat", renderedClassDir+"/infiniband/"+ibdev+"/ports/1/link_layer")
		Expect(err).NotTo(HaveOccurred(), "read the link layer of %s on %s: %s", ibdev, container, res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(Equal("InfiniBand"), "link layer of %s on %s", ibdev, container)
		Expect(rendered).To(MatchRegexp(`(?m)^umad\d+ `+major+`:\d+$`), "%s on %s renders no umad entry", ibdev, container)
	}
	for _, line := range strings.Split(rendered, "\n") {
		Expect(line).To(MatchRegexp(`^(uverbs|umad)\d+ `+major+`:\d+$`), "rendered RDMA entry of %s on %s", ibdev, container)
	}
	want := sortedLines(rendered + "\nrdma_cm " + rdmadev.RDMACM.String())

	res, err = h.Kube.ExecSh(ctx, ref, "test -d "+nriRDMADeviceDir+" && "+rdmaDeviceFilesScript(nriRDMADeviceDir))
	Expect(err).NotTo(HaveOccurred(), "list %s in %s: %s", nriRDMADeviceDir, ref.Pod, res.Combined())
	got := sortedLines(res.Stdout)
	Expect(got).To(Equal(want), "%s in %s must hold %s's device files and rdma_cm only", nriRDMADeviceDir, ref.Pod, ibdev)
	AddReportEntry(nriRDMADeviceDir+" in "+ref.Pod, got)
}

// requirePortInPod checks dranet moved the claimed NIC's port, and only it,
// into the pod, with its MAC, and that the node lost it and its node agent
// reports it away.
func requirePortInPod(ctx context.Context, h *harness.Harness, ref kube.PodRef, node cluster.Node, nic kube.DRADevice, nics []kube.DRADevice) {
	GinkgoHelper()
	ifName, mac := nic.StringAttribute(dranetDriver+"/ifName"), nic.StringAttribute(dranetDriver+"/mac")
	Expect(ifName).NotTo(BeEmpty(), "%s publishes no port", nic.Name)

	res, err := h.Kube.ExecSh(ctx, ref, "ls /sys/class/net")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	var simulated []string
	for _, n := range nics {
		if p := n.StringAttribute(dranetDriver + "/ifName"); p != "" && slices.Contains(strings.Fields(res.Stdout), p) {
			simulated = append(simulated, p)
		}
	}
	Expect(simulated).To(Equal([]string{ifName}), "simulated ports in %s, which claimed %s", ref.Pod, describeDevice(nic))
	res, err = h.Kube.ExecSh(ctx, ref, "cat /sys/class/net/"+ifName+"/address")
	Expect(err).NotTo(HaveOccurred(), res.Combined())
	Expect(strings.TrimSpace(res.Stdout)).To(Equal(mac), "MAC of %s in %s", ifName, ref.Pod)
	AddReportEntry("port in "+ref.Pod, ifName+" "+mac)

	_, err = nodePortMAC(ctx, node.Container, ifName)
	Expect(err).To(HaveOccurred(), "%s is still on %s while %s holds it", ifName, node.Name, ref.Pod)
	Eventually(func() (int, error) {
		return netdevPortsAway(ctx, h, node.Name)
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Equal(1), "ports the node agent on %s reports in another network namespace", node.Name)
}

// nodePortMAC reads the MAC of a port in the Kind node's network namespace;
// an error when the node has no such port.
func nodePortMAC(ctx context.Context, container, ifName string) (string, error) {
	res, err := runner.RunQuiet(ctx, "docker", "exec", container, "cat", "/sys/class/net/"+ifName+"/address")
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Combined()))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// netdevPortsAway is how many ports the node agent on node reports in another
// network namespace.
func netdevPortsAway(ctx context.Context, h *harness.Harness, node string) (int, error) {
	pod, err := h.Kube.RunningPodOnNode(ctx, nvmlMockNamespace, nvmlMockSelector, node)
	if err != nil {
		return 0, err
	}
	r, err := nodeAgentReadyz(ctx, h, pod)
	if err != nil {
		return 0, err
	}
	raw, ok := r.Components[netdevComponent]
	if !ok {
		return 0, fmt.Errorf("/readyz on %s lists no %s component", pod, netdevComponent)
	}
	var c componentProbe
	if err := json.Unmarshal(raw, &c); err != nil {
		return 0, err
	}
	n, ok := portsAway(c.Reason)
	if !ok || !c.OK {
		return 0, fmt.Errorf("%s on %s: ok=%t, %q", netdevComponent, pod, c.OK, c.Reason)
	}
	return n, nil
}

// collectGPUNICOnFailure saves what dranet and the GPU driver published and
// what the claims got.
func collectGPUNICOnFailure(ctx context.Context, h *harness.Harness) {
	if !CurrentSpecReport().Failed() || h == nil || h.Kube == nil {
		return
	}
	c := diagnostics.New(config.ArtifactsDir(), h.Kube, h.Cluster, "gpu-nic")
	c.Kubectl(ctx, "resourceslices.yaml", "get", "resourceslices", "-o", "yaml")
	c.Kubectl(ctx, "resourceclaims.yaml", "get", "resourceclaims", "-A", "-o", "yaml")
	c.Kubectl(ctx, "dranet-pods.txt", "get", "pods", "-n", dranetNamespace, "-o", "wide")
	c.Kubectl(ctx, "dranet-logs.txt", "logs", "-n", dranetNamespace, "-l", "app.kubernetes.io/name=dranet", "--tail=200")
	c.Kubectl(ctx, "dra-pods.txt", "get", "pods", "-n", draNamespace, "-o", "wide")
	// The node agent and NRI plugin say whether a claimed pod was left
	// unmodified, and how long the agent held the staging lock around it.
	c.Kubectl(ctx, "nvml-mock-logs.txt", "logs", "-n", nvmlMockNamespace, "-l", nvmlMockSelector,
		"--all-containers", "--prefix", "--timestamps", "--tail=1500")
}
