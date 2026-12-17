// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcidomain

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// declared is a profile's domains, as gb300 declares them.
var declared = []uint16{0x0000, 0x0002, 0x0008, 0x0009, 0x0010, 0x0012, 0x0016, 0x0018, 0x0019}

func hostWith(domains ...uint16) Host {
	h := Host{}
	for _, d := range domains {
		h[d] = append(h[d], Function{Address: fmt.Sprintf("%04x:00:00.0", d), Vendor: "0x1af4", Class: "0x020000"})
	}
	return h
}

func anyName(uint16, uint16) bool { return true }

func remaps(m Map) map[string]string {
	out := map[string]string{}
	for f, t := range m {
		out[fmt.Sprintf("%04x", f)] = fmt.Sprintf("%04x", t)
	}
	return out
}

func messages(st agent.PCIDomainState) []string {
	out := make([]string, 0, len(st.Problems))
	for _, p := range st.Problems {
		out = append(out, p.Reason+": "+p.Message)
	}
	return out
}

func TestChoose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		host               Host
		running, recorded  Map
		want               map[string]string
		problems           int
		reasonOfFirstRemap string
	}{
		// Docker Desktop's VM and a typical x86 host use domain 0000 alone.
		{name: "host uses 0000", host: hostWith(0), want: map[string]string{"0000": "0001"},
			reasonOfFirstRemap: "the host uses it (1 function, 0000:00:00.0)"},
		// A host whose domains the profile doesn't declare, such as a Hyper-V
		// guest, whose domains come from each device's instance GUID.
		{name: "no declared domain in use", host: hostWith(0x0001, 0x6045, 0x7a1c), want: map[string]string{}},
		// A host built like the profile's: every declared domain is in use,
		// and so are 5-7, 15 and 17.
		{
			name: "host uses every declared domain",
			host: hostWith(0, 2, 5, 6, 7, 8, 9, 0x10, 0x12, 0x15, 0x16, 0x17, 0x18, 0x19),
			want: map[string]string{
				"0000": "0001", "0002": "0003", "0008": "0004", "0009": "000a", "0010": "000b",
				"0012": "000c", "0016": "000d", "0018": "000e", "0019": "000f",
			},
		},
		// A restart keeps the recorded choice while it still avoids the host...
		{name: "restart keeps the record", host: hostWith(0), recorded: Map{0: 5}, want: map[string]string{"0000": "0005"}},
		// ...even when a lower domain moves for the first time...
		{
			name: "restart keeps the record ahead of a new move", host: hostWith(0, 2), recorded: Map{2: 1},
			want: map[string]string{"0000": "0003", "0002": "0001"},
		},
		// ...chooses again once the host took it...
		{name: "restart after the host took it", host: hostWith(0, 5), recorded: Map{0: 5}, want: map[string]string{"0000": "0001"}},
		// ...and moves nothing the host no longer uses.
		{name: "restart after the host left", host: hostWith(), recorded: Map{0: 5}, want: map[string]string{}},
		// A running node keeps what it renders and warns when the host takes it.
		{
			name: "running node, host took the rendered domain", host: hostWith(0, 1),
			running: Map{0: 1, 2: 2, 8: 8, 9: 9, 0x10: 0x10, 0x12: 0x12, 0x16: 0x16, 0x18: 0x18, 0x19: 0x19},
			want:    map[string]string{"0000": "0001"}, problems: 1,
		},
		{
			name: "running node, host took a declared domain", host: hostWith(0, 2),
			running: Map{0: 1, 2: 2, 8: 8, 9: 9, 0x10: 0x10, 0x12: 0x12, 0x16: 0x16, 0x18: 0x18, 0x19: 0x19},
			want:    map[string]string{"0000": "0001"}, problems: 1,
		},
		{
			name: "running node, host left", host: hostWith(),
			running: Map{0: 1, 2: 2, 8: 8, 9: 9, 0x10: 0x10, 0x12: 0x12, 0x16: 0x16, 0x18: 0x18, 0x19: 0x19},
			want:    map[string]string{"0000": "0001"}, reasonOfFirstRemap: "the host used it when the node started",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st := Choose(Input{Declared: declared, Host: tc.host, Running: tc.running, Recorded: tc.recorded, Fits: anyName})
			require.Equal(t, tc.want, remaps(m))
			require.Len(t, st.Problems, tc.problems, messages(st))
			require.Len(t, st.Remaps, len(tc.want))
			if tc.reasonOfFirstRemap != "" {
				require.Equal(t, tc.reasonOfFirstRemap, st.Remaps[0].Reason)
			}
		})
	}
}

// A running node whose profile now declares the domain it moved to chooses
// again: two declared domains never render as one.
func TestChooseAgainWhenTheProfileDeclaresTheTarget(t *testing.T) {
	t.Parallel()
	m, st := Choose(Input{Declared: []uint16{0, 1}, Host: hostWith(0), Running: Map{0: 1}, Fits: anyName})
	require.Equal(t, map[string]string{"0000": "0002"}, remaps(m))
	require.Empty(t, st.Problems)
}

// A domain with no free candidate stays as declared and is reported; the
// others still move.
func TestChooseFailsOpen(t *testing.T) {
	t.Parallel()
	h := Host{}
	for d := 0; d <= 0xffff; d++ {
		if d != 0x0003 {
			h[uint16(d)] = []Function{{Address: fmt.Sprintf("%04x:00:00.0", d)}}
		}
	}
	m, st := Choose(Input{Declared: []uint16{0, 2}, Host: h, Fits: anyName})
	require.Equal(t, map[string]string{"0000": "0003"}, remaps(m))
	require.Len(t, st.Problems, 1)
	require.Equal(t, agent.ReasonPCIDomainClash, st.Problems[0].Reason)
	require.Contains(t, st.Problems[0].Message, "PCI domain 0002 renders as declared although the host uses it")
}

// A candidate whose decimal form makes an interface name longer than
// IFNAMSIZ is skipped; when only such candidates are left the domain stays.
func TestChooseKeepsNamesValid(t *testing.T) {
	t.Parallel()
	fits := func(from, to uint16) bool { return len(IfName("enp3s0f0np0", from, to)) <= maxIfName }
	h := Host{}
	for d := range 1000 { // 0x0000-0x03e7 taken: what is free has four decimal digits
		h[uint16(d)] = []Function{{Address: fmt.Sprintf("%04x:00:00.0", d)}}
	}
	m, st := Choose(Input{Declared: []uint16{0}, Host: h, Fits: fits})
	require.Empty(t, m)
	require.Len(t, st.Problems, 1)
	require.Equal(t, "enP1000p3s0f0np0", IfName("enp3s0f0np0", 0, 1000), "16 characters: the kernel refuses it")
}

// A host Mellanox NIC in a declared domain is reported, and the move goes
// ahead; one in a domain the profile doesn't declare is not.
func TestChooseReportsHostNICs(t *testing.T) {
	t.Parallel()
	h := Host{
		0: {
			{Address: "0000:00:08.0", Vendor: "0x15b3", Class: "0x020700"},
			{Address: "0000:00:01.0", Vendor: "0x15b3", Class: "0x060400"}, // a ConnectX switch port, not a NIC
		},
		0x7a1c: {{Address: "7a1c:00:02.0", Vendor: "0x15b3", Class: "0x020000"}},
	}
	m, st := Choose(Input{Declared: declared, Host: h, Fits: anyName})
	require.Equal(t, map[string]string{"0000": "0001"}, remaps(m))
	require.Len(t, st.Problems, 1)
	require.Equal(t, agent.ReasonHostNICVisible, st.Problems[0].Reason)
	require.Contains(t, st.Problems[0].Message, "host function 0000:00:08.0 in declared PCI domain 0000 is a Mellanox NIC")
}

// Fits refuses a move that makes a netdev name on the moved domain longer
// than the kernel allows, and leaves other domains' names alone.
func TestFits(t *testing.T) {
	t.Parallel()
	s := &agent.State{NICs: nicstate.NICs{Netdevs: []nicstate.Netdev{{Name: "enp3s0f0np0", Function: "0000:03:00.0"}}}}
	fits := Fits(s)
	require.True(t, fits(0, 0x0001), "enP1p3s0f0np0")
	require.True(t, fits(0, 0x03e7), "enP999p3s0f0np0 is 15 characters")
	require.False(t, fits(0, 0x03e8), "enP1000p3s0f0np0 is 16 characters")
	require.True(t, fits(0x0002, 0x03e8), "no netdev on 0002")
}

// The engine config's addresses, such as NVLink switch BDFs, count as
// declared, since Apply rewrites them too.
func TestDeclaredCountsEngineAddresses(t *testing.T) {
	t.Parallel()
	s := &agent.State{
		Devices:   []agent.DeviceSpec{{PCIBusID: "0008:06:00.0"}},
		ConfigRaw: []byte("nvlink:\n  switches:\n    - bdf: \"0003:01:00.0\"\n"),
	}
	require.Contains(t, Declared(s), uint16(3))
}

func TestAddrAndIfName(t *testing.T) {
	t.Parallel()
	m := Map{0: 1, 8: 0xa}
	require.Equal(t, "0001:03:00.0", m.Addr("0000:03:00.0"))
	require.Equal(t, "000A:1B:00.0", m.Addr("0008:1B:00.0"), "case kept")
	require.Equal(t, "000a:06:00.0", m.Addr("0008:06:00.0"))
	require.Equal(t, "pci0001:00", m.Addr("pci0000:00"))
	require.Equal(t, "0001:03", m.Addr("0000:03"))
	require.Equal(t, "00000001:05:00.0", m.Addr("00000000:05:00.0"), "NVML's eight-digit domain, width kept")
	require.Equal(t, "0000000A:1B:00.0", m.Addr("00000008:1B:00.0"), "case kept")
	require.Equal(t, "00010000:05:00.0", m.Addr("00010000:05:00.0"), "past a domain")
	require.Equal(t, "10000:00:00.0", m.Addr("10000:00:00.0"), "a VMD domain")
	require.Equal(t, "0002:03:00.0", m.Addr("0002:03:00.0"))
	require.Equal(t, "mlx5_0", m.Addr("mlx5_0"))
	require.Empty(t, m.Addr(""))

	require.Equal(t, "enP1p3s0f0np0", IfName("enp3s0f0np0", 0, 1))
	require.Equal(t, "ibP1p3s0", IfName("ibp3s0", 0, 1))
	require.Equal(t, "enp3s0f0np0", IfName("enP2p3s0f0np0", 2, 0))
	require.Equal(t, "enP20p1s0f0np0", IfName("enP22p1s0f0np0", 22, 20))
	require.Equal(t, "enP2p3s0f0np0", IfName("enP2p3s0f0np0", 0, 1), "another domain's name")
	require.Equal(t, "eth0", IfName("eth0", 0, 1))
}

// Scan lists four-hex-digit domains with each function's vendor and class.
func TestScan(t *testing.T) {
	t.Parallel()
	sys := t.TempDir()
	for addr, attrs := range map[string][2]string{
		"0000:00:00.0":  {"0x8086", "0x060000"},
		"0000:03:00.0":  {"0x15b3", "0x020000"},
		"10000:00:00.0": {"0x8086", "0x010802"}, // a VMD domain
	} {
		dir := filepath.Join(sys, "bus/pci/devices", addr)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor"), []byte(attrs[0]+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "class"), []byte(attrs[1]+"\n"), 0o644))
	}
	h, err := Scan(sys)
	require.NoError(t, err)
	require.Equal(t, Host{0: {
		{Address: "0000:00:00.0", Vendor: "0x8086", Class: "0x060000"},
		{Address: "0000:03:00.0", Vendor: "0x15b3", Class: "0x020000"},
	}}, h)

	h, err = Scan(filepath.Join(sys, "absent"))
	require.NoError(t, err)
	require.Empty(t, h)
}

// The engine config's addresses move, and every other key keeps its exact
// value, including ones the engine's types don't know and integers too large
// for a float.
func TestApplyEngine(t *testing.T) {
	t.Parallel()
	raw := []byte(`version: "1.0"
device_defaults:
  pci: {bus_id: "0000:01:00.0", device_id: 0x2941}
  memory_bytes: 18446744073709551615
devices:
  - index: 0
    pci: {bus_id: "0000:1A:00.0"}
  - index: 1
    pci: {bus_id: "0008:06:00.0"}
pcie_topology:
  root_complexes:
    - {id: pci0000:00, numa_node: 0, devices: ["0000:1A:00.0"]}
nvlink:
  switches: [{bdf: "0000:05:00.0"}]
  links: [{link: 0, remote_pci_bus_id: "0000:05:00.0"}]
  device_links:
    - index: 0
      links: [{link: 1, remote_pci_bus_id: "0000:05:00.0"}]
    - index: 1
      links: [{link: 0, remote_index: 0, remote_pci_bus_id: "00000000:1A:00.0"}]
nics: {slots: [{name: nic0, address: "0000:03:00.0"}]}
`)
	out, err := applyEngine(raw, Map{0: 1})
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, yaml.Unmarshal(out, &got))
	require.Equal(t, "0001:01:00.0", dig(got, "device_defaults", "pci", "bus_id"))
	require.Equal(t, "0001:1A:00.0", dig(got, "devices", 0, "pci", "bus_id"))
	require.Equal(t, "0008:06:00.0", dig(got, "devices", 1, "pci", "bus_id"))
	require.Equal(t, "pci0001:00", dig(got, "pcie_topology", "root_complexes", 0, "id"))
	require.Equal(t, "0001:1A:00.0", dig(got, "pcie_topology", "root_complexes", 0, "devices", 0))
	require.Equal(t, "0001:05:00.0", dig(got, "nvlink", "switches", 0, "bdf"))
	require.Equal(t, "0001:05:00.0", dig(got, "nvlink", "links", 0, "remote_pci_bus_id"))
	require.Equal(t, "0001:05:00.0", dig(got, "nvlink", "device_links", 0, "links", 0, "remote_pci_bus_id"))
	require.Equal(t, "00000001:1A:00.0", dig(got, "nvlink", "device_links", 1, "links", 0, "remote_pci_bus_id"),
		"a peer GPU in NVML's eight-digit form moves with it")
	require.Equal(t, "0000:03:00.0", dig(got, "nics", "slots", 0, "address"), "the NIC declaration is the source's, not mock NVML's")
	require.Contains(t, string(out), "memory_bytes: 18446744073709551615")
	require.Contains(t, string(out), "device_id: 0x2941")
}

// An address a profile sets through a YAML merge key moves too, as the engine
// reads it, and a key the mapping sets itself wins over the merged one.
func TestApplyEngineFollowsMergeKeys(t *testing.T) {
	t.Parallel()
	raw := []byte(`base: &gpu
  pci: {bus_id: "0000:1A:00.0"}
devices:
  - <<: *gpu
    index: 0
  - <<: [*gpu]
    index: 1
    pci: {bus_id: "0008:06:00.0"}
`)
	out, err := applyEngine(raw, Map{0: 1})
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, yaml.Unmarshal(out, &got))
	require.Equal(t, "0001:1A:00.0", dig(got, "devices", 0, "pci", "bus_id"))
	require.Equal(t, "0008:06:00.0", dig(got, "devices", 1, "pci", "bus_id"))
}

// A parser that allows a repeated key may read any of its values, so every
// one moves.
func TestApplyEngineRewritesRepeatedKeys(t *testing.T) {
	t.Parallel()
	raw := []byte(`devices:
  - index: 0
    pci: {bus_id: "0000:1A:00.0"}
    pci: {bus_id: "0000:1B:00.0"}
`)
	out, err := applyEngine(raw, Map{0: 1})
	require.NoError(t, err)
	require.Contains(t, string(out), "0001:1A:00.0")
	require.Contains(t, string(out), "0001:1B:00.0")
	require.NotContains(t, string(out), "0000:1")
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

// A profile that declares no root complex hangs its devices off the default
// root, pci0000:00; when 0000 moves, the root moves with them.
func TestApplyMovesTheDefaultRoot(t *testing.T) {
	t.Parallel()
	s := &agent.State{
		Devices:  []agent.DeviceSpec{{PCIBusID: "0000:03:00.0"}, {PCIBusID: "0000:04:00.0"}},
		Switches: []agent.SwitchSpec{{PCIBusID: "0000:05:00.0"}},
	}
	require.Contains(t, Declared(s), uint16(0))
	require.NoError(t, Apply(s, Map{0: 1}))
	require.Equal(t, []agent.RootComplex{{
		ID: "pci0001:00", DeviceBDFs: []string{"0001:03:00.0", "0001:04:00.0", "0001:05:00.0"},
	}}, s.NodeShape.Topology.RootComplexes)
	require.Equal(t, "pci0001:00", s.PCITopology()[0].ID)
}

// A domain only off-bus NVLink addresses use never moves for the host, and
// no other domain moves onto it; nor is a host NIC in it reported, since no
// simulated NIC renders beside it.
func TestOffBusDomainStays(t *testing.T) {
	t.Parallel()
	s := &agent.State{
		Devices:   []agent.DeviceSpec{{PCIBusID: "0008:06:00.0"}},
		ConfigRaw: []byte("nvlink:\n  switches:\n    - bdf: \"0000:c1:00.0\"\n"),
	}
	s.NodeShape.Topology.RootComplexes = []agent.RootComplex{{ID: "pci0008:00", DeviceBDFs: []string{"0008:06:00.0"}}}
	require.Equal(t, []uint16{0, 8}, Declared(s))
	require.Equal(t, map[uint16]bool{0: true}, OffBus(s))

	m, st := Choose(Input{
		Declared: Declared(s), OffBus: OffBus(s), Fits: Fits(s),
		Host: Host{
			0: {{Address: "0000:05:00.0", Vendor: vendorMellanox, Class: "0x020000"}},
			8: {{Address: "0008:00:00.0"}},
		},
	})
	require.Equal(t, Map{8: 1}, m)
	require.Empty(t, st.Problems)

	// A running node keeps it as declared, with no clash.
	m, st = Choose(Input{
		Declared: Declared(s), OffBus: OffBus(s), Fits: Fits(s), Running: Map{0: 0, 8: 1},
		Host: Host{0: {{Address: "0000:00:00.0"}}, 8: {{Address: "0008:00:00.0"}}},
	})
	require.Equal(t, Map{8: 1}, m)
	require.Empty(t, st.Problems)
}

// An NVLink address that shares its domain with a function on the bus moves
// with it.
func TestOffBusIgnoresDomainsOnTheBus(t *testing.T) {
	t.Parallel()
	s := &agent.State{
		Devices:   []agent.DeviceSpec{{PCIBusID: "0000:06:00.0"}},
		ConfigRaw: []byte("nvlink:\n  switches:\n    - bdf: \"0000:c1:00.0\"\n"),
	}
	require.Empty(t, OffBus(s))
	m, _ := Choose(Input{Declared: Declared(s), OffBus: OffBus(s), Fits: Fits(s), Host: Host{0: {{Address: "0000:00:00.0"}}}})
	require.Equal(t, Map{0: 1}, m)
}

// A host NIC that fills a NIC slot is shown as the host has it, so it is no
// surprise in a merged /sys and isn't reported; an unbound one still is.
func TestBoundHostNICsArentReported(t *testing.T) {
	t.Parallel()
	nic := func(addr string) Function { return Function{Address: addr, Vendor: vendorMellanox, Class: "0x020000"} }
	_, st := Choose(Input{
		Declared: []uint16{0},
		Host:     Host{0: {nic("0000:05:00.0"), nic("0000:06:00.0")}},
		Bound:    map[string]bool{"0000:05:00.0": true},
		Fits:     func(uint16, uint16) bool { return true },
	})
	require.Len(t, st.Problems, 1)
	require.Equal(t, agent.ReasonHostNICVisible, st.Problems[0].Reason)
	require.Equal(t, "0000:06:00.0", st.Problems[0].Subject)
}
