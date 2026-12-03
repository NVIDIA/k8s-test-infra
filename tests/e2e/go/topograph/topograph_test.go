// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package topograph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepositoryLockIsValid(t *testing.T) {
	t.Parallel()
	l, err := LoadLock(filepath.Join("..", "..", "topograph.lock.json"))
	require.NoError(t, err)
	require.Equal(t, "nodenictopologies.v1alpha1.topograph.run", l.API.QualifiedResource())
	require.Equal(t, "nodenictopologies.topograph.run", l.API.CRDName())
	require.Equal(t, map[string]any{"addons": map[string]any{"nicTopology": map[string]any{"enabled": true}}},
		l.API.AddonValues(map[string]any{"enabled": true}))
}

func TestLoadLockRejects(t *testing.T) {
	t.Parallel()
	const valid = `{"commit": "%C", "archive": {"url": "https://x/%U.tar.gz", "sha256": "%S"},
	  "api": {"group": "g", "version": "v", "kind": "%K", "resource": "ks", "valuesKey": "a.b",
	          "pluginLabel": "%L", "lldpdRelease": "1.0.18"}}`
	commit, other, sum := strings.Repeat("a", 40), strings.Repeat("c", 40), strings.Repeat("b", 64)
	for name, tc := range map[string]struct{ commit, url, sum, kind, label string }{
		"valid":              {commit, commit, sum, "K", "k=v"},
		"short commit":       {"abc1234", "abc1234", sum, "K", "k=v"},
		"bad sha256":         {commit, commit, "xyz", "K", "k=v"},
		"url of another one": {commit, other, sum, "K", "k=v"},
		"empty api field":    {commit, commit, sum, "", "k=v"},
		"label without =":    {commit, commit, sum, "K", "plugin"},
		"label without key":  {commit, commit, sum, "K", "=v"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := strings.NewReplacer("%C", tc.commit, "%U", tc.url, "%S", tc.sum, "%K", tc.kind, "%L", tc.label).Replace(valid)
			path := filepath.Join(t.TempDir(), "lock.json")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			_, err := LoadLock(path)
			if name == "valid" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestParsePorts(t *testing.T) {
	t.Parallel()
	ports, err := ParsePorts("# ifname mac function switch switch-port\n" +
		"enp3s0f0np0 02:AA:00:00:00:01 0001:03:00.0 leaf-plane0 swp1\n\n" +
		"enP22p1s0f0np0 02:aa:00:00:00:09 0016:01:00.0 - -\n")
	require.NoError(t, err)
	require.Equal(t, []Port{
		{Interface: "enp3s0f0np0", MAC: "02:aa:00:00:00:01", Function: "0001:03:00.0", Switch: "leaf-plane0", SwitchPort: "swp1"},
		{Interface: "enP22p1s0f0np0", MAC: "02:aa:00:00:00:09", Function: "0016:01:00.0", Switch: "-", SwitchPort: "-"},
	}, ports)
	require.True(t, ports[0].ScaleOut())
	require.False(t, ports[1].ScaleOut())

	_, err = ParsePorts("enp3s0f0np0 02:aa:00:00:00:01 0001:03:00.0 leaf-plane0\n")
	require.ErrorContains(t, err, "line 1")
}

func TestNormalizeBusID(t *testing.T) {
	t.Parallel()
	require.Equal(t, "0009:06:00.0", NormalizeBusID("00000009:06:00.0"))
	require.Equal(t, "0009:06:00.0", NormalizeBusID("0009:06:00.0"))
	require.Equal(t, "000a:06:00.0", NormalizeBusID(" 0000000A:06:00.0 "))
}

// node is two GPUs, a scale-out port on each of two slots paired crosswise,
// and a front-end port. All identifiers are synthetic.
func node() (Node, map[string]int) {
	return Node{
		Name: "worker-0", UID: "uid-0",
		Ports: []Port{
			{Interface: "enp3s0f0np0", MAC: "02:00:00:00:00:01", Function: "0001:03:00.0", Switch: "leaf-plane0", SwitchPort: "swp1"},
			{Interface: "enP2p3s0f0np0", MAC: "02:00:00:00:00:02", Function: "0002:03:00.0", Switch: "leaf-plane0", SwitchPort: "swp2"},
			{Interface: "enP22p1s0f0np0", MAC: "02:00:00:00:00:03", Function: "0016:01:00.0", Switch: "-", SwitchPort: "-"},
		},
		Slots: map[string]string{"02:00:00:00:00:01": "nic0", "02:00:00:00:00:02": "nic1", "02:00:00:00:00:03": "nic4"},
		GPUs:  map[string]int{"0008:06:00.0": 0, "0009:06:00.0": 1},
	}, map[string]int{"nic0": 1, "nic1": 0}
}

func published(n Node) NodeNICTopology {
	var t NodeNICTopology
	t.Metadata.Name = "node-" + n.UID
	t.Metadata.OwnerReferences = []OwnerReference{{Kind: "Node", Name: n.Name, UID: n.UID}}
	t.Spec.NodeRef.Name, t.Spec.NodeRef.UID = n.Name, n.UID
	t.Status.NICs = map[string]NIC{
		"0001:03:00.0": {Interface: "enp3s0f0np0", SwitchName: "leaf-plane0", MappingMode: MappingDataDirect,
			BestGPUs: []GPU{{PCIAddress: "0009:06:00.0"}}},
		"0002:03:00.0": {Interface: "enP2p3s0f0np0", SwitchName: "leaf-plane0", MappingMode: MappingDataDirect,
			BestGPUs: []GPU{{PCIAddress: "0008:06:00.0"}}},
	}
	return t
}

func TestProblems(t *testing.T) {
	t.Parallel()
	n, pairs := node()
	require.Empty(t, n.Problems(published(n), pairs, nil))

	for name, tc := range map[string]struct {
		change func(*NodeNICTopology)
		want   string
	}{
		"pairing along the domain, not crosswise": {func(p *NodeNICTopology) {
			a, b := p.Status.NICs["0001:03:00.0"], p.Status.NICs["0002:03:00.0"]
			a.BestGPUs, b.BestGPUs = b.BestGPUs, a.BestGPUs
			p.Status.NICs["0001:03:00.0"], p.Status.NICs["0002:03:00.0"] = a, b
		}, "GPU 0 at 0008:06:00.0, want GPU 1"},
		"GPU outside the resolved state": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0001:03:00.0"]
			nic.BestGPUs = []GPU{{PCIAddress: "0019:06:00.0"}}
			p.Status.NICs["0001:03:00.0"] = nic
		}, "GPU at 0019:06:00.0 is not a GPU of the node's resolved NIC state"},
		"two best GPUs": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0001:03:00.0"]
			nic.BestGPUs = append(nic.BestGPUs, GPU{PCIAddress: "0008:06:00.0"})
			p.Status.NICs["0001:03:00.0"] = nic
		}, "want GPU 1 alone"},
		"PCI locality instead of Data Direct": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0001:03:00.0"]
			nic.MappingMode = "nic"
			p.Status.NICs["0001:03:00.0"] = nic
		}, `mapping mode "nic"`},
		"wrong switch": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0002:03:00.0"]
			nic.SwitchName = "leaf-plane1"
			p.Status.NICs["0002:03:00.0"] = nic
		}, `switch "leaf-plane1", want "leaf-plane0"`},
		"front-end NIC published": {func(p *NodeNICTopology) {
			p.Status.NICs["0016:01:00.0"] = NIC{Interface: "enP22p1s0f0np0"}
		}, "front-end port enP22p1s0f0np0"},
		"scale-out NIC missing": {func(p *NodeNICTopology) {
			delete(p.Status.NICs, "0002:03:00.0")
		}, "enP2p3s0f0np0 (0002:03:00.0) is not published"},
		"unknown NIC": {func(p *NodeNICTopology) {
			p.Status.NICs["0003:03:00.0"] = NIC{Interface: "enP3p3s0f0np0"}
		}, "0003:03:00.0 (enP3p3s0f0np0) is published but is not a live port"},
		"wrong interface": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0001:03:00.0"]
			nic.Interface = "enp3s0f1np1"
			p.Status.NICs["0001:03:00.0"] = nic
		}, `interface "enp3s0f1np1", want "enp3s0f0np0"`},
		"another node": {func(p *NodeNICTopology) {
			p.Spec.NodeRef.UID = "uid-1"
		}, "spec.nodeRef"},
		"another node's name": {func(p *NodeNICTopology) {
			p.Spec.NodeRef.Name = "worker-1"
		}, "spec.nodeRef is worker-1/uid-0"},
		"not owned by the node": {func(p *NodeNICTopology) {
			p.Metadata.OwnerReferences = nil
		}, "is not owned by Node worker-0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := published(n)
			tc.change(&p)
			require.Contains(t, strings.Join(n.Problems(p, pairs, nil), "\n"), tc.want)
		})
	}
}

func TestProblemsPortDown(t *testing.T) {
	t.Parallel()
	n, pairs := node()
	down := map[string]bool{"enp3s0f0np0": true}

	p := published(n)
	require.Contains(t, strings.Join(n.Problems(p, pairs, down), "\n"), "is down but still published")

	delete(p.Status.NICs, "0001:03:00.0")
	require.Empty(t, n.Problems(p, pairs, down))
}

func TestProblemsSlotOutsideTable(t *testing.T) {
	t.Parallel()
	n, _ := node()
	got := strings.Join(n.Problems(published(n), map[string]int{"nic0": 1, "nic2": 3}, nil), "\n")
	require.Contains(t, got, "slot nic1 has no GPU in the pairing table")
	require.Contains(t, got, "no published port of slot nic2")
}

func TestGPUProblemMatchesAnyDomainWidth(t *testing.T) {
	t.Parallel()
	n, _ := node()
	require.Empty(t, n.GPUProblem("nic0", "00000009:06:00.0", 1))
	require.Equal(t, "slot nic0: GPU 1 at 0009:06:00.0, want GPU 0", n.GPUProblem("nic0", "0009:06:00.0", 0))
}

func TestDomainMoves(t *testing.T) {
	t.Parallel()
	moves, err := ParseDomainMoves([]byte("remaps:\n- {from: \"0000\", to: \"0001\", reason: synthetic}\n"))
	require.NoError(t, err)
	require.Equal(t, map[string]string{"0000": "0001"}, moves)
	require.Equal(t, "0001:03:00.0", MoveDomain("00000000:03:00.0", moves))
	require.Equal(t, "0008:06:00.0", MoveDomain("0008:06:00.0", moves))

	none, err := ParseDomainMoves(nil)
	require.NoError(t, err)
	require.Empty(t, none)

	_, err = ParseDomainMoves([]byte("remaps:\n- {from: \"0\", to: \"0001\"}\n"))
	require.Error(t, err)
}

func TestMergeValuesKeepsNestedKeys(t *testing.T) {
	t.Parallel()
	values := map[string]any{"nodeDataBroker": map[string]any{"nodeSelector": map[string]string{"k": "v"}}}
	api := API{ValuesKey: "nodeDataBroker.addons.nicTopology"}
	MergeValues(values, api.AddonValues(map[string]any{"enabled": true}))
	require.Equal(t, map[string]any{"nodeDataBroker": map[string]any{
		"nodeSelector": map[string]string{"k": "v"},
		"addons":       map[string]any{"nicTopology": map[string]any{"enabled": true}},
	}}, values)
}
