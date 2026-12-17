// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostnic

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

// twoSlots is two NIC slots, each a network device on 0000 below its own
// root port and a Data Direct function in a GPU's domain, below the switch
// port the GPU sits under.
func twoSlots() nicstate.NICs {
	n := nicstate.NICs{
		Instances: []nicstate.Instance{{Slot: "nic0"}, {Slot: "nic1"}},
		RootPorts: []nicstate.RootPort{
			{Address: "0000:00:01.0", RootComplex: "pci0000:00"},
			{Address: "0000:00:02.0", RootComplex: "pci0000:00"},
			{Address: "0008:00:00.0", RootComplex: "pci0008:00"},
		},
		GPUs: []nicstate.GPU{{Index: 0, Address: "0008:06:00.0", RootComplex: "pci0008:00", Parent: "0008:02:00.0"}},
		Bridges: []nicstate.Bridge{
			{Address: "0008:01:00.0", Parent: "0008:00:00.0", RootComplex: "pci0008:00"},
			{Address: "0008:02:00.0", Parent: "0008:01:00.0", RootComplex: "pci0008:00"},
			{Address: "0008:02:01.0", Parent: "0008:01:00.0", RootComplex: "pci0008:00"},
		},
	}
	for i, slot := range []string{"nic0", "nic1"} {
		net := []string{"0000:01:00.0", "0000:02:00.0"}[i]
		dd := []string{"0008:03:00.0", "0008:04:00.0"}[i]
		n.Functions = append(n.Functions,
			nicstate.Function{Address: net, Slot: slot, Type: "network", RootPort: []string{"0000:00:01.0", "0000:00:02.0"}[i], VPD: map[string]string{"V3": "sim-" + slot}},
			nicstate.Function{Address: dd, Slot: slot, Type: "dataDirect", Parent: "0008:02:01.0", VPD: map[string]string{"V3": "sim-" + slot}},
		)
		n.Devices = append(n.Devices, nicstate.RDMADevice{Name: "mlx5_" + string(rune('0'+i)), Function: net})
		n.Netdevs = append(n.Netdevs, nicstate.Netdev{Name: "eth" + string(rune('0'+i)), Function: net})
	}
	return n
}

// A bound slot keeps its Data Direct function with the host's V3 and loses
// its network device; the unbound slot goes whole, and so do the root ports
// only the network devices used.
func TestBind(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	Bind(&n, []agent.HostNIC{{Slot: "nic0", V3: "host-v3"}})

	require.Equal(t, []nicstate.Function{{
		Address: "0008:03:00.0", Slot: "nic0", Type: "dataDirect", Parent: "0008:02:01.0", VPD: map[string]string{"V3": "host-v3"},
	}}, n.Functions)
	require.Equal(t, []nicstate.Instance{{Slot: "nic0"}}, n.Instances)
	require.Empty(t, n.Devices)
	require.Empty(t, n.Netdevs)
	require.Equal(t, []nicstate.RootPort{{Address: "0008:00:00.0", RootComplex: "pci0008:00"}}, n.RootPorts)
	require.Len(t, n.Bridges, 3, "the GPU's and the Data Direct function's switch ports stay")
}

// Bind leaves the slices it was given as they were, so a later pass over
// the same NICs starts from every declared slot.
func TestBindDoesNotWriteThroughItsInput(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	orig := twoSlots()
	copied := n
	Bind(&copied, []agent.HostNIC{{Slot: "nic0", V3: "host-v3"}})
	require.Equal(t, orig, n)
}

// A node that keeps its last NICs after a rejected declaration keeps their
// bindings too, rather than simulating NICs beside the host's.
func TestEnrichBindsKeptNICs(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, fakehost.Write(h.SysPath(), fakehost.FourNICs()))
	s := &agent.State{
		NICs: twoSlots(), NICsKept: true, NICError: "nics.slots: not a list",
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}},
	}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true}).Enrich(t.Context(), s))
	require.Len(t, s.HostNICs, 1)
	require.Empty(t, s.NICs.Devices)
}

// A host NIC without a V3 leaves the simulated one, which pairs with
// nothing.
func TestBindWithoutV3KeepsTheSimulatedOne(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	Bind(&n, []agent.HostNIC{{Slot: "nic1"}})
	require.Len(t, n.Functions, 1)
	require.Equal(t, "sim-nic1", n.Functions[0].VPD["V3"])
}

func TestReadDevice(t *testing.T) {
	t.Parallel()
	sys := t.TempDir()
	nics := fakehost.FourNICs()
	nics[1].Vendor, nics[1].Class = "8086", "0x020000"
	require.NoError(t, fakehost.Write(sys, nics))

	d, err := ReadDevice(sys, "0000:05:00")
	require.NoError(t, err)
	require.True(t, d.Network())
	require.Equal(t, nics[0].V3, d.V3())
	require.Len(t, d.Functions, 2)
	require.Equal(t, "0000:05:00.1", d.Functions[1].Address)
	require.Equal(t, []string{"mlx5_1"}, d.Functions[1].RDMA)
	require.Equal(t, filepath.Join("../../../devices/pci0000:00/0000:00:1c.0", "0000:05:00.1"), d.Functions[1].Link)

	d, err = ReadDevice(sys, "0000:06:00")
	require.NoError(t, err)
	require.False(t, d.Network(), "not Mellanox")

	_, err = ReadDevice(sys, "0000:0a:00")
	require.ErrorIs(t, err, fs.ErrNotExist)
	_, err = ReadDevice(t.TempDir(), "0000:05:00")
	require.ErrorIs(t, err, fs.ErrNotExist, "a host without a PCI bus")
}

// A slot's NUMA node is the one its filled network device declares; a slot
// that declares none, or whose filled devices disagree, has none.
func TestSlotNUMANodes(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	n.Functions[0].NUMANode, n.Functions[1].NUMANode = 1, 0 // nic0: network on 1, Data Direct on 0
	n.Functions[2].NUMANode = -1                            // nic1: network unknown
	require.Equal(t, map[string]int32{"nic0": 1}, SlotNUMANodes(&n), "the Data Direct function's node doesn't count")

	n.Functions[2].NUMANode = 0
	n.Functions = append(n.Functions, nicstate.Function{Address: "0000:02:00.1", Slot: "nic1", Type: "network", NUMANode: 1})
	require.Equal(t, map[string]int32{"nic0": 1}, SlotNUMANodes(&n), "nic1's network functions disagree")
}

// The enricher gives each host NIC its slot's NUMA node, and /readyz says
// it.
func TestEnrichTakesTheSlotsNUMANode(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, fakehost.Write(h.SysPath(), fakehost.FourNICs()))
	n := twoSlots()
	n.Functions[0].NUMANode, n.Functions[2].NUMANode = 1, -1
	board := health.NewBoard()
	s := &agent.State{
		NICs: n, NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}, {Slot: "nic1", Address: "0000:06:00"}},
	}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true, Board: board}).Enrich(t.Context(), s))
	require.Len(t, s.HostNICs, 2)
	require.Equal(t, int32(1), s.HostNICs[0].NUMANode)
	require.Equal(t, int32(-1), s.HostNICs[1].NUMANode, "nic1 declares none: the kernel's stays")
	require.Equal(t, map[string]int{"0000:05:00.0": 1, "0000:05:00.1": 1}, s.HostNICNUMANodes())

	p := health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Contains(t, p.Components[Component].Reason, "nic0=0000:05:00 (mlx5_0,mlx5_1) numa_node 1; nic1=0000:06:00 (mlx5_2,mlx5_3)")
}

// A slot's V3 is the one its filled network device declares.
func TestSlotV3s(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	n.Functions[0].VPD = nil // nic0's network function has none
	require.Equal(t, map[string]string{"nic1": "sim-nic1"}, SlotV3s(&n), "the Data Direct function's V3 doesn't count")
}

// Two host NICs with one V3 each get their slot's, which Data Direct
// functions keep and each host function's vpd shows; the host's bytes are
// not written through. A slot that declares no V3 can't help, and says so.
func TestEnrichGivesSharedV3sTheSlots(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	nics := fakehost.FourNICs()
	nics[1].V3 = nics[0].V3
	require.NoError(t, fakehost.Write(h.SysPath(), nics))
	board := health.NewBoard()
	s := &agent.State{
		NICs: twoSlots(), NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}, {Slot: "nic1", Address: "0000:06:00"}},
	}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true, Board: board}).Enrich(t.Context(), s))
	require.Len(t, s.HostNICs, 2)
	for _, hn := range s.HostNICs {
		require.True(t, hn.MokkaV3)
		require.Equal(t, "sim-"+hn.Slot, hn.V3)
		require.Equal(t, nics[0].V3, hn.HostV3)
		for _, f := range hn.Functions {
			kw, err := pcisysfs.DecodeVPD(f.VPD)
			require.NoError(t, err)
			require.Equal(t, "sim-"+hn.Slot, kw["V3"], f.Address)
			host, err := os.ReadFile(h.SysPath("bus/pci/devices", f.Address, "vpd"))
			require.NoError(t, err)
			kw, err = pcisysfs.DecodeVPD(host)
			require.NoError(t, err)
			require.Equal(t, nics[0].V3, kw["V3"], "the host's file is unchanged")
		}
	}
	for _, f := range s.NICs.Functions {
		require.Equal(t, "sim-"+f.Slot, f.VPD["V3"], "Data Direct %s", f.Address)
	}
	p := health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Contains(t, p.Components[Component].Reason, "; Mokka V3 on nic0, nic1 (host V3 shared)")

	s = &agent.State{
		NICs: twoSlots(), NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}, {Slot: "nic1", Address: "0000:06:00"}},
	}
	for i := range s.NICs.Functions {
		s.NICs.Functions[i].VPD = nil
	}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true, Board: board}).Enrich(t.Context(), s))
	for _, hn := range s.HostNICs {
		require.False(t, hn.MokkaV3)
		require.Equal(t, nics[0].V3, hn.V3, "the host's V3 stays")
	}
	p = health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Contains(t, p.Components[Component].Reason,
		"nic0: 0000:05:00 shares its VPD V3 with another host NIC, and the slot declares none, so pairing by V3 is ambiguous")
}

// A host NIC whose V3 only a NIC no binding names shares gets its slot's:
// the merged /sys shows that NIC too, with the same V3. Functions of one
// NIC and a Mellanox function that isn't a network controller don't share.
func TestEnrichGivesAV3SharedWithAnUnboundNICTheSlots(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	nics := fakehost.FourNICs()
	nics[2].V3 = nics[0].V3 // 0000:07:00, bound to no slot
	nics[3].V3 = nics[1].V3
	nics[3].Class = "0x080100" // a Data Direct function, not a NIC
	require.NoError(t, fakehost.Write(h.SysPath(), nics))
	s := &agent.State{
		NICs: twoSlots(), NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}, {Slot: "nic1", Address: "0000:06:00"}},
	}
	board := health.NewBoard()
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true, Board: board}).Enrich(t.Context(), s))
	require.Len(t, s.HostNICs, 2)
	nic0, nic1 := s.HostNICs[0], s.HostNICs[1]
	require.True(t, nic0.MokkaV3, "nic0 shares its V3 with the unbound 0000:07:00")
	require.Equal(t, "sim-nic0", nic0.V3)
	require.False(t, nic1.MokkaV3, "nic1's two functions and a Data Direct function share nothing")
	require.Equal(t, nics[1].V3, nic1.V3)
	p := health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Contains(t, p.Components[Component].Reason, "; Mokka V3 on nic0 (host V3 shared)")
}

// HostV3s lists each Mellanox network device once by V3, bound or not.
func TestHostV3s(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	nics := fakehost.FourNICs()
	nics[2].V3 = nics[0].V3
	nics[3].Vendor = "8086"
	require.NoError(t, fakehost.Write(h.SysPath(), nics))
	got, err := HostV3s(h.SysPath())
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		nics[0].V3: {"0000:05:00", "0000:07:00"},
		nics[1].V3: {"0000:06:00"},
	}, got)
	_, err = HostV3s(t.TempDir())
	require.Error(t, err)
}

// A Mellanox function that isn't a network controller, such as gb300's Data
// Direct function (class 0x0801), is not a NIC to bind.
func TestNetworkRefusesAMellanoxNonNetworkFunction(t *testing.T) {
	t.Parallel()
	require.False(t, Device{Functions: []Function{{Vendor: "0x15b3", Class: "0x080100"}}}.Network())
	require.True(t, Device{Functions: []Function{{Vendor: "0x15b3", Class: "0x020000"}}}.Network())
}

// With the NodeNetworkSurfaces gate off, bindings change nothing and the
// component says why.
func TestEnrichWithTheGateOffChangesNothing(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, fakehost.Write(h.SysPath(), fakehost.FourNICs()))
	board := health.NewBoard()
	s := &agent.State{
		NICs: twoSlots(), NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:05:00"}},
	}
	want := *s
	want.NICs = twoSlots()
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: false, Board: board}).Enrich(t.Context(), s))
	require.Equal(t, &want, s)
	p := health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Equal(t, "off: "+OffGate, p.Components[Component].Reason)
}

// networkOnlySlots is twoSlots without the Data Direct functions: each slot
// is one network device, as a ConnectX-9 slot with no Data Direct device is.
func networkOnlySlots() nicstate.NICs {
	n := twoSlots()
	n.Functions = slices.DeleteFunc(n.Functions, func(f nicstate.Function) bool { return f.Type == "dataDirect" })
	return n
}

// A slot pairs by V3 while it keeps a function its host NIC doesn't fill.
func TestV3Slots(t *testing.T) {
	t.Parallel()
	n := twoSlots()
	require.Equal(t, map[string]bool{"nic0": true, "nic1": true}, V3Slots(&n))
	n = networkOnlySlots()
	require.Empty(t, V3Slots(&n))
}

// Host NICs in slots that pair by no V3 bind with whatever V3 they have,
// shared or none, and nothing is reported: no Mokka V3, no problem.
func TestEnrichNeedsNoV3WithoutDataDirect(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	nics := fakehost.EightConnectX9NICs()
	nics[1].V3 = nics[0].V3
	nics[2].V3 = ""
	require.NoError(t, fakehost.Write(h.SysPath(), nics))
	board := health.NewBoard()
	s := &agent.State{
		NICs: networkOnlySlots(), NICsDeclared: true,
		HostNICBindings: []agent.HostNICBinding{{Slot: "nic0", Address: "0000:06:00"}, {Slot: "nic1", Address: "0000:07:00"}},
	}
	require.NoError(t, NewEnricher(h, Options{NetworkSurfaces: true, Board: board}).Enrich(t.Context(), s))
	require.Len(t, s.HostNICs, 2)
	for _, hn := range s.HostNICs {
		require.False(t, hn.MokkaV3, hn.Slot)
		for _, f := range hn.Functions {
			require.Nil(t, f.VPD, "%s shows the host's vpd", f.Address)
		}
	}
	require.Equal(t, nics[0].V3, s.HostNICs[0].V3)
	require.Empty(t, s.HostNICs[1].V3)
	require.Empty(t, s.NICs.Functions)
	p := health.Probe{Components: map[string]health.Probe{}}
	board.Merge(&p)
	require.Equal(t, "bound nic0=0000:06:00 (mlx5_1) numa_node 0; nic1=0000:07:00 (mlx5_2) numa_node 0", p.Components[Component].Reason)
}
