// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package netdev simulates the network interfaces a node's NIC drivers
// create. Each Ethernet port in State.NICs becomes a tap in the node's network
// namespace, with the port's name and MAC, so `ip link` and netlink consumers
// find it as they would a real port. The tap's file descriptor, which the
// agent holds, sits where the switch would be. A tap rather than a veth,
// because DRA drivers such as dranet drop every veth by default to hide pods'
// interfaces.
//
// Ports live as long as the agent process. When it goes, even by SIGKILL, the
// kernel closes its descriptors and deletes every tap, wherever it is, so
// nothing stays on the node; the agent creates the ports again when it starts.
// A port a NIC fault holds down (package nicfaults) is created down, so a
// restart or an upgrade never shows it up; the fault applier sets ports down
// and back up through SetUp while the agent runs.
//
// The simulator also keeps the live-ports file (package liveports), which
// lists a port only while its tap is in the node's namespace. A port moved
// into another namespace, as dranet moves one into a pod, is away: it leaves
// the file but is neither missing nor created again.
//
// Each port with a switch, a scale-out port, gets that switch's LLDP
// announcements written to its tap, as a cabled switch port would send them, and
// one lldpd in the node's network namespace listens on the ports, so lldpcli
// lists each scale-out port's switch as its neighbor.
package netdev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/nicfaults"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
)

const name = "netdev"

// Event reasons the simulator records.
const (
	// ReasonPortNotCreated: a declared port has no network interface.
	ReasonPortNotCreated = "NetworkPortNotCreated"
	// ReasonPortsCreated: every declared port has its interface again.
	ReasonPortsCreated = "NetworkPortsCreated"
)

// DefaultNodeNetNS is the node's network namespace as the agent sees it: the
// host's init process's, which hostPID makes PID 1.
const DefaultNodeNetNS = "/proc/1/ns/net"

// checkInterval is how often Run checks that every declared port exists,
// which retries a port that couldn't be created and catches a deletion whose
// event was lost. State changes don't come that often: an unchanged profile
// is never staged again.
const checkInterval = 30 * time.Second

// lockTimeout bounds Run's wait for the staging lock; a check that can't take
// it tries again on the next one.
const lockTimeout = 10 * time.Second

var (
	_ agent.Simulator        = (*Simulator)(nil)
	_ agent.Daemon           = (*Simulator)(nil)
	_ agent.LivePortsChanger = (*Simulator)(nil)
)

// Options configures the simulator.
type Options struct {
	// Enabled is the NodeNetworkSurfaces feature gate. Off, the simulator
	// creates nothing on any node.
	Enabled bool
	// NodeNetNS is the path of the node's network namespace; empty means
	// DefaultNodeNetNS.
	NodeNetNS string
	// Events records Events on the agent's pod; nil records none.
	Events agent.Events
	// Board is where the netdev component of /readyz goes, the board the
	// agent serves. It is required: New fails without it.
	Board *health.Board
	// StagingLockPath is the agent's staging lock (package staginggate),
	// which Run holds while it changes ports between reconciles, as the
	// agent does while it stages; empty takes no lock.
	StagingLockPath string
	// LLDPSocket is the node's lldpd's control socket; empty means
	// DefaultLLDPSocket.
	LLDPSocket string
	// LLDPSocketGroup is the group that may use the socket, with mode 0660.
	LLDPSocketGroup int
	// NodeName is the system name the node's lldpd announces.
	NodeName string
	// Faults is the node's NIC fault source, the one the fault applier
	// follows; a port it holds down is created down. Nil creates every port
	// up.
	Faults FaultSource
}

// FaultSource is the node's NIC fault source; *nicfaults.Source is one.
type FaultSource interface {
	// Refresh reads the fault document again.
	Refresh() bool
	// Snapshot is the faults in force as last read.
	Snapshot() nicfaults.Snapshot
}

// Simulator owns the node's simulated network interfaces.
type Simulator struct {
	path   string // the live-ports file
	opts   Options
	events agent.Events
	// board is where the netdev component of /readyz goes.
	board *health.Board
	// liveFileChanged tells the agent that Run changed the live-ports file,
	// so the parts that read it follow the change.
	liveFileChanged chan struct{}
	// open opens the links, and exclusive takes the staging lock; tests
	// replace them.
	open      func(events chan<- linkEvent) (links, error)
	exclusive func(ctx context.Context, path string) (io.Closer, error)

	// lldpd runs the node's lldpd; tests replace it.
	lldpd  lldpdRunner
	timing lldpTiming
	now    func() time.Time

	linkEvents chan linkEvent
	// check is how often Run checks the ports; tests shorten it.
	check time.Duration
	// portsChanged tells Run that the live scale-out ports' names, or a
	// port's switch, changed.
	portsChanged chan struct{}

	mu sync.Mutex
	// staged is whether Stage has run; want is the ports it was given, which
	// Run makes exist again when they go.
	staged bool
	want   []liveports.Port
	// rdmaPorts is the RDMA port each Ethernet port is, by port name: a
	// port fault names the RDMA port.
	rdmaPorts map[string]rdmaPort
	// links is nil until a port is declared, so a node without Ethernet
	// ports never opens its network namespace.
	links links
	// live are the ports whose tap is in the node's namespace, as the
	// live-ports file lists them, in the order State.NICs declares them;
	// away are the ones whose tap is in another namespace.
	live, away []liveports.Port
	// written is the live-ports file's content as last written; nil
	// before the first write.
	written []byte
	// declared is how many ports the node declares, and failed why each
	// one that has no interface doesn't.
	declared int
	failed   map[string]string
	// fileErr says why the live-ports file is behind the ports; empty when
	// it isn't.
	fileErr string
	// off says why the node has no ports; empty when it declares some.
	off string
	// reported is the last degradation an Event reported; empty when none.
	reported string
	// lldp is what the lldp component reports.
	lldp lldpStatus
}

// rdmaPort is an RDMA device's port.
type rdmaPort struct {
	device string
	number int
}

// New returns a netdev Simulator. It fails without opts.Board, so a
// simulator whose component /readyz wouldn't show is never built.
func New(h *host.Host, opts Options) (*Simulator, error) {
	if opts.Board == nil {
		return nil, errors.New("netdev: Options.Board is required")
	}
	if opts.NodeNetNS == "" {
		opts.NodeNetNS = DefaultNodeNetNS
	}
	if opts.LLDPSocket == "" {
		opts.LLDPSocket = DefaultLLDPSocket
	}
	events := opts.Events
	if events == nil {
		events = noEvents{}
	}
	s := &Simulator{
		path:   liveports.Path(h.Root),
		opts:   opts,
		events: events,
		board:  opts.Board,
		lldpd: newLLDPD(lldpdOptions{
			NodeNetNS: opts.NodeNetNS, Socket: opts.LLDPSocket,
			SocketGroup: opts.LLDPSocketGroup, SystemName: opts.NodeName,
		}),
		timing:          defaultLLDPTiming,
		now:             time.Now,
		liveFileChanged: make(chan struct{}, 1),
		linkEvents:      make(chan linkEvent, 256),
		check:           checkInterval,
		portsChanged:    make(chan struct{}, 1),
		exclusive:       exclusive,
	}
	s.open = func(ev chan<- linkEvent) (links, error) { return openLinks(opts.NodeNetNS, ev) }
	return s, nil
}

func exclusive(ctx context.Context, path string) (io.Closer, error) {
	l, err := staginggate.Exclusive(ctx, path)
	if err != nil {
		return nil, err
	}
	return l, nil
}

type noEvents struct{}

func (noEvents) Warning(string, string) {}
func (noEvents) Normal(string, string)  {}

// LivePortsChanged delivers a value each time Run changes the live-ports
// file, as when a port moves or it creates a lost port again; values coalesce
// until the agent takes one.
func (s *Simulator) LivePortsChanged() <-chan struct{} { return s.liveFileChanged }

// Name returns the simulator's stable identifier.
func (s *Simulator) Name() string { return name }

// Ready is always true: a port that can't be created degrades the node
// without failing it, and the netdev component says so.
func (s *Simulator) Ready() bool { return true }

// Stage makes the node's taps match the Ethernet ports in state and lists
// the ones that exist in the live-ports file. It never fails: a port it can't
// create is logged, reported on /readyz and recorded as a Warning Event.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	want, off := s.desired(state)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.off, s.declared = off, len(want)
	s.staged, s.want = true, want
	s.rdmaPorts = rdmaPorts(state)
	s.failed = s.reconcile(want)
	s.report()
	s.publish()
	s.reportLLDP()
	return nil
}

// desired returns the ports the node declares, or why it has none.
func (s *Simulator) desired(state *agent.State) ([]liveports.Port, string) {
	switch {
	case !s.opts.Enabled:
		return nil, "off: the NodeNetworkSurfaces feature gate is off"
	case !state.NetworkSurfaces:
		return nil, "off: the profile declares no NIC slots"
	case state.NICs.Empty():
		// A rejected declaration with nothing kept leaves the surfaces on
		// but empty; the nics component says why.
		return nil, "off: no NICs resolved; see the nics component"
	}
	var ports []liveports.Port
	for _, nd := range state.NICs.Netdevs {
		if nd.LinkLayer != nicstate.LinkLayerEthernet {
			continue
		}
		ports = append(ports, liveports.Port{
			Name: nd.Name, MAC: nd.Address, Function: nd.Function,
			Switch: nd.Peer.Switch, SwitchPort: nd.Peer.Port,
		})
	}
	if len(ports) == 0 {
		return nil, "off: no Ethernet ports, the node's NICs run InfiniBand"
	}
	return ports, ""
}

// rdmaPorts maps each interface on an RDMA port to that port.
func rdmaPorts(state *agent.State) map[string]rdmaPort {
	out := map[string]rdmaPort{}
	for _, d := range state.NICs.Devices {
		for _, p := range d.Ports {
			if p.Netdev != "" {
				out[p.Netdev] = rdmaPort{device: d.Name, number: p.Number}
			}
		}
	}
	return out
}

// faultedDown returns the ports a NIC fault holds down, a port fault on
// their RDMA port or an interface fault, as the fault source reads the
// document now. It fails open: until it has read a fault document, for
// example when the one on the node can't be parsed at start, every port comes
// up, as before faults; after that, a bad edit keeps the faults last read.
// s.mu is held.
func (s *Simulator) faultedDown() map[string]bool {
	down := map[string]bool{}
	if s.opts.Faults == nil {
		return down
	}
	s.opts.Faults.Refresh()
	snap := s.opts.Faults.Snapshot()
	if snap.Doc == nil {
		if snap.Err != nil {
			zap.L().Warn("NIC faults not read; creating every network port up", zap.Error(snap.Err))
		}
		return down
	}
	for n, p := range s.rdmaPorts {
		if _, ok := snap.Doc.Port(p.device, p.number); ok {
			down[n] = true
		}
	}
	for _, f := range snap.Doc.Netdevs {
		down[f.Name] = true
	}
	return down
}

// createPort creates a port's tap, down when down says a fault holds it.
func (s *Simulator) createPort(p liveports.Port, down map[string]bool) error {
	if down[p.Name] {
		zap.L().Info("creating a faulted network port down", zap.String("port", p.Name))
	}
	return s.links.Create(p.Name, p.MAC, !down[p.Name])
}

// reconcile creates and deletes taps until the live ports are want, and
// returns why each port it couldn't create isn't there. A port's line leaves
// the live-ports file before its tap goes, and joins it after its tap
// exists, so the file never lists a port without one.
func (s *Simulator) reconcile(want []liveports.Port) map[string]string {
	if s.fileChanged() {
		// Another writer changed the file: write it again even if the
		// ports are the same. No content is empty.
		s.written = []byte{}
	}
	if s.written == nil || (s.links == nil && len(want) == 0) {
		// The ports an earlier agent listed died with it.
		s.clearFile()
	}
	if s.links == nil && len(want) == 0 {
		s.fileErr = ""
		return nil
	}
	existing, err := s.listLinks()
	if err != nil {
		zap.L().Error("network ports not reconciled", zap.Error(err))
		return failAll(want, err)
	}
	s.recable(want)
	kept := keep(want, existing)
	if err := s.withdraw(want, kept, existing); err != nil {
		return failAll(slices.DeleteFunc(slices.Clone(want), func(p liveports.Port) bool { return kept[p.Name] }), err)
	}
	failed := s.create(want, kept)
	live, away := split(want, kept, existing)
	s.away = away
	if err := s.setLive(live); err != nil {
		// Readers see fewer ports than exist, never a port that doesn't.
		s.fileErr = err.Error()
	}
	zap.L().Info("network ports staged", zap.Int("declared", len(want)), zap.Int("live", len(s.live)),
		zap.Int("away", len(s.away)), zap.Int("failed", len(failed)))
	return failed
}

// withdraw takes the ports not kept, and the ones away, out of the live-ports
// file, then deletes the links not kept. While the file can't be written, it
// may still list a port due to go, so every link stays until it no longer
// does; the next check tries again.
func (s *Simulator) withdraw(want []liveports.Port, kept map[string]bool, existing map[string]link) error {
	live, _ := split(want, kept, existing)
	if err := s.setLive(live); err != nil {
		s.fileErr = err.Error() + "; until it is, no port is deleted and the file stays as it was"
		return err
	}
	s.fileErr = ""
	for n := range existing {
		if kept[n] {
			continue
		}
		if err := s.links.Delete(n); err != nil {
			zap.L().Warn("network port not deleted", zap.String("port", n), zap.Error(err))
		}
	}
	return nil
}

// listLinks opens the links on first use and lists Mokka's.
func (s *Simulator) listLinks() (map[string]link, error) {
	if s.links == nil {
		l, err := s.open(s.linkEvents)
		if err != nil {
			return nil, err
		}
		s.links = l
	}
	return s.links.List()
}

// keep returns the ports kept as they are: their tap is this agent's and is
// in the node's namespace with their MAC, or is away. Every other link of Mokka's
// goes.
func keep(want []liveports.Port, existing map[string]link) map[string]bool {
	kept := map[string]bool{}
	for _, p := range want {
		if l, ok := existing[p.Name]; ok && l.Held && (l.Away || strings.EqualFold(l.MAC, p.MAC)) {
			kept[p.Name] = true
		}
	}
	return kept
}

// split returns the kept ports of want whose tap is in the node's
// namespace, and the ones away from it.
func split(want []liveports.Port, kept map[string]bool, existing map[string]link) (live, away []liveports.Port) {
	for _, p := range want {
		switch {
		case !kept[p.Name]:
		case existing[p.Name].Away:
			away = append(away, p)
		default:
			live = append(live, p)
		}
	}
	return live, away
}

// create makes the ports of want not in kept, adds each one made to kept,
// and returns why each other one failed.
func (s *Simulator) create(want []liveports.Port, kept map[string]bool) map[string]string {
	failed := map[string]string{}
	var down map[string]bool
	for _, p := range want {
		if kept[p.Name] {
			continue
		}
		if down == nil {
			down = s.faultedDown()
		}
		if err := s.createPort(p, down); err != nil {
			zap.L().Warn("network port not created", zap.String("port", p.Name), zap.Error(err))
			failed[p.Name] = err.Error()
			continue
		}
		kept[p.Name] = true
	}
	return failed
}

func failAll(want []liveports.Port, err error) map[string]string {
	failed := make(map[string]string, len(want))
	for _, p := range want {
		failed[p.Name] = err.Error()
	}
	return failed
}

// setLive records the live ports and writes the live-ports file when its
// content changes. It tells the LLDP loop when the scale-out ports change,
// which a port that gains or loses its switch under the same name does too.
func (s *Simulator) setLive(ports []liveports.Port) error {
	if !slices.Equal(scaleOutPortNames(s.live), scaleOutPortNames(ports)) {
		s.signalPortsChanged()
	}
	s.live = ports
	data, err := liveports.Marshal(ports)
	if err != nil {
		zap.L().Error("live-ports file not written", zap.Error(err))
		return fmt.Errorf("live-ports file not written: %w", err)
	}
	if s.written != nil && string(data) == string(s.written) {
		return nil
	}
	if err := liveports.Write(s.path, ports); err != nil {
		zap.L().Error("live-ports file not written", zap.String("path", s.path), zap.Error(err))
		return fmt.Errorf("live-ports file not written: %w", err)
	}
	s.written = data
	return nil
}

func (s *Simulator) signalPortsChanged() {
	select {
	case s.portsChanged <- struct{}{}:
	default:
	}
}

// recable sends, for each live or away port that keeps its name but gets
// another switch or switch port in ports, the old switch's shutdown LLDPDU,
// so the neighbor's listener drops it at once instead of listing both until
// the TTL ends, then the new switch's announcement, and has lldpd's
// neighbors read again soon; s.mu is held.
func (s *Simulator) recable(ports []liveports.Port) {
	for _, p := range ports {
		old, ok := portNamed(s.live, p.Name)
		if !ok {
			old, ok = portNamed(s.away, p.Name)
		}
		if !ok {
			continue
		}
		if old.Switch != p.Switch || old.SwitchPort != p.SwitchPort {
			s.sendLLDP(old, 0)
			s.sendLLDP(p, lldpTTL)
			s.signalPortsChanged()
		}
	}
}

func portNamed(ports []liveports.Port, name string) (liveports.Port, bool) {
	i := slices.IndexFunc(ports, func(p liveports.Port) bool { return p.Name == name })
	if i < 0 {
		return liveports.Port{}, false
	}
	return ports[i], true
}

// fileChanged says whether the live-ports file differs from what the agent
// last wrote, as when an agent being replaced empties it after this one wrote
// it; s.mu is held.
func (s *Simulator) fileChanged() bool {
	if s.written == nil {
		return false
	}
	data, err := os.ReadFile(s.path)
	return err != nil || !bytes.Equal(data, s.written)
}

// clearFile empties a live-ports file an earlier agent left, so it lists no
// port that is gone; a node that never had one gets none.
func (s *Simulator) clearFile() {
	s.live = nil
	if _, err := os.Stat(s.path); err != nil {
		return
	}
	_ = s.setLive(nil) // logged; a file that can't be written lists no new port
}

// report logs, and records as an Event, a change in the ports the node is
// missing.
func (s *Simulator) report() {
	msg := s.degradation()
	switch {
	case msg == s.reported:
	case msg != "":
		s.events.Warning(ReasonPortNotCreated, msg)
	case s.off != "":
		zap.L().Info("network ports no longer declared", zap.String("why", s.off))
		s.events.Normal(ReasonPortsCreated, "no network port missing; "+s.off)
	default:
		zap.L().Info("network ports created", zap.Int("ports", s.declared))
		s.events.Normal(ReasonPortsCreated, fmt.Sprintf("all %d network ports created", s.declared))
	}
	s.reported = msg
}

// degradation says which ports the node is missing and why, and why the
// live-ports file is behind; empty when neither.
func (s *Simulator) degradation() string {
	var parts []string
	if len(s.failed) > 0 {
		names := slices.Sorted(maps.Keys(s.failed))
		why := make([]string, 0, len(names))
		for _, n := range names {
			why = append(why, n+": "+s.failed[n])
		}
		parts = append(parts, fmt.Sprintf("%d of %d network ports not created: %s", len(names), s.declared,
			strings.Join(why, "; ")))
	}
	if s.fileErr != "" {
		parts = append(parts, s.fileErr)
	}
	return strings.Join(parts, "; ")
}

// publish sets the netdev component of /readyz: not OK while a
// declared port has no interface or the live-ports file is behind; s.mu is
// held.
func (s *Simulator) publish() {
	degradation := s.degradation()
	probe := health.Probe{OK: degradation == ""}
	switch {
	case degradation != "":
		probe.Reason = degradation
	case s.off != "":
		probe.Reason = s.off
	case len(s.away) > 0:
		probe.Reason = fmt.Sprintf("%d network ports, %d in another network namespace", s.declared, len(s.away))
	default:
		probe.Reason = fmt.Sprintf("%d network ports", s.declared)
	}
	s.board.Set(name, probe)
}

// Run keeps the ports, and their LLDP, until ctx ends. A port whose tap
// something else deletes, or a link that kept a port from being created goes,
// is created again here, as is every declared port the periodic check finds
// missing; the agent's other simulators are not staged again for it. The
// LLDP side runs in a goroutine of its own, which Run waits for.
func (s *Simulator) Run(ctx context.Context) error {
	lldpDone := make(chan struct{})
	go func() {
		defer close(lldpDone)
		s.runLLDP(ctx)
	}()
	check := time.NewTicker(s.check)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			<-lldpDone
			return nil
		case ev := <-s.linkEvents:
			s.onLinkEvent(ctx, ev)
		case <-check.C:
			s.checkPorts(ctx)
		}
	}
}

// onLinkEvent checks the ports when a port's link, or a link in a missing
// port's way, goes, and when an away port comes back, and announces a port
// that comes up in the node's namespace. The event is matched by name, so one
// from a link already replaced finds nothing missing.
func (s *Simulator) onLinkEvent(ctx context.Context, ev linkEvent) {
	if s.affectsPorts(ev) {
		s.checkPorts(ctx)
	}
	if ev.Up {
		// A new or recreated port, or one set up again after a move,
		// would otherwise wait up to the 30 s announcement interval for
		// its neighbor, and /readyz with it. One that comes up in another
		// namespace, which the agent doesn't watch, gets the next one.
		s.announce(ev.Name, lldpTTL)
	}
}

// affectsPorts is whether ev is about a port's link, or a link in a missing
// port's way, going, or an away port coming back.
func (s *Simulator) affectsPorts(ev linkEvent) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	has := func(ports []liveports.Port) bool {
		return slices.ContainsFunc(ports, func(p liveports.Port) bool { return p.Name == ev.Name })
	}
	live, away := has(s.live), has(s.away)
	_, failed := s.failed[ev.Name]
	return ev.Deleted && (live || away || (failed && !ev.Lost)) || !ev.Deleted && away && !ev.Lost
}

// checkPorts makes the declared ports exist again when some are missing.
func (s *Simulator) checkPorts(ctx context.Context) {
	if why := s.missing(); why != "" {
		zap.L().Info("network ports missing; creating them", zap.String("why", why))
		s.resync(ctx)
	}
}

// missing says why the node's ports, or the live-ports file, differ from the
// declared ones: a port that couldn't be created, a live one whose tap is
// gone or moved, an away one that came back or is gone, or a file another
// writer changed; empty when they match.
func (s *Simulator) missing() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if why := s.degradation(); why != "" {
		return why
	}
	if s.fileChanged() {
		return "the live-ports file differs from what the agent wrote"
	}
	if s.links == nil || len(s.live)+len(s.away) == 0 {
		return ""
	}
	existing, err := s.links.List()
	if err != nil {
		return err.Error()
	}
	return s.moved(existing)
}

// moved says which live port is no longer whole in the node's namespace, or
// which away port came back or is gone; s.mu is held.
func (s *Simulator) moved(existing map[string]link) string {
	for _, p := range s.live {
		if l, ok := existing[p.Name]; !ok || !l.Held || l.Away {
			return p.Name + " has no tap of this agent's in the node's namespace"
		}
	}
	for _, p := range s.away {
		if l, ok := existing[p.Name]; !ok || !l.Away {
			return p.Name + " is no longer in another namespace"
		}
	}
	return ""
}

// resync makes the ports Stage last declared exist. It creates a port that
// has no link at all on its own, which changes no file, and reconciles under
// the staging lock, as Stage does, only when the live-ports file has to
// change: NRI makes no decision while the lock is held, so a port that stays
// blocked must not take it on every check. A changed file then tells the
// agent, so the parts that read it link the ports it now lists, without a
// reconcile that would hold the lock while restaging the whole tree.
func (s *Simulator) resync(ctx context.Context) {
	if !s.repair() {
		return
	}
	if s.opts.StagingLockPath != "" {
		lockCtx, cancel := context.WithTimeout(ctx, lockTimeout)
		defer cancel()
		lock, err := s.exclusive(lockCtx, s.opts.StagingLockPath)
		if err != nil {
			zap.L().Warn("network ports not reconciled; trying again on the next check", zap.Error(err))
			return
		}
		defer func() {
			if err := lock.Close(); err != nil {
				zap.L().Warn("staging lock not released", zap.Error(err))
			}
		}()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.staged {
		return
	}
	before := s.written
	s.failed = s.reconcile(s.want)
	s.report()
	s.publish()
	if !bytes.Equal(before, s.written) {
		select {
		case s.liveFileChanged <- struct{}{}:
		default:
		}
	}
}

// repair creates each declared port that has no link, here or away, and says
// whether the live-ports file, or the links in the node's namespace, still
// differ from the declared ports, which only a reconcile may change.
func (s *Simulator) repair() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.staged {
		return false
	}
	if s.links == nil {
		return s.openLinks()
	}
	existing, err := s.links.List()
	if err != nil {
		return true
	}
	failed := s.createAbsent(existing)
	kept := keep(s.want, existing)
	live, away := split(s.want, kept, existing)
	if s.fileErr != "" || s.fileChanged() || len(existing) > len(kept) || !slices.Equal(live, s.live) || !slices.Equal(away, s.away) {
		return true
	}
	s.failed = failed
	s.report()
	s.publish()
	return false
}

// openLinks opens the links for the check, without the staging lock, and
// says whether a reconcile has ports to make: while the node's namespace
// can't be opened, the ports stay reported as not created and NRI keeps the
// lock. s.mu is held.
func (s *Simulator) openLinks() bool {
	if len(s.want) == 0 {
		return s.fileChanged()
	}
	l, err := s.open(s.linkEvents)
	if err != nil {
		zap.L().Warn("network ports not created; trying again on the next check", zap.Error(err))
		s.failed = failAll(s.want, err)
		s.report()
		s.publish()
		return false
	}
	s.links = l
	return true
}

// createAbsent creates each declared port that has no link, here or away,
// adds it to existing, and returns why each other one failed; s.mu is held.
func (s *Simulator) createAbsent(existing map[string]link) map[string]string {
	failed := map[string]string{}
	var down map[string]bool
	for _, p := range s.want {
		if _, ok := existing[p.Name]; ok {
			continue
		}
		if down == nil {
			down = s.faultedDown()
		}
		if err := s.createPort(p, down); err != nil {
			zap.L().Warn("network port not created", zap.String("port", p.Name), zap.Error(err))
			failed[p.Name] = err.Error()
			continue
		}
		existing[p.Name] = link{MAC: p.MAC, Held: true}
	}
	return failed
}

// SetUp sets a port's tap up or down, as the NIC fault applier asks, so
// netlink consumers see the port's link go and come back. A port without a
// tap in the node's namespace, one away in a pod or not made yet, is left
// alone, as is every port on a node whose ports were never opened: one made
// later reads the faults when it is created.
func (s *Simulator) SetUp(name string, up bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.links == nil {
		return nil
	}
	return s.links.SetUp(name, up)
}

// Reload is a no-op: Stage applies every State.
func (s *Simulator) Reload(context.Context, *agent.State) error { return nil }

// Discard removes every port: their lines first, then their taps. A link this
// agent doesn't hold is left: it may belong to another agent, which would
// otherwise lose its ports.
func (s *Simulator) Discard(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	zap.L().Info("discarding simulator", zap.String("simulator", name))
	if s.links == nil {
		s.clearFile()
		return nil
	}
	// The ports go with the agent even if the file can't say so.
	errs := []error{s.setLive(nil)}
	existing, err := s.links.List()
	errs = append(errs, err)
	for n, l := range existing {
		if l.Held {
			errs = append(errs, s.links.Delete(n))
		}
	}
	errs = append(errs, s.links.Close())
	s.links = nil
	return errors.Join(errs...)
}
