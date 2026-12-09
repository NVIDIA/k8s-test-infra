// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package rdmatopo

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

func TestRepositoryLockIsValid(t *testing.T) {
	t.Parallel()
	l, err := LoadLock(filepath.Join("..", "..", "rdma-topo.lock.json"))
	require.NoError(t, err)
	require.Equal(t, "https://github.com/linux-rdma/rdma-core", l.Repo)
	require.Regexp(t, `^v[0-9]+\.[0-9]+$`, l.Release)
	require.Len(t, l.Commit, 40)
	require.Len(t, l.Script.SHA256, 64)
	require.Equal(t, "https://raw.githubusercontent.com/linux-rdma/rdma-core/"+l.Commit+"/kernel-boot/rdma_topo", l.Script.URL)
}

func TestLoadLockRejects(t *testing.T) {
	t.Parallel()
	commit, sum := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for name, body := range map[string]string{
		"short commit":     `{"commit": "abc1234", "script": {"url": "https://x/abc1234/rdma_topo", "sha256": "` + sum + `"}}`,
		"bad sha256":       `{"commit": "` + commit + `", "script": {"url": "https://x/` + commit + `/rdma_topo", "sha256": "xyz"}}`,
		"url off a commit": `{"commit": "` + commit + `", "script": {"url": "https://x/v66.0/rdma_topo", "sha256": "` + sum + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "lock.json")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			_, err := LoadLock(path)
			require.Error(t, err)
		})
	}
}

func TestFetchChecksTheChecksum(t *testing.T) {
	t.Parallel()
	const script = "#!/usr/bin/env python3\n"
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The first answer fails, as GitHub's raw host sometimes does.
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// A failed write shows up as the client's checksum error.
		_, _ = w.Write([]byte(script))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256([]byte(script))

	l := Lock{backoff: time.Millisecond}
	l.Script.URL, l.Script.SHA256 = srv.URL, hex.EncodeToString(sum[:])
	dir := t.TempDir()
	path, err := l.Fetch(t.Context(), dir)
	require.NoError(t, err)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, script, string(got))
	require.EqualValues(t, 2, requests.Load(), "one retry after the 503")

	// A cached copy that changed is downloaded again, not run.
	require.NoError(t, os.WriteFile(path, []byte("tampered"), 0o600))
	again, err := l.Fetch(t.Context(), dir)
	require.NoError(t, err)
	got, err = os.ReadFile(again)
	require.NoError(t, err)
	require.Equal(t, script, string(got))
	require.EqualValues(t, 3, requests.Load(), "a download replaces the changed copy")

	// A cached copy with the pinned checksum needs no network.
	srv.Close()
	again, err = l.Fetch(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, path, again)

	// Without the network, a changed copy is refused.
	require.NoError(t, os.WriteFile(path, []byte("tampered"), 0o600))
	_, err = l.Fetch(t.Context(), dir)
	require.ErrorContains(t, err, "after 4 attempts", "the changed copy must not run")
}

func TestFetchRefusesTheWrongChecksum(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A failed write shows up as the client's checksum error.
		_, _ = w.Write([]byte("not the pinned script"))
	}))
	t.Cleanup(srv.Close)
	var l Lock
	l.Script.URL, l.Script.SHA256 = srv.URL, strings.Repeat("0", 64)
	_, err := l.Fetch(t.Context(), t.TempDir())
	require.ErrorContains(t, err, "the lock pins")
}

func TestTopologyRunsTheScriptOnTheTree(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	// A stand-in for rdma_topo that lists one pair and echoes the tree it got.
	script := filepath.Join(t.TempDir(), "rdma_topo")
	require.NoError(t, os.WriteFile(script, []byte(`import json, os, sys
assert sys.argv[1:] == ["topology", "-j"], sys.argv
print(json.dumps([{"rdma_nic_pf_bdf": "0001:03:00.0", "rdma_dma_bdf": os.environ["RDMA_TOPO_DEVDIR"], "gpu_bdf": "0009:06:00.0"}]))
`), 0o600))
	pairs, err := Topology(t.Context(), script, "/tree/sys/bus/pci/devices")
	require.NoError(t, err)
	require.Equal(t, []Pair{{NIC: "0001:03:00.0", DMA: "/tree/sys/bus/pci/devices/", GPU: "0009:06:00.0"}}, pairs)
}

func TestTopologyReportsTheScriptsOwnError(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	// rdma_topo prints its errors to stdout and exits 100.
	script := filepath.Join(t.TempDir(), "rdma_topo")
	require.NoError(t, os.WriteFile(script, []byte(`import sys
print("PCI device 0001:03:00.0 has no modalias")
sys.exit(100)
`), 0o600))
	_, err := Topology(t.Context(), script, "/tree/sys/bus/pci/devices")
	require.ErrorContains(t, err, "has no modalias")
}

func TestParseTopology(t *testing.T) {
	t.Parallel()
	pairs, err := ParseTopology([]byte(`[{"rdma_nic_pf_bdf": "0001:03:00.0", "rdma_dma_bdf": "0009:03:00.0",
	  "gpu_bdf": "0009:06:00.0", "numa_node": 0, "subsystems": {}}]`))
	require.NoError(t, err)
	require.Equal(t, []Pair{{NIC: "0001:03:00.0", DMA: "0009:03:00.0", GPU: "0009:06:00.0"}}, pairs)

	_, err = ParseTopology([]byte("RDMA NIC=0001:03:00.0, GPU=0009:06:00.0"))
	require.ErrorContains(t, err, "RDMA NIC=0001:03:00.0", "the output it couldn't parse")
}

// node has two scale-out NICs, two functions each, paired crosswise with two
// GPUs through their Data Direct functions. All identifiers are synthetic.
func node() (gb300.Node, map[string]int) {
	return gb300.Node{
		PFs: map[string]string{
			"0001:03:00.0": "nic0", "0001:03:00.1": "nic0",
			"0002:03:00.0": "nic1", "0002:03:00.1": "nic1",
		},
		GPUs:       map[string]int{"0008:06:00.0": 0, "0009:06:00.0": 1},
		DataDirect: map[string]string{"nic0": "0009:03:00.0", "nic1": "0008:03:00.0"},
	}, map[string]int{"nic0": 1, "nic1": 0}
}

func TestProblems(t *testing.T) {
	t.Parallel()
	n, table := node()
	good := []Pair{
		{NIC: "0001:03:00.0", DMA: "0009:03:00.0", GPU: "0009:06:00.0"},
		{NIC: "0002:03:00.0", DMA: "0008:03:00.0", GPU: "0008:06:00.0"},
	}
	require.Empty(t, Problems(n, good, table))

	for name, tc := range map[string]struct {
		pairs []Pair
		want  string
	}{
		"pairing along the domain": {[]Pair{
			{NIC: "0001:03:00.0", DMA: "0009:03:00.0", GPU: "0008:06:00.0"},
			{NIC: "0002:03:00.0", DMA: "0008:03:00.0", GPU: "0009:06:00.0"},
		}, "NIC 0001:03:00.0: slot nic0: GPU 0 at 0008:06:00.0, want GPU 1"},
		"wrong Data Direct function": {[]Pair{
			{NIC: "0001:03:00.0", DMA: "0008:03:00.0", GPU: "0009:06:00.0"},
			good[1],
		}, "NIC 0001:03:00.0: Data Direct function 0008:03:00.0, want 0009:03:00.0"},
		"front-end NIC listed": {append(slices.Clone(good), Pair{NIC: "0016:01:00.0", GPU: "0008:06:00.0"}),
			"NIC 0016:01:00.0 (GPU 0008:06:00.0) is not a GB300 scale-out PF"},
		"GPU outside the GB300 GPUs": {[]Pair{
			{NIC: "0001:03:00.0", GPU: "0019:06:00.0"},
			good[1],
		}, "GPU at 0019:06:00.0 is not one of the node's GB300 GPUs"},
		"slot missing":      {good[:1], "no pair for slot nic1"},
		"slot listed twice": {append(slices.Clone(good), Pair{NIC: "0002:03:00.1", GPU: "0008:06:00.0"}), "slot nic1 is listed more than once"},
		"nothing listed":    {nil, "no pair for slot nic0"},
		"unknown NIC address": {append(slices.Clone(good), Pair{NIC: "0003:03:00.0", GPU: "0008:06:00.0"}),
			"NIC 0003:03:00.0 (GPU 0008:06:00.0) is not a GB300 scale-out PF"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Contains(t, strings.Join(Problems(n, tc.pairs, table), "\n"), tc.want)
		})
	}
}

func TestProblemsSlotOutsideTable(t *testing.T) {
	t.Parallel()
	n, _ := node()
	got := strings.Join(Problems(n, []Pair{{NIC: "0001:03:00.0", GPU: "0009:06:00.0"}}, map[string]int{"nic2": 3}), "\n")
	require.Contains(t, got, "slot nic0 has no GPU in the pairing table")
	require.Contains(t, got, "no pair for slot nic2")
}

// numaTopology is `rdma_topo topology -j` (rdma-core v66.0) on a vrnvl72
// node's rendered tree, without the subsystems each entry also lists.
const numaTopology = `[
 {"numa_node": 0, "gpu_bdfs": ["0002:c1:00.0", "0002:81:00.0"],
  "rdma_nic_boards": [{"board_sn": "UNKNOWN", "nics": [
   {"parent_bdf": "0001:02:00.0", "ats": false, "pf_bdfs": ["0001:03:00.0"]},
   {"parent_bdf": "0003:00:00.0", "ats": false, "pf_bdfs": ["0003:01:00.0"]},
   {"parent_bdf": "0004:02:00.0", "ats": false, "pf_bdfs": ["0004:03:00.0"]},
   {"parent_bdf": "0006:00:00.0", "ats": false, "pf_bdfs": ["0006:01:00.0"]}]}]},
 {"numa_node": 1, "gpu_bdfs": ["000a:81:00.0", "000a:e1:00.0"],
  "rdma_nic_boards": [{"board_sn": "UNKNOWN", "nics": [
   {"parent_bdf": "0009:02:00.0", "ats": false, "pf_bdfs": ["0009:03:00.0"]},
   {"parent_bdf": "000b:00:00.0", "ats": false, "pf_bdfs": ["000b:01:00.0"]},
   {"parent_bdf": "000c:02:00.0", "ats": false, "pf_bdfs": ["000c:03:00.0"]},
   {"parent_bdf": "000e:00:00.0", "ats": false, "pf_bdfs": ["000e:01:00.0"]}]}]}
]`

// The two shapes decode into each other's zero values, so each parser must
// refuse the other's by its keys.
func TestParseTopologyRejectsTheNUMAShape(t *testing.T) {
	t.Parallel()
	_, err := ParseTopology([]byte(numaTopology))
	require.ErrorContains(t, err, `entry 0 is not a NIC-GPU pair: it has no "rdma_dma_bdf"`)
}

func TestParseNUMATopologyRejectsThePairsShape(t *testing.T) {
	t.Parallel()
	_, err := ParseNUMATopology([]byte(`[{"rdma_nic_pf_bdf": "0001:03:00.0", "rdma_dma_bdf": "0009:03:00.0",
	  "gpu_bdf": "0009:06:00.0", "numa_node": 0}]`))
	require.ErrorContains(t, err, `entry 0 is not a NUMA-based complex: it has no "gpu_bdfs"`)
}

func TestParseNUMATopology(t *testing.T) {
	t.Parallel()
	complexes, err := ParseNUMATopology([]byte(numaTopology))
	require.NoError(t, err)
	require.Equal(t, NUMAComplex{Node: 1, GPUs: []string{"000a:81:00.0", "000a:e1:00.0"},
		NICs: []string{"0009:03:00.0", "000b:01:00.0", "000c:03:00.0", "000e:01:00.0"}}, complexes[1])

	// rdma_topo lists a node's only NIC function without the board.
	complexes, err = ParseNUMATopology([]byte(`[{"numa_node": 1, "gpu_bdfs": ["0008:06:00.0"],
	  "rdma_nic_ats": false, "rdma_nic_pf_bdf": "0001:03:00.0"}]`))
	require.NoError(t, err)
	require.Equal(t, []NUMAComplex{{Node: 1, GPUs: []string{"0008:06:00.0"}, NICs: []string{"0001:03:00.0"}}}, complexes)

	_, err = ParseNUMATopology([]byte("NUMA Node=0"))
	require.ErrorContains(t, err, "NUMA Node=0", "the output it couldn't parse")
}

// numaComplexes is numaTopology parsed: the vrnvl72 tray's two NUMA nodes,
// each with its GPUs and ConnectX-9 functions.
func numaComplexes(t *testing.T) []NUMAComplex {
	t.Helper()
	complexes, err := ParseNUMATopology([]byte(numaTopology))
	require.NoError(t, err)
	return complexes
}

func TestNUMAProblems(t *testing.T) {
	t.Parallel()
	n := vrnvl72.NewNUMANode(nil)
	require.Empty(t, NUMAProblems(n, numaComplexes(t)))

	for name, tc := range map[string]struct {
		change func(cs []NUMAComplex) []NUMAComplex
		want   string
	}{
		"ConnectX-9 on the wrong NUMA node": {func(cs []NUMAComplex) []NUMAComplex {
			cs[0].NICs = []string{"0001:03:00.0", "0003:01:00.0", "0004:03:00.0"}
			cs[1].NICs = append(cs[1].NICs, "0006:01:00.0")
			return cs
		}, "ConnectX-9 0006:01:00.0 is on NUMA node 1, want 0"},
		"ConnectX-9 missing": {func(cs []NUMAComplex) []NUMAComplex {
			cs[1].NICs = []string{"000b:01:00.0", "000c:03:00.0", "000e:01:00.0"}
			return cs
		}, "ConnectX-9 0009:03:00.0 (NUMA node 1) is not listed"},
		"NIC outside the tray": {func(cs []NUMAComplex) []NUMAComplex {
			cs[0].NICs = append(cs[0].NICs, "0007:01:00.0")
			return cs
		}, "NIC 0007:01:00.0 on NUMA node 0 is not one of the tray's ConnectX-9 functions"},
		"BlueField-4 listed": {func(cs []NUMAComplex) []NUMAComplex {
			cs[1].NICs = append(cs[1].NICs, "000d:41:00.1")
			return cs
		}, "BlueField-4 function 000d:41:00.1 is listed on NUMA node 1; the table expects rdma_topo to leave BlueField-4 out"},
		"GPU on the wrong NUMA node": {func(cs []NUMAComplex) []NUMAComplex {
			cs[0].GPUs = []string{"0002:c1:00.0"}
			cs[1].GPUs = append(cs[1].GPUs, "0002:81:00.0")
			return cs
		}, "GPU 0002:81:00.0 is on NUMA node 1, want 0"},
		"GPU missing": {func(cs []NUMAComplex) []NUMAComplex {
			cs[1].GPUs = []string{"000a:81:00.0"}
			return cs
		}, "GPU 000a:e1:00.0 (NUMA node 1) is not listed"},
		"NIC listed as a GPU": {func(cs []NUMAComplex) []NUMAComplex {
			cs[0].GPUs = append(cs[0].GPUs, "0001:03:00.0")
			return cs
		}, "GPU 0001:03:00.0 on NUMA node 0 is not one of the tray's GPUs"},
		"function listed twice": {func(cs []NUMAComplex) []NUMAComplex {
			cs[1].NICs = append(cs[1].NICs, "000E:01:00.0")
			return cs
		}, "NIC 000e:01:00.0 is listed more than once"},
		"NUMA node listed twice": {func(cs []NUMAComplex) []NUMAComplex {
			return append(cs, NUMAComplex{Node: 1})
		}, "NUMA node 1 is listed more than once"},
		"NUMA node missing": {func(cs []NUMAComplex) []NUMAComplex {
			return cs[:1]
		}, "no complex for NUMA node 1"},
		"nothing listed": {func([]NUMAComplex) []NUMAComplex {
			return nil
		}, "ConnectX-9 0001:03:00.0 (NUMA node 0) is not listed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Contains(t, NUMAProblems(n, tc.change(numaComplexes(t))), tc.want)
		})
	}
}

func TestNUMAProblemsReadTheMovedAddresses(t *testing.T) {
	t.Parallel()
	moved := numaComplexes(t)
	moved[0].NICs[0] = "0010:03:00.0"
	n := vrnvl72.NewNUMANode(map[string]string{"0001": "0010"})
	require.Empty(t, NUMAProblems(n, moved))
	require.Contains(t, NUMAProblems(n, numaComplexes(t)), "NIC 0001:03:00.0 on NUMA node 0 is not one of the tray's ConnectX-9 functions")
}
