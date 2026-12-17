// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package hostnic

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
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
