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
