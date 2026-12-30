// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	crisim "github.com/NVIDIA/k8s-test-infra/internal/agent/cri"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/rdmasource"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// remapNode compiles a chart profile, as its node agent named node-a does, on
// a host whose /sys lists one function in each of hostDomains, runs the
// pcidomain enricher with the gate set to gate, and stages pcibus with it.
// enricher is reused when given, as a running node's is.
func remapNode(t *testing.T, h *host.Host, enricher *pcidomain.Enricher, profile string, gate bool,
	hostDomains ...uint16) (*agent.State, *pcidomain.Enricher) {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	for _, d := range hostDomains {
		addr := fmt.Sprintf("%04x:00:00.0", d)
		require.NoError(t, os.MkdirAll(h.SysPath("bus/pci/devices", addr), 0o755))
		require.NoError(t, os.WriteFile(h.SysPath("bus/pci/devices", addr, "vendor"), []byte("0x8086\n"), 0o644))
	}
	doc := assembledDocument(t, profile, "[]")
	state, err := compileState(doc, filepath.Join(chartDir, "profiles", profile+".yaml"))
	require.NoError(t, err)
	require.Empty(t, state.NICError)
	// The file source sets it; the enricher rewrites it with the State.
	state.ConfigRaw = doc
	if enricher == nil {
		enricher = pcidomain.NewEnricher(h, pcidomain.Options{NetworkSurfaces: gate})
	}
	require.NoError(t, enricher.Enrich(t.Context(), state))
	require.NoError(t, rdmasource.NewEnricher(true).Enrich(t.Context(), state))
	require.NoError(t, pcibus.New(h, pcibus.Options{}).Stage(t.Context(), state))
	return state, enricher
}

func domainOf(t *testing.T, addr string) uint16 {
	t.Helper()
	d, ok := pcidomain.Domain(addr)
	require.True(t, ok, addr)
	return d
}

// On every slotted profile, a host that uses the lowest declared domain on
// the PCIe bus, the first GPU's and the first netdev's moves them all, and
// every surface shows the same addresses: the rendered tree, the State the
// other simulators read, mock NVML's engine config and the interface names
// derived from an address. The expected addresses come from the resolved
// state, never from the profile.
func TestPCIDomainsMoveOffTheHostOnEverySlottedProfile(t *testing.T) {
	for _, profile := range []string{"gb300", "vrnvl72"} {
		t.Run(profile, func(t *testing.T) {
			h := host.New(t.TempDir())
			declared, _ := remapNode(t, host.New(t.TempDir()), nil, profile, false)
			offBus := pcidomain.OffBus(declared)
			lowest := slices.Min(slices.DeleteFunc(pcidomain.Declared(declared), func(d uint16) bool { return offBus[d] }))
			gpuDomain := domainOf(t, declared.Devices[0].PCIBusID)
			nicDomain := domainOf(t, declared.NICs.Netdevs[0].Function)

			state, _ := remapNode(t, h, nil, profile, true, lowest, gpuDomain, nicDomain)
			moved := pcidomain.MapOf(state.PCIDomains)
			require.Contains(t, moved, lowest)
			require.Contains(t, moved, gpuDomain)
			require.Contains(t, moved, nicDomain)
			require.Empty(t, state.PCIDomains.Problems)
			for from, to := range moved {
				require.NotContains(t, pcidomain.Declared(declared), to, "%04x moved onto a declared domain", from)
			}

			requireTreeAvoids(t, h, state, lowest, gpuDomain, nicDomain)
			requireStateMoved(t, declared, state, moved)
			requireEngineMoved(t, state, lowest)
			require.Equal(t, moved, pcidomain.Recorded(h.RootPath(pcidomain.RecordFile), pcidomain.Declared(declared)), "the record holds the moves")
		})
	}
}

// requireTreeAvoids checks the rendered tree holds every function of the
// State, where the State puts it, and none in a domain the host uses.
func requireTreeAvoids(t *testing.T, h *host.Host, state *agent.State, hostDomains ...uint16) {
	t.Helper()
	entries, err := os.ReadDir(h.RootPath("sys/bus/pci/devices"))
	require.NoError(t, err)
	require.Len(t, entries, len(state.Devices)+len(state.Switches)+nicTreeSize(&state.NICs))
	for _, e := range entries {
		require.NotContains(t, hostDomains, domainOf(t, e.Name()), e.Name())
	}
	for _, d := range state.Devices {
		require.FileExists(t, h.RootPath("sys/bus/pci/devices", strings.ToLower(d.PCIBusID), "vendor"))
	}
	for _, f := range state.NICs.Functions {
		link, err := os.Readlink(h.RootPath("sys/bus/pci/devices", f.Address))
		require.NoError(t, err, f.Address)
		require.Equal(t, "../../../"+treePath(t, &state.NICs, f.Address), link)
	}
}

// requireStateMoved checks the State moved as a whole, keeping bus, device
// and function, and its netdevs took the names the kernel derives on their
// new domain, with every reference to them.
func requireStateMoved(t *testing.T, declared, state *agent.State, moved pcidomain.Map) {
	t.Helper()
	for i, d := range state.Devices {
		was := declared.Devices[i].PCIBusID
		require.Equal(t, moved.Addr(was), d.PCIBusID)
		require.Equal(t, strings.ToLower(was[4:]), strings.ToLower(d.PCIBusID[4:]))
	}
	require.NotEmpty(t, state.NICs.Netdevs)
	renamed := 0
	for i, n := range state.NICs.Netdevs {
		was := declared.NICs.Netdevs[i]
		if n.Name != was.Name {
			renamed++
		}
		require.Equal(t, moved.Addr(was.Function), n.Function)
		require.Equal(t, pcidomain.IfName(was.Name, domainOf(t, was.Function), domainOf(t, n.Function)), n.Name)
		require.LessOrEqual(t, len(n.Name), 15, n.Name)
	}
	require.NotZero(t, renamed, "a netdev on a moved domain takes the name the kernel derives there")
	names := map[string]bool{}
	for _, n := range state.NICs.Netdevs {
		names[n.Name] = true
	}
	for _, dev := range state.NICs.Devices {
		for _, p := range dev.Ports {
			require.True(t, p.Netdev == "" || names[p.Netdev],
				"%s port %d names netdev %s, which the node doesn't render", dev.Name, p.Number, p.Netdev)
			for _, g := range p.GIDs {
				require.True(t, g.Netdev == "" || names[g.Netdev],
					"%s port %d GID %d names netdev %s, which the node doesn't render", dev.Name, p.Number, g.Index, g.Netdev)
			}
		}
	}
	requireNoAddressOn(t, state, moved)
	requireRootsKept(t, declared, state, moved)
}

// requireNoAddressOn checks that no address in the NIC tree or the root
// complexes is left on a moved domain, whichever field holds it, so a field
// added later is covered too.
func requireNoAddressOn(t *testing.T, state *agent.State, moved pcidomain.Map) {
	t.Helper()
	b, err := json.Marshal(struct {
		NICs          any
		RootComplexes any
	}{state.NICs, state.NodeShape.Topology.RootComplexes})
	require.NoError(t, err)
	var doc any
	require.NoError(t, json.Unmarshal(b, &doc))
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				walk(path+"."+k, e)
			}
		case []any:
			for i, e := range v {
				walk(fmt.Sprintf("%s[%d]", path, i), e)
			}
		case string:
			for from := range moved {
				domain := fmt.Sprintf("%04x:", from)
				s := strings.ToLower(v)
				require.False(t, strings.HasPrefix(s, domain) || strings.HasPrefix(s, "pci"+domain),
					"%s is %s, on moved domain %04x", path, v, from)
			}
		}
	}
	walk("State", doc)
}

// requireRootsKept checks that each moved device stays in the root complex its
// declared address had, with the same NUMA node: a device that lost its root
// would be adopted by a root of its own with an unknown NUMA node.
func requireRootsKept(t *testing.T, declared, state *agent.State, moved pcidomain.Map) {
	t.Helper()
	rootOf := func(topo []agent.RootComplex, bdf string) agent.RootComplex {
		for _, rc := range topo {
			if slices.Contains(rc.DeviceBDFs, strings.ToLower(bdf)) {
				return rc
			}
		}
		require.Failf(t, "no root complex", "%s is in no root complex", bdf)
		return agent.RootComplex{}
	}
	was, now := declared.PCITopology(), state.PCITopology()
	for i, d := range state.Devices {
		from := rootOf(was, declared.Devices[i].PCIBusID)
		to := rootOf(now, d.PCIBusID)
		require.Equal(t, moved.Addr(from.ID), to.ID, "GPU %s's root complex", d.PCIBusID)
		require.Equal(t, from.NUMANode, to.NUMANode, "GPU %s's NUMA node", d.PCIBusID)
	}
}

// requireEngineMoved checks mock NVML reports the State's addresses.
func requireEngineMoved(t *testing.T, state *agent.State, hostDomain uint16) {
	t.Helper()
	var cfg engine.YAMLConfig
	require.NoError(t, yaml.Unmarshal(state.ConfigRaw, &cfg))
	moved := 0
	for _, d := range cfg.Devices {
		if d.PCI == nil || d.PCI.BusID == "" {
			continue
		}
		moved++
		require.NotEqual(t, hostDomain, domainOf(t, d.PCI.BusID), "engine device %d", d.Index)
		require.True(t, slices.ContainsFunc(state.Devices, func(s agent.DeviceSpec) bool {
			return strings.EqualFold(s.PCIBusID, d.PCI.BusID)
		}), "engine device %d at %s, which the State doesn't have", d.Index, d.PCI.BusID)
	}
	require.Equal(t, len(state.Devices), moved, "every GPU has its address in the engine config")
	if cfg.PCIeTopology != nil {
		for _, rc := range cfg.PCIeTopology.RootComplexes {
			require.Contains(t, pcidomain.Declared(state), domainOf(t, rc.ID), rc.ID)
			require.NotEqual(t, hostDomain, domainOf(t, rc.ID), rc.ID)
		}
	}
}

// The rack-scale profiles declare their NVSwitches in domain 0000, in switch
// trays off the node's PCIe bus, and nothing else there on vrnvl72. A host
// that uses 0000, as most do, leaves those addresses as declared, and no
// other domain moves onto 0000.
func TestOffBusNVSwitchesStayOnTheHostsDomain(t *testing.T) {
	h := host.New(t.TempDir())
	state, _ := remapNode(t, h, nil, "vrnvl72", true, 0)
	require.Equal(t, map[uint16]bool{0: true}, pcidomain.OffBus(state))
	require.Empty(t, state.PCIDomains.Remaps)
	require.Empty(t, state.PCIDomains.Problems)

	var cfg engine.YAMLConfig
	require.NoError(t, yaml.Unmarshal(state.ConfigRaw, &cfg))
	require.NotNil(t, cfg.NVLink)
	require.NotEmpty(t, cfg.NVLink.Switches)
	for _, sw := range cfg.NVLink.Switches {
		require.Equal(t, uint16(0), domainOf(t, sw.BDF), sw.BDF)
	}
	requireTreeAvoids(t, h, state, 0)
}

func TestGPUOnlyMergedPCIMovesOffHostDomains(t *testing.T) {
	for _, gate := range []bool{false, true} {
		t.Run(fmt.Sprintf("network gate %v", gate), func(t *testing.T) {
			h := host.New(t.TempDir())
			declared, _ := remapNode(t, host.New(t.TempDir()), nil, "h100", gate)
			domain := domainOf(t, declared.Devices[0].PCIBusID)
			start := func() *agent.State {
				e := pcidomain.NewEnricher(h, pcidomain.Options{NetworkSurfaces: gate, PCIDiscovery: true})
				state, _ := remapNode(t, h, e, "h100", gate, domain)
				return state
			}
			state := start()
			require.False(t, state.NetworkSurfaces)
			moved := pcidomain.MapOf(state.PCIDomains)
			require.Contains(t, moved, domain)
			require.Empty(t, state.PCIDomains.Problems)
			requireTreeAvoids(t, h, state, domain)
			requireEngineMoved(t, state, domain)
			requireRootsKept(t, declared, state, moved)
			require.Equal(t, moved, pcidomain.Recorded(h.RootPath(pcidomain.RecordFile), pcidomain.Declared(declared)))
			require.Equal(t, moved, pcidomain.MapOf(start().PCIDomains))
		})
	}
}

func TestPCIDomainsStayDeclaredWithoutAMergedView(t *testing.T) {
	for _, tc := range []struct {
		profile string
		gate    bool
		off     string
	}{
		{"a100", true, pcidomain.OffNoSlots},
		{"gb300", false, pcidomain.OffGate},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			declared, _ := remapNode(t, host.New(t.TempDir()), nil, tc.profile, tc.gate)
			h := host.New(t.TempDir())
			state, _ := remapNode(t, h, nil, tc.profile, tc.gate, pcidomain.Declared(declared)...)
			require.Equal(t, agent.PCIDomainState{Off: tc.off}, state.PCIDomains)
			require.Equal(t, declared.Devices, state.Devices)
			require.Equal(t, declared.ConfigRaw, state.ConfigRaw)
			require.NoFileExists(t, h.RootPath(pcidomain.RecordFile))
		})
	}
}

// On a GPU-only node the gate changes nothing: with it on or off, the node
// renders the same PCI tree, without the kernel files, and serves the same
// CDI spec, without the drivers directory.
func TestGPUOnlyNodeIsTheSameWithTheGateOnOrOff(t *testing.T) {
	render := func(gate bool) ([]string, string) {
		h := host.New(t.TempDir())
		state, _ := remapNode(t, h, nil, "h100", gate, 0)
		require.False(t, state.NetworkSurfaces)
		require.NoError(t, crisim.New(h, crisim.Options{}).Apply(t.Context(), state))
		spec, err := os.ReadFile(h.RunPath("cdi/nvidia.yaml"))
		require.NoError(t, err)
		return sysTree(t, h.Root), string(spec)
	}
	onTree, onSpec := render(true)
	offTree, offSpec := render(false)
	require.Equal(t, offTree, onTree)
	require.Equal(t, offSpec, onSpec)
	for _, p := range onTree {
		require.NotContains(t, p, "modalias", "no kernel files on a GPU-only node")
	}
	require.NotContains(t, onSpec, "sys/bus/pci/drivers")
}

// On a slotted node the CDI spec serves the agent's drivers directory, which
// the rendered functions' driver links point into, only with the gate on:
// off, the host's stays visible.
func TestSlottedNodeServesTheDriversDirectoryWithTheGateOn(t *testing.T) {
	for _, gate := range []bool{true, false} {
		t.Run(fmt.Sprintf("gate %v", gate), func(t *testing.T) {
			h := host.New(t.TempDir())
			state, _ := remapNode(t, h, nil, "gb300", gate)
			require.Equal(t, gate, state.NetworkSurfaces)
			require.NoError(t, crisim.New(h, crisim.Options{}).Apply(t.Context(), state))
			spec, err := os.ReadFile(h.RunPath("cdi/nvidia.yaml"))
			require.NoError(t, err)
			require.Equal(t, gate, strings.Contains(string(spec), "containerPath: /sys/bus/pci/drivers"), string(spec))
		})
	}
}

// A restart keeps the domain the node recorded while the host still avoids
// it, and a running node never renumbers: when the host takes a domain it
// renders, it keeps it and reports the clash.
func TestPCIDomainsStayPutAcrossRestartsAndWhileRunning(t *testing.T) {
	h := host.New(t.TempDir())
	declared, _ := remapNode(t, host.New(t.TempDir()), nil, "gb300", false)
	lowest := slices.Min(pcidomain.Declared(declared))

	// Start on a host that also uses the lowest free domain.
	first, _ := remapNode(t, h, nil, "gb300", true, lowest, lowest+1)
	to := pcidomain.MapOf(first.PCIDomains)[lowest]
	require.Greater(t, to, lowest+1)
	requireStateMoved(t, declared, first, pcidomain.MapOf(first.PCIDomains))

	// Restart once the host no longer uses lowest+1: the record wins.
	require.NoError(t, os.RemoveAll(h.SysPath("bus/pci/devices", fmt.Sprintf("%04x:00:00.0", lowest+1))))
	restarted, running := remapNode(t, h, nil, "gb300", true)
	require.Equal(t, to, pcidomain.MapOf(restarted.PCIDomains)[lowest])
	require.Equal(t, first.NICs, restarted.NICs)
	requireStateMoved(t, declared, restarted, pcidomain.MapOf(restarted.PCIDomains))

	// The host takes the rendered domain while the node runs.
	again, _ := remapNode(t, h, running, "gb300", true, to)
	require.Equal(t, to, pcidomain.MapOf(again.PCIDomains)[lowest])
	require.Equal(t, first.NICs, again.NICs)
	require.Len(t, again.PCIDomains.Problems, 1)
	require.Equal(t, agent.ReasonPCIDomainClash, again.PCIDomains.Problems[0].Reason)
	require.False(t, again.PCIDomains.Status().OK)
}

// A record is kept only by a node whose profile declares the same domains it
// was chosen for: after a profile change the node picks as a fresh node on
// the same host would, so identical hosts running one profile render the
// same addresses whatever they ran before.
func TestPCIDomainsRechooseAfterAProfileChange(t *testing.T) {
	h := host.New(t.TempDir())
	before, _ := remapNode(t, h, nil, "vrnvl72", true, 0)
	fresh, _ := remapNode(t, host.New(t.TempDir()), nil, "gb300", true, 0)
	require.Contains(t, pcidomain.MapOf(fresh.PCIDomains), uint16(0))
	require.NotEqual(t, pcidomain.MapOf(before.PCIDomains)[0], pcidomain.MapOf(fresh.PCIDomains)[0],
		"the profiles pick different domains for 0000, or the case proves nothing")

	changed, _ := remapNode(t, h, nil, "gb300", true)
	require.Equal(t, pcidomain.MapOf(fresh.PCIDomains), pcidomain.MapOf(changed.PCIDomains))
	require.Equal(t, fresh.NICs, changed.NICs)
	declared, _ := remapNode(t, host.New(t.TempDir()), nil, "gb300", false)
	requireStateMoved(t, declared, changed, pcidomain.MapOf(changed.PCIDomains))
}
