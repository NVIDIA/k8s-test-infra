// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// fakeLLDPD lists as neighbors what fakeLinks delivered on the ports it
// listens on.
type fakeLLDPD struct {
	links *fakeLinks

	mu        sync.Mutex
	ifaces    []string
	starts    [][]string
	exit      chan error
	failStart error
}

func (l *fakeLLDPD) Start(_ context.Context, ifaces []string) (<-chan error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.starts = append(l.starts, slices.Clone(ifaces))
	if l.failStart != nil {
		return nil, l.failStart
	}
	l.ifaces, l.exit = slices.Clone(ifaces), make(chan error, 1)
	return l.exit, nil
}

func (l *fakeLLDPD) Stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ifaces = nil
}

func (l *fakeLLDPD) Neighbors(context.Context) (map[string][]neighbor, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ifaces == nil {
		return nil, errors.New("connection refused")
	}
	got := map[string][]neighbor{}
	for _, i := range l.ifaces {
		if n, ok := l.links.heardOn(i); ok {
			got[i] = append(got[i], n)
		}
	}
	return got, nil
}

// crash ends the running lldpd as if it exited by itself.
func (l *fakeLLDPD) crash() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ifaces = nil
	l.exit <- errors.New("signal: segmentation fault")
}

func (l *fakeLLDPD) startList() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.starts)
}

func (l *fakeLLDPD) running() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ifaces != nil
}

// decodeLLDPDU reads the switch, switch port and TTL out of an LLDPDU, and
// checks the TLVs every LLDPDU starts with, in their order.
func decodeLLDPDU(pdu []byte) (neighbor, uint16, error) {
	var n neighbor
	var ttl uint16
	var types []int
	for len(pdu) >= 2 {
		h := binary.BigEndian.Uint16(pdu)
		typ, size := int(h>>9), int(h&0x1ff)
		if len(pdu) < 2+size {
			return n, 0, errors.New("short TLV")
		}
		v := pdu[2 : 2+size]
		pdu = pdu[2+size:]
		types = append(types, typ)
		switch typ {
		case tlvPortID:
			n.Port = string(v[1:])
		case tlvTTL:
			ttl = binary.BigEndian.Uint16(v)
		case tlvSystemName:
			n.Switch = string(v)
		case tlvEnd:
			if len(types) < 4 || !slices.Equal(types[:3], []int{tlvChassisID, tlvPortID, tlvTTL}) {
				return n, 0, fmt.Errorf("TLVs %v", types)
			}
			return n, ttl, nil
		}
	}
	return n, 0, errors.New("no end TLV")
}

func startRun(t *testing.T, s *Simulator) (cancel func()) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return func() {
		stop()
		require.NoError(t, <-done)
	}
}

func lldpReason(s *Simulator) string { return component(s, lldpName).Reason }

// The node's lldpd listens on the scale-out port, its switch announces itself
// there, and the component is ready once lldpd lists it.
// A clean stop sends the shutdown LLDPDU before lldpd stops.
func TestLLDPNeighborsMakeTheNodeReady(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.False(t, component(s, lldpName).OK, "not ready before lldpd lists the neighbor")

	stop := startRun(t, s)
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)
	require.Equal(t, "1 scale-out ports have an LLDP neighbor", lldpReason(s))
	require.Equal(t, [][]string{{"enp3s0f0np0"}}, fakeD.startList())
	n, _ := fake.heardOn("enp3s0f0np0")
	require.Equal(t, neighbor{Switch: "leaf-plane0", Port: "swp1"}, n)
	_, ok := fake.heardOn("enP22p1s0f0np0")
	require.False(t, ok, "a front-end port has no switch")

	stop()
	_, ok = fake.heardOn("enp3s0f0np0")
	require.False(t, ok, "the switch said goodbye")
	require.False(t, fakeD.running())
	require.Empty(t, ev.list(), "no Event while ready within the grace period")
}

// A port that misses its neighbor past the grace period is reported once,
// then its recovery.
func TestMissingNeighborsAreReportedAfterTheGracePeriod(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	s.timing.grace = 20 * time.Millisecond
	fake.muted["enp3s0f0np0"] = true
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()

	const want = "1 of 1 scale-out ports have no LLDP neighbor: enp3s0f0np0"
	require.Eventually(t, func() bool { return len(ev.list()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, "Warning "+ReasonLLDPNeighborsMissing+": "+want, ev.list()[0])
	require.Equal(t, want, lldpReason(s))
	require.True(t, s.Ready(), "LLDP never fails the agent")
	sent := fake.sentCount()
	require.Eventually(t, func() bool { return fake.sentCount() > sent }, time.Second, time.Millisecond,
		"a missing neighbor gets its switch's announcement again")

	fake.mu.Lock()
	delete(fake.muted, "enp3s0f0np0")
	fake.mu.Unlock()
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)
	require.Equal(t, []string{
		"Warning " + ReasonLLDPNeighborsMissing + ": " + want,
		"Normal " + ReasonLLDPNeighborsReady + ": 1 scale-out ports have an LLDP neighbor",
	}, ev.list())
}

// lldpd that exits is reported, started again and read at once; one that
// can't start is retried.
func TestLLDPDIsStartedAgain(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	s.timing.restartMin, s.timing.restartMax = 50*time.Millisecond, 50*time.Millisecond
	// Ready, the node is checked rarely; a restarted lldpd is read at once.
	s.timing.checkReady = time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)

	fakeD.crash()
	require.Eventually(t, func() bool {
		return strings.HasPrefix(lldpReason(s), "lldpd isn't running: lldpd exited: signal: segmentation fault")
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)
	require.Len(t, fakeD.startList(), 2)
}

func TestLLDPDThatCantStartIsReported(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	fakeD.failStart = errors.New("lldpd didn't create its socket within 10s")
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()

	require.Eventually(t, func() bool { return len(fakeD.startList()) > 2 }, time.Second, time.Millisecond)
	require.Equal(t, "lldpd isn't running: lldpd didn't create its socket within 10s", lldpReason(s))
	require.False(t, component(s, lldpName).OK)
}

// lldpd restarts on the new scale-out ports when they change, keeps running
// when only a front-end port changes, and stops when none is left.
func TestLLDPDFollowsThePorts(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)

	st := ethernetState()
	st.NICs.Netdevs = st.NICs.Netdevs[:2]
	require.NoError(t, s.Stage(t.Context(), st))
	require.Never(t, func() bool { return len(fakeD.startList()) > 1 }, 30*time.Millisecond, time.Millisecond,
		"the same scale-out ports keep the same lldpd")

	st.NICs.Netdevs = append(st.NICs.Netdevs, nicstate.Netdev{Name: "enp3s0f1np1", Function: "0000:03:00.1",
		Slot: "nic0", LinkLayer: nicstate.LinkLayerEthernet, Address: "02:00:00:00:00:02",
		Peer: nicstate.Peer{Switch: "leaf-plane1", Port: "swp1"}})
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return len(fakeD.startList()) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, []string{"enp3s0f0np0", "enp3s0f1np1"}, fakeD.startList()[1])

	st.NICs.Netdevs = st.NICs.Netdevs[1:2]
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return !fakeD.running() }, time.Second, time.Millisecond)
}

// A port that gains a switch under the same name, as when a profile turns a
// front-end NIC into a scale-out one, gets lldpd at once.
func TestLLDPDStartsWhenAPortGainsASwitch(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	st := ethernetState()
	st.NICs.Netdevs = st.NICs.Netdevs[2:]
	require.NoError(t, s.Stage(t.Context(), st))
	stop := startRun(t, s)
	defer stop()
	require.Never(t, func() bool { return len(fakeD.startList()) > 0 }, 30*time.Millisecond, time.Millisecond)

	st.NICs.Netdevs[0].Peer = nicstate.Peer{Switch: "leaf-plane0", Port: "swp2"}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return len(fakeD.startList()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, []string{"enP22p1s0f0np0"}, fakeD.startList()[0])
}

// A far end that comes up gets its switch's announcement at once.
func TestAFarEndThatComesUpAnnounces(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return fake.sentCount() == 1 }, time.Second, time.Millisecond)

	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Far: true, Running: true}
	require.Eventually(t, func() bool { return fake.sentCount() == 2 }, time.Second, time.Millisecond)
	s.linkEvents <- linkEvent{Name: "enP22p1s0f0np0", Far: true, Running: true}
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Running: true}
	require.Never(t, func() bool { return fake.sentCount() > 2 }, 30*time.Millisecond, time.Millisecond)
}

// Nodes without scale-out ports, the default gb300's included, are
// LLDP-ready without lldpd.
func TestLLDPOnNodesWithoutScaleOutPorts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		enabled bool
		state   *agent.State
		reason  string
		lldpd   bool
	}{
		{"gate off", false, ethernetState(), "off: the NodeNetworkSurfaces feature gate is off", false},
		{"no NIC slots", true, &agent.State{}, "off: the profile declares no NIC slots", false},
		{"front-end only", true, &agent.State{NICs: nicstate.NICs{
			Instances: []nicstate.Instance{{Slot: "frontend0"}},
			Netdevs: []nicstate.Netdev{{Name: "enP22p1s0f0np0", Function: "0016:01:00.0", Slot: "frontend0",
				LinkLayer: nicstate.LinkLayerEthernet, Address: "02:00:00:00:00:03"}},
		}}, "off: no port has a switch", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, ev := newSim(t, tc.enabled)
			fakeD := s.lldpd.(*fakeLLDPD)
			require.NoError(t, s.Stage(t.Context(), tc.state))
			stop := startRun(t, s)
			require.Eventually(t, func() bool { return lldpReason(s) == tc.reason }, time.Second, time.Millisecond)
			require.True(t, component(s, lldpName).OK)
			if tc.lldpd {
				require.Eventually(t, func() bool { return len(fakeD.startList()) > 0 }, time.Second, time.Millisecond)
			} else {
				require.Empty(t, fakeD.startList())
			}
			stop()
			require.Empty(t, ev.list())
		})
	}
}

func TestLLDPDU(t *testing.T) {
	t.Parallel()
	pdu := lldpdu("leaf-plane2", "swp4", lldpTTL)
	n, ttl, err := decodeLLDPDU(pdu)
	require.NoError(t, err)
	require.Equal(t, neighbor{Switch: "leaf-plane2", Port: "swp4"}, n)
	require.EqualValues(t, 120, ttl)
	require.Equal(t, []byte{0x02, 0x07, 0x04}, pdu[:3], "chassis ID TLV, 7 bytes, subtype MAC")
	// The first six bytes of SHA-256("mokka-standin-switch/leaf-plane2"), made
	// locally administered unicast; lldpcli shows them as 62:a2:31:57:b3:0a.
	chassis := []byte{0x62, 0xa2, 0x31, 0x57, 0xb3, 0x0a}
	require.Equal(t, chassis, pdu[3:9])
	require.Equal(t, chassis, lldpdu("leaf-plane2", "swp1", lldpTTL)[3:9], "the same chassis on every port of a switch")
	require.Equal(t, []byte{0x7a, 0x77, 0x1d, 0x59, 0x84, 0x85}, lldpdu("leaf-plane3", "swp4", lldpTTL)[3:9])

	shutdown := lldpdu("leaf-plane2", "swp4", 0)
	_, ttl, err = decodeLLDPDU(shutdown)
	require.NoError(t, err)
	require.Zero(t, ttl)
	require.Less(t, len(shutdown), len(pdu), "a shutdown LLDPDU carries only the mandatory TLVs")

	frame := lldpFrame([]byte{0x02, 0, 0, 0, 0, 0x09}, shutdown)
	require.Len(t, frame, minFrame)
	require.Equal(t, []byte(lldpMulticast), frame[:6])
	require.Equal(t, []byte{0x88, 0xcc}, frame[12:14])
}

func TestParseNeighbors(t *testing.T) {
	t.Parallel()
	out := `{"lldp": [{"interface": [
	  {"name": "enp3s0f0np0", "via": "LLDP", "rid": "1", "age": "0 day, 00:00:05",
	   "chassis": [{"id": [{"type": "mac", "value": "02:11:22:33:44:55"}], "name": [{"value": "leaf-plane0"}],
	                "descr": [{"value": "Mokka stand-in switch"}]}],
	   "port": [{"id": [{"type": "ifname", "value": "swp1"}], "descr": [{"value": "swp1"}], "ttl": [{"value": "120"}]}]},
	  {"name": "enp3s0f1np1", "via": "LLDP", "rid": "2",
	   "chassis": [{"id": [{"type": "mac", "value": "02:11:22:33:44:66"}]}],
	   "port": [{"id": [{"type": "ifname", "value": "swp1"}]}]}
	]}]}`
	got, err := parseNeighbors([]byte(out))
	require.NoError(t, err)
	require.Equal(t, map[string][]neighbor{
		"enp3s0f0np0": {{Switch: "leaf-plane0", Port: "swp1"}},
		"enp3s0f1np1": {{Port: "swp1"}},
	}, got)

	got, err = parseNeighbors([]byte(`{"lldp": [{}]}`))
	require.NoError(t, err)
	require.Empty(t, got, "lldpd with no neighbors")
	_, err = parseNeighbors([]byte("lldpcli: unable to connect"))
	require.Error(t, err)
}

// A scale-out port that couldn't be created is netdev's to report: lldp
// neither waits for its neighbor nor records an Event for it.
func TestLLDPLeavesAMissingPortToNetdev(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	s.timing.grace = 0
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()

	require.Eventually(t, func() bool {
		return lldpReason(s) == "off: no scale-out port is in the node's network namespace; the netdev component says why"
	}, time.Second, time.Millisecond)
	require.True(t, component(s, lldpName).OK)
	for _, e := range ev.list() {
		require.NotContains(t, e, ReasonLLDPNeighborsMissing)
	}
}

// With no port to run lldpd on, the check waits the long interval.
func TestLLDPCheckIdlesWithoutPorts(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), &agent.State{}))
	l := &lldpLoop{s: s}
	require.Equal(t, s.timing.checkReady, l.check(t.Context()))
}

// A check that reads lldpd's neighbors resets the wait before the next
// restart, so an lldpd that ran well isn't held back by old failures.
func TestLLDPCheckResetsTheRestartBackoff(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	l := &lldpLoop{s: s, backoff: s.timing.restartMin}
	l.failed(errors.New("boom"))
	l.failed(errors.New("boom"))
	require.Equal(t, 4*s.timing.restartMin, l.backoff)

	exited, err := s.lldpd.Start(t.Context(), []string{"enp3s0f0np0"})
	require.NoError(t, err)
	l.exited = exited
	l.check(t.Context())
	require.Equal(t, s.timing.restartMin, l.backoff)
}

// A port moved into a pod still hears its switch, though the node's lldpd
// no longer lists it.
func TestAnAwayPortStillHearsItsSwitch(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.set("enp3s0f0np0", &link{Paired: true, Away: true})
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	sent := fake.sentCount()

	s.announceAll(lldpTTL)
	require.Equal(t, sent+1, fake.sentCount())
	require.Equal(t, "off: no scale-out port is in the node's network namespace; the netdev component says why",
		lldpReason(s))
}

// A clean exit is reported as one, not as a missing error.
func TestExitErrorNamesACleanExit(t *testing.T) {
	t.Parallel()
	require.EqualError(t, fmt.Errorf("lldpd exited: %w", exitError(nil)), "lldpd exited: exit status 0")
	other := errors.New("signal: killed")
	require.Equal(t, other, exitError(other))
}
