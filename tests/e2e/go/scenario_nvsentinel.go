//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/cluster"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/nvsentinel"
)

// The NVSentinel stack the scenarios labelled nvsentinel share: NVSentinel's
// released chart with its NIC health monitor on, node_exporter, and
// cert-manager, which NVSentinel's MongoDB needs for TLS. Every chart comes
// from tests/e2e/nvsentinel.lock.json. The stack stays installed after a
// run, so a re-run and the other nvsentinel scenarios reuse it.
const (
	nvsentinelNamespace   = "nvsentinel"
	nvsentinelRelease     = "nvsentinel"
	nodeExporterNamespace = "monitoring"
	nodeExporterRelease   = "node-exporter"
	certManagerNamespace  = "cert-manager"
	certManagerRelease    = "cert-manager"

	// The app.kubernetes.io/name of the node daemons that read the node's
	// /sys: NVSentinel's NIC monitor and metadata collector, and
	// node_exporter. Mokka's pod selector names them, so they read the
	// merged /sys with the simulated NICs.
	nicMonitorName        = "nic-health-monitor"
	metadataCollectorName = "nvidia-metadata-collector"
	nodeExporterName      = "prometheus-node-exporter"

	// nodeExporterPort is where node_exporter serves its metrics.
	nodeExporterPort = 9100

	// nvsentinelProfileAnnotation, on NVSentinel's namespace, is the Mokka
	// profile its node daemons last started on.
	nvsentinelProfileAnnotation = "mokka.nvidia.com/e2e-profile"

	// nvsentinelSetupTimeout covers MongoDB's start through the Percona
	// operator and cert-manager, the slowest part of a cold install.
	nvsentinelSetupTimeout = 15 * time.Minute
)

// nvsentinelOverlay is what the e2e adds to the guide's NVSentinel values:
// the guide's GPU health monitor reads the GPU Operator's DCGM, which the e2e
// cluster doesn't run.
const nvsentinelOverlay = `global:
  gpuHealthMonitor:
    enabled: false
  dcgm:
    enabled: false
`

// nvidiaRuntimeClass is the RuntimeClass NVSentinel's metadata collector
// asks for. On a real cluster the GPU Operator creates it; Mokka doesn't
// create what an operator owns, so the e2e does, as the guide tells users
// without the GPU Operator to.
const nvidiaRuntimeClass = `apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: nvidia
handler: nvidia
`

// gpuPresentLabel is the label GFD puts on GPU nodes. NVSentinel's labeler
// marks the nodes carrying it for its node daemons; without GFD the e2e sets
// it.
const gpuPresentLabel = "nvidia.com/gpu.present"

// nvsentinelEnv is the installed stack and the node the faults go to.
type nvsentinelEnv struct {
	h       *harness.Harness
	profile string
	// node is the simulated node faults are injected on; mock is the
	// nvml-mock pod on it, where nvml-mock-ctl runs.
	node cluster.Node
	mock kube.PodRef
}

// setupNVSentinel installs, or reuses, the NVSentinel stack on the cluster
// and returns once its node daemons run on the profile under test. It
// fails unless exactly one profile is selected and it is the one the
// nvml-mock release runs.
func setupNVSentinel(ctx context.Context, diagSub string) *nvsentinelEnv {
	GinkgoHelper()
	profiles := config.SelectedProfileNames()
	Expect(profiles).To(HaveLen(1), "the NVSentinel scenarios run one profile; set E2E_PROFILES")
	profileName := profiles[0]
	lock, err := nvsentinel.LoadLock(filepath.Join(repoRoot(), "tests", "e2e", "nvsentinel.lock.json"))
	Expect(err).NotTo(HaveOccurred())

	h := setupCluster(ctx, diagSub)
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct
		if CurrentSpecReport().Failed() {
			printNVSentinelState(ctx, h)
		}
	})
	Expect(deployedProfile(ctx, h)).To(Equal(profileName),
		"E2E_PROFILES names %s, but the nvml-mock release runs another profile", profileName)

	reinstalledMokka := selectSysReaders(ctx, h)
	installNVSentinelPrerequisites(ctx, h, lock)
	installedBefore := releaseExists(ctx, h, nvsentinelRelease, nvsentinelNamespace)
	installNVSentinel(ctx, h, lock)
	installNodeExporter(ctx, h, lock)
	waitNVSentinel(ctx, h)
	if installedBefore && (reinstalledMokka || startedOnProfile(ctx, h) != profileName) {
		restartSysReaders(ctx, h)
	}
	recordProfile(ctx, h, profileName)

	nodes := sgpuNodes(ctx, h)
	return &nvsentinelEnv{h: h, profile: profileName, node: nodes[0], mock: nvmlPodOnNode(ctx, h, nodes[0].Name)}
}

// deployedProfile is the gpu.profile the nvml-mock release was installed
// with.
func deployedProfile(ctx context.Context, h *harness.Harness) string {
	GinkgoHelper()
	data, err := h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
	Expect(err).NotTo(HaveOccurred(), "read the nvml-mock release's values")
	var v struct {
		GPU struct {
			Profile string `json:"profile"`
		} `json:"gpu"`
	}
	Expect(yaml.Unmarshal(data, &v)).To(Succeed())
	return v.GPU.Profile
}

// selectSysReaders adds the node daemons that read the node's /sys to the
// nvml-mock release's pod selector, keeping the selectors it has. It
// reports whether it upgraded the release: daemons that started before
// then don't have the merged /sys.
func selectSysReaders(ctx context.Context, h *harness.Harness) bool {
	GinkgoHelper()
	data, err := h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
	Expect(err).NotTo(HaveOccurred(), "read the nvml-mock release's values")
	var v struct {
		NRI struct {
			HostSys struct {
				PodSelectors []podSelectorJSON `json:"podSelectors"`
			} `json:"hostSys"`
		} `json:"nri"`
	}
	Expect(yaml.Unmarshal(data, &v)).To(Succeed())
	sels, changed := v.NRI.HostSys.PodSelectors, false
	for _, name := range []string{nicMonitorName, metadataCollectorName, nodeExporterName} {
		podLabels := map[string]string{"app.kubernetes.io/name": name}
		if !slices.ContainsFunc(sels, func(s podSelectorJSON) bool { return selects(s, podLabels) }) {
			sels, changed = withSelector(sels, podLabels), true
		}
	}
	if changed {
		By("selecting NVSentinel's NIC monitor and metadata collector, and node_exporter, for the merged /sys")
		setHostSysPodSelectors(ctx, h, "nvml-mock", sels)
	}
	return changed
}

// installNVSentinelPrerequisites creates what the GPU Operator and GFD would
// on a real cluster, and installs cert-manager.
func installNVSentinelPrerequisites(ctx context.Context, h *harness.Harness, lock nvsentinel.Lock) {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "get", "runtimeclass", "nvidia", "--ignore-not-found", "-o", "name")
	Expect(err).NotTo(HaveOccurred(), "look up RuntimeClass nvidia: %s", out)
	if strings.TrimSpace(out) == "" {
		Expect(h.Kube.Apply(ctx, []byte(nvidiaRuntimeClass))).To(Succeed(), "create RuntimeClass nvidia")
	}
	for _, n := range sgpuNodes(ctx, h) {
		out, err := h.Kube.KubectlCombined(ctx, "label", "node", n.Name, gpuPresentLabel+"=true", "--overwrite")
		Expect(err).NotTo(HaveOccurred(), "label %s %s: %s", n.Name, gpuPresentLabel, out)
	}

	By("helm upgrade --install cert-manager " + lock.CertManager.Version)
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            certManagerRelease,
		Chart:           lock.CertManager.Ref(),
		Namespace:       certManagerNamespace,
		CreateNamespace: true,
		HideOutput:      true,
		Set:             map[string]string{"crds.enabled": "true"},
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install cert-manager")
}

// installNVSentinel installs the pinned NVSentinel chart with the guide's
// values and the e2e's overlay. It applies the chart's Percona CRDs first
// and waits for them: the install doesn't wait, since MongoDB takes minutes,
// and Helm then wouldn't wait for the CRDs it installs either.
func installNVSentinel(ctx context.Context, h *harness.Harness, lock nvsentinel.Lock) {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	Expect(pullChart(ctx, lock.NVSentinel.Ref(), dir)).To(Succeed())
	chart := filepath.Join(dir, "nvsentinel")
	crds := filepath.Join(chart, "charts", "mongodb-store", "charts", "psmdb-operator", "crds")
	Expect(crds).To(BeADirectory(), "NVSentinel %s has no Percona CRDs where the e2e and the guide expect them",
		lock.NVSentinel.Version)
	out, err := h.Kube.KubectlCombined(ctx, "apply", "--server-side", "--force-conflicts", "-f", crds)
	Expect(err).NotTo(HaveOccurred(), "apply the Percona CRDs: %s", out)
	out, err = h.Kube.KubectlCombined(ctx, "wait", "--for=condition=Established", "-f", crds, "--timeout=2m")
	Expect(err).NotTo(HaveOccurred(), "wait for the Percona CRDs: %s", out)

	overlay := filepath.Join(GinkgoT().TempDir(), "nvsentinel-e2e.values.yaml")
	Expect(os.WriteFile(overlay, []byte(nvsentinelOverlay), 0o600)).To(Succeed())
	By("helm upgrade --install nvsentinel " + lock.NVSentinel.Version)
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            nvsentinelRelease,
		Chart:           chart,
		Namespace:       nvsentinelNamespace,
		CreateNamespace: true,
		HideOutput:      true,
		ValuesFiles:     []string{guideNVSentinelValues(), overlay},
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install NVSentinel")
}

// guideNVSentinelValues is the values file of Mokka's NVSentinel guide,
// which the e2e installs with, so the guide can't drift from what CI runs.
func guideNVSentinelValues() string {
	return filepath.Join(repoRoot(), "docs", "guides", "nv-sentinel", "nvsentinel-values.yaml")
}

// installNodeExporter installs node_exporter's pinned chart at its defaults.
func installNodeExporter(ctx context.Context, h *harness.Harness, lock nvsentinel.Lock) {
	GinkgoHelper()
	By("helm upgrade --install node-exporter " + lock.NodeExporter.Version)
	Expect(h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:            nodeExporterRelease,
		Chart:           lock.NodeExporter.Ref(),
		Namespace:       nodeExporterNamespace,
		CreateNamespace: true,
		HideOutput:      true,
		Wait:            true,
		Timeout:         config.HelmTimeout(),
	})).To(Succeed(), "install node_exporter")
}

// waitNVSentinel waits for every NVSentinel deployment and daemon set. The
// NIC monitor reports nothing until the platform connector, which waits on
// MongoDB, is up.
func waitNVSentinel(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	By("waiting for NVSentinel's deployments and daemon sets")
	out, err := h.Kube.KubectlCombined(ctx, "wait", "-n", nvsentinelNamespace, "--for=condition=Available",
		"deployment", "--all", fmt.Sprintf("--timeout=%s", nvsentinelSetupTimeout))
	Expect(err).NotTo(HaveOccurred(), "NVSentinel's deployments: %s", out)
	for _, ns := range []string{nvsentinelNamespace, nodeExporterNamespace} {
		for _, ds := range daemonSetNames(ctx, h, ns) {
			assertions.WaitDaemonSetReady(ctx, h.Kube, ns, ds, nvsentinelSetupTimeout, config.PollInterval())
		}
	}
}

// startedOnProfile is the profile NVSentinel's node daemons last started on,
// or "" before the e2e recorded one.
func startedOnProfile(ctx context.Context, h *harness.Harness) string {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "get", "namespace", nvsentinelNamespace, "-o",
		"jsonpath={.metadata.annotations."+strings.NewReplacer(".", `\.`, "/", `\/`).Replace(nvsentinelProfileAnnotation)+"}")
	Expect(err).NotTo(HaveOccurred(), "read %s on namespace %s: %s", nvsentinelProfileAnnotation, nvsentinelNamespace, out)
	return strings.TrimSpace(out)
}

func recordProfile(ctx context.Context, h *harness.Harness, profileName string) {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "annotate", "namespace", nvsentinelNamespace, "--overwrite",
		nvsentinelProfileAnnotation+"="+profileName)
	Expect(err).NotTo(HaveOccurred(), "annotate namespace %s: %s", nvsentinelNamespace, out)
}

// restartSysReaders restarts the node daemons that read the node's /sys, as
// a reboot does after a NIC change on a real node: a daemon that started on
// another profile's NICs, or before the merged /sys, reads a stale tree.
// The metadata collector goes first, since the NIC monitor reads the NIC
// topology it writes when it starts.
func restartSysReaders(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	By("restarting the node daemons that read /sys, which started on another NIC tree")
	for _, step := range []struct{ ns, name string }{
		{nvsentinelNamespace, metadataCollectorName},
		{nvsentinelNamespace, nicMonitorName},
		{nodeExporterNamespace, nodeExporterName},
	} {
		selector := "app.kubernetes.io/name=" + step.name
		out, err := h.Kube.KubectlCombined(ctx, "rollout", "restart", "daemonset", "-n", step.ns, "-l", selector)
		Expect(err).NotTo(HaveOccurred(), "restart %s: %s", step.name, out)
		out, err = h.Kube.KubectlCombined(ctx, "rollout", "status", "daemonset", "-n", step.ns, "-l", selector,
			fmt.Sprintf("--timeout=%s", config.ReadyTimeout()))
		Expect(err).NotTo(HaveOccurred(), "wait for %s: %s", step.name, out)
	}
}

// daemonSetNames lists the daemon sets in ns.
func daemonSetNames(ctx context.Context, h *harness.Harness, ns string) []string {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "get", "daemonset", "-n", ns, "-o", "jsonpath={.items[*].metadata.name}")
	Expect(err).NotTo(HaveOccurred(), "list daemon sets in %s: %s", ns, out)
	return strings.Fields(out)
}

// releaseExists reports whether Helm holds a release name in ns: Helm keeps
// a release as secrets labelled with its name and owner.
func releaseExists(ctx context.Context, h *harness.Harness, name, ns string) bool {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "get", "secret", "-n", ns, "-l", "owner=helm,name="+name,
		"-o", "name", "--ignore-not-found")
	Expect(err).NotTo(HaveOccurred(), "find the %s release: %s", name, out)
	return strings.Contains(out, "secret/")
}

// pullChart pulls ref, a chart reference with its digest, and unpacks it
// into dir. Helm refuses the chart when the registry serves another digest.
func pullChart(ctx context.Context, ref, dir string) error {
	res, err := runner.RunQuiet(ctx, "helm", "pull", ref, "--untar", "--untardir", dir)
	if err != nil {
		return fmt.Errorf("helm pull %s: %w: %s", ref, err, res.Combined())
	}
	return nil
}

// printNVSentinelState writes what explains a failed NVSentinel spec to the
// spec's output: the simulated nodes' cordon state and NVSentinel's
// conditions, NVSentinel's pods, and the NIC monitor's log.
func printNVSentinelState(ctx context.Context, h *harness.Harness) {
	for _, args := range [][]string{
		{"get", "nodes", "-o", `custom-columns=NAME:.metadata.name,UNSCHEDULABLE:.spec.unschedulable`},
		{"get", "nodes", "-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{range .status.conditions[?(@.reason)]}{"  "}{.type}={.status} {.message}{"\n"}{end}{end}`},
		{"get", "pods", "-n", nvsentinelNamespace, "-o", "wide"},
		{"logs", "-n", nvsentinelNamespace, "-l", "app.kubernetes.io/name=" + nicMonitorName, "--tail=80", "--prefix"},
		{"get", "events", "-n", nvsentinel.EventNamespace, "--field-selector", "involvedObject.kind=Node"},
	} {
		out, err := h.Kube.KubectlCombined(ctx, args...)
		GinkgoWriter.Printf("--- kubectl %s (err=%v)\n%s\n", strings.Join(args, " "), err, out)
	}
}
