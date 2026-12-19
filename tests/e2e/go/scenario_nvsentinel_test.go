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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/source"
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

	// nodeExporterPort is where node_exporter serves its metrics, and
	// nicMonitorMetricsPort NVSentinel's NIC monitor (the chart's
	// global.metricsPort).
	nodeExporterPort      = 9100
	nicMonitorMetricsPort = 2112

	// nvsentinelProfileAnnotation, on NVSentinel's namespace, is the Mokka
	// profile its node daemons last started on.
	nvsentinelProfileAnnotation = "mokka.nvidia.com/e2e-profile"

	// nvsentinelSetupTimeout covers MongoDB's start through the Percona
	// operator and cert-manager, the slowest part of a cold install.
	nvsentinelSetupTimeout = 15 * time.Minute
)

// nvsentinelOverlay is what the e2e adds to the guide's NVSentinel values:
// the guide's GPU health monitor reads the GPU Operator's DCGM, which the e2e
// cluster doesn't run. It also runs MongoDB 7.0 instead of the chart's 8.0,
// which refuses to start on Linux 6.19 or newer (SERVER-121912), the CI
// runners' kernel. Remove the image pin once NVSentinel's chart ships a
// MongoDB that starts on that kernel.
const nvsentinelOverlay = `global:
  gpuHealthMonitor:
    enabled: false
  dcgm:
    enabled: false
mongodb-store:
  psmdb-db:
    image:
      repository: percona/percona-server-mongodb
      tag: 7.0.50-26@sha256:1d74dd3588d23402500cb3185b5f677bf6309732b0eb50038313d982b616725f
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
	requireDefaultNICs(ctx, h, profileName)

	reinstalledMokka := selectSysReaders(ctx, h)
	// A run that died mid-spec leaves its fault on the node, as faults
	// outlive agent restarts and profile changes; start from none.
	clearNICFaults(ctx, h)
	if releaseExists(ctx, h, nvsentinelRelease, nvsentinelNamespace) {
		if reinstalledMokka || startedOnProfile(ctx, h) != profileName {
			rebootSysReaders(ctx, h)
		}
		// Before anything waits on a scheduled pod: a stale fault, or a
		// NIC monitor that still knows the NICs another profile had, has
		// cordoned the nodes and drained what runs there, cert-manager
		// included.
		waitUncordoned(ctx, h)
	}
	installNVSentinelPrerequisites(ctx, h, lock)
	installNVSentinel(ctx, h, lock)
	installNodeExporter(ctx, h, lock)
	waitNVSentinel(ctx, h)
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

// requireDefaultNICs fails, before anything is installed, unless the
// nvml-mock release renders profile's default NIC configuration. On another
// one, such as gb300's eth-multiplane, NVSentinel cordons the workers with
// no fault (#1718), and the stack it leaves installed keeps them cordoned.
func requireDefaultNICs(ctx context.Context, h *harness.Harness, profile string) {
	GinkgoHelper()
	want, ok := nicFunctionsByProfile[profile]
	if !ok || !config.NodeNetworkSurfaces() {
		return
	}
	nics, err := source.ResolveNICs(deployedDocument(ctx, h), "e2e")
	Expect(err).NotTo(HaveOccurred(), "resolve the deployed NIC declaration")
	Expect(nics.Functions).To(HaveLen(want),
		"the NVSentinel scenarios need %s's default NIC configuration (%d NIC functions); "+
			"reinstall nvml-mock without a NIC configuration override", profile, want)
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

// nicMonitorStateFile is where NVSentinel's NIC monitor keeps, on the node,
// the ports and devices it has seen. With the file gone the monitor starts
// as after a reboot: its first poll clears every condition it raised before
// and reports the ports it finds.
const nicMonitorStateFile = "/var/run/nic_health_monitor/state.json"

// holdLabel is a node label no node has: as a daemon set's node selector it
// stops the daemon set's pods while the scenario changes their node state.
const holdLabel = "mokka.nvidia.com/e2e-hold"

// rebootSysReaders makes the node daemons that read the node's /sys start
// as a reboot does after a NIC change on a real node: a daemon that started
// on another profile's NICs, or before the merged /sys, reads a stale tree.
// The NIC monitor also forgets what it saw, as on a new boot ID;
// restarted alone it would keep failing the NICs the new profile lacks. The
// metadata collector goes first, since the NIC monitor reads the NIC
// topology it writes when it starts.
func rebootSysReaders(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	By("rebooting the node daemons that read /sys, which started on another NIC tree")
	nodes := sgpuNodes(ctx, h)
	restartDaemonSet(ctx, h, nvsentinelNamespace, metadataCollectorName)

	holdDaemonSet(ctx, h, nvsentinelNamespace, nicMonitorName, true)
	for _, n := range nodes {
		res, err := runner.RunQuiet(ctx, "docker", "exec", n.Container, "rm", "-f", nicMonitorStateFile)
		Expect(err).NotTo(HaveOccurred(), "remove the NIC monitor's state on %s: %s", n.Name, res.Combined())
	}
	holdDaemonSet(ctx, h, nvsentinelNamespace, nicMonitorName, false)

	restartDaemonSet(ctx, h, nodeExporterNamespace, nodeExporterName)
}

// clearNICFaults runs nvml-mock-ctl nic clear on every simulated node.
func clearNICFaults(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	By("nvml-mock-ctl nic clear on every simulated node")
	for _, n := range sgpuNodes(ctx, h) {
		res, err := h.Kube.ExecQuiet(ctx, nvmlPodOnNode(ctx, h, n.Name), "nvml-mock-ctl", "nic", "clear")
		Expect(err).NotTo(HaveOccurred(), "nvml-mock-ctl nic clear on %s: %s", n.Name, res.Combined())
	}
}

// restartDaemonSet restarts the daemon set labelled name in ns and waits for
// it.
func restartDaemonSet(ctx context.Context, h *harness.Harness, ns, name string) {
	GinkgoHelper()
	selector := "app.kubernetes.io/name=" + name
	out, err := h.Kube.KubectlCombined(ctx, "rollout", "restart", "daemonset", "-n", ns, "-l", selector)
	Expect(err).NotTo(HaveOccurred(), "restart %s: %s", name, out)
	waitDaemonSetRollout(ctx, h, ns, name)
}

func waitDaemonSetRollout(ctx context.Context, h *harness.Harness, ns, name string) {
	GinkgoHelper()
	out, err := h.Kube.KubectlCombined(ctx, "rollout", "status", "daemonset", "-n", ns,
		"-l", "app.kubernetes.io/name="+name, fmt.Sprintf("--timeout=%s", config.ReadyTimeout()))
	Expect(err).NotTo(HaveOccurred(), "wait for %s: %s", name, out)
}

// holdDaemonSet stops the pods of the daemon set labelled name in ns, and
// waits until none is left, or lets them run again and waits for them.
func holdDaemonSet(ctx context.Context, h *harness.Harness, ns, name string, hold bool) {
	GinkgoHelper()
	value := "null"
	if hold {
		value = `"true"`
	}
	selector := "app.kubernetes.io/name=" + name
	patch := fmt.Sprintf(`{"spec":{"template":{"spec":{"nodeSelector":{%q:%s}}}}}`, holdLabel, value)
	// kubectl patch takes names, not a label selector.
	out, err := h.Kube.KubectlCombined(ctx, "get", "daemonset", "-n", ns, "-l", selector, "-o", "name")
	Expect(err).NotTo(HaveOccurred(), "find %s's daemon set: %s", name, out)
	Expect(strings.Fields(out)).To(HaveLen(1), "one daemon set labelled %s in %s", selector, ns)
	out, err = h.Kube.KubectlCombined(ctx, "patch", "-n", ns, strings.TrimSpace(out), "--type=strategic", "-p", patch)
	Expect(err).NotTo(HaveOccurred(), "set %s's node selector %s=%s: %s", name, holdLabel, value, out)
	if !hold {
		waitDaemonSetRollout(ctx, h, ns, name)
		return
	}
	Eventually(func() (string, error) {
		return h.Kube.KubectlCombined(ctx, "get", "pods", "-n", ns, "-l", selector, "-o", "name")
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "%s's pods stop", name)
}

// waitUncordoned waits until no simulated node is cordoned: NVSentinel
// uncordons a node once the checks that cordoned it clear, and a node a
// stale fault cordoned clears once its readers reboot.
func waitUncordoned(ctx context.Context, h *harness.Harness) {
	GinkgoHelper()
	for _, n := range sgpuNodes(ctx, h) {
		Eventually(func() (string, error) {
			return h.Kube.KubectlCombined(ctx, "get", "node", n.Name, "-o", "jsonpath={.spec.unschedulable}")
		}).WithContext(ctx).WithTimeout(nvsentinelSetupTimeout).WithPolling(config.PollInterval()).
			ShouldNot(Equal("true"), "NVSentinel uncordons %s", n.Name)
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
	printRestartedContainers(ctx, h, nvsentinelNamespace)
}

// printRestartedContainers writes the last state and the previous run's log
// of every container in ns that restarted, such as a crash-looping mongod,
// whose current log is empty between restarts.
func printRestartedContainers(ctx context.Context, h *harness.Harness, ns string) {
	var pods struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				ContainerStatuses []struct {
					Name         string          `json:"name"`
					RestartCount int             `json:"restartCount"`
					LastState    json.RawMessage `json:"lastState"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := h.Kube.GetJSON(ctx, &pods, "pods", "-n", ns); err != nil {
		GinkgoWriter.Printf("--- restarted containers in %s: %v\n", ns, err)
		return
	}
	for _, p := range pods.Items {
		for _, c := range p.Status.ContainerStatuses {
			if c.RestartCount == 0 {
				continue
			}
			logs, err := h.Kube.KubectlCombined(ctx, "logs", "-n", ns, p.Metadata.Name, "-c", c.Name, "--previous", "--tail=40")
			GinkgoWriter.Printf("--- %s/%s restarted %d times, last state %s; previous log (err=%v)\n%s\n",
				p.Metadata.Name, c.Name, c.RestartCount, c.LastState, err, logs)
		}
	}
}
