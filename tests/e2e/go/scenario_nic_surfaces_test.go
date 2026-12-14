//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/internal/agent/netdev"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/assertions"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/harness"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/kube"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/runner"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

// nodeNetDev lists the interfaces of the node's network namespace: hostPID
// makes the node's init PID 1 in the node agent's container.
const nodeNetDev = "/proc/1/net/dev"

// nicEntriesScript prints "<class> <function> <name>" for every RDMA device
// and netdev below a function of the PCI tree the node agent renders
// (assertions.PCIDevicesDir).
var nicEntriesScript = "cd " + assertions.PCIDevicesDir + ` && for d in *; do for c in infiniband net; do ` +
	`for e in "$d/$c"/*; do if [ -e "$e" ]; then echo "$c $d ${e##*/}"; fi; done; done; done`

// requireNICSurfaces checks, on every simulated node, that each NIC function
// of the vrnvl72 capture carries the RDMA device and netdev the capture shows
// on it, that the netdev is a link in the node's network namespace, and that
// its port hears an LLDP neighbor if and only if it is a ConnectX-9. It reads
// the node agent's rendered PCI tree, the node's interfaces and lldpcli, and
// joins them to the table by PCI address after the node's domain moves, never
// to Mokka's NIC declaration.
func requireNICSurfaces(ctx context.Context, h *harness.Harness, profileName string) {
	GinkgoHelper()
	if profileName != "vrnvl72" {
		Skip("the NIC surface table is vrnvl72's")
	}
	if !config.NodeNetworkSurfaces() {
		Skip("the NodeNetworkSurfaces gate is off, so the node renders no NIC surfaces")
	}
	for _, n := range sgpuNodes(ctx, h) {
		agent := nvmlPodOnNode(ctx, h, n.Name)
		agent.Container = nodeAgentContainer
		expected := vrnvl72.NewNICNode(domainMoves(ctx, rdmaTopoNode{name: n.Name, container: n.Container}))
		var got vrnvl72.NICRendered
		// lldpd hears a switch only after its first frame, up to 30s after
		// the port comes up.
		Eventually(func() ([]string, error) {
			var err error
			if got, err = renderedNICSurfaces(ctx, h, agent); err != nil {
				return nil, err
			}
			return vrnvl72.NICProblems(expected, got), nil
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(BeEmpty(), "NIC surfaces on node %s", n.Name)
		GinkgoWriter.Printf("NIC surfaces on %s: RDMA devices %v, netdevs %v, LLDP neighbors %v\n",
			n.Name, got.RDMA, got.Netdevs, got.Neighbors)
	}
}

// tapPortsScript prints, for each interface in a Kind node's network
// namespace with the alias in $1, its name, its operstate and the link type
// `ip -d link` shows.
const tapPortsScript = `for d in /sys/class/net/*; do
  [ "$(cat "$d/ifalias" 2>/dev/null)" = "$1" ] || continue
  i=${d##*/}
  printf '%s %s %s\n' "$i" "$(cat "$d/operstate" 2>/dev/null || echo missing)" \
    "$(ip -d -o link show "$i" 2>/dev/null | grep -o 'tun type [a-z]*' | tr ' ' '-' || true)"
done`

// requireTapPorts checks, on every simulated node of a profile with Ethernet
// ports, gb300 and vrnvl72 among them, that the node has one link with
// Mokka's alias per Ethernet port the profile declares, and that each is a
// tap, which dranet's default filter keeps where it drops veths, with
// operstate up, as a real port reads and dranet publishes as dra.net/state.
func requireTapPorts(ctx context.Context, h *harness.Harness, profileName string) {
	GinkgoHelper()
	if !config.NodeNetworkSurfaces() {
		Skip("the NodeNetworkSurfaces gate is off, so the node has no Ethernet ports")
	}
	declared := 0
	for _, nd := range renderedNICs(ctx, h, profileName).Netdevs {
		if nd.LinkLayer == nicstate.LinkLayerEthernet {
			declared++
		}
	}
	if declared == 0 {
		Skip("profile " + profileName + " declares no Ethernet ports")
	}
	for _, n := range sgpuNodes(ctx, h) {
		Eventually(func() ([]string, error) {
			res, err := runner.RunQuiet(ctx, "docker", "exec", n.Container, "sh", "-c", tapPortsScript, "sh", syslayer.PortAlias)
			if err != nil {
				return nil, fmt.Errorf("read the ports on %s: %w: %s", n.Name, err, res.Combined())
			}
			return tapPortProblems(res.Stdout, declared), nil
		}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
			Should(BeEmpty(), "Ethernet ports on node %s are taps with operstate up", n.Name)
		GinkgoWriter.Printf("Ethernet ports on %s: %d taps, operstate up\n", n.Name, declared)
	}
}

// tapPortProblems lists what keeps tapPortsScript's output from showing
// declared ports, each a tap with operstate up.
func tapPortProblems(out string, declared int) []string {
	var lines, problems []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != declared {
		problems = append(problems, fmt.Sprintf("%d links with Mokka's alias, want %d: %q", len(lines), declared, out))
	}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) != 3 || f[1] != "up" || f[2] != "tun-type-tap" {
			problems = append(problems, "not a tap with operstate up: "+l)
		}
	}
	return problems
}

// renderedNICSurfaces reads, in the node agent's container on a node, the
// RDMA devices and netdevs below each PCI function, the node's interfaces and
// the switches its lldpd hears.
func renderedNICSurfaces(ctx context.Context, h *harness.Harness, agent kube.PodRef) (vrnvl72.NICRendered, error) {
	var got vrnvl72.NICRendered
	entries, err := h.Kube.ExecSh(ctx, agent, nicEntriesScript)
	if err != nil {
		return got, fmt.Errorf("list the NIC entries of %s on %s: %w: %s", assertions.PCIDevicesDir, agent.Pod, err, entries.Combined())
	}
	if got.RDMA, got.Netdevs, err = vrnvl72.NICParseEntries([]byte(entries.Stdout)); err != nil {
		return got, err
	}
	links, err := h.Kube.ExecQuiet(ctx, agent, "cat", nodeNetDev)
	if err != nil {
		return got, fmt.Errorf("read %s on %s: %w: %s", nodeNetDev, agent.Pod, err, links.Combined())
	}
	got.Links = vrnvl72.NICParseNetDev([]byte(links.Stdout))
	lldp, err := h.Kube.ExecQuiet(ctx, agent, "lldpcli", "-u", netdev.DefaultLLDPSocket, "-f", "json0", "show", "neighbors")
	if err != nil {
		return got, fmt.Errorf("lldpcli on %s: %w: %s", agent.Pod, err, lldp.Combined())
	}
	got.Neighbors, err = vrnvl72.NICParseNeighbors([]byte(lldp.Stdout))
	return got, err
}

// lldpMoveNetNS is the network namespace on the Kind node that a scale-out
// port is moved into, as a DRA driver moves one into a pod.
const lldpMoveNetNS = "mokka-e2e-lldp-move"

// lldpAwayMark is the file the LLDP sampler creates in the node agent's
// container once it has seen the moved port leave. /dev/shm is writable there
// although the root file system isn't.
const lldpAwayMark = "/dev/shm/mokka-e2e-lldp-away"

// lldpArmedMark is the file the spec creates in the node agent's container
// right before it moves the port. Until then the moved port has no reason to
// leave lldpd's list, so the sampler takes its absence as a failure.
const lldpArmedMark = "/dev/shm/mokka-e2e-lldp-armed"

// lldpcliPortGone is what lldpcli prints when a port it listed leaves before
// it asks lldpd about that port. lldpcli then skips every port after it in
// that run, so such a read says nothing about the other ports.
const lldpcliPortGone = "incorrect received message type"

// lldpSamplerScript reads lldpd's neighbors in the node agent's container
// every 50 ms. It prints a "gap:" line for every read that misses a switch on
// one of the ports in $3, and exits once the port in $2 has left lldpd's list
// and come back, or after two minutes. It creates the file $4 once it has seen
// the port leave, so the spec moves the port back only after that: a read
// between two of the sampler's could otherwise see a short absence the
// sampler missed. The port in $2 missing before the file $5 exists makes it
// print an "early:" line and exit 2. A read that hit lldpcliPortGone ($1) is
// read again.
const lldpSamplerScript = `sock=$0 gone=$1 moved=$2 others=$3 mark=$4 armed=$5 away=0 end=$(( $(date +%s) + 120 ))
rm -f "$mark"
while [ "$(date +%s)" -lt "$end" ]; do
  out=$(lldpcli -u "$sock" -f keyvalue show neighbors 2>&1)
  case "$out" in *"$gone"*) sleep 0.05; continue ;; esac
  for o in $others; do
    case "$out" in *"lldp.$o.chassis.name="*) ;; *) echo "gap: $o at $(date +%s.%N): $out" | head -c 300; echo;; esac
  done
  case "$out" in
    *"lldp.$moved.chassis.name="*) if [ "$away" = 1 ]; then echo back; exit 0; fi ;;
    *) if [ ! -e "$armed" ]; then echo "early: $moved left before the move: $out" | head -c 300; echo; exit 2; fi
       [ "$away" = 1 ] || : > "$mark"; away=1 ;;
  esac
  sleep 0.05
done
echo timeout; exit 1`

// requireLLDPKeptWhileAPortMoves moves one scale-out port of a node into
// another network namespace and back, as a DRA driver does for a pod, and
// checks that lldpd lists the other ports' switches on every read meanwhile:
// the node agent changes lldpd's interfaces rather than restarting it.
func requireLLDPKeptWhileAPortMoves(ctx context.Context, h *harness.Harness, profileName string) {
	GinkgoHelper()
	if profileName != "vrnvl72" {
		Skip("the NIC surface table is vrnvl72's")
	}
	if !config.NodeNetworkSurfaces() {
		Skip("the NodeNetworkSurfaces gate is off, so the node runs no lldpd")
	}
	n := sgpuNodes(ctx, h)[0]
	agent := nvmlPodOnNode(ctx, h, n.Name)
	agent.Container = nodeAgentContainer

	var scaleOut []string
	for _, f := range vrnvl72.NewNICNode(domainMoves(ctx, rdmaTopoNode{name: n.Name, container: n.Container})) {
		if vrnvl72.NICHearsSwitch(f.Kind) {
			scaleOut = append(scaleOut, f.Netdev)
		}
	}
	slices.Sort(scaleOut)
	Expect(len(scaleOut)).To(BeNumerically(">=", 2), "the table needs a second scale-out port to watch")
	Eventually(func() ([]string, error) { return lldpNeighbors(ctx, h, agent) }).
		WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Equal(scaleOut), "lldpd on %s hears every scale-out port's switch", n.Name)
	moved, others := scaleOut[0], scaleOut[1:]

	type sample struct {
		res runner.Result
		err error
	}
	res, err := h.Kube.ExecQuiet(ctx, agent, "rm", "-f", lldpArmedMark)
	Expect(err).NotTo(HaveOccurred(), "clear %s: %s", lldpArmedMark, res.Combined())
	sampled := make(chan sample, 1)
	go func() {
		defer GinkgoRecover()
		res, err := h.Kube.ExecQuiet(ctx, agent, "sh", "-c", lldpSamplerScript,
			netdev.DefaultLLDPSocket, lldpcliPortGone, moved, strings.Join(others, " "), lldpAwayMark, lldpArmedMark)
		sampled <- sample{res, err}
	}()
	time.Sleep(2 * time.Second) // the sampler's first reads see every port

	DeferCleanup(func(ctx SpecContext) { //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
		_, _ = runner.RunQuiet(ctx, "docker", "exec", n.Container, "sh", "-c", // best effort: the port may be back already
			"ip netns exec "+lldpMoveNetNS+" ip link set "+moved+" netns 1; ip netns del "+lldpMoveNetNS+"; ip link set "+moved+" up")
		_, _ = h.Kube.ExecQuiet(ctx, agent, "rm", "-f", lldpAwayMark, lldpArmedMark) // best effort: the agent may have restarted
	})
	res, err = h.Kube.ExecQuiet(ctx, agent, "sh", "-c", ": > "+lldpArmedMark)
	Expect(err).NotTo(HaveOccurred(), "arm the sampler: %s", res.Combined())
	select {
	case got := <-sampled:
		Fail(fmt.Sprintf("the sampler stopped before %s moved (%v):\n%s", moved, got.err, got.res.Combined()))
	default:
	}
	res, err = runner.Run(ctx, "docker", "exec", n.Container, "sh", "-c",
		"ip netns add "+lldpMoveNetNS+" && ip link set "+moved+" netns "+lldpMoveNetNS)
	Expect(err).NotTo(HaveOccurred(), "move %s out of %s's network namespace: %s", moved, n.Name, res.Combined())
	Eventually(func() error {
		res, err := h.Kube.ExecQuiet(ctx, agent, "sh", "-c", "test -e "+lldpAwayMark)
		if err != nil {
			return fmt.Errorf("%w: %s", err, res.Combined())
		}
		return nil
	}).WithContext(ctx).WithTimeout(config.ReadyTimeout()).WithPolling(config.PollInterval()).
		Should(Succeed(), "lldpd drops %s once it leaves the node", moved)
	// A link arrives down in a new network namespace; the DRA driver that
	// hands a port back sets it up again.
	res, err = runner.Run(ctx, "docker", "exec", n.Container, "sh", "-c",
		"ip netns exec "+lldpMoveNetNS+" ip link set "+moved+" netns 1 && ip netns del "+lldpMoveNetNS+
			" && ip link set "+moved+" up")
	Expect(err).NotTo(HaveOccurred(), "move %s back: %s", moved, res.Combined())

	var got sample
	Eventually(sampled).WithTimeout(3 * time.Minute).Should(Receive(&got))
	Expect(got.err).NotTo(HaveOccurred(), "%s never came back to lldpd's list:\n%s", moved, got.res.Combined())
	Expect(got.res.Stdout).NotTo(ContainSubstring("gap:"),
		"while %s moved, lldpd must keep listing the switches of %v", moved, others)
}

// lldpNeighbors lists, sorted, the ports on which the node's lldpd hears a
// switch.
func lldpNeighbors(ctx context.Context, h *harness.Harness, agent kube.PodRef) ([]string, error) {
	res, err := h.Kube.ExecQuiet(ctx, agent, "lldpcli", "-u", netdev.DefaultLLDPSocket, "-f", "json0", "show", "neighbors")
	if err != nil {
		return nil, fmt.Errorf("lldpcli on %s: %w: %s", agent.Pod, err, res.Combined())
	}
	if strings.Contains(res.Combined(), lldpcliPortGone) {
		return nil, fmt.Errorf("lldpcli on %s read a partial list: %s", agent.Pod, res.Stderr)
	}
	heard, err := vrnvl72.NICParseNeighbors([]byte(res.Stdout))
	if err != nil {
		return nil, err
	}
	var ports []string
	for port, switches := range heard {
		if slices.ContainsFunc(switches, func(s string) bool { return s != "" }) {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports, nil
}
