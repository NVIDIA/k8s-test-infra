// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package nicfaults

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// Two NICs, each on its own function: mlx5_0, a RoCE port with an Ethernet
// interface, and mlx5_1, an InfiniBand port with an IPoIB one. Identifiers
// are synthetic.
const (
	roceFn = "sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
	ibFn   = "sys/devices/pci0000:00/0000:00:02.0/0000:02:00.0"
	eth    = "enp1s0f0np0"
	ipoib  = "ibp2s0"
)

func nodeNICs() *nicstate.NICs {
	return &nicstate.NICs{
		Devices: []nicstate.RDMADevice{
			{
				Name: "mlx5_0", Function: "0000:01:00.0", NodeType: "1: CA", NodeGUID: "0000:0000:0000:0001",
				Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyRoCE, Width: 4, LaneSpeed: "NDR", CapMask: "0x0", Netdev: eth}},
			},
			{
				Name: "mlx5_1", Function: "0000:02:00.0", NodeType: "1: CA", NodeGUID: "0000:0000:0000:0002",
				Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB, Width: 4, LaneSpeed: "NDR", CapMask: "0x0", Netdev: ipoib}},
			},
		},
		Netdevs: []nicstate.Netdev{
			{Name: eth, Function: "0000:01:00.0", LinkLayer: nicstate.LinkLayerEthernet, Address: "02:00:00:00:00:01"},
			{Name: ipoib, Function: "0000:02:00.0", LinkLayer: nicstate.LinkLayerInfiniBand},
		},
	}
}

// fakeLinks records each tap change, as netdev's SetUp makes it: only when
// the tap is in another state.
type fakeLinks struct {
	mu    sync.Mutex
	down  map[string]bool
	calls []string
	err   error
}

func (f *fakeLinks) SetUp(name string, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.down[name] == !up {
		return nil
	}
	f.down[name] = !up
	f.calls = append(f.calls, fmt.Sprintf("%s up=%t", name, up))
	return nil
}

type node struct {
	t     *testing.T
	host  *host.Host
	root  string
	doc   string
	src   *Source
	sim   *Simulator
	links *fakeLinks
	// now is the Simulator's clock.
	now time.Time
}

// newNode renders nodeNICs below a new root, copies the tree into the layer
// as the agent serves it, and returns a Simulator staged on it.
func newNode(t *testing.T) *node {
	t.Helper()
	h := host.New(t.TempDir())
	root := h.Root
	for _, fn := range []string{roceFn, ibFn} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, fn), 0o755))
	}
	render(t, root)
	copyToLayer(t, root)
	n := &node{t: t, host: h, root: root, doc: filepath.Join(root, faults.RelPath), links: &fakeLinks{down: map[string]bool{}}, now: t0}
	n.restart()
	return n
}

// t0 is when the tests' counter faults are set.
var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// restart gives the node a new Simulator and source, as a new agent.
func (n *node) restart() {
	n.t.Helper()
	n.links = &fakeLinks{down: map[string]bool{}}
	n.src = NewSource(n.doc)
	sim, err := New(n.host, Options{Source: n.src, Links: n.links, Now: func() time.Time { return n.now }})
	require.NoError(n.t, err)
	n.sim = sim
}

func render(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, nicsysfs.Render(nicsysfs.Options{Root: root, NICs: nodeNICs(), Dirs: map[string]string{
		"0000:01:00.0": roceFn, "0000:02:00.0": ibFn,
	}}))
}

// copyToLayer copies the rendered sys/devices into the layer, as the
// sys-overlay simulator does.
func copyToLayer(t *testing.T, root string) {
	t.Helper()
	src := filepath.Join(root, "sys/devices")
	dst := filepath.Join(syslayer.Dir(root), syslayer.DevicesRelPath)
	require.NoError(t, filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		switch {
		case d.IsDir():
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
		}
		return nil
	}))
}

// reconcile stages the Simulator on the node and applies, as a reconcile
// does.
func (n *node) reconcile(surfaces bool) {
	n.t.Helper()
	st := &agent.State{NetworkSurfaces: surfaces, NICs: *nodeNICs()}
	require.NoError(n.t, n.sim.Stage(n.t.Context(), st))
	n.sim.FinishStage(st)
}

// write writes the fault document and has the Simulator follow it, as the
// agent does on the source's signal.
func (n *node) write(doc string) {
	n.t.Helper()
	require.NoError(n.t, os.MkdirAll(filepath.Dir(n.doc), 0o755))
	require.NoError(n.t, os.WriteFile(n.doc, []byte(doc), 0o644))
	n.src.Refresh()
	n.sim.FollowNICFaults(n.t.Context())
}

// read returns a run-time file's value, and checks the layer serves the same
// contents.
func (n *node) read(k nicsysfs.Kind, entry, rel string) string {
	n.t.Helper()
	class := map[nicsysfs.Kind]string{nicsysfs.RDMA: nicsysfs.ClassInfiniband, nicsysfs.Netdev: nicsysfs.ClassNet}[k]
	dir, err := filepath.EvalSymlinks(filepath.Join(n.root, class, entry))
	require.NoError(n.t, err)
	b, err := os.ReadFile(filepath.Join(dir, rel))
	require.NoError(n.t, err)
	require.Len(n.t, b, nicsysfs.FixedSize, "%s/%s keeps its size", entry, rel)
	root, err := filepath.EvalSymlinks(n.root)
	require.NoError(n.t, err)
	inSys, err := filepath.Rel(filepath.Join(root, "sys/devices"), dir)
	require.NoError(n.t, err)
	served, err := os.ReadFile(filepath.Join(syslayer.Dir(n.root), syslayer.DevicesRelPath, inSys, rel))
	require.NoError(n.t, err)
	require.Equal(n.t, string(b), string(served), "the merged /sys serves %s/%s as rendered", entry, rel)
	return strings.TrimRight(string(b), " \n")
}

type link struct{ operstate, carrier, carrierChanges string }

func (n *node) link(netdev string) link {
	n.t.Helper()
	return link{
		operstate:      n.read(nicsysfs.Netdev, netdev, "operstate"),
		carrier:        n.read(nicsysfs.Netdev, netdev, "carrier"),
		carrierChanges: n.read(nicsysfs.Netdev, netdev, "carrier_changes"),
	}
}

func (n *node) portState(device string) [2]string {
	n.t.Helper()
	return [2]string{n.read(nicsysfs.RDMA, device, "ports/1/state"), n.read(nicsysfs.RDMA, device, "ports/1/phys_state")}
}

var (
	active   = [2]string{"4: ACTIVE", "5: LinkUp"}
	disabled = [2]string{"1: DOWN", "3: Disabled"}
)

const portDown = "version: 1\nports:\n  - device: mlx5_0\n    port: 1\n    state: down\n"

// A port fault takes the port's RDMA state, its interface's link and its
// tap down together, in the rendered tree and the merged /sys; clearing it
// brings all of them back, and each carrier change is counted.
func TestPortDownAndBack(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	require.Equal(t, active, n.portState("mlx5_0"))
	require.Equal(t, link{"up", "1", "0"}, n.link(eth))

	n.write(portDown)
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))
	require.Equal(t, active, n.portState("mlx5_1"), "the other port stays up")
	require.Equal(t, link{"up", "1", "0"}, n.link(ipoib))
	require.Equal(t, []string{eth + " up=false"}, n.links.calls)
	require.Empty(t, n.sim.Reason())

	// Applying again changes nothing and counts no change.
	n.sim.FollowNICFaults(t.Context())
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))

	n.write("version: 1\n")
	require.Equal(t, active, n.portState("mlx5_0"))
	require.Equal(t, link{"up", "1", "2"}, n.link(eth))
	require.Equal(t, []string{eth + " up=false", eth + " up=true"}, n.links.calls)
	require.Empty(t, n.sim.Reason())
}

// An interface fault on an Ethernet port also takes the RDMA port down, as
// mlx5 shows a RoCE port whose interface is down; clearing it brings the
// port back. On an InfiniBand port it changes only the IPoIB link, which has
// no tap.
func TestInterfaceDown(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)

	n.write("version: 1\nnetdevs:\n  - name: " + eth + "\n    operstate: down\n")
	require.Equal(t, disabled, n.portState("mlx5_0"), "a RoCE port follows its interface")
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))
	require.Equal(t, []string{eth + " up=false"}, n.links.calls)

	n.write("version: 1\nnetdevs:\n  - name: " + ipoib + "\n    operstate: down\n")
	require.Equal(t, active, n.portState("mlx5_0"), "clearing the interface fault brings the port back")
	require.Equal(t, link{"up", "1", "2"}, n.link(eth))
	require.Equal(t, active, n.portState("mlx5_1"), "an InfiniBand port doesn't follow its IPoIB interface")
	require.Equal(t, link{"down", "0", "1"}, n.link(ipoib))
	require.Equal(t, []string{eth + " up=false", eth + " up=true"}, n.links.calls, "IPoIB has no tap")
}

// A port fault and an interface fault on the same Ethernet link hold the
// port and the link down until both clear.
func TestALinkStaysDownWhileAnyFaultHoldsIt(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown + "netdevs:\n  - name: " + eth + "\n    operstate: down\n")
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))

	n.write("version: 1\nnetdevs:\n  - name: " + eth + "\n    operstate: down\n")
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))

	n.write("version: 1\n")
	require.Equal(t, active, n.portState("mlx5_0"))
	require.Equal(t, link{"up", "1", "2"}, n.link(eth))
}

// Clearing restores the value the renderer seeded, whatever it is, not a
// fixed "up".
func TestClearRestoresTheSeededValue(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown)

	seeds := filepath.Join(n.root, nicsysfs.SeedsRelPath)
	b, err := os.ReadFile(seeds)
	require.NoError(t, err)
	b = []byte(strings.ReplaceAll(string(b), `\u001f4: ACTIVE"`, `\u001f2: INIT"`))
	require.NoError(t, os.WriteFile(seeds, b, 0o644))

	n.write("version: 1\n")
	require.Equal(t, [2]string{"2: INIT", "5: LinkUp"}, n.portState("mlx5_0"))
}

// A re-render, and an agent that stops and starts again, keep a port down:
// the files are run-time values and the document outlives the agent.
func TestAFaultSurvivesARestart(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown)

	render(t, n.root)
	require.Equal(t, disabled, n.portState("mlx5_0"), "a re-render keeps the fault")
	require.NoError(t, nicsysfs.Clear(n.root))
	render(t, n.root)
	copyToLayer(t, n.root)
	require.Equal(t, disabled, n.portState("mlx5_0"), "a restart renders the kept value")

	n.restart()
	// netdev creates the faulted port's tap down.
	n.links.down[eth] = true
	n.reconcile(true)
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Equal(t, link{"down", "0", "1"}, n.link(eth), "no carrier change counted for a link that stayed down")
	require.Empty(t, n.links.calls, "the tap was created down and stays down")

	n.write("version: 1\n")
	require.Equal(t, []string{eth + " up=true"}, n.links.calls, "clearing the fault brings the tap up")
}

// A tap netdev created down for a fault that cleared before the agent's
// first pass comes up on that pass; one a fault holds stays down.
func TestTheFirstPassBringsUpATapNoFaultHolds(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.links.down[eth] = true

	n.reconcile(true)

	require.Equal(t, []string{eth + " up=true"}, n.links.calls)
	require.Empty(t, n.sim.Reason())

	// Later passes leave a tap no fault took down alone.
	n.links.down[eth] = true
	n.sim.FollowNICFaults(t.Context())
	require.Equal(t, []string{eth + " up=true"}, n.links.calls)
}

// A tap the first pass couldn't bring up is tried again on the next one.
func TestTheFirstPassRetriesATapItCouldNotBringUp(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.links.down[eth] = true
	n.links.err = errors.New("boom")

	n.reconcile(true)
	require.Contains(t, n.sim.Reason(), "bring the tap up")

	n.links.err = nil
	n.sim.FollowNICFaults(t.Context())
	require.Equal(t, []string{eth + " up=true"}, n.links.calls)
	require.Empty(t, n.sim.Reason())
}

// A fault for a port or an interface the node doesn't have is a reason on
// /readyz; the others still apply.
func TestAFaultThatCantApplyIsAReason(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown + "  - device: mlx5_7\n    port: 1\n    state: down\n" +
		"netdevs:\n  - name: eth9\n    operstate: down\n")

	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Contains(t, n.sim.Reason(), "mlx5_7 port 1: no such port on this node")
	require.Contains(t, n.sim.Reason(), "interface eth9: no such interface on this node")
	require.True(t, n.sim.Ready(), "a fault never fails the node")

	n.write(portDown)
	require.Empty(t, n.sim.Reason())
}

// A tap that can't be set is reported, and the files still change.
func TestATapThatCantBeSetIsAReason(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.links.err = errors.New("a link with this name exists and is not Mokka's")
	n.write(portDown)
	require.Equal(t, link{"down", "0", "1"}, n.link(eth))
	require.Contains(t, n.sim.Reason(), "interface "+eth+": take the tap down")
}

// After a fault clears, the applier leaves the tap to its other owners.
func TestAClearedTapIsLeftAlone(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown)
	n.write("version: 1\n")
	n.links.calls = nil
	n.links.down[eth] = true // another owner takes the tap down
	n.sim.FollowNICFaults(t.Context())
	require.Empty(t, n.links.calls)
}

// A document this agent can't read, such as one a newer Mokka wrote, leaves
// the faults last read in force and says why; one it can read again takes
// over.
func TestANewerDocumentKeepsTheFaultsInForce(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown)

	n.write("version: 4\nports: []\n")
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Contains(t, n.sim.Reason(), "newer than this Mokka reads")

	n.write("version: 1\n")
	require.Equal(t, active, n.portState("mlx5_0"))
	require.Empty(t, n.sim.Reason())
}

// With no document read, as when the agent starts on a newer one, nothing
// changes: the ports stay as the renderer kept them.
func TestNoDocumentReadChangesNothing(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(n.doc), 0o755))
	require.NoError(t, os.WriteFile(n.doc, []byte("version: 4\n"), 0o644))
	require.NoError(t, nicsysfs.WriteRuntime(n.root, nicsysfs.RDMA, "mlx5_0", "ports/1/state", "1: DOWN"))

	n.reconcile(true)
	v, err := nicsysfs.ReadRuntime(n.root, nicsysfs.RDMA, "mlx5_0", "ports/1/state")
	require.NoError(t, err)
	require.Equal(t, "1: DOWN", v)
	require.Contains(t, n.sim.Reason(), "newer than this Mokka reads")
	require.Empty(t, n.links.calls)
}

// A node that shows no network surfaces has nothing to fault, and says so
// while a fault is in force.
func TestNoSurfacesIsAReason(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(false)
	require.Empty(t, n.sim.Reason())
	n.write(portDown)
	require.Contains(t, n.sim.Reason(), "the node shows no network surfaces")
	require.Equal(t, active, n.portState("mlx5_0"))
}

// A tap netdev makes again comes up; following the live ports takes it down
// again while its fault holds.
func TestATapMadeAgainGoesDown(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(portDown)
	n.links.down[eth] = false // netdev made the tap again, up

	n.sim.FollowLivePorts(t.Context())
	require.Equal(t, []string{eth + " up=false", eth + " up=false"}, n.links.calls)
}

// The source publishes a change once, and a document that doesn't parse
// leaves the last one in force.
func TestSourceSignalsEachChange(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), faults.RelPath)
	src := NewSource(path)
	require.Nil(t, src.Snapshot().Doc, "nothing read yet")

	require.True(t, src.Refresh(), "a missing document is no faults")
	require.True(t, src.Snapshot().Doc.Empty())
	<-src.Changed()
	require.False(t, src.Refresh())

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(portDown), 0o644))
	require.True(t, src.Refresh())
	_, ok := src.Snapshot().Doc.Port("mlx5_0", 1)
	require.True(t, ok)
	require.False(t, src.Refresh())

	require.NoError(t, os.WriteFile(path, []byte("version: 1\nports: [\n"), 0o644))
	require.True(t, src.Refresh())
	require.False(t, src.Refresh(), "the same error is no change")
	snap := src.Snapshot()
	require.Error(t, snap.Err)
	_, ok = snap.Doc.Port("mlx5_0", 1)
	require.True(t, ok, "the faults last read stay in force")

	require.NoError(t, os.WriteFile(path, []byte(portDown), 0o644))
	require.True(t, src.Refresh(), "the error cleared")
	require.NoError(t, src.Snapshot().Err)
	require.Len(t, src.Changed(), 1, "changes coalesce")
}

// counterDoc is a version 2 document with counter faults, each a YAML flow
// mapping.
func counterDoc(counters ...string) string {
	var doc strings.Builder
	doc.WriteString("version: 2\ncounters:\n")
	for _, c := range counters {
		doc.WriteString("  - " + c + "\n")
	}
	return doc.String()
}

const symbolErrorRel = "ports/1/counters/symbol_error"

func (n *node) symbolErrors() string {
	n.t.Helper()
	return n.read(nicsysfs.RDMA, "mlx5_1", symbolErrorRel)
}

// tick moves the clock and applies, as each interval does while a counter
// grows.
func (n *node) tick(d time.Duration) {
	n.t.Helper()
	n.now = n.now.Add(d)
	n.sim.FollowNICFaults(n.t.Context())
}

// A counter fault sets a counter, grows it by whole counts from when it was
// set, holds it when the growth stops, and gives it back its boot value when
// the fault is removed, in the rendered tree and the merged /sys.
func TestCounterSetGrowStopAndReset(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	require.Equal(t, "0", n.symbolErrors())

	n.write(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 5}"))
	require.Equal(t, "5", n.symbolErrors())
	require.Equal(t, "0", n.read(nicsysfs.RDMA, "mlx5_0", symbolErrorRel), "the other port's counter stays")

	n.write(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 5, ratePerSecond: 2.5, since: " + t0.Format(time.RFC3339) + "}"))
	n.tick(time.Second)
	require.Equal(t, "7", n.symbolErrors())
	n.tick(3 * time.Second)
	require.Equal(t, "15", n.symbolErrors())

	n.write(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 15}"))
	n.tick(time.Hour)
	require.Equal(t, "15", n.symbolErrors(), "a stopped counter keeps its value")
	require.FileExists(t, filepath.Join(n.root, HeldRelPath))

	n.write("version: 1\n")
	require.Equal(t, "0", n.symbolErrors(), "removing the fault resets the counter")
	require.NoFileExists(t, filepath.Join(n.root, HeldRelPath), "no counter held, no record")
	require.Empty(t, n.sim.Reason())
}

// A growing counter the kernel reads at a fixed width stops at its maximum,
// as the hardware's does, rather than wrap.
func TestAGrowingCounterStopsAtItsMaximum(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	const rel = "ports/1/counters/local_link_integrity_errors"
	n.write(counterDoc("{device: mlx5_1, port: 1, name: local_link_integrity_errors, value: 10, ratePerSecond: 1, since: " + t0.Format(time.RFC3339) + "}"))
	n.tick(4 * time.Second)
	require.Equal(t, "14", n.read(nicsysfs.RDMA, "mlx5_1", rel))
	n.tick(2 * time.Second)
	require.Equal(t, "15", n.read(nicsysfs.RDMA, "mlx5_1", rel), "a 4-bit counter stops at 15")
	n.tick(time.Hour)
	require.Equal(t, "15", n.read(nicsysfs.RDMA, "mlx5_1", rel))
	require.Empty(t, n.sim.Reason())
}

// The counter's folder comes from the renderer: hw_counters/ for the
// driver's counters, and an interface's counters by its name.
func TestCounterFolders(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(counterDoc(
		"{device: mlx5_0, port: 1, name: rnr_nak_retry_err, value: 3}",
		"{netdev: "+eth+", name: rx_missed_errors, value: 4}",
		"{netdev: "+ipoib+", name: carrier_changes, value: 9}",
	))
	require.Equal(t, "3", n.read(nicsysfs.RDMA, "mlx5_0", "ports/1/hw_counters/rnr_nak_retry_err"))
	require.Equal(t, "4", n.read(nicsysfs.Netdev, eth, "statistics/rx_missed_errors"))
	require.Equal(t, "9", n.link(ipoib).carrierChanges)
	require.Empty(t, n.sim.Reason())
}

// A rate counts from the time the fault was set, so an agent that stops and
// starts again neither restarts the count nor goes back.
func TestARateSurvivesARestart(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 0, ratePerSecond: 10, since: " + t0.Format(time.RFC3339) + "}"))
	n.tick(2 * time.Second)
	require.Equal(t, "20", n.symbolErrors())

	require.NoError(t, nicsysfs.Clear(n.root))
	render(t, n.root)
	copyToLayer(t, n.root)
	require.Equal(t, "20", n.symbolErrors(), "a restart renders the kept value")

	n.now = n.now.Add(3 * time.Second)
	n.restart()
	n.reconcile(true)
	require.Equal(t, "50", n.symbolErrors(), "the count follows the clock")
}

// A fault removed while the agent was down resets its counter when the next
// agent starts, from the record of held counters.
func TestACounterFaultRemovedWhileTheAgentWasDownResets(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 7}"))
	require.Equal(t, "7", n.symbolErrors())

	require.NoError(t, faults.Remove(n.doc))
	n.restart()
	n.reconcile(true)
	require.Equal(t, "0", n.symbolErrors())
	require.NoFileExists(t, filepath.Join(n.root, HeldRelPath))
}

// While a counter fault holds an interface's carrier_changes, a link change
// adds nothing, so the count never goes down; once the fault is removed,
// the counter starts again from 0 and counts link changes.
func TestACarrierChangesFaultCountsAlone(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	carrier := "{netdev: " + eth + ", name: carrier_changes, value: 10}"
	n.write(counterDoc(carrier))
	require.Equal(t, link{"up", "1", "10"}, n.link(eth))

	n.write(strings.Replace(portDown, "version: 1", "version: 2", 1) + "counters:\n  - " + carrier + "\n")
	require.Equal(t, link{"down", "0", "10"}, n.link(eth))

	n.write(portDown)
	require.Equal(t, link{"down", "0", "0"}, n.link(eth), "reset as a driver reload")
	n.write("version: 1\n")
	require.Equal(t, link{"up", "1", "1"}, n.link(eth), "link changes count again")
}

// A counter fault on a port or interface the node doesn't have, or on a
// counter it doesn't render, is a reason; the others still apply.
func TestACounterThatCantApplyIsAReason(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.reconcile(true)
	n.write(counterDoc(
		"{device: mlx5_1, port: 1, name: symbol_error, value: 1}",
		"{device: mlx5_7, port: 1, name: symbol_error, value: 1}",
		"{device: mlx5_1, port: 1, name: no_such_counter, value: 1}",
	))
	require.Equal(t, "1", n.symbolErrors())
	require.Contains(t, n.sim.Reason(), "mlx5_7 port 1 counter symbol_error: no such counter on this node")
	require.Contains(t, n.sim.Reason(), "mlx5_1 port 1 counter no_such_counter: not a counter this node renders")
}

// While a counter grows, Run signals a change each interval, so the agent
// applies the new count; a held counter needs no signal.
func TestRunSignalsWhileACounterGrows(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), faults.RelPath)
	src := NewSource(path)
	sim, err := New(host.New(t.TempDir()), Options{Source: src, Interval: 5 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(counterDoc(
		"{device: mlx5_1, port: 1, name: symbol_error, value: 0, ratePerSecond: 1, since: "+t0.Format(time.RFC3339)+"}")), 0o644))
	go func() { _ = sim.Run(t.Context()) }()
	for range 3 {
		select {
		case <-sim.NICFaultsChanged():
		case <-time.After(5 * time.Second):
			require.FailNow(t, "no change signalled while the counter grows")
		}
	}
	require.True(t, growing(src.Snapshot().Doc))
	require.False(t, growing(faults.New()))
}

// A held counter needs no signal after the one its document's change sends.
func TestRunDoesNotSignalForAHeldCounter(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), faults.RelPath)
	src := NewSource(path)
	sim, err := New(host.New(t.TempDir()), Options{Source: src, Interval: 5 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(counterDoc("{device: mlx5_1, port: 1, name: symbol_error, value: 3}")), 0o644))
	go func() { _ = sim.Run(t.Context()) }()
	select {
	case <-sim.NICFaultsChanged():
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no change signalled for the new document")
	}
	select {
	case <-sim.NICFaultsChanged():
		require.FailNow(t, "a held counter signalled again")
	case <-time.After(100 * time.Millisecond):
	}
}

// A document that changes only the time a counter grows from is a change:
// the counter's value follows it.
func TestSourceSignalsANewSince(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), faults.RelPath)
	src := NewSource(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(counterDoc(
		"{device: mlx5_1, port: 1, name: symbol_error, value: 0, ratePerSecond: 1, since: 2026-01-01T00:00:00Z}")), 0o644))
	require.True(t, src.Refresh())
	require.NoError(t, os.WriteFile(path, []byte(counterDoc(
		"{device: mlx5_1, port: 1, name: symbol_error, value: 0, ratePerSecond: 1, since: 2026-01-01T00:00:01Z}")), 0o644))
	require.True(t, src.Refresh(), "a new since is a change")
}
