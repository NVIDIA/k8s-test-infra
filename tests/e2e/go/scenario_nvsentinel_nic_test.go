//go:build e2e

// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/framework/config"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/nvsentinel"
)

const (
	// nicSignalTimeout bounds how long NVSentinel and node_exporter take to
	// show a fault or its clearing. Both poll every second, and the
	// prototype saw a cordon within 2 s.
	nicSignalTimeout = 2 * time.Minute
	// noCordonWindow is how long a warning-only fault must leave the node
	// schedulable after NVSentinel reported it. A fatal event cordons within
	// seconds.
	noCordonWindow = 20 * time.Second

	// The counters the scenario changes: a fatal one, and one NVSentinel
	// only warns about, above its rate of 10 a second.
	fatalCounter   = "link_downed"
	warningCounter = "port_rcv_errors"
	warningRate    = "20"
	// NVSentinel warns when carrier_changes grows by more than 2 between
	// two polls; a port going down and up again adds 2.
	carrierCounter = "carrier_changes"
	carrierChanges = "3"

	// The values node_exporter gives a port whose state reads "1: DOWN"
	// and "4: ACTIVE".
	ibStateDown, ibStateActive = 1.0, 4.0
)

// nicTarget is a simulated RDMA port the scenario faults, with the check
// that watches its link layer and its netdev, if it has one.
type nicTarget struct {
	device string
	port   int
	netdev string
	// state and degradation are the NIC monitor's checks for the port's
	// link layer.
	state, degradation string
	// devices is how many RDMA devices the node renders with a port of
	// this link layer, all of which the state check discovers.
	devices int
}

func (t nicTarget) String() string { return fmt.Sprintf("%s port %d", t.device, t.port) }

// portArg is the port number as nvml-mock-ctl and node_exporter spell it.
func (t nicTarget) portArg() string { return strconv.Itoa(t.port) }

func (t nicTarget) entity() *regexp.Regexp { return nvsentinel.Port(t.device, t.port) }

// NVSentinel's NIC health monitor, from its released chart with its shipped
// NIC configuration, reads the simulated NICs through Mokka's merged /sys:
// each fault nvml-mock-ctl injects raises the check NVSentinel ships for it,
// a fatal one cordons the node, and clearing the fault clears the check and
// uncordons the node. node_exporter shows a port going down and up (#1460).
//
// Ordered: the faults go to one node one after another, and each spec
// leaves the node healthy for the next.
var _ = Describe("NVSentinel NIC health monitor", Label("nvsentinel", "nvsentinel-nic"), Ordered, func() {
	var (
		env      *nvsentinelEnv
		ib, eth  *nicTarget
		counters *nicTarget
	)

	BeforeAll(func(ctx SpecContext) {
		env = setupNVSentinel(ctx, "nvsentinel-nic")
		ib, eth = nicTargets(ctx, env)
		Expect(ib != nil || eth != nil).To(BeTrue(), "profile %s renders no RDMA port", env.profile)
		// Counters go to the first port the monitor computes on: an
		// InfiniBand one where the node has it.
		counters = firstOf(ib, eth)
		GinkgoWriter.Printf("faults go to %s: InfiniBand %v, Ethernet %v\n", env.node.Name, ib, eth)
	})

	It("raises InfiniBandStateCheck and cordons the node on an InfiniBand port down, and clears both on nic clear",
		Label("nvsentinel-port"), func(ctx SpecContext) {
			if ib == nil {
				Skip("profile " + env.profile + " has no InfiniBand port")
			}
			expectPortFault(ctx, env, *ib, "port", "--device", ib.device, "--port", ib.portArg(), "--state", "down")
		})

	It("raises EthernetStateCheck and cordons the node on an Ethernet port down, and clears both on nic clear",
		Label("nvsentinel-port"), func(ctx SpecContext) {
			if eth == nil {
				Skip("profile " + env.profile + " has no Ethernet port")
			}
			expectPortFault(ctx, env, *eth, "port", "--device", eth.device, "--port", eth.portArg(), "--state", "down")
		})

	It("raises EthernetStateCheck and cordons the node when an Ethernet port's interface goes down, and clears both on nic clear",
		Label("nvsentinel-port"), func(ctx SpecContext) {
			// On Ethernet the RDMA port follows its interface down, as on
			// mlx5 RoCE ports; an IPoIB interface going down changes nothing
			// NVSentinel reads.
			if eth == nil || eth.netdev == "" {
				Skip("profile " + env.profile + " has no Ethernet port with an interface")
			}
			expectPortFault(ctx, env, *eth, "netdev", "--name", eth.netdev, "--operstate", "down")
		})

	It("raises a fatal degradation check and cordons the node on link_downed, and clears both on --reset",
		Label("nvsentinel-counter"), func(ctx SpecContext) {
			t := *counters
			waitMonitorSaw(ctx, env, t)
			since := nicFault(ctx, env, "counter", "--device", t.device, "--port", t.portArg(), "--name", fatalCounter, "--add", "1")
			expectFatal(ctx, env, t.degradation, t.entity(), t.String(), since)
			nicFault(ctx, env, "counter", "--device", t.device, "--port", t.portArg(), "--name", fatalCounter, "--reset")
			expectCleared(ctx, env, t.degradation, t.entity())
		})

	It("warns about a port_rcv_errors rate without cordoning the node, and warns no more after --reset",
		Label("nvsentinel-counter"), func(ctx SpecContext) {
			t := *counters
			expectWarning(ctx, env, t, warningCounter,
				[]string{"--device", t.device, "--port", t.portArg()}, "--rate", warningRate)
		})

	It("warns about carrier_changes on an Ethernet interface without cordoning the node, and warns no more after --reset",
		Label("nvsentinel-counter"), func(ctx SpecContext) {
			// NVSentinel reads carrier_changes on Ethernet interfaces only.
			if eth == nil || eth.netdev == "" {
				Skip("profile " + env.profile + " has no Ethernet port with an interface")
			}
			t := *eth
			expectWarning(ctx, env, t, carrierCounter, []string{"--netdev", t.netdev}, "--add", carrierChanges)
		})

	It("raises InfiniBandCharDeviceCheck and cordons the node when a device's character devices go, and clears both on --clear",
		Label("nvsentinel-chardev"), func(ctx SpecContext) {
			// NVSentinel checks character devices of InfiniBand ports only;
			// vrnvl72's ports are all Ethernet.
			if ib == nil {
				Skip("profile " + env.profile + " has no InfiniBand port, whose character devices NVSentinel checks")
			}
			t := *ib
			waitMonitorSaw(ctx, env, t)
			dev := nvsentinel.Device(t.device)
			since := nicFault(ctx, env, "chardev", "--device", t.device)
			expectFatal(ctx, env, nvsentinel.InfiniBandCharDeviceCheck, dev, t.device, since)
			nicFault(ctx, env, "chardev", "--device", t.device, "--clear")
			expectCleared(ctx, env, nvsentinel.InfiniBandCharDeviceCheck, dev)
		})
})

// nicTargets picks, from the NICs the node renders, the first InfiniBand
// port and the first Ethernet port, by device name; nil where the profile
// has none.
func nicTargets(ctx context.Context, env *nvsentinelEnv) (ib, eth *nicTarget) {
	GinkgoHelper()
	nics := renderedNICs(ctx, env.h, env.profile)
	devices := slices.Clone(nics.Devices)
	slices.SortFunc(devices, func(a, b nicstate.RDMADevice) int { return naturalCompare(a.Name, b.Name) })
	perTechnology := devicesPerTechnology(devices)
	for _, d := range devices {
		for _, p := range d.Ports {
			t := &nicTarget{device: d.Name, port: p.Number, netdev: p.Netdev, devices: perTechnology[p.Technology]}
			switch p.Technology {
			case v1alpha1.NICTechnologyIB:
				t.state, t.degradation = nvsentinel.InfiniBandStateCheck, nvsentinel.InfiniBandDegradationCheck
				if ib == nil {
					ib = t
				}
			case v1alpha1.NICTechnologyRoCE:
				t.state, t.degradation = nvsentinel.EthernetStateCheck, nvsentinel.EthernetDegradationCheck
				if eth == nil {
					eth = t
				}
			case v1alpha1.NICTechnologyEFA:
				// NVSentinel's NIC monitor has no check for EFA ports.
			}
		}
	}
	return ib, eth
}

// devicesPerTechnology counts the devices with a port of each link layer.
func devicesPerTechnology(devices []nicstate.RDMADevice) map[v1alpha1.NICTechnology]int {
	n := map[v1alpha1.NICTechnology]int{}
	for _, d := range devices {
		seen := map[v1alpha1.NICTechnology]bool{}
		for _, p := range d.Ports {
			if !seen[p.Technology] {
				seen[p.Technology] = true
				n[p.Technology]++
			}
		}
	}
	return n
}

// naturalCompare orders mlx5_2 before mlx5_10.
func naturalCompare(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// firstOf is a unless it is nil.
func firstOf[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

// expectPortFault takes t down with the nvml-mock-ctl nic command fault,
// checks NVSentinel's fatal state check, the cordon and node_exporter, then
// clears every NIC fault and checks that all three recover.
func expectPortFault(ctx context.Context, env *nvsentinelEnv, t nicTarget, fault ...string) {
	GinkgoHelper()
	waitMonitorSaw(ctx, env, t)
	since := nicFault(ctx, env, fault...)
	expectFatal(ctx, env, t.state, t.entity(), t.String(), since)
	expectPortMetrics(ctx, env, t, false)

	By("nvml-mock-ctl nic clear")
	nicCtl(ctx, env, "clear")
	expectCleared(ctx, env, t.state, t.entity())
	expectPortMetrics(ctx, env, t, true)
}

// expectWarning changes counter on t, at what (its port or its interface)
// with action, and checks that NVSentinel warns with an Event and neither
// fails t's degradation check nor cordons the node. It then resets the
// counter and checks that no further warning comes: a reset ends the
// monitor's latch on the counter, so growth that went on would warn again.
func expectWarning(ctx context.Context, env *nvsentinelEnv, t nicTarget, counter string, what []string, action ...string) {
	GinkgoHelper()
	waitMonitorSaw(ctx, env, t)
	at := append(append([]string{"counter"}, what...), "--name", counter)
	since := nicFault(ctx, env, append(slices.Clone(at), action...)...)
	warnings := func(since time.Time) func() ([]nvsentinel.Event, error) {
		return func() ([]nvsentinel.Event, error) {
			events, err := nodeEvents(ctx, env)
			return nvsentinel.NonFatal(events, env.node.Name, t.degradation, t.entity(), since, counter), err
		}
	}
	Eventually(warnings(since)).WithContext(ctx).WithTimeout(nicSignalTimeout).WithPolling(config.PollInterval()).
		ShouldNot(BeEmpty(), "a %s Event for %s on %s", t.degradation, counter, t)
	Consistently(func() (nvsentinel.Node, error) { return nodeState(ctx, env) }).
		WithContext(ctx).WithTimeout(noCordonWindow).WithPolling(config.PollInterval()).
		Should(And(
			WithTransform(func(n nvsentinel.Node) bool { return n.Spec.Unschedulable }, BeFalse()),
			WithTransform(func(n nvsentinel.Node) bool { return n.Failing(t.degradation, t.entity()) }, BeFalse()),
		), "%s on %s is a warning: no fatal %s, no cordon", counter, t, t.degradation)

	reset := nicFault(ctx, env, append(at, "--reset")...)
	Consistently(warnings(reset)).WithContext(ctx).WithTimeout(noCordonWindow).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "no %s Event for %s on %s after --reset", t.degradation, counter, t)
}

// waitMonitorSaw waits until NVSentinel's NIC monitor reads the node's
// simulated NICs now and has reported t's state check healthy for t on a
// schedulable node. The monitor raises a fault only on a port it has seen
// healthy, and reports nothing before NVSentinel's platform connector is
// up. A node condition can be older than the monitor reading it, as after a
// node restart where the monitor started before Mokka's merged /sys, so the
// monitor must also have finished a poll since the wait began that
// discovered every device the node renders on t's link layer.
func waitMonitorSaw(ctx context.Context, env *nvsentinelEnv, t nicTarget) {
	GinkgoHelper()
	began := time.Now()
	Eventually(func() (string, error) {
		if why, err := monitorReads(ctx, env, t, began); why != "" || err != nil {
			return why, err
		}
		n, err := nodeState(ctx, env)
		if err != nil {
			return "", err
		}
		switch _, seen := n.Condition(t.state); {
		case !seen:
			return "no " + t.state + " condition yet", nil
		case n.Failing(t.state, t.entity()):
			return t.state + " fails " + t.String(), nil
		case n.Spec.Unschedulable:
			return "cordoned", nil
		}
		return "", nil
	}).WithContext(ctx).WithTimeout(nvsentinelSetupTimeout).WithPolling(config.PollInterval()).
		Should(BeEmpty(), "NVSentinel's NIC monitor reads the simulated NICs and reports %s healthy on a schedulable %s before the fault",
			t, env.node.Name)
}

// monitorReads says why the NIC monitor on the faulted node doesn't yet show
// that it reads the simulated NICs: a poll completed after since, whose
// t.state check discovered at least t.devices devices. It returns "" once
// it does.
func monitorReads(ctx context.Context, env *nvsentinelEnv, t nicTarget, since time.Time) (string, error) {
	text, err := nicMonitorMetrics(ctx, env)
	if err != nil {
		return "", err
	}
	node := map[string]string{"node": env.node.Name}
	polls, err := nvsentinel.Samples(text, "nic_health_monitor_poll_cycle_last_completed_timestamp_seconds", node)
	if err != nil {
		return "", err
	}
	if len(polls) == 0 || time.Unix(int64(slices.Max(polls)), 0).Before(since.Truncate(time.Second)) {
		return "the NIC monitor has completed no poll since " + since.Format(time.TimeOnly), nil
	}
	found, ok, err := nvsentinel.Gauge(text, "nic_health_monitor_devices_discovered",
		map[string]string{"node": env.node.Name, "check": t.state})
	switch {
	case err != nil:
		return "", err
	case !ok || int(found) < t.devices:
		return fmt.Sprintf("the NIC monitor's %s discovers %v devices, the node renders %d: it doesn't read the merged /sys",
			t.state, found, t.devices), nil
	}
	return "", nil
}

// nicFault runs nvml-mock-ctl nic with args on the faulted node and returns
// when it did, to the second, as Event timestamps go.
func nicFault(ctx context.Context, env *nvsentinelEnv, args ...string) time.Time {
	GinkgoHelper()
	since := time.Now().Truncate(time.Second)
	By("nvml-mock-ctl nic " + strings.Join(args, " "))
	nicCtl(ctx, env, args...)
	// A spec that fails leaves no fault behind for the next one.
	DeferCleanup(func(ctx SpecContext) { nicCtl(ctx, env, "clear") }) //nolint:contextcheck // Ginkgo cleanup ctx is intentionally distinct from the outer spec ctx
	return since
}

// nicCtl runs nvml-mock-ctl nic in the nvml-mock pod on the faulted node, as
// the suite injects GPU faults.
func nicCtl(ctx context.Context, env *nvsentinelEnv, args ...string) {
	GinkgoHelper()
	res, err := env.h.Kube.ExecQuiet(ctx, env.mock, append([]string{"nvml-mock-ctl", "nic"}, args...)...)
	Expect(err).NotTo(HaveOccurred(), "nvml-mock-ctl nic %s: %s", strings.Join(args, " "), res.Combined())
}

// expectFatal waits for check's node condition to fail entity, which what
// names, and for the node to be cordoned.
func expectFatal(ctx context.Context, env *nvsentinelEnv, check string, entity *regexp.Regexp, what string, since time.Time) {
	GinkgoHelper()
	Eventually(func() (nvsentinel.Node, error) { return nodeState(ctx, env) }).
		WithContext(ctx).WithTimeout(nicSignalTimeout).WithPolling(time.Second).
		Should(And(
			WithTransform(func(n nvsentinel.Node) bool { return n.Failing(check, entity) }, BeTrue()),
			WithTransform(func(n nvsentinel.Node) bool { return n.Spec.Unschedulable }, BeTrue()),
		), "NVSentinel fails %s for %s on %s and cordons it", check, entity, env.node.Name)
	AddReportEntry(fmt.Sprintf("%s for %s: condition and cordon after", check, what),
		time.Since(since).Round(time.Second).String())
}

// expectCleared waits for check's node condition to stop failing entity, and
// for the node to be uncordoned.
func expectCleared(ctx context.Context, env *nvsentinelEnv, check string, entity *regexp.Regexp) {
	GinkgoHelper()
	Eventually(func() (nvsentinel.Node, error) { return nodeState(ctx, env) }).
		WithContext(ctx).WithTimeout(nicSignalTimeout).WithPolling(time.Second).
		Should(And(
			WithTransform(func(n nvsentinel.Node) bool { return n.Failing(check, entity) }, BeFalse()),
			WithTransform(func(n nvsentinel.Node) bool { return n.Spec.Unschedulable }, BeFalse()),
		), "NVSentinel clears %s for %s on %s and uncordons it", check, entity, env.node.Name)
}

// expectPortMetrics waits for node_exporter on the faulted node to show t
// up or down: its RDMA port state, and on Ethernet its interface.
func expectPortMetrics(ctx context.Context, env *nvsentinelEnv, t nicTarget, up bool) {
	GinkgoHelper()
	wantState, wantUp := ibStateDown, 0.0
	if up {
		wantState, wantUp = ibStateActive, 1.0
	}
	type metric struct {
		name   string
		labels map[string]string
		want   float64
	}
	metrics := []metric{{"node_infiniband_state_id", map[string]string{"device": t.device, "port": t.portArg()}, wantState}}
	// An IPoIB interface exists in sysfs only, so node_exporter's netclass
	// collector lists Ethernet interfaces alone.
	if t.state == nvsentinel.EthernetStateCheck && t.netdev != "" {
		metrics = append(metrics, metric{"node_network_up", map[string]string{"device": t.netdev}, wantUp})
	}
	for _, m := range metrics {
		Eventually(func() (float64, error) {
			text, err := nodeExporterMetrics(ctx, env)
			if err != nil {
				return 0, err
			}
			v, ok, err := nvsentinel.Gauge(text, m.name, m.labels)
			if err == nil && !ok {
				err = fmt.Errorf("node_exporter on %s serves no %s%v", env.node.Name, m.name, m.labels)
			}
			return v, err
		}).WithContext(ctx).WithTimeout(nicSignalTimeout).WithPolling(time.Second).
			Should(Equal(m.want), "%s%v on %s", m.name, m.labels, env.node.Name)
	}
}

// nodeState reads the faulted node.
func nodeState(ctx context.Context, env *nvsentinelEnv) (nvsentinel.Node, error) {
	var n nvsentinel.Node
	err := env.h.Kube.GetJSON(ctx, &n, "node", env.node.Name)
	return n, err
}

// nodeEvents reads the Events NVSentinel records for the faulted node.
func nodeEvents(ctx context.Context, env *nvsentinelEnv) ([]nvsentinel.Event, error) {
	var list struct {
		Items []nvsentinel.Event `json:"items"`
	}
	err := env.h.Kube.GetJSON(ctx, &list, "events", "-n", nvsentinel.EventNamespace,
		"--field-selector", "involvedObject.kind=Node,involvedObject.name="+env.node.Name)
	return list.Items, err
}

// nicMonitorMetrics reads NVSentinel's NIC monitor's metrics on the faulted
// node through the API server's pod proxy.
func nicMonitorMetrics(ctx context.Context, env *nvsentinelEnv) (string, error) {
	pod, err := env.h.Kube.RunningPodOnNode(ctx, nvsentinelNamespace, "app.kubernetes.io/name="+nicMonitorName, env.node.Name)
	if err != nil {
		return "", err
	}
	out, err := env.h.Kube.GetRawQuiet(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/metrics",
		nvsentinelNamespace, pod, nicMonitorMetricsPort))
	if err != nil {
		return "", fmt.Errorf("read the NIC monitor's metrics on %s: %w: %s", env.node.Name, err, out)
	}
	return out, nil
}

// nodeExporterMetrics reads node_exporter's metrics on the faulted node
// through the API server's pod proxy.
func nodeExporterMetrics(ctx context.Context, env *nvsentinelEnv) (string, error) {
	pod, err := env.h.Kube.RunningPodOnNode(ctx, nodeExporterNamespace, "app.kubernetes.io/name="+nodeExporterName, env.node.Name)
	if err != nil {
		return "", err
	}
	out, err := env.h.Kube.GetRawQuiet(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/metrics",
		nodeExporterNamespace, pod, nodeExporterPort))
	if err != nil {
		return "", fmt.Errorf("read node_exporter's metrics on %s: %w: %s", env.node.Name, err, out)
	}
	return out, nil
}
