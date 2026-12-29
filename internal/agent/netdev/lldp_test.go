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
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// fakeLLDPD lists as neighbors what fakeLinks delivered on the ports it
// listens on.
type fakeLLDPD struct {
	links *fakeLinks

	mu        sync.Mutex
	ifaces    []string
	starts    [][]string
	sets      [][]string
	exit      chan error
	failStart error
	failSet   error
	// wedged makes a running lldpd leave every read unanswered.
	wedged bool
	// hold, when set, keeps Start waiting until it is closed.
	hold <-chan struct{}
}

func (l *fakeLLDPD) Start(ctx context.Context, ifaces []string) (<-chan error, error) {
	l.mu.Lock()
	hold := l.hold
	l.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.starts = append(l.starts, slices.Clone(ifaces))
	if l.failStart != nil {
		return nil, l.failStart
	}
	l.ifaces, l.exit = slices.Clone(ifaces), make(chan error, 1)
	return l.exit, nil
}

func (l *fakeLLDPD) SetInterfaces(_ context.Context, ifaces []string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets = append(l.sets, slices.Clone(ifaces))
	if l.ifaces == nil {
		return errors.New("connection refused")
	}
	if l.failSet != nil {
		return l.failSet
	}
	l.ifaces = slices.Clone(ifaces)
	return nil
}

func (l *fakeLLDPD) setList() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sets)
}

func (l *fakeLLDPD) setFailSet(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failSet = err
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
	if l.wedged {
		return nil, context.DeadlineExceeded
	}
	got := map[string][]neighbor{}
	for _, i := range l.ifaces {
		got[i] = append(got[i], l.links.heardAll(i)...)
	}
	return got, nil
}

func (l *fakeLLDPD) setWedged(w bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wedged = w
}

// holdStarts keeps every later start waiting until release is closed.
func (l *fakeLLDPD) holdStarts(release <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hold = release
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
// checks the TLVs every LLDPDU starts with, in their order. It matches on
// 802.1AB's type numbers, not the encoder's constants, so a wrong constant
// fails it.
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
		case 2: // Port ID
			n.Port = string(v[1:])
		case 3: // Time To Live
			ttl = binary.BigEndian.Uint16(v)
		case 5: // System Name
			n.Switch = string(v)
		case 0: // End of LLDPDU
			if len(types) < 4 || !slices.Equal(types[:3], []int{1, 2, 3}) { // Chassis ID, Port ID, TTL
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

// fakeClock is a clock that moves only when the test moves it.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// A port that misses its neighbor past the grace period is reported once,
// then its recovery. The grace period runs on a clock the test moves, so a
// slow machine never ends it before lldpd's neighbors are read.
func TestMissingNeighborsAreReportedAfterTheGracePeriod(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	clock := &fakeClock{now: time.Unix(1, 0)}
	s.now = clock.Now
	fake.muted["enp3s0f0np0"] = true
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()

	const want = "1 of 1 scale-out ports have no LLDP neighbor: enp3s0f0np0"
	require.Eventually(t, func() bool { return lldpReason(s) == want }, time.Second, time.Millisecond)
	require.Empty(t, ev.list(), "no Event within the grace period")

	clock.Add(s.timing.grace + time.Millisecond)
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
	// The component is set before the Event is recorded, so wait for it.
	events := []string{
		"Warning " + ReasonLLDPNeighborsMissing + ": " + want,
		"Normal " + ReasonLLDPNeighborsReady + ": 1 scale-out ports have an LLDP neighbor",
	}
	require.Eventually(t, func() bool { return slices.Equal(events, ev.list()) }, time.Second, time.Millisecond)
}

// lldpd that exits is reported, started again and read at once; one that
// can't start is retried. The restart waits until the test has seen the exit
// reported, so a slow machine never hides it.
func TestLLDPDIsStartedAgain(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	// Ready, the node is checked rarely; a restarted lldpd is read at once.
	s.timing.checkReady = time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)

	release := make(chan struct{})
	fakeD.holdStarts(release)
	fakeD.crash()
	require.Eventually(t, func() bool {
		return strings.HasPrefix(lldpReason(s), "lldpd isn't running: lldpd exited: signal: segmentation fault")
	}, time.Second, time.Millisecond)
	close(release)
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

// lldpd takes on the new scale-out ports when they change, without starting
// again, whether a port joins or leaves while another stays; it keeps running
// untouched when only a front-end port changes, and stops when none is left.
// Checks and periodic announcements wait an hour here, so a joining port
// hears its switch only through the announcement its join sends.
func TestLLDPDFollowsThePorts(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return len(fakeD.startList()) == 1 }, time.Second, time.Millisecond)

	st := ethernetState()
	first, ib, second := st.NICs.Netdevs[0], st.NICs.Netdevs[1], secondScaleOutPort()
	st.NICs.Netdevs = []nicstate.Netdev{first, ib}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Never(t, func() bool { return len(fakeD.startList()) > 1 || len(fakeD.setList()) > 0 },
		30*time.Millisecond, time.Millisecond, "the same scale-out ports keep the same lldpd")

	st.NICs.Netdevs = []nicstate.Netdev{first, ib, second}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return len(fakeD.setList()) == 1 }, time.Second, time.Millisecond)
	require.Equal(t, []string{"enp3s0f0np0", "enp3s0f1np1"}, fakeD.setList()[0])
	require.Len(t, fakeD.startList(), 1, "lldpd takes on a joining port without starting again")
	require.Eventually(t, func() bool {
		return slices.Contains(fake.heardAll("enp3s0f1np1"), neighbor{Switch: "leaf-plane1", Port: "swp1"})
	}, time.Second, time.Millisecond, "the joining port hears its switch at once")

	// The port a DRA driver moves into a pod leaves; the other one stays.
	st.NICs.Netdevs = []nicstate.Netdev{ib, second}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return len(fakeD.setList()) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, []string{"enp3s0f1np1"}, fakeD.setList()[1])
	require.Len(t, fakeD.startList(), 1, "lldpd lets a port go without starting again")

	st.NICs.Netdevs = []nicstate.Netdev{ib}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return !fakeD.running() }, time.Second, time.Millisecond)
}

// A port that moves into a pod and back leaves lldpd on both ports again.
func TestLLDPDTakesBackAPortThatReturns(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	both := ethernetState()
	both.NICs.Netdevs = append(both.NICs.Netdevs, secondScaleOutPort())
	require.NoError(t, s.Stage(t.Context(), both))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return len(fakeD.startList()) == 1 }, time.Second, time.Millisecond)

	away := ethernetState()
	away.NICs.Netdevs = []nicstate.Netdev{away.NICs.Netdevs[1], secondScaleOutPort()}
	require.NoError(t, s.Stage(t.Context(), away))
	require.Eventually(t, func() bool { return len(fakeD.setList()) == 1 }, time.Second, time.Millisecond)

	require.NoError(t, s.Stage(t.Context(), both))
	require.Eventually(t, func() bool { return len(fakeD.setList()) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, [][]string{{"enp3s0f1np1"}, {"enp3s0f0np0", "enp3s0f1np1"}}, fakeD.setList())
	require.Len(t, fakeD.startList(), 1)
}

// A port re-cabled under the same name gets its old switch's shutdown LLDPDU
// and its new switch's announcement at once, so lldpd never lists both, and
// keeps the same lldpd.
func TestARecabledPortDropsItsOldSwitch(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool {
		return slices.Equal(fake.heardAll("enp3s0f0np0"), []neighbor{{Switch: "leaf-plane0", Port: "swp1"}})
	}, time.Second, time.Millisecond)

	st := ethernetState()
	st.NICs.Netdevs[0].Peer = nicstate.Peer{Switch: "leaf-plane1", Port: "swp2"}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool {
		return slices.Equal(fake.heardAll("enp3s0f0np0"), []neighbor{{Switch: "leaf-plane1", Port: "swp2"}})
	}, time.Second, time.Millisecond, "the old switch is gone and the new one heard")
	require.Len(t, fakeD.startList(), 1, "the same ports keep the same lldpd")
}

// A port moved into a pod still hears its switch, so a new cable drops the
// old switch there too.
func TestAnAwayPortThatIsRecabledDropsItsOldSwitch(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.set("enp3s0f0np0", &link{Held: true, Away: true})
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	s.announceAll(lldpTTL)
	require.Equal(t, []neighbor{{Switch: "leaf-plane0", Port: "swp1"}}, fake.heardAll("enp3s0f0np0"))

	st := ethernetState()
	st.NICs.Netdevs[0].Peer = nicstate.Peer{Switch: "leaf-plane1", Port: "swp2"}
	require.NoError(t, s.Stage(t.Context(), st))
	require.Equal(t, []neighbor{{Switch: "leaf-plane1", Port: "swp2"}}, fake.heardAll("enp3s0f0np0"))
}

// A port handed back from another namespace arrives down: it rejoins the
// file at once and hears its switch as soon as it is set up.
func TestAPortBackFromAPodHearsItsSwitchOnceUp(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.check = time.Hour
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.set("enp3s0f0np0", &link{Held: true, Away: true})
	fake.setDown("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()

	fake.set("enp3s0f0np0", &link{MAC: "02:00:00:00:00:01", Held: true})
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0"}
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 2 }, time.Second, time.Millisecond)
	_, heard := fake.heardOn("enp3s0f0np0")
	require.False(t, heard, "a port that is down hears nothing")

	fake.setDown("enp3s0f0np0", false)
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Up: true}
	require.Eventually(t, func() bool { _, ok := fake.heardOn("enp3s0f0np0"); return ok }, time.Second, time.Millisecond)
}

// An announcement that misses a port that is down, as one just moved is, or
// whose tap went, is logged without a warning: it is the port's state, not a
// fault. Not parallel: it replaces the global logger.
func TestAnAnnouncementToADownOrGonePortDoesNotWarn(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	port := liveports.Port{Name: "enp3s0f0np0", Switch: "leaf-plane0", SwitchPort: "swp1"}
	send := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.sendLLDP(port, lldpTTL)
	}

	fake.setDown(port.Name, true)
	require.False(t, send(), "a port that is down")
	fake.setDown(port.Name, false)
	fake.set(port.Name, nil)
	require.False(t, send(), "a port whose tap went")
	require.Zero(t, logs.FilterMessage("LLDP announcement not sent").Len())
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

// A port that comes up in the node's namespace gets its switch's
// announcement at once; any other change to its link doesn't.
func TestAPortThatComesUpAnnounces(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return fake.sentCount() == 1 }, time.Second, time.Millisecond)

	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Up: true}
	require.Eventually(t, func() bool { return fake.sentCount() == 2 }, time.Second, time.Millisecond)
	s.linkEvents <- linkEvent{Name: "enP22p1s0f0np0", Up: true}
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0"}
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
	}{
		{"gate off", false, ethernetState(), "off: the NodeNetworkSurfaces feature gate is off"},
		{"no NIC slots", true, &agent.State{}, "off: the profile declares no NIC slots"},
		{"front-end only", true, &agent.State{NetworkSurfaces: true, NICs: nicstate.NICs{
			Instances: []nicstate.Instance{{Slot: "frontend0"}},
			Netdevs: []nicstate.Netdev{{Name: "enP22p1s0f0np0", Function: "0016:01:00.0", Slot: "frontend0",
				LinkLayer: nicstate.LinkLayerEthernet, Address: "02:00:00:00:00:03"}},
		}}, "off: no port has a switch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, ev := newSim(t, tc.enabled)
			fakeD := s.lldpd.(*fakeLLDPD)
			require.NoError(t, s.Stage(t.Context(), tc.state))
			stop := startRun(t, s)
			require.Eventually(t, func() bool { return lldpReason(s) == tc.reason }, time.Second, time.Millisecond)
			require.True(t, component(s, lldpName).OK)
			require.Empty(t, fakeD.startList())
			stop()
			require.Empty(t, ev.list())
		})
	}
}

func TestLLDPDU(t *testing.T) {
	t.Parallel()
	pdu := mustLLDPDU(t, "leaf-plane2", "swp4", lldpTTL)
	n, ttl, err := decodeLLDPDU(pdu)
	require.NoError(t, err)
	require.Equal(t, neighbor{Switch: "leaf-plane2", Port: "swp4"}, n)
	require.EqualValues(t, 120, ttl)
	require.Equal(t, []byte{0x02, 0x07, 0x04}, pdu[:3], "chassis ID TLV, 7 bytes, subtype MAC")
	// The first six bytes of SHA-256("mokka-standin-switch/leaf-plane2"), made
	// locally administered unicast; lldpcli shows them as 62:a2:31:57:b3:0a.
	chassis := []byte{0x62, 0xa2, 0x31, 0x57, 0xb3, 0x0a}
	require.Equal(t, chassis, pdu[3:9])
	require.Equal(t, chassis, mustLLDPDU(t, "leaf-plane2", "swp1", lldpTTL)[3:9], "the same chassis on every port of a switch")
	require.Equal(t, []byte{0x7a, 0x77, 0x1d, 0x59, 0x84, 0x85}, mustLLDPDU(t, "leaf-plane3", "swp4", lldpTTL)[3:9])

	shutdown := mustLLDPDU(t, "leaf-plane2", "swp4", 0)
	_, ttl, err = decodeLLDPDU(shutdown)
	require.NoError(t, err)
	require.Zero(t, ttl)
	require.Less(t, len(shutdown), len(pdu), "a shutdown LLDPDU carries only the mandatory TLVs")

	frame := lldpFrame([]byte{0x02, 0, 0, 0, 0, 0x09}, shutdown)
	require.Len(t, frame, minFrame)
	require.Equal(t, []byte{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}, frame[:6], "nearest-bridge group address")
	require.Equal(t, []byte{0x88, 0xcc}, frame[12:14], "LLDP EtherType")
}

func mustLLDPDU(t *testing.T, switchName, switchPort string, ttl uint16) []byte {
	t.Helper()
	pdu, err := lldpdu(switchName, switchPort, ttl)
	require.NoError(t, err)
	return pdu
}

// 802.1AB caps a chassis ID, port ID or system name at 255 octets, and the
// 9-bit TLV length couldn't hold much more without spilling into the type.
func TestLLDPDURefusesNamesOverTheLimit(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 256)
	_, err := lldpdu(long, "swp1", lldpTTL)
	require.ErrorContains(t, err, "switch name is 256 octets")
	_, err = lldpdu("leaf-plane0", long, lldpTTL)
	require.ErrorContains(t, err, "switch port name is 256 octets")

	n, _, err := decodeLLDPDU(mustLLDPDU(t, long[1:], long[1:], lldpTTL))
	require.NoError(t, err)
	require.Equal(t, neighbor{Switch: long[1:], Port: long[1:]}, n, "255 octets fit")
}

// A port whose switch name is too long sends no frame; the others still do.
func TestAPortWithATooLongSwitchNameSendsNothing(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.timing.checkPending, s.timing.checkReady = time.Hour, time.Hour
	st := ethernetState()
	st.NICs.Netdevs[0].Peer.Switch = strings.Repeat("a", 256)
	st.NICs.Netdevs[2].Peer = nicstate.Peer{Switch: "leaf-plane1", Port: "swp1"}
	require.NoError(t, s.Stage(t.Context(), st))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool {
		_, ok := fake.heardOn("enP22p1s0f0np0")
		return ok
	}, time.Second, time.Millisecond)
	require.Empty(t, fake.heardAll("enp3s0f0np0"))
}

// The LLDPDUs leaf-plane2 sends on swp4, written out by hand from IEEE
// 802.1AB: each TLV header is 7 bits of type and 9 bits of length.
func TestLLDPDUGolden(t *testing.T) {
	t.Parallel()
	chassis := []byte{
		0x02, 0x07, // Chassis ID, 7 octets
		0x04,                               // subtype 4: MAC address
		0x62, 0xa2, 0x31, 0x57, 0xb3, 0x0a, // leaf-plane2's chassis
	}
	port := []byte{
		0x04, 0x05, // Port ID, 5 octets
		0x05,                   // subtype 5: interface name
		0x73, 0x77, 0x70, 0x34, // "swp4"
	}
	end := []byte{0x00, 0x00} // End of LLDPDU

	full := slices.Concat(chassis, port, []byte{
		0x06, 0x02, // Time To Live, 2 octets
		0x00, 0x78, // 120 s
		0x08, 0x04, // Port Description, 4 octets
		0x73, 0x77, 0x70, 0x34, // "swp4"
		0x0a, 0x0b, // System Name, 11 octets
		0x6c, 0x65, 0x61, 0x66, 0x2d, 0x70, 0x6c, 0x61, 0x6e, 0x65, 0x32, // "leaf-plane2"
		0x0c, 0x15, // System Description, 21 octets
		0x4d, 0x6f, 0x6b, 0x6b, 0x61, 0x20, 0x73, 0x74, 0x61, 0x6e, 0x64, // "Mokka stand"
		0x2d, 0x69, 0x6e, 0x20, 0x73, 0x77, 0x69, 0x74, 0x63, 0x68, // "-in switch"
		0x0e, 0x04, // System Capabilities, 4 octets
		0x00, 0x14, // system: bridge (bit 2) and router (bit 4)
		0x00, 0x10, // enabled: router
	}, end)
	require.Equal(t, full, mustLLDPDU(t, "leaf-plane2", "swp4", 120))

	shutdown := slices.Concat(chassis, port, []byte{
		0x06, 0x02, // Time To Live, 2 octets
		0x00, 0x00, // 0: drop this neighbor now
	}, end)
	require.Equal(t, shutdown, mustLLDPDU(t, "leaf-plane2", "swp4", 0))

	src := []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x09}
	frame := slices.Concat(
		[]byte{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}, // nearest-bridge group address
		src,
		[]byte{0x88, 0xcc}, // LLDP EtherType
		shutdown,
		make([]byte, 60-14-len(shutdown)), // zero padding to the 60-octet minimum frame
	)
	require.Equal(t, frame, lldpFrame(src, shutdown))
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

// An lldpd that runs but stops answering is started again once three reads
// in a row fail; a good read in between starts the count again.
func TestAWedgedLLDPDIsStartedAgain(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	ctx := t.Context()
	require.NoError(t, s.Stage(ctx, ethernetState()))
	l := &lldpLoop{s: s, backoff: s.timing.restartMin}
	l.sync(ctx)
	require.Len(t, fakeD.startList(), 1)

	fakeD.setWedged(true)
	l.check(ctx)
	l.check(ctx)
	fakeD.setWedged(false)
	l.check(ctx)
	fakeD.setWedged(true)
	l.check(ctx)
	l.check(ctx)
	require.True(t, fakeD.running(), "no three failed reads in a row yet")
	require.Equal(t, "lldpd isn't running: lldpd doesn't answer: context deadline exceeded", lldpReason(s))

	l.check(ctx)
	require.False(t, fakeD.running(), "the third failed read in a row stops it")
	require.Equal(t, "lldpd isn't running: lldpd didn't answer 3 reads in a row: context deadline exceeded",
		lldpReason(s))
	require.NotNil(t, l.retry, "and starts it again after the backoff")

	fakeD.setWedged(false)
	l.retry = nil
	l.sync(ctx)
	require.Len(t, fakeD.startList(), 2)
	l.check(ctx)
	require.True(t, component(s, lldpName).OK)
}

// A port moved into a pod still hears its switch, though the node's lldpd
// no longer lists it.
func TestAnAwayPortStillHearsItsSwitch(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.set("enp3s0f0np0", &link{Held: true, Away: true})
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

// lldpd that can't take the new ports is started again on them: the node's
// neighbors come back, if later.
func TestLLDPDThatRefusesNewPortsIsStartedAgain(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	fakeD := s.lldpd.(*fakeLLDPD)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	stop := startRun(t, s)
	defer stop()
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)

	fakeD.setFailSet(errors.New("lldpcli: exit status 1"))
	st := ethernetState()
	st.NICs.Netdevs = append(st.NICs.Netdevs, secondScaleOutPort())
	require.NoError(t, s.Stage(t.Context(), st))
	require.Eventually(t, func() bool { return len(fakeD.startList()) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, [][]string{{"enp3s0f0np0", "enp3s0f1np1"}}, fakeD.setList())
	require.Equal(t, []string{"enp3s0f0np0", "enp3s0f1np1"}, fakeD.startList()[1])
	require.Eventually(t, func() bool { return component(s, lldpName).OK }, time.Second, time.Millisecond)
}

// secondScaleOutPort is a scale-out port beside ethernetState's one.
func secondScaleOutPort() nicstate.Netdev {
	return nicstate.Netdev{Name: "enp3s0f1np1", Function: "0000:03:00.1",
		Slot: "nic0", LinkLayer: nicstate.LinkLayerEthernet, Address: "02:00:00:00:00:02",
		Peer: nicstate.Peer{Switch: "leaf-plane1", Port: "swp1"}}
}

// The stand-in switch port's MAC is a locally administered unicast address,
// fixed per node port. The second name's hash has the multicast bit set, which
// the MAC must clear.
func TestSwitchPortMAC(t *testing.T) {
	t.Parallel()
	require.Equal(t, "22:4c:92:e7:92:59", switchPortMAC("enp3s0f0np0").String())
	require.Equal(t, "5e:fa:8b:a1:87:d1", switchPortMAC("enP22p1s0f0np0").String())
}
