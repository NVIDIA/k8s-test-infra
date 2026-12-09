// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package netdev

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
)

// Event reasons for the node's LLDP.
const (
	// ReasonLLDPNeighborsMissing: for longer than the grace period, the
	// node's lldpd hasn't listed a scale-out port's switch, or isn't running.
	ReasonLLDPNeighborsMissing = "LLDPNeighborsMissing"
	// ReasonLLDPNeighborsReady: every scale-out port has its switch again.
	ReasonLLDPNeighborsReady = "LLDPNeighborsReady"
)

const lldpName = "lldp"

// lldpTiming is how often the LLDP loop acts; tests shorten it.
type lldpTiming struct {
	// interval is how often each switch announces itself.
	interval time.Duration
	// checkPending and checkReady are how often lldpd's neighbors are read
	// while a scale-out port has none, and once every one has.
	checkPending, checkReady time.Duration
	// grace is how long the node may miss a neighbor before a Warning Event:
	// lldpd needs a moment after every start.
	grace time.Duration
	// restartMin and restartMax bound the wait before lldpd is started
	// again after it exits or fails to start.
	restartMin, restartMax time.Duration
}

var defaultLLDPTiming = lldpTiming{
	interval:     30 * time.Second,
	checkPending: time.Second,
	checkReady:   30 * time.Second,
	grace:        time.Minute,
	restartMin:   time.Second,
	restartMax:   time.Minute,
}

// lldpStatus is what the lldp component of /readyz reports; Simulator.mu
// guards it.
type lldpStatus struct {
	// down says why lldpd isn't running or doesn't answer; empty when it
	// does, or when the node has no ports for it.
	down string
	// checked is whether lldpd's neighbors were read since it started.
	checked bool
	// missing are the scale-out ports lldpd lists no neighbor from their
	// switch on.
	missing []string
	// degradedSince is when the component stopped being OK; zero while OK.
	degradedSince time.Time
	// reported is the degradation a Warning Event last reported.
	reported string
}

// lldpLoop runs the node's lldpd and the switches' announcements; only
// runLLDP's goroutine uses it.
type lldpLoop struct {
	s *Simulator
	// ifaces are the ports the running lldpd listens on; exited gets its
	// exit. Both are nil while it isn't running.
	ifaces []string
	exited <-chan error
	// retry fires when lldpd is due to start again; backoff is the wait
	// after the next failure.
	retry   <-chan time.Time
	backoff time.Duration
	// unanswered counts the reads in a row the running lldpd didn't answer.
	unanswered int
}

// maxUnanswered is how many reads in a row a running lldpd may leave
// unanswered before it is taken as wedged and started again.
const maxUnanswered = 3

// runLLDP keeps the node's lldpd on the live scale-out ports, sends each
// scale-out port's switch announcement every interval, and reads lldpd's
// neighbors for the lldp component, until ctx ends. On a clean stop each
// switch says goodbye (TTL 0) before lldpd stops. It runs apart from the
// ports' own loop, so an lldpd that is slow to start, stop or answer never
// delays a port that has to be created again.
func (s *Simulator) runLLDP(ctx context.Context) {
	l := &lldpLoop{s: s, backoff: s.timing.restartMin}
	announce := time.NewTicker(s.timing.interval)
	defer announce.Stop()
	check := time.NewTimer(s.timing.checkPending)
	defer check.Stop()
	l.sync(ctx)
	for {
		select {
		case <-ctx.Done():
			l.shutdown()
			return
		// A new or stopped lldpd, or one with new ports, has to be read
		// soon, whatever the last check found: frames sent before it
		// resumed, or before it took on a port, are lost.
		case <-s.portsChanged:
			l.sync(ctx)
			check.Reset(s.timing.checkPending)
		case err := <-l.exited:
			l.failed(fmt.Errorf("lldpd exited: %w", exitError(err)))
			check.Reset(s.timing.checkPending)
		case <-l.retry:
			l.retry = nil
			l.sync(ctx)
			check.Reset(s.timing.checkPending)
		case <-announce.C:
			s.announceAll(lldpTTL)
		case <-check.C:
			check.Reset(l.check(ctx))
		}
	}
}

// sync runs lldpd on the live scale-out ports: it starts lldpd, sets the
// running one's interface pattern to those ports when they changed, and stops
// it when there are none. A new pattern keeps the neighbors of the ports that
// stay, which a restart would drop on every port; a pattern lldpd refuses
// falls back to a restart. A front-end port has no switch to hear, so it gets
// no lldpd.
func (l *lldpLoop) sync(ctx context.Context) {
	names := l.s.scaleOutNames()
	if l.exited != nil && slices.Equal(names, l.ifaces) {
		return
	}
	if l.exited != nil && len(names) > 0 {
		err := l.s.lldpd.SetInterfaces(ctx, names)
		if err == nil {
			added := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(l.ifaces, n) })
			l.ifaces = names
			// Announce a port lldpd just took on right away; the next check
			// announces again if lldpd wasn't listening on it yet.
			for _, n := range added {
				l.s.announce(n, lldpTTL)
			}
			return
		}
		zap.L().Warn("lldpd didn't take the new ports; starting it again", zap.Strings("interfaces", names), zap.Error(err))
	}
	l.stop()
	if len(names) == 0 {
		l.s.setNeighbors(nil)
		return
	}
	exited, err := l.s.lldpd.Start(ctx, names)
	if err != nil {
		l.failed(err)
		return
	}
	l.ifaces, l.exited, l.unanswered = names, exited, 0
	l.s.lldpStarted()
	l.s.announceAll(lldpTTL)
}

// failed records why lldpd isn't running and starts it again after the
// backoff.
func (l *lldpLoop) failed(err error) {
	zap.L().Warn("lldpd not running", zap.Error(err), zap.Duration("retry_in", l.backoff))
	l.ifaces, l.exited = nil, nil
	l.s.lldpDown(err.Error())
	l.retry = time.After(l.backoff)
	l.backoff = min(2*l.backoff, l.s.timing.restartMax)
}

func (l *lldpLoop) stop() {
	if l.exited == nil {
		return
	}
	l.s.lldpd.Stop()
	l.ifaces, l.exited = nil, nil
}

// shutdown sends each switch's shutdown LLDPDU, so lldpd and any other
// listener drop the neighbors at once, then stops lldpd.
func (l *lldpLoop) shutdown() {
	l.s.announceAll(0)
	l.stop()
}

// check reads lldpd's neighbors and announces again each switch it misses.
// It returns when to check next: soon while a scale-out port has no
// neighbor, or lldpd is due to run and doesn't, so a lasting gap is
// reported; later once every one has, or when lldpd has no port to run on.
func (l *lldpLoop) check(ctx context.Context) time.Duration {
	if l.exited == nil {
		l.s.mu.Lock()
		defer l.s.mu.Unlock()
		l.s.reportLLDP()
		if scaleOut(l.s.live) == 0 {
			return l.s.timing.checkReady
		}
		return l.s.timing.checkPending
	}
	got, err := l.s.lldpd.Neighbors(ctx)
	if err != nil {
		l.unanswered++
		if l.unanswered >= maxUnanswered {
			// Alive but wedged: its exit would never come, so the
			// neighbors would age out on every port.
			l.stop()
			l.failed(fmt.Errorf("lldpd didn't answer %d reads in a row: %w", maxUnanswered, err))
			return l.s.timing.checkPending
		}
		l.s.lldpDown("lldpd doesn't answer: " + err.Error())
		return l.s.timing.checkPending
	}
	l.unanswered = 0
	l.backoff = l.s.timing.restartMin
	missing := l.s.setNeighbors(got)
	for _, n := range missing {
		l.s.announce(n, lldpTTL)
	}
	if len(missing) > 0 {
		return l.s.timing.checkPending
	}
	return l.s.timing.checkReady
}

// scaleOutNames returns the names of the live scale-out ports, which lldpd
// listens on.
func (s *Simulator) scaleOutNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scaleOutPortNames(s.live)
}

func scaleOutPortNames(ports []liveports.Port) []string {
	return portNames(slices.DeleteFunc(slices.Clone(ports), func(p liveports.Port) bool { return p.Switch == "" }))
}

func portNames(ports []liveports.Port) []string {
	names := make([]string, 0, len(ports))
	for _, p := range ports {
		names = append(names, p.Name)
	}
	return names
}

// announce sends the switch announcement of one scale-out port, live or
// away: a port moved into a pod still hears its switch, as a real one does.
func (s *Simulator) announce(port string, ttl uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range slices.Concat(s.live, s.away) {
		if p.Name == port {
			s.sendLLDP(p, ttl)
		}
	}
}

func (s *Simulator) announceAll(ttl uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := 0
	for _, p := range slices.Concat(s.live, s.away) {
		if s.sendLLDP(p, ttl) {
			sent++
		}
	}
	if sent > 0 {
		zap.L().Debug("LLDP announcements sent", zap.Int("ports", sent), zap.Uint16("ttl", ttl))
	}
}

// sendLLDP sends p's switch announcement; s.mu is held.
func (s *Simulator) sendLLDP(p liveports.Port, ttl uint16) bool {
	if p.Switch == "" || s.links == nil {
		return false
	}
	pdu, err := lldpdu(p.Switch, p.SwitchPort, ttl)
	if err != nil {
		zap.L().Warn("LLDP announcement not sent", zap.String("port", p.Name), zap.Error(err))
		return false
	}
	if err := s.links.SendLLDP(p.Name, pdu); err != nil {
		if errors.Is(err, errPortDown) || errors.Is(err, errPortGone) {
			// A port moved into another namespace is down until it is
			// set up there, and one whose tap went is created again; the
			// next announcement after that reaches it.
			zap.L().Debug("LLDP announcement not sent", zap.String("port", p.Name), zap.Error(err))
			return false
		}
		zap.L().Warn("LLDP announcement not sent", zap.String("port", p.Name), zap.Error(err))
		return false
	}
	return true
}

// lldpStarted records a new lldpd, whose neighbors aren't read yet.
func (s *Simulator) lldpStarted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lldp.down, s.lldp.checked, s.lldp.missing = "", false, nil
	s.reportLLDP()
}

func (s *Simulator) lldpDown(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lldp.down, s.lldp.checked = why, false
	s.reportLLDP()
}

// setNeighbors records the neighbors lldpd lists and returns the live
// scale-out ports with none from their switch. A port that doesn't exist is
// netdev's to report, not lldp's.
func (s *Simulator) setNeighbors(got map[string][]neighbor) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var missing []string
	for _, p := range s.live {
		want := neighbor{Switch: p.Switch, Port: p.SwitchPort}
		if p.Switch != "" && !slices.Contains(got[p.Name], want) {
			missing = append(missing, p.Name)
		}
	}
	s.lldp.down, s.lldp.checked, s.lldp.missing = "", true, missing
	s.reportLLDP()
	return missing
}

func scaleOut(ports []liveports.Port) int {
	n := 0
	for _, p := range ports {
		if p.Switch != "" {
			n++
		}
	}
	return n
}

// lldpProbe is the lldp component of /readyz; s.mu is held. It is OK when
// every scale-out port has a neighbor named after its switch, and on nodes
// that have none.
func (s *Simulator) lldpProbe() health.Probe {
	n := scaleOut(s.live)
	switch {
	case s.off != "":
		return health.Probe{OK: true, Reason: s.off}
	case scaleOut(s.want) == 0:
		return health.Probe{OK: true, Reason: "off: no port has a switch"}
	case n == 0:
		return health.Probe{OK: true, Reason: "off: no scale-out port is in the node's network namespace; the netdev component says why"}
	case s.lldp.down != "":
		return health.Probe{Reason: "lldpd isn't running: " + s.lldp.down}
	case !s.lldp.checked:
		return health.Probe{Reason: "waiting for lldpd's neighbors"}
	case len(s.lldp.missing) > 0:
		return health.Probe{Reason: fmt.Sprintf("%d of %d scale-out ports have no LLDP neighbor: %s",
			len(s.lldp.missing), n, strings.Join(s.lldp.missing, ", "))}
	default:
		return health.Probe{OK: true, Reason: fmt.Sprintf("%d scale-out ports have an LLDP neighbor", n)}
	}
}

// reportLLDP sets the lldp component on the Board and records an Event when
// it has been degraded for the grace period, again when its degradation
// changes, and when it recovers; s.mu is held.
func (s *Simulator) reportLLDP() {
	p := s.lldpProbe()
	s.board.Set(lldpName, p)
	if p.OK {
		if s.lldp.reported != "" {
			zap.L().Info("LLDP neighbors ready", zap.String("reason", p.Reason))
			s.events.Normal(ReasonLLDPNeighborsReady, p.Reason)
		}
		s.lldp.reported, s.lldp.degradedSince = "", time.Time{}
		return
	}
	now := s.now()
	if s.lldp.degradedSince.IsZero() {
		s.lldp.degradedSince = now
	}
	if now.Sub(s.lldp.degradedSince) < s.timing.grace || p.Reason == s.lldp.reported {
		return
	}
	zap.L().Warn("LLDP neighbors missing", zap.String("reason", p.Reason))
	s.events.Warning(ReasonLLDPNeighborsMissing, p.Reason)
	s.lldp.reported = p.Reason
}
