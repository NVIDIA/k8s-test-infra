// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package topograph

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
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
	const valid = `{"tag": "%T",
	  "image": {"repository": "registry.example/topograph", "digest": "%D"},
	  "chart": {"repo": "%R", "name": "topograph", "version": "1.2.3", "sha256": "%S"},
	  "api": {"group": "g", "version": "v", "kind": "%K", "resource": "ks", "valuesKey": "a.b",
	          "pluginLabel": "%L", "lldpdRelease": "1.0.18"}}`
	sum := strings.Repeat("b", 64)
	digest, repo := "sha256:"+sum, "https://charts.example/topograph"
	type fields struct{ tag, digest, repo, sum, kind, label string }
	ok := fields{"v1.2.3", digest, repo, sum, "K", "k=v"}
	for name, change := range map[string]func(*fields){
		"valid":               func(*fields) {},
		"no tag":              func(f *fields) { f.tag = "" },
		"digest without algo": func(f *fields) { f.digest = sum },
		"short digest":        func(f *fields) { f.digest = "sha256:abc" },
		"chart over http":     func(f *fields) { f.repo = "http://charts.example/topograph" },
		"chart repo no host":  func(f *fields) { f.repo = "https://" },
		"bad chart sha256":    func(f *fields) { f.sum = "xyz" },
		"empty api field":     func(f *fields) { f.kind = "" },
		"label without =":     func(f *fields) { f.label = "plugin" },
		"label without key":   func(f *fields) { f.label = "=v" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := ok
			change(&f)
			body := strings.NewReplacer("%T", f.tag, "%D", f.digest, "%R", f.repo,
				"%S", f.sum, "%K", f.kind, "%L", f.label).Replace(valid)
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

func TestImageValuesPinTheDigest(t *testing.T) {
	t.Parallel()
	l := Lock{Tag: "v1.2.3", Image: Image{Repository: "registry.example/topograph", Digest: "sha256:" + strings.Repeat("d", 64)}}
	require.Equal(t, map[string]any{
		"repository": "registry.example/topograph",
		"tag":        "v1.2.3@sha256:" + strings.Repeat("d", 64),
	}, l.ImageValues())
}

func TestChartURL(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{"https://charts.example/org/topograph", "https://charts.example/org/topograph/"} {
		c := Chart{Repo: repo, Name: "topograph", Version: "1.2.3"}
		require.Equal(t, "https://charts.example/org/topograph/charts/topograph-1.2.3.tgz", c.ChartURL())
	}
}

func TestFetchChart(t *testing.T) {
	t.Parallel()
	archive := []byte("chart archive")
	sum := sha256.Sum256(archive)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/org/charts/topograph-1.2.3.tgz" {
			http.NotFound(w, r)
			return
		}
		// The first answer fails, as a chart repository sometimes does.
		if n == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	c := Chart{Repo: srv.URL + "/org", Name: "topograph", Version: "1.2.3", SHA256: hex.EncodeToString(sum[:])}
	dir := t.TempDir()
	path, err := c.FetchChart(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "topograph-1.2.3.tgz"), path)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, archive, got)

	c.SHA256 = strings.Repeat("0", 64)
	_, err = c.FetchChart(t.Context(), t.TempDir())
	require.ErrorContains(t, err, "the lock pins "+c.SHA256)

	before := calls.Load()
	c.Version = "9.9.9"
	_, err = c.FetchChart(t.Context(), t.TempDir())
	require.ErrorContains(t, err, "404")
	require.Equal(t, before+1, calls.Load(), "a 404 isn't retried")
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

	_, err = ParsePorts("enp3s0f0np0 02:aa:00:00:00:01 0001:03:00.0 leaf-plane0\n")
	require.ErrorContains(t, err, "line 1")
}

func TestGB300Switch(t *testing.T) {
	t.Parallel()
	require.Equal(t, "leaf-plane0", GB300Switch("0012:03:00.0"))
	require.Equal(t, "leaf-plane2", GB300Switch("0001:03:00.2"))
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
		Node: gb300.Node{
			PFs:  map[string]string{"0001:03:00.0": "nic0", "0002:03:00.0": "nic1"},
			GPUs: map[string]int{"0008:06:00.0": 0, "0009:06:00.0": 1},
		},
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
		"GPU outside the GB300 GPUs": {func(p *NodeNICTopology) {
			nic := p.Status.NICs["0001:03:00.0"]
			nic.BestGPUs = []GPU{{PCIAddress: "0019:06:00.0"}}
			p.Status.NICs["0001:03:00.0"] = nic
		}, "GPU at 0019:06:00.0 is not one of the node's GB300 GPUs"},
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
		}, "port enP22p1s0f0np0 (0016:01:00.0) is published but is not a GB300 scale-out PF"},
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
		"owned by a deleted node of the same name": {func(p *NodeNICTopology) {
			p.Metadata.OwnerReferences = []OwnerReference{{Kind: "Node", Name: "worker-0", UID: "uid-old"}}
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

func TestProblemsSwitchIsTheTables(t *testing.T) {
	t.Parallel()
	n, pairs := node()
	// The live ports name the stand-in's switches; the table decides.
	for i := range n.Ports {
		if n.ScaleOut(n.Ports[i]) {
			n.Ports[i].Switch = "spine-plane0"
		}
	}
	p := published(n)
	for addr, nic := range p.Status.NICs {
		nic.SwitchName = "spine-plane0"
		p.Status.NICs[addr] = nic
	}
	require.Contains(t, strings.Join(n.Problems(p, pairs, nil), "\n"), `switch "spine-plane0", want "leaf-plane0"`)
}

func TestProblemsPortOutsideTable(t *testing.T) {
	t.Parallel()
	n, pairs := node()
	// A port at an address the tray has no scale-out PF at must not be
	// published, whatever switch it reaches.
	delete(n.PFs, "0002:03:00.0")
	require.Contains(t, strings.Join(n.Problems(published(n), pairs, nil), "\n"),
		"port enP2p3s0f0np0 (0002:03:00.0) is published but is not a GB300 scale-out PF")
}

func TestProblemsMissingPort(t *testing.T) {
	t.Parallel()
	n, pairs := node()
	// The node created one port of nic1 but not its second, and Topograph
	// publishes only what it finds.
	n.PFs["0002:03:00.1"] = "nic1"
	require.Equal(t, []string{"scale-out PF 0002:03:00.1 of slot nic1 is not a live port"},
		n.Problems(published(n), pairs, nil))
}

// gb300Published is the NodeNICTopology a GB300 node renders when its NIC
// declaration puts each slot at the address of declared[slot]: Topograph
// pairs each PF with the GPU of the slot declared there.
func gb300Published(n Node, moves map[string]string, declared map[string]string) NodeNICTopology {
	t := published(n)
	t.Status.NICs = map[string]NIC{}
	for _, p := range n.Ports {
		gpu := ""
		for addr, index := range gb300.GPUs {
			if index == gb300.Pairs[declared[n.PFs[p.Function]]] {
				gpu = gb300.MoveDomain(addr, moves)
			}
		}
		t.Status.NICs[p.Function] = NIC{Interface: p.Interface, SwitchName: GB300Switch(p.Function), MappingMode: MappingDataDirect,
			BestGPUs: []GPU{{PCIAddress: gpu}}}
	}
	return t
}

func TestProblemsSwappedDeclaration(t *testing.T) {
	t.Parallel()
	moves := map[string]string{"0000": "0001"}
	ports := make([]Port, 0, len(gb300.PFs))
	for _, addr := range slices.Sorted(maps.Keys(gb300.PFs)) {
		ports = append(ports, Port{Interface: "if-" + addr, Function: gb300.MoveDomain(addr, moves)})
	}
	n := NewGB300Node("worker-0", "uid-0", ports, moves)
	same := map[string]string{"nic0": "nic0", "nic1": "nic1", "nic2": "nic2", "nic3": "nic3"}
	require.Empty(t, n.Problems(gb300Published(n, moves, same), gb300.Pairs, nil))

	// nic0 and nic1 declared at each other's addresses, each with its own
	// V3 key: every PF of both pairs with the other slot's GPU.
	swapped := map[string]string{"nic0": "nic1", "nic1": "nic0", "nic2": "nic2", "nic3": "nic3"}
	got := n.Problems(gb300Published(n, moves, swapped), gb300.Pairs, nil)
	require.Len(t, got, 8)
	require.Contains(t, strings.Join(got, "\n"), "0001:03:00.0 (if-0000:03:00.0): slot nic0: GPU 0 at 0008:06:00.0, want GPU 1")
}

func TestNewGB300NodeMovesDomains(t *testing.T) {
	t.Parallel()
	ports := []Port{{Interface: "enp3s0f2np2", Function: "0001:03:00.2"}}
	n := NewGB300Node("worker-0", "uid-0", ports, map[string]string{"0000": "0001"})
	require.Equal(t, "worker-0", n.Name)
	require.Equal(t, "uid-0", n.UID)
	require.Equal(t, ports, n.Ports)
	require.Equal(t, "nic0", n.PFs["0001:03:00.2"])
	require.NotContains(t, n.PFs, "0000:03:00.2")
	require.True(t, n.ScaleOut(ports[0]))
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
