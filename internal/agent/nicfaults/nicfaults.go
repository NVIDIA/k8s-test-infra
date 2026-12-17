// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package nicfaults applies the node's NIC faults (MEP-0020): the faults
// nvml-mock-ctl writes to the fault document (package internal/nic/faults),
// shown on every surface the kernel would change.
//
// A Source reads the document and publishes a snapshot of the faults in
// force; the Simulator follows it. A port fault takes the port's RDMA state
// down (state "1: DOWN", phys_state "3: Disabled") and its interface's link
// with it: operstate down, carrier 0, one more carrier change, and, for an
// Ethernet port, its tap down, so netlink consumers get the link event. An
// interface fault changes the link; on an Ethernet port it also takes the
// RDMA state down, as mlx5 shows a RoCE port whose interface is down, and on
// an InfiniBand port it leaves the RDMA state alone. The Simulator owns those
// files, so every port and interface no fault holds shows the value the
// renderer seeded, and clearing a fault restores it.
//
// A counter fault holds one counter at its value, and grows it on every
// interval from the time the fault was set, so the count follows the clock
// across an agent restart. While it holds an interface's carrier_changes,
// the fault alone counts: a link change adds nothing, so the counter never
// goes down. A counter goes back to its seeded value, 0, only when its fault
// is removed, as a driver reload would. The Simulator records the counters
// it holds in its state folder (HeldRelPath), so a fault removed while the
// agent was down still resets its counter.
//
// A missing character device fault takes an RDMA device's umad, issm and
// uverbs class entries out of the merged /sys. The sysfs layer
// (internal/agent/sysoverlay) removes them, following the same source, in the
// classes the node's kernel lacks, which selected containers get bound from
// the layer. A class the kernel has is overlaid, and an overlay keeps a
// removed entry readable by name and an entry put back unreadable, so the
// fault isn't applied there: the Simulator says so as its reason.
//
// Files change in the rendered tree and in the copy the merged /sys serves
// (nicsysfs.WriteServed), in place and at a fixed size, so a consumer already
// running sees the change at once and never half of it. The rendered files
// are run-time values, so a re-render or an agent restart keeps a fault in
// force; the document lives in the agent's state folder and outlives the
// agent too.
//
// The Simulator never fails the node: a fault it can't apply, a document it
// can't read, or a node without network surfaces is a reason on its /readyz
// component, and the rest still applies.
package nicfaults

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/fsutil"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// name is also the /readyz component.
const name = "nic-faults"

var (
	_ agent.Simulator         = (*Simulator)(nil)
	_ agent.Daemon            = (*Simulator)(nil)
	_ agent.StageFinalizer    = (*Simulator)(nil)
	_ agent.Reasoner          = (*Simulator)(nil)
	_ agent.NICFaultsChanger  = (*Simulator)(nil)
	_ agent.NICFaultsFollower = (*Simulator)(nil)
	_ agent.LivePortsFollower = (*Simulator)(nil)
)

// What a fault holds a port and an interface at, as the kernel shows a port
// that is disabled.
const (
	downState     = "1: DOWN"
	downPhysState = "3: Disabled"
	downOperState = "down"
	downCarrier   = "0"
)

// Links sets a port's tap up or down in the node's network namespace. The
// netdev simulator, which owns the taps, is one.
type Links interface {
	// SetUp does nothing when the tap already is up, or down, or isn't in
	// the node's namespace.
	SetUp(name string, up bool) error
}

// Options configures the Simulator.
type Options struct {
	// Source is the node's fault source; required.
	Source *Source
	// Links changes the Ethernet ports' taps; nil leaves them as they are.
	Links Links
	// Interval is how often the source reads the document, and a growing
	// counter grows; zero means DefaultInterval.
	Interval time.Duration
	// Now is the clock counters grow by; nil means time.Now.
	Now func() time.Time
}

// HeldRelPath is the record, below the agent's host path, of the counters a
// counter fault last held, so the Simulator resets a counter whose fault
// was removed while the agent was down.
const HeldRelPath = "state/nic-counters-held.json"

// counterFile is one counter's run-time file: of an RDMA device or of an
// interface, relative to its directory.
type counterFile struct {
	Device string `json:"device,omitempty"`
	Netdev string `json:"netdev,omitempty"`
	Rel    string `json:"file"`
}

// entry is the file's entry and its kind.
func (f counterFile) entry() (nicsysfs.Kind, string) {
	if f.Netdev != "" {
		return nicsysfs.Netdev, f.Netdev
	}
	return nicsysfs.RDMA, f.Device
}

// port is one RDMA port of the node and the interface on it, if any.
type port struct {
	device string
	number int
	netdev string
}

// Simulator applies the snapshot of the faults in force.
type Simulator struct {
	host *host.Host
	opts Options

	mu sync.Mutex
	// surfaces is whether the node shows its network surfaces; ports and
	// netdevs are its RDMA ports and its interfaces, each interface with
	// whether it is Ethernet, which has a tap.
	surfaces bool
	ports    []port
	netdevs  map[string]bool
	// heldDown are the taps a fault took down, which come back up when it
	// clears.
	heldDown map[string]bool
	// held are the counters a counter fault holds, as HeldRelPath records
	// them; nil until read.
	held map[counterFile]bool
	// changed signals a change to the faults in force, or that a counter
	// grew.
	changed chan struct{}
	// adopted is whether a pass has seen the node's interfaces since the
	// agent started (see adoptTaps).
	adopted bool
	// reason says what the last pass couldn't apply; empty when it applied
	// everything.
	reason string
}

// New returns the Simulator. It fails without a Source.
func New(h *host.Host, opts Options) (*Simulator, error) {
	if opts.Source == nil {
		return nil, errors.New("nic-faults: a fault source is required")
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Simulator{host: h, opts: opts, heldDown: map[string]bool{}, changed: make(chan struct{}, 1)}, nil
}

// Name implements agent.Simulator.
func (s *Simulator) Name() string { return name }

// Ready implements agent.Simulator: faults never fail the node; Reason says
// what didn't apply.
func (s *Simulator) Ready() bool { return true }

// Reason implements agent.Reasoner.
func (s *Simulator) Reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// Stage records the node's ports and interfaces and reads the document, so
// the reconcile applies the faults in force now. It writes nothing: the
// files it changes are rendered in the same Stage wave.
func (s *Simulator) Stage(_ context.Context, state *agent.State) error {
	var (
		ports   []port
		netdevs map[string]bool
	)
	if state.NetworkSurfaces {
		ports, netdevs = nodePorts(&state.NICs)
	}
	s.mu.Lock()
	s.surfaces, s.ports, s.netdevs = state.NetworkSurfaces, ports, netdevs
	s.mu.Unlock()
	s.opts.Source.Refresh()
	return nil
}

// nodePorts are the RDMA ports and the interfaces of nics.
func nodePorts(nics *nicstate.NICs) ([]port, map[string]bool) {
	var ports []port
	for _, d := range nics.Devices {
		for _, p := range d.Ports {
			ports = append(ports, port{device: d.Name, number: p.Number, netdev: p.Netdev})
		}
	}
	netdevs := map[string]bool{}
	for _, n := range nics.Netdevs {
		netdevs[n.Name] = n.LinkLayer == nicstate.LinkLayerEthernet
	}
	return ports, netdevs
}

// FinishStage applies the faults once the Stage wave has rendered the tree,
// under the staging lock and before the Apply wave copies the tree to the
// layer, so neither sees the other half done.
func (s *Simulator) FinishStage(*agent.State) { s.apply() }

// FollowNICFaults implements agent.NICFaultsFollower.
func (s *Simulator) FollowNICFaults(context.Context) { s.apply() }

// FollowLivePorts applies the faults again when the live ports change, as
// they do when netdev makes a port's tap again. netdev creates a faulted tap
// down from the faults it read; this pass covers a fault that changed since.
func (s *Simulator) FollowLivePorts(context.Context) { s.apply() }

// NICFaultsChanged implements agent.NICFaultsChanger: the source's changes,
// and each interval while a counter grows.
func (s *Simulator) NICFaultsChanged() <-chan struct{} { return s.changed }

// Run reads the document every interval until ctx ends, and signals a
// change on each interval a counter grows.
func (s *Simulator) Run(ctx context.Context) error {
	t := time.NewTicker(s.opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.opts.Source.Changed():
			s.notify()
		case <-t.C:
			s.opts.Source.Refresh()
			if growing(s.opts.Source.Snapshot().Doc) {
				s.notify()
			}
		}
	}
}

func (s *Simulator) notify() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// growing reports whether a counter fault in doc grows.
func growing(doc *faults.Doc) bool {
	return doc != nil && slices.ContainsFunc(doc.Counters, faults.CounterFault.Growing)
}

// Reload is a no-op: Stage records every State.
func (s *Simulator) Reload(context.Context, *agent.State) error { return nil }

// Discard leaves every file as it is: a fault outlives the agent, and the
// renderer keeps the files' values for the next one.
func (s *Simulator) Discard(context.Context) error { return nil }

// apply shows the snapshot on every port and interface of the node. With no
// document read yet, it changes nothing.
func (s *Simulator) apply() {
	snap := s.opts.Source.Snapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	var problems []string
	if snap.Err != nil {
		problems = append(problems, snap.Err.Error())
	}
	switch {
	case snap.Doc == nil:
	case !s.surfaces:
		if !snap.Doc.Empty() {
			problems = append(problems, "no NIC fault applies: the node shows no network surfaces "+
				"(the NodeNetworkSurfaces gate is off, or the profile declares no NIC slots)")
		}
	default:
		problems = append(problems, s.applyDoc(snap.Doc)...)
	}
	s.setReason(problems)
}

// applyDoc shows doc on every port and interface, and returns what it
// couldn't apply.
func (s *Simulator) applyDoc(doc *faults.Doc) []string {
	boot := nicsysfs.LoadBootValues(s.host.Root)
	counted := carrierCounted(doc)
	ifDown, problems := s.downInterfaces(doc)
	linkDown, portProblems := s.showPorts(boot, doc, ifDown)
	problems = append(problems, portProblems...)
	maps.Copy(linkDown, ifDown)
	problems = append(problems, s.adoptTaps(linkDown)...)
	for _, n := range slices.Sorted(maps.Keys(s.netdevs)) {
		if err := s.showLink(boot, n, s.netdevs[n], linkDown[n], !counted[n]); err != nil {
			problems = append(problems, err.Error())
		}
	}
	problems = append(problems, s.showCounters(boot, doc)...)
	return append(problems, s.charDeviceProblems(doc)...)
}

// downInterfaces are the node's interfaces an interface fault holds down,
// and the faults that name an interface the node doesn't have.
func (s *Simulator) downInterfaces(doc *faults.Doc) (map[string]bool, []string) {
	down := map[string]bool{}
	var problems []string
	for _, f := range doc.Netdevs {
		if _, ok := s.netdevs[f.Name]; !ok {
			problems = append(problems, f.String()+": no such interface on this node")
			continue
		}
		down[f.Name] = true
	}
	return down, problems
}

// showPorts holds down every port a port fault names, and every Ethernet
// port whose interface ifDown holds down: mlx5 reports a RoCE port DOWN and
// Disabled while its interface is down (MEP-0020 D2). An InfiniBand port
// keeps its state while its IPoIB interface is down. It returns the
// interfaces of the ports a port fault holds down, which go down with them,
// and what it couldn't apply.
func (s *Simulator) showPorts(boot nicsysfs.BootValues, doc *faults.Doc, ifDown map[string]bool) (map[string]bool, []string) {
	linkDown := map[string]bool{}
	var problems []string
	known := map[faults.PortFault]bool{}
	for _, p := range s.ports {
		known[faults.PortFault{Device: p.device, Port: p.number}] = true
		_, down := doc.Port(p.device, p.number)
		if down && p.netdev != "" {
			linkDown[p.netdev] = true
		}
		// An interface's link layer is its port's, so an Ethernet interface
		// is on an Ethernet port.
		down = down || (ifDown[p.netdev] && s.netdevs[p.netdev])
		if err := s.showPort(boot, p, down); err != nil {
			problems = append(problems, err.Error())
		}
	}
	for _, f := range doc.Ports {
		if !known[faults.PortFault{Device: f.Device, Port: f.Port}] {
			problems = append(problems, f.String()+": no such port on this node")
		}
	}
	return linkDown, problems
}

// charDeviceProblems says which missing character device faults the sysfs
// layer can't apply: a device the node lacks or that has no character
// devices, and the classes the node's kernel has, which stay overlaid.
func (s *Simulator) charDeviceProblems(doc *faults.Doc) []string {
	var problems []string
	for _, f := range doc.MissingCharDevices {
		if !slices.ContainsFunc(s.ports, func(p port) bool { return p.device == f.Device }) {
			problems = append(problems, f.String()+": no such RDMA device on this node")
			continue
		}
		entries, err := nicsysfs.RenderedCharDevices(s.host.Root, f.Device)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", f, err))
		}
		if len(entries) == 0 {
			problems = append(problems, "device "+f.Device+": the node renders no umad, issm or uverbs entry for it")
			continue
		}
		for _, class := range slices.Sorted(maps.Keys(entries)) {
			if _, err := os.Stat(s.host.SysPath(class)); err == nil {
				problems = append(problems, fmt.Sprintf("%s: kept in /sys/%s, which the node's kernel has: "+
					"selected containers see it through an overlay, which would keep a removed entry readable", f, class))
			}
		}
	}
	return problems
}

const carrierChanges = "carrier_changes"

// carrierCounted is the interfaces whose carrier_changes a counter fault
// holds: the fault counts their carrier changes itself, so a link change
// adds nothing. Without this, showLink would count the change and
// showCounters take it back in the same pass, and a reader could see the
// counter go up and then down.
func carrierCounted(doc *faults.Doc) map[string]bool {
	counted := map[string]bool{}
	for _, c := range doc.Counters {
		if c.Netdev != "" && c.Name == carrierChanges {
			counted[c.Netdev] = true
		}
	}
	return counted
}

// showCounters holds every counter a fault names at its value now, and
// gives a counter whose fault was removed back its boot value.
func (s *Simulator) showCounters(boot nicsysfs.BootValues, doc *faults.Doc) []string {
	var problems []string
	if s.held == nil {
		held, err := loadHeld(s.host.RootPath(HeldRelPath))
		if err != nil {
			// Without the record, only counters a fault names now are
			// known; a counter whose fault was removed while the agent
			// was down keeps its value.
			problems = append(problems, err.Error())
		}
		s.held = held
	}
	before := maps.Clone(s.held)
	holds, held := s.holdCounters(doc)
	problems = append(problems, held...)
	problems = append(problems, s.resetCounters(boot, holds)...)
	if !maps.Equal(before, s.held) {
		if err := saveHeld(s.host.RootPath(HeldRelPath), s.held); err != nil {
			problems = append(problems, fmt.Sprintf("record the counters faults hold: %v", err))
		}
	}
	return problems
}

// holdCounters shows every counter a fault names at its value now, up to
// the largest value its file shows, and returns the files it holds and
// what it couldn't apply.
func (s *Simulator) holdCounters(doc *faults.Doc) (map[counterFile]bool, []string) {
	var problems []string
	now := s.opts.Now()
	holds := map[counterFile]bool{}
	for _, c := range doc.Counters {
		f, ok := fileOf(c)
		if !ok {
			problems = append(problems, c.String()+": not a counter this node renders")
			continue
		}
		k, entry := f.entry()
		value := strconv.FormatUint(c.At(now, nicsysfs.CounterMax(k, c.Name)), 10)
		changed, err := s.set(k, entry, f.Rel, value)
		switch {
		case errors.Is(err, nicsysfs.ErrNotRendered):
			problems = append(problems, c.String()+": no such counter on this node")
			continue
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", c, err))
		case changed:
			zap.L().Debug("NIC counter set", zap.Stringer("counter", c), zap.String("value", value))
		}
		holds[f] = true
		s.held[f] = true
	}
	return holds, problems
}

// resetCounters gives every counter a fault held before, and no fault
// holds now, its boot value, and returns what it couldn't reset.
func (s *Simulator) resetCounters(boot nicsysfs.BootValues, holds map[counterFile]bool) []string {
	var problems []string
	for _, f := range slices.SortedFunc(maps.Keys(s.held), compareCounterFiles) {
		if holds[f] {
			continue
		}
		k, entry := f.entry()
		value, ok := boot.Value(k, entry, f.Rel)
		if !ok {
			// Not rendered now: reset it once it is, since a re-render
			// gives a counter back the value it kept.
			continue
		}
		if _, err := s.set(k, entry, f.Rel, value); err != nil {
			problems = append(problems, fmt.Sprintf("reset %s/%s: %v", entry, f.Rel, err))
			continue
		}
		delete(s.held, f)
		zap.L().Info("NIC counter fault removed; counter reset to its boot value",
			zap.String("entry", entry), zap.String("file", f.Rel), zap.String("value", value))
	}
	return problems
}

// fileOf is the run-time file of the counter c names, from the renderer's
// lists.
func fileOf(c faults.CounterFault) (counterFile, bool) {
	if c.Netdev != "" {
		rel, ok := nicsysfs.NetdevCounterRel(c.Name)
		return counterFile{Netdev: c.Netdev, Rel: rel}, ok
	}
	rel, ok := nicsysfs.RDMACounterRel(c.Port, c.Name)
	return counterFile{Device: c.Device, Rel: rel}, ok
}

func compareCounterFiles(a, b counterFile) int {
	return cmp.Or(cmp.Compare(a.Netdev, b.Netdev), cmp.Compare(a.Device, b.Device), cmp.Compare(a.Rel, b.Rel))
}

// loadHeld reads the record of held counters; a missing record holds none.
func loadHeld(path string) (map[counterFile]bool, error) {
	held := map[counterFile]bool{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return held, nil
	}
	var files []counterFile
	if err == nil {
		err = json.Unmarshal(data, &files)
	}
	if err != nil {
		return held, fmt.Errorf("read the counters NIC faults held: %w", err)
	}
	for _, f := range files {
		held[f] = true
	}
	return held, nil
}

// saveHeld writes the record of held counters, or removes it when none are
// held.
func saveHeld(path string, held map[counterFile]bool) error {
	if len(held) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(slices.SortedFunc(maps.Keys(held), compareCounterFiles))
	if err != nil {
		return err
	}
	return fsutil.Write(path, data, 0o644)
}

// showPort holds an RDMA port down, or gives it back its boot state. A port
// that isn't rendered, as with the InfiniBand mock tier off, matters only
// when a fault names it.
func (s *Simulator) showPort(boot nicsysfs.BootValues, p port, down bool) error {
	dir := fmt.Sprintf("ports/%d/", p.number)
	want := map[string]string{"state": downState, "phys_state": downPhysState}
	var errs []error
	for _, f := range []string{"state", "phys_state"} {
		value := want[f]
		if !down {
			v, ok := boot.Value(nicsysfs.RDMA, p.device, dir+f)
			if !ok {
				continue
			}
			value = v
		}
		changed, err := s.set(nicsysfs.RDMA, p.device, dir+f, value)
		if err != nil {
			errs = append(errs, err)
		}
		if changed {
			zap.L().Info("NIC port state changed", zap.String("device", p.device), zap.Int("port", p.number),
				zap.String("file", f), zap.String("value", value), zap.Bool("fault", down))
		}
	}
	if err := errors.Join(errs...); err != nil {
		if !down && errors.Is(err, nicsysfs.ErrNotRendered) {
			return nil
		}
		return fmt.Errorf("%s port %d: %w", p.device, p.number, err)
	}
	return nil
}

// showLink holds an interface's link down, or gives it back its boot
// state, and, when count is set, counts each change of its carrier as the
// kernel does. An Ethernet interface's tap follows.
func (s *Simulator) showLink(boot nicsysfs.BootValues, netdev string, ethernet, down, count bool) error {
	operstate, carrier := downOperState, downCarrier
	if !down {
		var ok1, ok2 bool
		operstate, ok1 = boot.Value(nicsysfs.Netdev, netdev, "operstate")
		carrier, ok2 = boot.Value(nicsysfs.Netdev, netdev, "carrier")
		if !ok1 || !ok2 {
			// Not rendered: nothing to restore, and the tap, if any, is
			// netdev's to make.
			return s.showTap(netdev, ethernet, down)
		}
	}
	var errs []error
	_, err := s.set(nicsysfs.Netdev, netdev, "operstate", operstate)
	errs = append(errs, err)
	if err == nil {
		changed, err := s.set(nicsysfs.Netdev, netdev, "carrier", carrier)
		errs = append(errs, err)
		if changed && count {
			errs = append(errs, s.countCarrierChange(netdev))
		}
		if changed {
			zap.L().Info("NIC interface link changed", zap.String("netdev", netdev),
				zap.String("operstate", operstate), zap.Bool("fault", down))
		}
	}
	errs = append(errs, s.showTap(netdev, ethernet, down))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("interface %s: %w", netdev, err)
	}
	return nil
}

// adoptTaps, on the agent's first pass over the node's interfaces, takes
// over the taps netdev created at start, and returns what it couldn't set.
// netdev creates a faulted port down from the faults it read then, so a
// fault that cleared before this pass would leave a tap down that no fault
// holds. Each Ethernet tap no fault holds now is set up, which changes
// nothing on one already up; the taps are this agent's own, so it fights no
// other owner of the link.
// A tap netdev creates again later, for a fault that clears before the next
// pass, stays down until the next fault on it clears; the window is one pass.
func (s *Simulator) adoptTaps(linkDown map[string]bool) []string {
	if s.adopted || len(s.netdevs) == 0 || s.opts.Links == nil {
		return nil
	}
	s.adopted = true
	var problems []string
	for _, n := range slices.Sorted(maps.Keys(s.netdevs)) {
		if !s.netdevs[n] || linkDown[n] {
			continue
		}
		if err := s.opts.Links.SetUp(n, true); err != nil {
			// Held, so the next pass tries again.
			s.heldDown[n] = true
			problems = append(problems, fmt.Sprintf("interface %s: bring the tap up: %v", n, err))
		}
	}
	return problems
}

// showTap takes an Ethernet interface's tap down while a fault holds it, and
// brings back up one a fault took down. A tap no fault took down is left
// alone, so the applier never fights another owner of the link.
func (s *Simulator) showTap(netdev string, ethernet, down bool) error {
	if !ethernet || s.opts.Links == nil {
		return nil
	}
	switch {
	case down:
		if !s.heldDown[netdev] {
			zap.L().Info("taking a faulted port's tap down", zap.String("netdev", netdev))
		}
		// Held even when it fails, so clearing the fault brings it back.
		s.heldDown[netdev] = true
		if err := s.opts.Links.SetUp(netdev, false); err != nil {
			return fmt.Errorf("take the tap down: %w", err)
		}
	case s.heldDown[netdev]:
		if err := s.opts.Links.SetUp(netdev, true); err != nil {
			return fmt.Errorf("bring the tap back up: %w", err)
		}
		delete(s.heldDown, netdev)
		zap.L().Info("bringing a cleared port's tap back up", zap.String("netdev", netdev))
	}
	return nil
}

// set writes a run-time file, rendered and served, and reports whether the
// rendered file held another value.
func (s *Simulator) set(k nicsysfs.Kind, entry, rel, value string) (bool, error) {
	cur, err := nicsysfs.ReadRuntime(s.host.Root, k, entry, rel)
	if err != nil {
		return false, fmt.Errorf("%s: %w", rel, nicsysfs.ErrNotRendered)
	}
	if err := nicsysfs.WriteServed(s.host.Root, k, entry, rel, value); err != nil {
		return false, fmt.Errorf("%s: %w", rel, err)
	}
	return cur != value, nil
}

// countCarrierChange adds one to an interface's carrier_changes, as the
// kernel does for each carrier change, either way.
func (s *Simulator) countCarrierChange(netdev string) error {
	cur, err := nicsysfs.ReadRuntime(s.host.Root, nicsysfs.Netdev, netdev, "carrier_changes")
	if err != nil {
		return fmt.Errorf("carrier_changes: %w", nicsysfs.ErrNotRendered)
	}
	n, err := strconv.ParseUint(cur, 10, 64)
	if err != nil {
		// Something other than a counter: start counting again from the
		// boot value, as a driver reload would.
		zap.L().Warn("carrier_changes is not a counter; counting from 0", zap.String("netdev", netdev), zap.String("value", cur))
		n = 0
	}
	if err := nicsysfs.WriteServed(s.host.Root, nicsysfs.Netdev, netdev, "carrier_changes", strconv.FormatUint(n+1, 10)); err != nil {
		return fmt.Errorf("carrier_changes: %w", err)
	}
	return nil
}

// setReason records what the last pass couldn't apply, and logs a change.
func (s *Simulator) setReason(problems []string) {
	reason := ""
	if len(problems) > 0 {
		reason = "NIC faults not fully applied: " + strings.Join(problems, "; ")
	}
	if reason == s.reason {
		return
	}
	s.reason = reason
	if reason != "" {
		zap.L().Warn("NIC faults not fully applied", zap.Strings("problems", problems))
	} else {
		zap.L().Info("NIC faults applied")
	}
}
