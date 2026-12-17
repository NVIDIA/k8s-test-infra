// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/rdmasource"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/mountview"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

type hostNICEvents struct {
	mu                sync.Mutex
	warnings, normals []string
}

func (r *hostNICEvents) Warning(reason, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = append(r.warnings, reason+": "+msg)
}

func (r *hostNICEvents) Normal(reason, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.normals = append(r.normals, reason+": "+msg)
}

// hostNICNode runs a node of profile, gb300 unless set, whose host has
// nics, with bindings (a YAML flow sequence, or empty for none) in its config
// document, through the enricher chain the agent runs, and stages pcibus with
// the result.
type hostNICNode struct {
	t       *testing.T
	profile string
	host    *host.Host
	board   *health.Board
	events  *hostNICEvents
	chain   []agent.Enricher
}

func newHostNICNode(t *testing.T, nics []fakehost.NIC) *hostNICNode {
	t.Helper()
	return newProfileHostNICNode(t, "gb300", nics)
}

func newProfileHostNICNode(t *testing.T, profile string, nics []fakehost.NIC) *hostNICNode {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	n := &hostNICNode{t: t, profile: profile, host: host.New(t.TempDir()), board: health.NewBoard(), events: &hostNICEvents{}}
	require.NoError(t, fakehost.Write(n.host.SysPath(), nics))
	n.chain = []agent.Enricher{
		hostnic.NewEnricher(n.host, hostnic.Options{NetworkSurfaces: true, Board: n.board, Events: n.events}),
		pcidomain.NewEnricher(n.host, pcidomain.Options{NetworkSurfaces: true}),
		rdmasource.NewEnricher(true),
	}
	return n
}

func (n *hostNICNode) run(bindings string) *agent.State {
	n.t.Helper()
	doc := assembledDocument(n.t, n.profile, "[]")
	if bindings != "" {
		doc = append(doc, []byte("\nnic_host_bindings: "+bindings+"\n")...)
	}
	state, err := compileState(doc, filepath.Join(chartDir, "profiles", n.profile+".yaml"))
	require.NoError(n.t, err)
	require.Empty(n.t, state.NICError)
	// As the file source carries it: the engine config declares gb300's
	// off-bus NVSwitches in domain 0000.
	state.ConfigRaw = doc
	for _, e := range n.chain {
		require.NoError(n.t, e.Enrich(n.t.Context(), state))
	}
	require.NoError(n.t, pcibus.New(n.host, pcibus.Options{}).Stage(n.t.Context(), state))
	return state
}

func (n *hostNICNode) component() health.Probe {
	p := health.Probe{Components: map[string]health.Probe{}}
	n.board.Merge(&p)
	return p.Components[hostnic.Component]
}

const fourBindings = `[{slot: nic0, address: "0000:05:00"}, {slot: nic1, address: "0000:06:00"}, {slot: nic2, address: "0000:07:00"}, {slot: nic3, address: "0000:08:00"}]`

// Host NICs that fill every gb300 slot replace its network devices: the node
// simulates none in domain 0000, moves no domain, and each slot's Data Direct
// function carries its host NIC's V3, so the GPU below it pairs with the host
// NIC. The tree shows the host functions and RDMA devices through links to
// the node's root complex, and the node's /sys is never written.
func TestHostNICsFillSlots(t *testing.T) {
	n := newHostNICNode(t, fakehost.FourNICs())
	hostTree := snapshot(t, n.host.SysPath())
	state := n.run(fourBindings)

	require.Empty(t, n.events.warnings)
	require.Len(t, n.events.normals, 1)
	require.True(t, strings.HasPrefix(n.events.normals[0], hostnic.ReasonBound+": bound nic0=0000:05:00 (mlx5_0,mlx5_1)"), n.events.normals[0])
	p := n.component()
	require.True(t, p.OK)
	require.Contains(t, p.Reason, "nic3=0000:08:00 (mlx5_6,mlx5_7) numa_node 1")
	require.Contains(t, p.Reason, "nic0=0000:05:00 (mlx5_0,mlx5_1) numa_node 0")
	// Each host function shows its slot's network NUMA node in Mokka's /sys
	// view: nic0 and nic1 on 0, nic2 and nic3 on 1.
	require.Equal(t, map[string]int{
		"0000:05:00.0": 0, "0000:05:00.1": 0, "0000:06:00.0": 0, "0000:06:00.1": 0,
		"0000:07:00.0": 1, "0000:07:00.1": 1, "0000:08:00.0": 1, "0000:08:00.1": 1,
	}, state.HostNICNUMANodes())

	require.NotEmpty(t, state.NICs.Functions)
	for _, f := range state.NICs.Functions {
		require.Equal(t, "dataDirect", f.Type, f.Address)
		require.False(t, strings.HasPrefix(f.Address, "0000:"), f.Address)
	}
	for _, b := range state.NICs.Bridges {
		require.False(t, strings.HasPrefix(b.Address, "0000:"), b.Address)
	}
	require.Empty(t, state.NICs.Devices, "no simulated RDMA device")
	require.Empty(t, state.NICs.Netdevs, "no simulated netdev")
	require.Empty(t, state.PCIDomains.Remaps, "no domain move")
	require.Empty(t, state.PCIDomains.Problems, "no HostNICVisible for bound NICs")

	hostV3 := map[string]string{}
	for _, hn := range state.HostNICs {
		hostV3[hn.Slot] = hn.V3
	}
	require.Len(t, hostV3, 4)
	devices := n.host.RootPath(pcisysfs.PCIDevicesRelPath)
	for _, f := range state.NICs.Functions {
		b, err := os.ReadFile(filepath.Join(devices, f.Address, "vpd"))
		require.NoError(t, err)
		vpd, err := pcisysfs.DecodeVPD(b)
		require.NoError(t, err)
		require.Equal(t, hostV3[f.Slot], vpd["V3"], f.Address)
	}
	for _, g := range state.NICs.GPUs {
		require.NotEmpty(t, g.Parent, "GPU %d", g.Index)
		require.FileExists(t, filepath.Join(devices, g.Address, "vendor"))
	}

	target, err := os.Readlink(n.host.RootPath(pcisysfs.SysDevicesRelPath, "pci0000:00"))
	require.NoError(t, err)
	require.Equal(t, pcisysfs.HostSysMountPath+"/devices/pci0000:00", target, "the node's root complex where a served container has it")
	target, err = os.Readlink(n.host.RootPath("driver", pcisysfs.SysDevicesRelPath, "pci0000:00"))
	require.NoError(t, err)
	require.Equal(t, "/sys/devices/pci0000:00", target, "the DRA driver reads the driver root's copy and keeps the node's /sys")
	target, err = os.Readlink(filepath.Join(devices, "0000:05:00.1"))
	require.NoError(t, err)
	require.Equal(t, "../../../devices/pci0000:00/0000:00:1c.0/0000:05:00.1", target)
	for i := range 8 {
		target, err := os.Readlink(n.host.RootPath("sys/class/infiniband", "mlx5_"+string(rune('0'+i))))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(target, "../../devices/pci0000:00/0000:00:1c."), target)
	}

	// A second pass changes nothing and records no new Event.
	state = n.run(fourBindings)
	require.Len(t, state.HostNICs, 4)
	require.Len(t, n.events.normals, 1)
	require.Equal(t, hostTree, snapshot(t, n.host.SysPath()), "the node's /sys is never written")

	// Without the bindings, the node renders its NICs again and the host
	// links go.
	state = n.run("")
	require.Empty(t, state.HostNICs)
	require.NotEmpty(t, state.NICs.Devices)
	_, err = os.Lstat(filepath.Join(devices, "0000:05:00.1"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, "off: "+hostnic.OffNoBindings, n.component().Reason)
	require.Equal(t, hostTree, snapshot(t, n.host.SysPath()), "the node's /sys is never written")
}

// A binding the node can't honor leaves its slot empty and the rest bound,
// fails no probe, and records a Warning Event that names the slot.
func TestHostNICBindingFailsOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		bindings string
		nics     func() []fakehost.NIC
		want     string
	}{
		"missing device": {
			`[{slot: nic0, address: "0000:05:00"}, {slot: nic1, address: "0000:0a:00"}]`,
			fakehost.FourNICs, "nic1: the host has no PCI device 0000:0a:00; the slot stays empty",
		},
		"not a network controller": {fourBindings, func() []fakehost.NIC {
			n := fakehost.FourNICs()
			n[3].Vendor, n[3].Class = "1af4", "0x010000"
			return n
		}, "nic3: 0000:08:00 is vendor 0x1af4 class 0x010000, not a Mellanox network controller; the slot stays empty"},
		"unknown slot": {
			`[{slot: nic0, address: "0000:05:00"}, {slot: nic9, address: "0000:06:00"}]`,
			fakehost.FourNICs, "nic9: the node has no NIC slot nic9",
		},
		"device bound twice": {
			`[{slot: nic0, address: "0000:05:00"}, {slot: nic1, address: "0000:05:00"}]`,
			fakehost.FourNICs, "nic1: 0000:05:00 already fills nic0; the slot stays empty",
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newHostNICNode(t, tc.nics())
			state := n.run(tc.bindings)
			p := n.component()
			require.True(t, p.OK, "fails open")
			require.Contains(t, p.Reason, tc.want)
			require.Equal(t, []string{hostnic.ReasonInvalid + ": " + tc.want}, n.events.warnings)
			require.NotEmpty(t, state.HostNICs, "the good bindings hold")
			require.False(t, slices.ContainsFunc(state.HostNICs, func(hn agent.HostNIC) bool {
				return strings.HasPrefix(tc.want, hn.Slot+":")
			}), "the bad slot stays empty")
			for _, f := range state.NICs.Functions {
				require.Equal(t, "dataDirect", f.Type, f.Address)
			}
			require.Empty(t, state.PCIDomains.Remaps)

			n.run(tc.bindings)
			require.Len(t, n.events.warnings, 1, "an unchanged problem records no new Event")
		})
	}
}

// slotV3s are, by slot, the V3 each rendered Data Direct function's vpd
// holds.
func (n *hostNICNode) slotV3s(state *agent.State) map[string]string {
	n.t.Helper()
	out := map[string]string{}
	for _, f := range state.NICs.Functions {
		b, err := os.ReadFile(n.host.RootPath(pcisysfs.PCIDevicesRelPath, f.Address, "vpd"))
		require.NoError(n.t, err)
		vpd, err := pcisysfs.DecodeVPD(b)
		require.NoError(n.t, err)
		out[f.Slot] = vpd["V3"]
	}
	return out
}

// shownV3 is the V3 Mokka's /sys view shows for hn's function i: its
// override, or else the host's own vpd.
func (n *hostNICNode) shownV3(hn agent.HostNIC, i int) map[string]string {
	n.t.Helper()
	b := hn.Functions[i].VPD
	if b == nil {
		var err error
		b, err = os.ReadFile(n.host.SysPath("bus/pci/devices", hn.Functions[i].Address, "vpd"))
		require.NoError(n.t, err)
	}
	vpd, err := pcisysfs.DecodeVPD(b)
	require.NoError(n.t, err)
	return vpd
}

// Host NICs whose VPD is one fixed image share one V3, so every Data Direct
// function would match every NIC. Each slot then pairs by the V3 a simulated
// NIC there has: its Data Direct function keeps it, and each host function's
// vpd shows it in Mokka's /sys view, the host's bytes otherwise. The node's
// /sys is never written; /readyz and the Event name the slots.
func TestHostNICsSharingAV3PairByTheirSlots(t *testing.T) {
	nics := fakehost.FourNICs()
	for i := range nics {
		nics[i].V3 = nics[0].V3
	}
	n := newHostNICNode(t, nics)
	hostTree := snapshot(t, n.host.SysPath())
	state := n.run(fourBindings)

	require.Empty(t, n.events.warnings)
	require.Len(t, n.events.normals, 1)
	require.Contains(t, n.events.normals[0], "; Mokka V3 on nic0, nic1, nic2, nic3 (host V3 shared)")
	require.Contains(t, n.component().Reason, "Mokka V3 on nic0, nic1, nic2, nic3 (host V3 shared)")

	dataDirect := n.slotV3s(state)
	require.Len(t, dataDirect, 4)
	seen := map[string]bool{}
	for _, hn := range state.HostNICs {
		require.True(t, hn.MokkaV3, hn.Slot)
		require.Equal(t, nics[0].V3, hn.HostV3)
		require.Equal(t, dataDirect[hn.Slot], hn.V3, hn.Slot)
		require.False(t, seen[hn.V3], "%s shares %s", hn.Slot, hn.V3)
		seen[hn.V3] = true
		for i := range hn.Functions {
			vpd := n.shownV3(hn, i)
			require.Equal(t, hn.V3, vpd["V3"], hn.Functions[i].Address)
			require.Equal(t, "MOCK-PN-0001", vpd["PN"], "the host's other keywords stay")
			require.Equal(t, "Mock ConnectX NIC", vpd[pcisysfs.VPDNameKeyword])
		}
	}
	require.Equal(t, hostTree, snapshot(t, n.host.SysPath()), "the node's /sys is never written")
}

// Only the NICs that share a V3, or have none, get their slot's; a NIC with
// a unique V3 keeps it. A host NIC with no vpd file at all fills its slot
// but pairs with nothing, which is reported.
func TestHostNICsKeepAUniqueV3(t *testing.T) {
	nics := fakehost.FourNICs()
	nics[1].V3 = nics[0].V3
	nics[2].V3 = ""
	n := newHostNICNode(t, nics)
	require.NoError(t, os.Remove(n.host.SysPath("devices/pci0000:00/0000:00:1c.3/0000:08:00.0/vpd")))
	require.NoError(t, os.Remove(n.host.SysPath("devices/pci0000:00/0000:00:1c.3/0000:08:00.1/vpd")))
	state := n.run(fourBindings)

	require.Equal(t, []string{hostnic.ReasonInvalid +
		": nic3: 0000:08:00 has no VPD V3 and no vpd file to show Mokka's in, so its GPUs pair with no NIC"}, n.events.warnings)
	reason := n.component().Reason
	require.Contains(t, reason, "Mokka V3 on nic0, nic1 (host V3 shared); Mokka V3 on nic2 (no host V3)")
	dataDirect := n.slotV3s(state)
	for _, hn := range state.HostNICs {
		switch hn.Slot {
		case "nic0", "nic1", "nic2":
			require.True(t, hn.MokkaV3, hn.Slot)
			require.Equal(t, dataDirect[hn.Slot], n.shownV3(hn, 0)["V3"], hn.Slot)
			require.NotEqual(t, nics[0].V3, hn.V3, hn.Slot)
		case "nic3":
			require.False(t, hn.MokkaV3)
			require.Nil(t, hn.Functions[0].VPD)
			require.NotEmpty(t, dataDirect[hn.Slot], "the Data Direct function keeps the simulated V3")
		}
	}

	unique := fakehost.FourNICs()
	n = newHostNICNode(t, unique)
	state = n.run(fourBindings)
	require.NotContains(t, n.component().Reason, "Mokka V3")
	for i, hn := range state.HostNICs {
		require.False(t, hn.MokkaV3)
		require.Equal(t, unique[i].V3, hn.V3)
		require.Nil(t, hn.Functions[0].VPD, "a unique V3 needs no override")
	}
}

// Bindings the node can't parse are ignored as a whole: every slot renders
// as declared, and the component and a Warning Event say why.
func TestHostNICBindingsThatDontParseAreIgnored(t *testing.T) {
	for name, bindings := range map[string]string{
		"bad address": `[{slot: nic0, address: "0000:05:00.0"}]`,
		"slot twice":  `[{slot: nic0, address: "0000:05:00"}, {slot: nic0, address: "0000:06:00"}]`,
		"not a list":  `{slot: nic0}`,
	} {
		t.Run(name, func(t *testing.T) {
			n := newHostNICNode(t, fakehost.FourNICs())
			state := n.run(bindings)
			require.NotEmpty(t, state.HostNICBindingError)
			require.Empty(t, state.HostNICs)
			require.NotEmpty(t, state.NICs.Devices, "every slot renders as declared")
			require.Len(t, n.events.warnings, 1)
			require.Contains(t, n.events.warnings[0], "nics.hostNICs ignored")
			require.True(t, n.component().OK)
		})
	}
}

// Without a binding, the host NIC enricher changes nothing: the State is the
// one the chain without it makes, so a GPU-only or fully simulated node
// renders exactly as before.
func TestNoBindingChangesNothing(t *testing.T) {
	without := func(chain []agent.Enricher) []agent.Enricher { return chain[1:] }
	with := newHostNICNode(t, fakehost.FourNICs())
	plain := newHostNICNode(t, fakehost.FourNICs())
	plain.chain = without(plain.chain)
	got, want := with.run(""), plain.run("")
	require.Equal(t, want, got)
	require.Equal(t, snapshot(t, plain.host.RootPath("sys")), snapshot(t, with.host.RootPath("sys")))
	require.True(t, slices.ContainsFunc(got.PCIDomains.Remaps, func(r agent.PCIDomainRemap) bool { return r.From == "0000" }),
		"0000 moves off the host's, as before")
	require.Equal(t, "off: "+hostnic.OffNoBindings, with.component().Reason)
}

// A binding removed from a running node takes its host links with it, and
// the other bindings keep theirs.
func TestRemovedBindingTakesItsHostLinks(t *testing.T) {
	n := newHostNICNode(t, fakehost.FourNICs())
	n.run(fourBindings)
	state := n.run(`[{slot: nic0, address: "0000:05:00"}, {slot: nic1, address: "0000:06:00"}, {slot: nic2, address: "0000:07:00"}]`)
	require.Len(t, state.HostNICs, 3)
	for name, want := range map[string]bool{"mlx5_0": true, "mlx5_5": true, "mlx5_6": false, "mlx5_7": false} {
		_, err := os.Lstat(n.host.RootPath("sys/class/infiniband", name))
		require.Equal(t, want, err == nil, name)
	}
	_, err := os.Lstat(n.host.RootPath(pcisysfs.PCIDevicesRelPath, "0000:08:00.0"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.FileExists(t, n.host.SysPath("devices/pci0000:00/0000:00:1c.3/0000:08:00.0/vendor"))

	// The pass that drops the last binding, with the domain move failing
	// open (a host it can't read), renders the slots' NICs in domain 0000,
	// below the root complex the tree still links to the node's own until
	// pcisysfs replaces the link. Retracting their entries first must not
	// walk into the node's /sys.
	hostDev := n.host.SysPath("devices/pci0000:00/0000:00:00.0/0000:01:00.0/0000:02:00.0/0000:03:00.0/infiniband/mlx5_9/node_guid")
	require.NoError(t, os.MkdirAll(filepath.Dir(hostDev), 0o755))
	require.NoError(t, os.WriteFile(hostDev, []byte("0000:0000:0000:0009\n"), 0o644))
	hostTree := snapshot(t, n.host.SysPath())
	n.chain[1] = pcidomain.NewEnricher(host.New(t.TempDir()), pcidomain.Options{NetworkSurfaces: true})
	state = n.run("")
	require.Empty(t, state.HostNICs)
	require.Empty(t, state.PCIDomains.Remaps, "0000 renders as declared")
	require.DirExists(t, n.host.RootPath(pcisysfs.SysDevicesRelPath, "pci0000:00/0000:00:00.0/0000:01:00.0/0000:02:00.0/0000:03:00.0/infiniband"),
		"a simulated NIC now renders where the host link was")
	require.Equal(t, hostTree, snapshot(t, n.host.SysPath()), "the node's /sys is unchanged")
}

// A GPU container, served the tree as the CRI spec mounts it (over
// /sys/devices and /sys/bus/pci/devices, the node's /sys/devices at
// pcisysfs.HostSysMountPath), reads a bound host NIC's function, its VPD and
// its RDMA device from the node, and the slot's simulated Data Direct
// function from the tree.
func TestHostNICsReadInAServedContainer(t *testing.T) {
	n := newHostNICNode(t, fakehost.FourNICs())
	state := n.run(fourBindings)
	view := mountview.View{
		{Container: "/sys/devices", Host: n.host.RootPath(pcisysfs.SysDevicesRelPath)},
		{Container: "/sys/bus/pci/devices", Host: n.host.RootPath(pcisysfs.PCIDevicesRelPath)},
		{Container: pcisysfs.HostSysMountPath + "/devices", Host: n.host.SysPath("devices")},
	}
	fn := "/sys/bus/pci/devices/0000:05:00.0"
	vendor, err := view.ReadFile(fn + "/vendor")
	require.NoError(t, err)
	require.Equal(t, "0x15b3\n", string(vendor))
	b, err := view.ReadFile(fn + "/vpd")
	require.NoError(t, err)
	vpd, err := pcisysfs.DecodeVPD(b)
	require.NoError(t, err)
	require.Equal(t, state.HostNICs[0].V3, vpd["V3"])
	guid, err := view.ReadFile(fn + "/infiniband/mlx5_0/node_guid")
	require.NoError(t, err)
	require.Equal(t, "0000:0000:0000:0001\n", string(guid))

	dd := state.NICs.Functions[0].Address
	vendor, err = view.ReadFile("/sys/bus/pci/devices/" + dd + "/vendor")
	require.NoError(t, err)
	require.Equal(t, "0x15b3\n", string(vendor), dd)
}

// The bindings nics.hostNICs sets reach the node agent as it reads them.
func TestChartCarriesHostNICBindings(t *testing.T) {
	doc := helmDocument(t, "--set-json", `nics.hostNICs=[{"slot":"nic0","address":"0000:05:00"},{"slot":"nic1","address":"0000:06:00"}]`)
	got, err := hostNICBindings(doc)
	require.NoError(t, err)
	require.Equal(t, []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}, {Slot: "nic1", Address: "0000:06:00"}}, got)
}
