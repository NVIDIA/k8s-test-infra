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
	n := &node{t: t, host: h, root: root, doc: filepath.Join(root, faults.RelPath), links: &fakeLinks{down: map[string]bool{}}}
	n.src = NewSource(n.doc)
	sim, err := New(h, Options{Source: n.src, Links: n.links})
	require.NoError(t, err)
	n.sim = sim
	return n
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

	// netdev creates the faulted port's tap down.
	links := &fakeLinks{down: map[string]bool{eth: true}}
	src := NewSource(n.doc)
	sim, err := New(n.host, Options{Source: src, Links: links})
	require.NoError(t, err)
	n.src, n.sim, n.links = src, sim, links
	n.reconcile(true)
	require.Equal(t, disabled, n.portState("mlx5_0"))
	require.Equal(t, link{"down", "0", "1"}, n.link(eth), "no carrier change counted for a link that stayed down")
	require.Empty(t, links.calls, "the tap was created down and stays down")

	n.write("version: 1\n")
	require.Equal(t, []string{eth + " up=true"}, links.calls, "clearing the fault brings the tap up")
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
	n.links.err = fmt.Errorf("boom")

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

	n.write("version: 2\nports: []\n")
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
	require.NoError(t, os.WriteFile(n.doc, []byte("version: 2\n"), 0o644))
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
