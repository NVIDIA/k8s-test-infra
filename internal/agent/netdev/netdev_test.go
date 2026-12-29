// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

// fakeLinks keeps links in memory and records the order of what it does.
type fakeLinks struct {
	mu      sync.Mutex
	links   map[string]link
	foreign map[string]bool
	failing map[string]error
	ops     []string
	tries   int
	closed  bool
	// heard holds the neighbors each port got an LLDPDU from, as lldpd
	// keeps them: by chassis and port ID, until a shutdown LLDPDU from the
	// same pair. muted ports drop what is sent on them; down ones refuse
	// it, as a tap that isn't up does.
	heard map[string]map[string]neighbor
	muted map[string]bool
	down  map[string]bool
	sent  int
	// onDelete, when set, runs before a link is deleted.
	onDelete func(name string)
}

func newFakeLinks() *fakeLinks {
	return &fakeLinks{
		links: map[string]link{}, foreign: map[string]bool{}, failing: map[string]error{},
		heard: map[string]map[string]neighbor{}, muted: map[string]bool{}, down: map[string]bool{},
	}
}

func (f *fakeLinks) List() (map[string]link, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.links), nil
}

func (f *fakeLinks) Create(name, mac string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries++
	if f.foreign[name] {
		return errForeignLink
	}
	if err := f.failing[name]; err != nil {
		return err
	}
	f.links[name] = link{MAC: mac, Held: true}
	f.ops = append(f.ops, "create "+name)
	return nil
}

func (f *fakeLinks) SetUp(name string, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.foreign[name] {
		return errForeignLink
	}
	if l, ok := f.links[name]; !ok || l.Away || f.down[name] == !up {
		return nil
	}
	f.down[name] = !up
	f.ops = append(f.ops, fmt.Sprintf("up %s %t", name, up))
	return nil
}

func (f *fakeLinks) Delete(name string) error {
	if f.onDelete != nil {
		f.onDelete(name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.links, name)
	f.ops = append(f.ops, "delete "+name)
	return nil
}

func (f *fakeLinks) SendLLDP(name string, pdu []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.links[name]; !ok {
		return fmt.Errorf("no tap for port %s: %w", name, errPortGone)
	}
	if f.down[name] {
		return errPortDown
	}
	f.sent++
	if f.muted[name] {
		return nil
	}
	n, ttl, err := decodeLLDPDU(pdu)
	if err != nil {
		return err
	}
	// The chassis ID's value follows its 2-octet header and subtype.
	key := fmt.Sprintf("%x/%s", pdu[3:9], n.Port)
	if ttl == 0 {
		delete(f.heard[name], key)
		return nil
	}
	if f.heard[name] == nil {
		f.heard[name] = map[string]neighbor{}
	}
	f.heard[name][key] = n
	return nil
}

// heardOn returns the neighbor a port holds, when it holds one.
func (f *fakeLinks) heardOn(name string) (neighbor, bool) {
	all := f.heardAll(name)
	if len(all) == 0 {
		return neighbor{}, false
	}
	return all[0], true
}

// heardAll returns every neighbor a port holds, sorted.
func (f *fakeLinks) heardAll(name string) []neighbor {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := slices.Collect(maps.Values(f.heard[name]))
	slices.SortFunc(all, func(a, b neighbor) int { return strings.Compare(a.Switch+"/"+a.Port, b.Switch+"/"+b.Port) })
	return all
}

func (f *fakeLinks) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent
}

func (f *fakeLinks) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	// Closing the descriptors deletes the taps this agent holds.
	maps.DeleteFunc(f.links, func(_ string, l link) bool { return l.Held })
	return nil
}

func (f *fakeLinks) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.links))
}

type recordedEvents struct {
	mu     sync.Mutex
	events []string
}

func (r *recordedEvents) Warning(reason, msg string) { r.add("Warning " + reason + ": " + msg) }
func (r *recordedEvents) Normal(reason, msg string)  { r.add("Normal " + reason + ": " + msg) }
func (r *recordedEvents) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordedEvents) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func newSim(t *testing.T, enabled bool) (*Simulator, *fakeLinks, *recordedEvents) {
	t.Helper()
	fake := newFakeLinks()
	ev := &recordedEvents{}
	s, err := New(host.New(t.TempDir()), Options{Enabled: enabled, Events: ev, Board: health.NewBoard()})
	require.NoError(t, err)
	s.open = func(chan<- linkEvent) (links, error) { return fake, nil }
	s.lldpd = &fakeLLDPD{links: fake}
	s.timing = lldpTiming{
		interval: time.Hour, checkPending: time.Millisecond, checkReady: 5 * time.Millisecond,
		grace: time.Hour, restartMin: time.Millisecond, restartMax: 5 * time.Millisecond,
	}
	return s, fake, ev
}

// ethernetState is a node with one scale-out Ethernet port, one front-end
// Ethernet port and one IPoIB netdev.
func ethernetState() *agent.State {
	return &agent.State{NetworkSurfaces: true, NICs: nicstate.NICs{
		Instances: []nicstate.Instance{{Slot: "nic0", GPUs: []int32{0}}, {Slot: "frontend0"}},
		Netdevs: []nicstate.Netdev{
			{Name: "enp3s0f0np0", Function: "0000:03:00.0", Slot: "nic0", LinkLayer: nicstate.LinkLayerEthernet,
				Address: "02:00:00:00:00:01", Peer: nicstate.Peer{Switch: "leaf-plane0", Port: "swp1"}},
			{Name: "ibp4s0", Function: "0000:04:00.0", Slot: "nic0", LinkLayer: nicstate.LinkLayerInfiniBand,
				Address: "00:00:10:49:fe:80:00:00:00:00:00:00:02:00:00:00:00:00:00:02"},
			{Name: "enP22p1s0f0np0", Function: "0016:01:00.0", Slot: "frontend0", LinkLayer: nicstate.LinkLayerEthernet,
				Address: "02:00:00:00:00:03"},
		},
	}}
}

// component is a /readyz component as the agent shows it.
func component(s *Simulator, n string) health.Probe {
	var p health.Probe
	s.board.Merge(&p)
	return p.Components[n]
}

// readPorts reads the live-ports file as a reader without the staging lock
// does: again when the file isn't one Write left.
func readPorts(t *testing.T, s *Simulator) []liveports.Port {
	t.Helper()
	for {
		ports, err := liveports.Read(s.path)
		if errors.Is(err, liveports.ErrPartial) {
			continue
		}
		require.NoError(t, err)
		return ports
	}
}

func TestStageCreatesATapPerEthernetPortAndListsIt(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)

	require.NoError(t, s.Stage(t.Context(), ethernetState()))

	require.Equal(t, []string{"enP22p1s0f0np0", "enp3s0f0np0"}, fake.names(), "an IPoIB netdev is no tap")
	require.Equal(t, []liveports.Port{
		{Name: "enp3s0f0np0", MAC: "02:00:00:00:00:01", Function: "0000:03:00.0", Switch: "leaf-plane0", SwitchPort: "swp1"},
		{Name: "enP22p1s0f0np0", MAC: "02:00:00:00:00:03", Function: "0016:01:00.0"},
	}, readPorts(t, s), "a front-end port has a tap and no peer")
	require.Equal(t, "2 network ports", component(s, name).Reason)
	require.True(t, component(s, name).OK)
}

func TestStageIsIdempotent(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.ops = nil

	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.Empty(t, fake.ops)
}

// A node with nothing to show gets no namespace, no link and no file.
func TestNothingRunsWithoutEthernetPortsOrWithTheGateOff(t *testing.T) {
	t.Parallel()
	for caseName, c := range map[string]struct {
		enabled bool
		state   *agent.State
		reason  string
	}{
		"gate off": {false, ethernetState(), "off: the NodeNetworkSurfaces feature gate is off"},
		"no slots": {true, &agent.State{}, "off: the profile declares no NIC slots"},
		// A rejected declaration with nothing kept: the surfaces are on, so
		// the reason comes from the NICs, not from the slots.
		"no NICs resolved": {true, &agent.State{NetworkSurfaces: true}, "off: no NICs resolved; see the nics component"},
		"InfiniBand":       {true, &agent.State{NetworkSurfaces: true, NICs: nicstate.NICs{Instances: []nicstate.Instance{{Slot: "nic0"}}}}, "off: no Ethernet ports, the node's NICs run InfiniBand"},
	} {
		t.Run(caseName, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newSim(t, c.enabled)
			opened := false
			s.open = func(chan<- linkEvent) (links, error) { opened = true; return newFakeLinks(), nil }

			require.NoError(t, s.Stage(t.Context(), c.state))
			require.NoError(t, s.Discard(t.Context()))

			require.False(t, opened)
			require.NoFileExists(t, s.path)
			require.Equal(t, c.reason, component(s, name).Reason)
			require.True(t, component(s, name).OK)
		})
	}
}

// A port that goes leaves the file before its tap goes.
func TestARemovedPortLeavesTheFileBeforeItsTap(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.onDelete = func(n string) {
		for _, p := range readPorts(t, s) {
			require.NotEqual(t, n, p.Name, "%s still listed while its tap is deleted", n)
		}
	}

	next := ethernetState()
	next.NICs.Netdevs = next.NICs.Netdevs[:2]
	require.NoError(t, s.Stage(t.Context(), next))

	require.Equal(t, []string{"enp3s0f0np0"}, fake.names())
	require.Len(t, readPorts(t, s), 1)
}

// A changed MAC re-creates the port; a changed peer only rewrites its line.
func TestChangedPortsAreRecreatedOnlyWhenTheirLinkChanges(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.ops = nil

	next := ethernetState()
	next.NICs.Netdevs[0].Peer.Port = "swp9"
	next.NICs.Netdevs[2].Address = "02:00:00:00:00:09"
	require.NoError(t, s.Stage(t.Context(), next))

	require.Equal(t, []string{"delete enP22p1s0f0np0", "create enP22p1s0f0np0"}, fake.ops)
	ports := readPorts(t, s)
	require.Equal(t, "swp9", ports[0].SwitchPort)
	require.Equal(t, "02:00:00:00:00:09", ports[1].MAC)
}

// A link of Mokka's that isn't declared, or that this agent doesn't hold, such
// as an earlier agent's veth, is left over and is replaced.
func TestLeftoverLinksAreReplaced(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	fake.links["enp3s0f0np0"] = link{MAC: "02:00:00:00:00:01", Held: false}
	fake.links["enpstray"] = link{MAC: "02:00:00:00:00:99", Held: true}

	require.NoError(t, s.Stage(t.Context(), ethernetState()))

	require.Equal(t, []string{"enP22p1s0f0np0", "enp3s0f0np0"}, fake.names())
	require.True(t, fake.links["enp3s0f0np0"].Held)
}

// A port that can't be created degrades the node: the agent stays ready, the
// netdev component says which port is missing, an Event reports it once, and
// another once it recovers.
func TestAPortThatCantBeCreatedIsReportedNotFailed(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	fake.foreign["enp3s0f0np0"] = true

	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.NoError(t, s.Stage(t.Context(), ethernetState()))

	require.True(t, s.Ready())
	const want = "1 of 2 network ports not created: enp3s0f0np0: a link with this name exists and is not Mokka's"
	require.Equal(t, want, component(s, name).Reason)
	require.False(t, component(s, name).OK)
	require.Equal(t, []liveports.Port{{Name: "enP22p1s0f0np0", MAC: "02:00:00:00:00:03", Function: "0016:01:00.0"}},
		readPorts(t, s), "a port without its tap is not listed")

	delete(fake.foreign, "enp3s0f0np0")
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.True(t, component(s, name).OK)
	require.Equal(t, []string{
		"Warning " + ReasonPortNotCreated + ": " + want,
		"Normal " + ReasonPortsCreated + ": all 2 network ports created",
	}, ev.list())
}

// The ports an earlier agent listed died with it: its file is emptied even
// when this agent can't open the namespaces.
func TestPortsAreReportedWhenTheNamespaceCantBeOpened(t *testing.T) {
	t.Parallel()
	s, _, ev := newSim(t, true)
	s.open = func(chan<- linkEvent) (links, error) { return nil, errors.New("operation not permitted") }
	require.NoError(t, liveports.Write(s.path, []liveports.Port{{Name: "gone0", MAC: "02:00:00:00:00:42", Function: "0000:09:00.0"}}))

	require.NoError(t, s.Stage(t.Context(), ethernetState()))

	require.False(t, component(s, name).OK)
	require.Len(t, ev.list(), 1)
	require.Empty(t, readPorts(t, s))
}

// Discard empties the file before deleting the taps and releases the
// links; an earlier agent's file is emptied on the first Stage.
func TestDiscardRemovesEverything(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, liveports.Write(s.path, []liveports.Port{{Name: "gone0", MAC: "02:00:00:00:00:42", Function: "0000:09:00.0"}}))

	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.Len(t, readPorts(t, s), 2, "the earlier agent's line is gone")

	fake.onDelete = func(string) { require.Empty(t, readPorts(t, s)) }
	require.NoError(t, s.Discard(t.Context()))
	require.Empty(t, fake.names())
	require.True(t, fake.closed)
	require.FileExists(t, s.path)
	require.Empty(t, readPorts(t, s))
}

// creates counts the times the fake created a port.
func (f *fakeLinks) creates(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, op := range f.ops {
		if op == "create "+name {
			n++
		}
	}
	return n
}

func (f *fakeLinks) set(name string, l *link) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l == nil {
		delete(f.links, name)
		return
	}
	f.links[name] = *l
}

func (f *fakeLinks) setDown(name string, down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down[name] = down
}

func (f *fakeLinks) setForeign(name string, foreign bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.foreign[name] = foreign
}

func runSim(t *testing.T, s *Simulator) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
}

// A port deleted outside Mokka is created again by netdev alone. Changes to
// other links, and an event from a link already replaced, change nothing.
func TestADeletedPortIsCreatedAgain(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.check = time.Hour
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	runSim(t, s)

	s.linkEvents <- linkEvent{Name: "eth0", Deleted: true}
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0"}
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Deleted: true} // the port is still there
	require.Never(t, func() bool { return fake.creates("enp3s0f0np0") > 1 }, 50*time.Millisecond, time.Millisecond)

	fake.set("enp3s0f0np0", nil)
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Lost: true, Deleted: true}
	require.Eventually(t, func() bool { return fake.creates("enp3s0f0np0") == 2 }, time.Second, time.Millisecond)
	require.True(t, component(s, name).OK)
}

// A port Run adds to the live-ports file tells the agent, so the parts that
// read the file follow it; one it creates again without changing the file
// doesn't.
func TestAPortThatJoinsTheFileLaterTellsTheAgent(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.check = 10 * time.Millisecond
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	runSim(t, s)
	// One goroutine takes the changes and counts them: a condition that
	// took them itself could take one after require.Never returned, as
	// Never doesn't wait for the last check it started.
	var changes atomic.Int32
	go func() {
		for {
			select {
			case <-t.Context().Done():
				return
			case <-s.LivePortsChanged():
				changes.Add(1)
			}
		}
	}()
	changed := func(n int32) func() bool { return func() bool { return changes.Load() > n } }
	require.Never(t, changed(0), 50*time.Millisecond, time.Millisecond, "Stage's own file isn't a change")

	fake.setForeign("enp3s0f0np0", false)
	require.Eventually(t, changed(0), time.Second, time.Millisecond)
	require.Len(t, readPorts(t, s), 2)

	fake.set("enP22p1s0f0np0", nil)
	require.Eventually(t, func() bool { return fake.creates("enP22p1s0f0np0") == 2 }, time.Second, time.Millisecond)
	require.Never(t, changed(1), 50*time.Millisecond, time.Millisecond, "the file still lists it")

	// A leftover link beside a deleted port takes a reconcile to remove,
	// which lists the same ports.
	fake.set("enpstray", &link{MAC: "02:00:00:00:00:99", Held: true})
	fake.set("enP22p1s0f0np0", nil)
	require.Eventually(t, func() bool { return !slices.Contains(fake.names(), "enpstray") }, time.Second, time.Millisecond)
	require.Equal(t, 3, fake.creates("enP22p1s0f0np0"))
	require.Never(t, changed(1), 50*time.Millisecond, time.Millisecond, "a reconcile that leaves the file as it was")
}

// Without the agent's board, the netdev component would never reach /readyz.
func TestNewNeedsTheBoard(t *testing.T) {
	t.Parallel()
	_, err := New(host.New(t.TempDir()), Options{Enabled: true})
	require.ErrorContains(t, err, "Board is required")
}

// A port that couldn't be created is created once the link in its way goes.
// The event of this agent's tap going doesn't count: the node's link is what was
// in the way.
func TestAPortIsCreatedOnceTheLinkInItsWayGoes(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.check = time.Hour
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	runSim(t, s)

	fake.setForeign("enp3s0f0np0", false)
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Lost: true, Deleted: true}
	require.Never(t, func() bool { return component(s, name).OK }, 50*time.Millisecond, time.Millisecond)

	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Deleted: true}
	require.Eventually(t, func() bool { return component(s, name).OK }, time.Second, time.Millisecond)
	require.Len(t, readPorts(t, s), 2)
}

// The periodic check creates a port that couldn't be created and a live one
// whose deletion went unseen, and does nothing while every port is there.
func TestMissingPortsAreCreatedLater(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.check = 10 * time.Millisecond
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	runSim(t, s)

	fake.setForeign("enp3s0f0np0", false)
	require.Eventually(t, func() bool { return component(s, name).OK }, time.Second, time.Millisecond,
		"the check retries a missing port")
	require.Never(t, func() bool { return fake.creates("enp3s0f0np0") > 1 }, 50*time.Millisecond, time.Millisecond,
		"nothing missing, nothing created")

	fake.set("enp3s0f0np0", nil) // its event was lost
	require.Eventually(t, func() bool { return fake.creates("enp3s0f0np0") == 2 }, time.Second, time.Millisecond)
}

// The check changes the live-ports file only under the staging lock, and
// takes it only for that: a port that stays blocked, or a deleted one it
// creates again, leaves NRI's decisions alone.
func TestTheCheckTakesTheStagingLockOnlyToChangeTheFile(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.opts.StagingLockPath = filepath.Join(t.TempDir(), staginggate.FileName)
	s.check = 10 * time.Millisecond
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	lock, err := staginggate.Exclusive(t.Context(), s.opts.StagingLockPath)
	require.NoError(t, err)
	runSim(t, s)

	tries := func() int { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.tries }
	before := tries()
	require.Eventually(t, func() bool { return tries() > before+2 }, time.Second, time.Millisecond,
		"a blocked port is tried on every check without the lock")
	fake.set("enP22p1s0f0np0", nil)
	require.Eventually(t, func() bool { return fake.creates("enP22p1s0f0np0") == 2 }, time.Second, time.Millisecond,
		"a deleted port the file lists comes back without the lock")

	fake.setForeign("enp3s0f0np0", false)
	require.Eventually(t, func() bool { return fake.creates("enp3s0f0np0") == 1 }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return len(readPorts(t, s)) > 1 }, 100*time.Millisecond, time.Millisecond,
		"the file waits for the lock")
	require.NoError(t, lock.Close())
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 2 }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return component(s, name).OK }, time.Second, time.Millisecond,
		"the component follows the file")
}

// While the node's namespace can't be opened, the check tries again without
// the staging lock, and takes the lock once, to list the ports, when the open
// works.
func TestTheCheckOpensTheNamespaceWithoutTheStagingLock(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	s.opts.StagingLockPath = "staging.lock"
	s.check = 10 * time.Millisecond
	var mu sync.Mutex
	opens, locks := 0, 0
	openErr := errors.New("operation not permitted")
	s.open = func(chan<- linkEvent) (links, error) {
		mu.Lock()
		defer mu.Unlock()
		opens++
		if openErr != nil {
			return nil, openErr
		}
		return fake, nil
	}
	s.exclusive = func(context.Context, string) (io.Closer, error) {
		mu.Lock()
		defer mu.Unlock()
		locks++
		return io.NopCloser(nil), nil
	}
	count := func() (int, int) { mu.Lock(); defer mu.Unlock(); return opens, locks }
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.False(t, component(s, name).OK)
	runSim(t, s)

	require.Eventually(t, func() bool { o, _ := count(); return o > 3 }, time.Second, time.Millisecond)
	_, l := count()
	require.Zero(t, l, "no lock while the open fails")

	mu.Lock()
	openErr = nil
	mu.Unlock()
	require.Eventually(t, func() bool { return component(s, name).OK }, time.Second, time.Millisecond)
	require.Len(t, readPorts(t, s), 2)
	require.Never(t, func() bool { _, l := count(); return l != 1 }, 50*time.Millisecond, time.Millisecond,
		"one lock, to list the ports")
}

// A file another writer changed, as an agent being replaced empties it after
// this one wrote it, is written again under the staging lock on the next
// check.
func TestTheCheckRestoresAFileAnotherWriterChanged(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	s.opts.StagingLockPath = filepath.Join(t.TempDir(), staginggate.FileName)
	s.check = 10 * time.Millisecond
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	want := readPorts(t, s)
	require.Len(t, want, 2)
	lock, err := staginggate.Exclusive(t.Context(), s.opts.StagingLockPath)
	require.NoError(t, err)
	runSim(t, s)

	require.NoError(t, liveports.Write(s.path, nil))
	require.Never(t, func() bool { return len(readPorts(t, s)) > 0 }, 50*time.Millisecond, time.Millisecond,
		"the file waits for the lock")
	require.NoError(t, lock.Close())
	require.Eventually(t, func() bool { return slices.Equal(readPorts(t, s), want) }, time.Second, time.Millisecond)
	require.True(t, component(s, name).OK)
}

// A port moved into another namespace, as dranet moves one into a pod, is
// away: it leaves the file and is not created again; it rejoins the file
// when it comes back, and is created again once it is gone.
func TestAPortMovedIntoAPodIsAwayNotMissing(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	s.check = 10 * time.Millisecond
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	runSim(t, s)

	fake.set("enp3s0f0np0", &link{Held: true, Away: true})
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0", Deleted: true}
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 1 }, time.Second, time.Millisecond)
	// Run sets the component after it writes the file, so the component
	// may still be behind the file here.
	away := health.Probe{OK: true, Reason: "2 network ports, 1 in another network namespace"}
	require.EventuallyWithT(t, func(c *assert.CollectT) { require.Equal(c, away, component(s, name)) },
		time.Second, time.Millisecond)
	require.Never(t, func() bool {
		p := component(s, name)
		return fake.creates("enp3s0f0np0") > 1 || p.OK != away.OK || p.Reason != away.Reason
	}, 100*time.Millisecond, time.Millisecond, "the port stays away and is not created again")
	require.Empty(t, ev.list(), "nothing is missing")

	fake.set("enp3s0f0np0", &link{MAC: "02:00:00:00:00:01", Held: true})
	s.linkEvents <- linkEvent{Name: "enp3s0f0np0"}
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 2 }, time.Second, time.Millisecond)
	require.Equal(t, 1, fake.creates("enp3s0f0np0"))

	fake.set("enp3s0f0np0", &link{Held: true, Away: true})
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 1 }, time.Second, time.Millisecond)
	fake.set("enp3s0f0np0", nil) // the pod's namespace went, and the tap with it
	require.Eventually(t, func() bool { return fake.creates("enp3s0f0np0") == 2 }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return len(readPorts(t, s)) == 2 }, time.Second, time.Millisecond)
}

// Another agent's ports, which this agent doesn't hold, stay when
// this one stops.
func TestDiscardLeavesAnotherAgentsPorts(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.set("enpother0", &link{MAC: "02:00:00:00:00:77"})

	require.NoError(t, s.Discard(t.Context()))
	require.Equal(t, []string{"enpother0"}, fake.names())
}

// A node that stops declaring ports after one went missing says so without
// claiming the ports were created.
func TestANodeThatGoesOffIsNotReportedAsRecovered(t *testing.T) {
	t.Parallel()
	s, fake, ev := newSim(t, true)
	fake.setForeign("enp3s0f0np0", true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))

	require.NoError(t, s.Stage(t.Context(), &agent.State{}))
	require.True(t, component(s, name).OK)
	events := ev.list()
	require.Len(t, events, 2)
	require.Equal(t, "Normal "+ReasonPortsCreated+": no network port missing; off: the profile declares no NIC slots", events[1])
}

// A degradation shows even when the node no longer declares ports.
func TestADegradationShowsOverOff(t *testing.T) {
	t.Parallel()
	s, _, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.NoError(t, os.Remove(s.path))
	require.NoError(t, os.Mkdir(s.path, 0o755))

	require.NoError(t, s.Stage(t.Context(), &agent.State{}))
	require.False(t, component(s, name).OK)
	require.Contains(t, component(s, name).Reason, "live-ports file not written")
}

// While the file can't be written, a port due to go keeps its tap, since
// the file may still list it.
func TestPortsStayWhileTheFileCantWithdrawThem(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	require.NoError(t, os.Remove(s.path))
	require.NoError(t, os.Mkdir(s.path, 0o755))

	st := ethernetState()
	st.NICs.Netdevs = st.NICs.Netdevs[:2]
	require.NoError(t, s.Stage(t.Context(), st))
	require.Equal(t, []string{"enP22p1s0f0np0", "enp3s0f0np0"}, fake.names(), "nothing deleted")
	require.False(t, component(s, name).OK)
	require.Contains(t, component(s, name).Reason, "live-ports file not written")

	require.NoError(t, os.Remove(s.path))
	require.NoError(t, s.Stage(t.Context(), st))
	require.Equal(t, []string{"enp3s0f0np0"}, fake.names())
	require.True(t, component(s, name).OK)
	require.Len(t, readPorts(t, s), 1)
}

// SetUp changes a port's tap only when it differs, leaves a node whose ports
// were never opened alone, and refuses a link that isn't Mokka's.
func TestSetUpChangesOnlyATapThatDiffers(t *testing.T) {
	t.Parallel()
	s, fake, _ := newSim(t, true)
	require.NoError(t, s.SetUp("enp3s0f0np0", false), "no ports opened yet")
	require.NoError(t, s.Stage(t.Context(), ethernetState()))
	fake.ops = nil

	require.NoError(t, s.SetUp("enp3s0f0np0", false))
	require.NoError(t, s.SetUp("enp3s0f0np0", false))
	require.NoError(t, s.SetUp("enp3s0f0np0", true))
	require.NoError(t, s.SetUp("ibp4s0", false), "an IPoIB netdev has no tap")
	require.Equal(t, []string{"up enp3s0f0np0 false", "up enp3s0f0np0 true"}, fake.ops)

	fake.foreign["enP22p1s0f0np0"] = true
	require.ErrorIs(t, s.SetUp("enP22p1s0f0np0", false), errForeignLink)
}
