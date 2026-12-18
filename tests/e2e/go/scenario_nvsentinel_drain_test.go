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
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/helm"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/nvsentinel"
)

const (
	// The workload NVSentinel's node drainer moves off the faulted node. The
	// guide's values drain every namespace outside NVSentinel's system ones
	// in Immediate mode, so a pod that never ends on its own is evicted.
	drainNamespace = "nvsentinel-drain-e2e"
	drainWorkload  = "nic-workload"

	// restartSettle is how long the checks keep watching after Mokka's node
	// pod is back: the new agent's first fault passes and a few of
	// NVSentinel's one-second polls.
	restartSettle = 15 * time.Second

	// rolloutAnnotation, on Mokka's node pods, changes on every Helm upgrade
	// the scenario makes, so the upgrade replaces the pods.
	rolloutAnnotation = "mokka.nvidia.com/e2e-rollout"

	// samplerStop is the file, on the node, that ends the samplers.
	// node_exporter, which mounts the node's root at /host/root, sees it
	// there.
	samplerStop      = "/var/tmp/nvsentinel-drain-e2e-stop"
	nodeExporterRoot = "/host/root"
	// nodeExporterContainer is node_exporter's container name, as crictl
	// lists it.
	nodeExporterContainer = "node-exporter"
	// nodeExporterSys is where node_exporter reads the node's /sys, which
	// Mokka merges with the simulated NICs.
	nodeExporterSys = "/host/sys"
)

// sysfsSamplerScript reads the files it is given until the stop file shows
// up, and prints a line each time what they read changes, then the number
// of samples. A file that can't be read reads "missing". read is a shell
// builtin, so a sample forks nothing.
const sysfsSamplerScript = `stop=$1; shift
prev=; n=0
while [ ! -e "$stop" ]; do
  cur=
  for f in "$@"; do
    v=missing
    { read -r v < "$f"; } 2>/dev/null
    cur="$cur|$v"
  done
  if [ "$cur" != "$prev" ]; then echo "$(date +%T) $cur"; prev=$cur; fi
  n=$((n+1))
  sleep 0.02 2>/dev/null
done
echo "samples $n"`

// inContainerScript runs a script on the node in the mount namespace of the
// running container named $1, so the script reads the files that container
// sees with its own tools. It runs beside the container rather than through
// kubectl exec: Mokka's node agent restarts containerd when it stops and
// starts, which ends every exec session on the node.
const inContainerScript = `id=$(crictl ps --name "$1" --state running -q | head -n1)
[ -n "$id" ] || { echo "no running container $1" >&2; exit 1; }
pid=$(crictl inspect -o go-template --template '{{.info.pid}}' "$id") || exit 1
script=$2; shift 2
exec nsenter -t "$pid" -m -- sh -c "$script" sh "$@"`

// linkMonitorScript prints the node's netlink link events until the stop
// file shows up.
const linkMonitorScript = `ip -ts -o monitor link & pid=$!
while [ ! -e "$1" ]; do sleep 0.2; done
kill $pid`

// upFlag matches a link's UP flag, and not LOWER_UP, in ip's flag list, or
// its operstate UP.
var upFlag = regexp.MustCompile(`<([^>]*,)?UP(,[^>]*)?>| state UP `)

// NVSentinel's node drainer moves a workload off a node whose NIC port
// failed, and the node comes back when the fault clears. A Mokka restart or
// upgrade while the fault is active shows no consumer the port come back,
// and an uninstall drops the fault (#1561, MEP-0020's test plan).
//
// Ordered: the specs fault the same node one after another, and each leaves
// it healthy and schedulable.
var _ = Describe("NVSentinel NIC remediation", Label("nvsentinel", "nvsentinel-drain"), Ordered, func() {
	var (
		env   *nvsentinelEnv
		t     nicTarget
		ports []nicTarget
	)

	BeforeAll(func(ctx SpecContext) {
		env = setupNVSentinel(ctx, "nvsentinel-drain")
		ports = nicPorts(ctx, env)
		ib, eth := nicTargets(ctx, env)
		// An Ethernet port where the node has one: its link is a tap that
		// goes away with the agent, the case a restart could show up.
		p := firstOf(eth, ib)
		Expect(p).NotTo(BeNil(), "profile %s renders no RDMA port", env.profile)
		t = *p
		GinkgoWriter.Printf("the port fault goes to %s on %s (%d devices on its link layer)\n", t, env.node.Name, t.devices)
	})

	It("cordons and drains the node on a port down, keeps it across a Mokka restart and upgrade, and uncordons on nic clear",
		func(ctx SpecContext) {
			waitMonitorSaw(ctx, env, t)
			workloadPod := startWorkload(ctx, env)

			since := nicFault(ctx, env, "port", "--device", t.device, "--port", strconv.Itoa(t.port), "--state", "down")
			expectFatal(ctx, env, t.state, t.entity(), t.String(), since)
			expectRescheduled(ctx, env, workloadPod, since)

			holdsFault(ctx, env, t, ports, "an agent restart (pod delete)", func() {
				By("deleting Mokka's node pod on " + env.node.Name)
				out, err := env.h.Kube.KubectlCombined(ctx, "delete", "pod", "-n", nvmlMockNamespace, env.mock.Pod, "--wait=false")
				Expect(err).NotTo(HaveOccurred(), "delete %s: %s", env.mock.Pod, out)
				waitNewMockPod(ctx, env)
			})
			holdsFault(ctx, env, t, ports, "a helm upgrade", func() {
				rolloutMokka(ctx, env)
				waitNewMockPod(ctx, env)
			})

			By("nvml-mock-ctl nic clear")
			cleared := time.Now()
			nicCtl(ctx, env, "clear")
			expectCleared(ctx, env, t.state, t.entity())
			AddReportEntry("nic clear to uncordon, NVSentinel not restarted", time.Since(cleared).Round(time.Second).String())
			expectPortMetrics(ctx, env, t, true)
		})

	It("drops the fault when Mokka is uninstalled and installed again", Label("nvsentinel-reinstall"), func(ctx SpecContext) {
		waitMonitorSaw(ctx, env, t)
		since := nicFault(ctx, env, "port", "--device", t.device, "--port", strconv.Itoa(t.port), "--state", "down")
		expectFatal(ctx, env, t.state, t.entity(), t.String(), since)

		uninstalled := time.Now()
		reinstallMokka(ctx, env)
		res, err := env.h.Kube.ExecQuiet(ctx, env.mock, "nvml-mock-ctl", "nic", "status")
		Expect(err).NotTo(HaveOccurred(), "nvml-mock-ctl nic status: %s", res.Combined())
		Expect(strings.TrimSpace(res.Stdout)).To(Equal("no NIC faults"), "the new install starts with no NIC fault")

		// NVSentinel isn't restarted: its NIC monitor reads the layer the new
		// install renders healthy.
		expectCleared(ctx, env, t.state, t.entity())
		AddReportEntry("helm uninstall to uncordon, NVSentinel not restarted", time.Since(uninstalled).Round(time.Second).String())
		expectPortMetrics(ctx, env, t, true)
	})
})

// nicPorts lists every simulated RDMA port on the faulted node, with the
// checks that watch it.
func nicPorts(ctx context.Context, env *nvsentinelEnv) []nicTarget {
	GinkgoHelper()
	var out []nicTarget
	for _, d := range renderedNICs(ctx, env.h, env.profile).Devices {
		for _, p := range d.Ports {
			t := nicTarget{device: d.Name, port: p.Number, netdev: p.Netdev}
			switch p.Technology {
			case v1alpha1.NICTechnologyIB:
				t.state, t.degradation = nvsentinel.InfiniBandStateCheck, nvsentinel.InfiniBandDegradationCheck
			case v1alpha1.NICTechnologyRoCE:
				t.state, t.degradation = nvsentinel.EthernetStateCheck, nvsentinel.EthernetDegradationCheck
			default:
				continue
			}
			out = append(out, t)
		}
	}
	return out
}

// startWorkload runs a one-replica Deployment that prefers the faulted node
// and may run on any simulated node, and returns its pod once it runs there.
func startWorkload(ctx context.Context, env *nvsentinelEnv) string {
	GinkgoHelper()
	By("starting a workload on " + env.node.Name)
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %[2]s
  template:
    metadata:
      labels:
        app: %[2]s
    spec:
      terminationGracePeriodSeconds: 0
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms:
              - matchExpressions:
                  - {key: %[3]s, operator: In, values: [%[4]s]}
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 100
              preference:
                matchExpressions:
                  - {key: kubernetes.io/hostname, operator: In, values: [%[5]s]}
      containers:
        - name: workload
          image: %[6]s
          imagePullPolicy: IfNotPresent
          command: [sleep, infinity]
          resources:
            requests: {cpu: 10m, memory: 16Mi}
`, drainNamespace, drainWorkload, sgpuNodeLabel, sgpuNodeLabelValue, env.node.Name, config.Image())
	// A namespace an earlier run deleted may still be going: its pods'
	// sandboxes stop slowly after Mokka restarts containerd.
	Eventually(func() (string, error) {
		return env.h.Kube.KubectlCombined(ctx, "get", "namespace", drainNamespace, "--ignore-not-found", "-o", "name")
	}).WithContext(ctx).WithTimeout(nvsentinelSetupTimeout).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "namespace %s from an earlier run is gone", drainNamespace)
	Expect(env.h.Kube.Apply(ctx, []byte(manifest))).To(Succeed(), "create the workload")
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		out, err := env.h.Kube.KubectlCombined(ctx, "delete", "namespace", drainNamespace, "--ignore-not-found", "--wait=false")
		Expect(err).NotTo(HaveOccurred(), "delete namespace %s: %s", drainNamespace, out)
	})

	Eventually(func() (map[string]string, error) { return workloadPods(ctx, env) }).
		WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(And(HaveLen(1), ContainElement(env.node.Name)), "the workload runs on %s", env.node.Name)
	running, err := workloadPods(ctx, env)
	Expect(err).NotTo(HaveOccurred())
	for pod := range running {
		return pod
	}
	Fail("the workload's pod went away")
	return ""
}

// workloadPods maps the workload's ready pods that aren't being deleted to
// their nodes.
func workloadPods(ctx context.Context, env *nvsentinelEnv) (map[string]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := env.h.Kube.GetJSON(ctx, &list, "pods", "-n", drainNamespace, "-l", "app="+drainWorkload); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range list.Items {
		if p.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				out[p.Metadata.Name] = p.Spec.NodeName
			}
		}
	}
	return out, nil
}

// expectRescheduled waits until NVSentinel's node drainer has evicted pod
// and its replacement runs on another node.
func expectRescheduled(ctx context.Context, env *nvsentinelEnv, pod string, since time.Time) {
	GinkgoHelper()
	Eventually(func() (map[string]string, error) { return workloadPods(ctx, env) }).
		WithContext(ctx).WithTimeout(nicSignalTimeout).WithPolling(time.Second).
		Should(And(HaveLen(1), Not(HaveKey(pod)), Not(ContainElement(env.node.Name))),
			"NVSentinel drains %s and the workload runs on another node", env.node.Name)
	running, err := workloadPods(ctx, env)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("the workload moved from %s to %v\n", env.node.Name, running)
	AddReportEntry("port down to the workload running on another node", time.Since(since).Round(time.Second).String())
}

// holdsFault runs action, which restarts Mokka's agent on the faulted node,
// and checks that no consumer sees t come back meanwhile, or any other port
// fail: NVSentinel keeps t's check failing and the node cordoned, node_exporter's
// view of t's files never changes, and the node's netlink shows no up event
// for t's link. A port without an interface (InfiniBand only) has no link,
// so the netlink watcher's events aren't checked for it.
func holdsFault(ctx context.Context, env *nvsentinelEnv, t nicTarget, ports []nicTarget, what string, action func()) {
	GinkgoHelper()
	By("checking that the fault holds across " + what)
	files := []string{fmt.Sprintf("%s/class/infiniband/%s/ports/%d/state", nodeExporterSys, t.device, t.port)}
	if t.netdev != "" {
		files = append(files, fmt.Sprintf("%s/class/net/%s/operstate", nodeExporterSys, t.netdev))
	}

	res, err := onNode(ctx, env, `rm -f "$1"`, samplerStop)
	Expect(err).NotTo(HaveOccurred(), "clear %s: %s", samplerStop, res.Combined())
	// Best effort: stops a sampler a failure left running.
	DeferCleanup(func(ctx SpecContext) { _, _ = onNode(ctx, env, `touch "$1"`, samplerStop) }) //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx

	sysfsDone := startOnNode(ctx, env, inContainerScript,
		append([]string{nodeExporterContainer, sysfsSamplerScript, nodeExporterRoot + samplerStop}, files...)...)
	linksDone := startOnNode(ctx, env, linkMonitorScript, samplerStop)
	stop := make(chan struct{})
	watched := make(chan nodeWatch, 1)
	go func() {
		defer GinkgoRecover()
		watched <- watchNode(ctx, env, t, ports, stop)
	}()
	time.Sleep(2 * time.Second) // the samplers' first reads see the fault

	start := time.Now()
	action()
	restarted := time.Since(start)
	time.Sleep(restartSettle)
	close(stop)
	res, err = onNode(ctx, env, `touch "$1"`, samplerStop)
	Expect(err).NotTo(HaveOccurred(), "stop the samplers: %s", res.Combined())
	sysfs, links, w := <-sysfsDone, <-linksDone, <-watched

	Expect(sysfs.err).NotTo(HaveOccurred(), "sample %v as node_exporter sees them: %s", files, sysfs.res.Combined())
	Expect(links.err).NotTo(HaveOccurred(), "monitor the links on %s: %s", env.node.Name, links.res.Combined())
	samples := samplesTaken(sysfs.res.Stdout)
	GinkgoWriter.Printf("%s took %s; node_exporter's view of %v over %d samples:\n%s", what, restarted.Round(time.Second),
		files, samples, sysfs.res.Stdout)
	if t.netdev != "" {
		GinkgoWriter.Printf("netlink events for %s:\n%s\n", t.netdev, strings.Join(linkEvents(links.res.Stdout, t.netdev), "\n"))
	}
	AddReportEntry(what+": Mokka back after", restarted.Round(time.Second).String())
	AddReportEntry(what+": sysfs samples, NVSentinel polls", fmt.Sprintf("%d, %d", samples, w.polls))
	Expect(samples).To(BeNumerically(">", 0), "the sysfs sampler ran until it was stopped:\n%s", sysfs.res.Combined())

	Expect(w.problems).To(BeEmpty(), "NVSentinel over %d polls during %s", w.polls, what)
	// One line, and it reads the fault: a file the sampler can't read
	// prints "missing", which would also give one unchanged line.
	want := "|1: DOWN"
	if t.netdev != "" {
		want += "|down"
	}
	Expect(sysfsChanges(sysfs.res.Stdout)).To(ConsistOf(HaveSuffix(want)),
		"node_exporter reads %v as %s, unchanged, through %s:\n%s", files, want, what, sysfs.res.Stdout)
	if t.netdev != "" {
		// The restart deletes and recreates t's tap, so the watcher must
		// see events for it; none means it watched the wrong name or
		// started late.
		Expect(linkEvents(links.res.Stdout, t.netdev)).NotTo(BeEmpty(),
			"ip monitor saw %s go and come back through %s:\n%s", t.netdev, what, links.res.Stdout)
		Expect(upEvents(links.res.Stdout, t.netdev)).To(BeEmpty(), "no netlink up event for %s through %s", t.netdev, what)
	}
}

// nodeRun is how a command on the node ended.
type nodeRun struct {
	res runner.Result
	err error
}

// onNode runs a shell script with args in the faulted node's container.
func onNode(ctx context.Context, env *nvsentinelEnv, script string, args ...string) (runner.Result, error) {
	return runner.RunQuiet(ctx, "docker", append([]string{"exec", env.node.Container, "sh", "-c", script, "sh"}, args...)...)
}

// startOnNode runs a shell script on the node in the background; the
// channel gets how it ended.
func startOnNode(ctx context.Context, env *nvsentinelEnv, script string, args ...string) <-chan nodeRun {
	done := make(chan nodeRun, 1)
	go func() {
		defer GinkgoRecover()
		res, err := onNode(ctx, env, script, args...)
		done <- nodeRun{res, err}
	}()
	return done
}

// nodeWatch is what watchNode saw.
type nodeWatch struct {
	problems []string
	polls    int
}

// maxReadErrors is how many node reads in a row may fail before watchNode
// records a problem. The API server runs on the control plane, which the
// restart doesn't touch, so one failed read is noise, not a finding.
const maxReadErrors = 3

// watchNode reads the faulted node every second until stop closes, and
// records each poll on which NVSentinel shows anything but t's fault. A
// failed read counts as no poll; maxReadErrors of them in a row, or no
// successful read at all, is a problem.
func watchNode(ctx context.Context, env *nvsentinelEnv, t nicTarget, ports []nicTarget, stop <-chan struct{}) nodeWatch {
	var w nodeWatch
	failed := 0
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		n, err := nodeState(ctx, env)
		var problems []string
		switch {
		case err != nil:
			if failed++; failed == maxReadErrors {
				problems = []string{fmt.Sprintf("%d node reads in a row failed, the last: %v", failed, err)}
			}
		default:
			failed = 0
			w.polls++
			problems = nodeProblems(n, t, ports)
		}
		for _, p := range problems {
			w.problems = append(w.problems, time.Now().Format(time.TimeOnly)+" "+p)
		}
		select {
		case <-stop:
		case <-ctx.Done():
		case <-tick.C:
			continue
		}
		if w.polls == 0 {
			w.problems = append(w.problems, "no node read succeeded")
		}
		return w
	}
}

// anyEntity matches every entity a check names.
var anyEntity = regexp.MustCompile(`.`)

// nodeProblems says how n shows anything but t's fault: t's state check no
// longer failing, the node schedulable, or a NIC check failing another port.
func nodeProblems(n nvsentinel.Node, t nicTarget, ports []nicTarget) []string {
	var out []string
	if !n.Failing(t.state, t.entity()) {
		out = append(out, fmt.Sprintf("%s no longer fails %s", t.state, t))
	}
	if !n.Spec.Unschedulable {
		out = append(out, "the node is schedulable")
	}
	for _, p := range ports {
		if p.device == t.device && p.port == t.port {
			continue
		}
		for _, check := range []string{p.state, p.degradation} {
			if n.Failing(check, p.entity()) {
				out = append(out, fmt.Sprintf("%s fails %s, a healthy port", check, p))
			}
		}
	}
	if n.Failing(nvsentinel.InfiniBandCharDeviceCheck, anyEntity) {
		out = append(out, nvsentinel.InfiniBandCharDeviceCheck+" fails")
	}
	return out
}

// samplesTaken is the number of samples the sysfs sampler reports, or 0
// when it didn't run to the stop file.
func samplesTaken(out string) int {
	var n int
	for _, l := range strings.Split(out, "\n") {
		if _, err := fmt.Sscanf(l, "samples %d", &n); err == nil {
			return n
		}
	}
	return 0
}

// sysfsChanges is the sampler's lines that record a value.
func sysfsChanges(out string) []string {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l != "" && !strings.HasPrefix(l, "samples ") {
			lines = append(lines, l)
		}
	}
	return lines
}

// linkEvents is the netlink events in ip monitor's output for netdev.
func linkEvents(out, netdev string) []string {
	var events []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, " "+netdev+":") {
			events = append(events, l)
		}
	}
	return events
}

// upEvents is the netlink events in ip monitor's output that show netdev up.
func upEvents(out, netdev string) []string {
	var up []string
	for _, l := range linkEvents(out, netdev) {
		if upFlag.MatchString(l) {
			up = append(up, l)
		}
	}
	return up
}

// waitNewMockPod waits for Mokka's DaemonSet to be ready again and points
// env at its pod on the faulted node.
func waitNewMockPod(ctx context.Context, env *nvsentinelEnv) {
	GinkgoHelper()
	old := env.mock.Pod
	Eventually(func() (string, error) {
		names, err := env.h.Kube.RunningPodNames(ctx, nvmlMockNamespace, nvmlMockSelector)
		if err != nil {
			return "", err
		}
		for _, n := range names {
			if on, err := env.h.Kube.PodNode(ctx, nvmlMockNamespace, n); err != nil || on != env.node.Name {
				continue
			}
			return n, nil
		}
		return "", nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(And(Not(BeEmpty()), Not(Equal(old))), "a new Mokka node pod runs on %s", env.node.Name)
	assertions.WaitDaemonSetReady(ctx, env.h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
	env.mock = nvmlPodOnNode(ctx, env.h, env.node.Name)
}

// rolloutMokka upgrades the nvml-mock release with its values and a new pod
// annotation, which replaces every node pod, as a values change does.
func rolloutMokka(ctx context.Context, env *nvsentinelEnv) {
	GinkgoHelper()
	data, err := json.Marshal(map[string]any{"podAnnotations": map[string]string{
		rolloutAnnotation: time.Now().UTC().Format(time.RFC3339Nano),
	}})
	Expect(err).NotTo(HaveOccurred())
	values := filepath.Join(GinkgoT().TempDir(), "rollout.values.json")
	Expect(os.WriteFile(values, data, 0o600)).To(Succeed())
	By("helm upgrade nvml-mock --reuse-values with a new pod annotation")
	Expect(env.h.Helm.UpgradeInstall(ctx, helm.Release{
		Name:        "nvml-mock",
		Chart:       chartDir(),
		Namespace:   nvmlMockNamespace,
		HideOutput:  true,
		ReuseValues: true,
		ValuesFiles: []string{values},
		Wait:        true,
		Timeout:     config.HelmTimeout(),
	})).To(Succeed(), "upgrade nvml-mock")
}

// reinstallMokka uninstalls the nvml-mock release and installs it again
// with the same values.
func reinstallMokka(ctx context.Context, env *nvsentinelEnv) {
	GinkgoHelper()
	data, err := env.h.Helm.UserValues(ctx, "nvml-mock", nvmlMockNamespace)
	Expect(err).NotTo(HaveOccurred(), "read the nvml-mock release's values")
	values := filepath.Join(GinkgoT().TempDir(), "nvml-mock.values.yaml")
	Expect(os.WriteFile(values, data, 0o600)).To(Succeed())
	install := func(ctx context.Context) error {
		return env.h.Helm.UpgradeInstall(ctx, helm.Release{
			Name:        "nvml-mock",
			Chart:       chartDir(),
			Namespace:   nvmlMockNamespace,
			HideOutput:  true,
			ValuesFiles: []string{values},
			Wait:        true,
			Timeout:     config.HelmTimeout(),
		})
	}
	// A failure between the uninstall and the install leaves the cluster
	// without Mokka; put it back for the scenarios after this one.
	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		if !releaseExists(ctx, env.h, "nvml-mock", nvmlMockNamespace) {
			Expect(install(ctx)).To(Succeed(), "install nvml-mock again")
		}
	})

	By("helm uninstall nvml-mock")
	Expect(env.h.Helm.Uninstall(ctx, "nvml-mock", nvmlMockNamespace)).To(Succeed())
	Eventually(func() ([]any, error) {
		var list struct {
			Items []any `json:"items"`
		}
		err := env.h.Kube.GetJSON(ctx, &list, "pods", "-n", nvmlMockNamespace, "-l", nvmlMockSelector)
		return list.Items, err
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "Mokka's node pods are gone")

	By("helm install nvml-mock with the same values")
	Expect(install(ctx)).To(Succeed(), "install nvml-mock again")
	assertions.WaitDaemonSetReady(ctx, env.h.Kube, nvmlMockNamespace, "nvml-mock", config.ReadyTimeout(), config.PollInterval())
	env.mock = nvmlPodOnNode(ctx, env.h, env.node.Name)
}
