// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package rdmatopo runs rdma-core's rdma_topo against a node's rendered PCI
// tree and checks what it lists: on GB300, the NIC-to-GPU pairs against the
// GB300 pairing table; on vrnvl72, the NUMA groups against the vrnvl72 one.
// It has no build tag, so its unit tests run with `go test ./...`.
package rdmatopo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/gb300"
	"github.com/NVIDIA/k8s-test-infra/tests/e2e/go/vrnvl72"
)

// Lock is tests/e2e/rdma-topo.lock.json: the rdma-core commit whose rdma_topo
// script the e2e runs, and the script's checksum.
type Lock struct {
	Repo    string `json:"repo"`
	Release string `json:"release"`
	Commit  string `json:"commit"`
	Script  struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	} `json:"script"`

	// backoff is the wait before a download's second attempt, which grows
	// with each attempt; zero means fetchBackoff. Tests set it short.
	backoff time.Duration
}

var (
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// LoadLock reads and checks the lock at path.
func LoadLock(path string) (Lock, error) {
	var l Lock
	data, err := os.ReadFile(path)
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("parse %s: %w", path, err)
	}
	switch {
	case !commitRE.MatchString(l.Commit):
		return l, fmt.Errorf("%s: commit %q is not a full commit hash", path, l.Commit)
	case !sha256RE.MatchString(l.Script.SHA256):
		return l, fmt.Errorf("%s: script sha256 %q is not a SHA-256 digest", path, l.Script.SHA256)
	case !strings.Contains(l.Script.URL, l.Commit):
		return l, fmt.Errorf("%s: script url %q is not at commit %s", path, l.Script.URL, l.Commit)
	}
	return l, nil
}

// Fetch returns the pinned script from dir, downloading it there first when
// dir holds no copy with the pinned checksum. The copy is named for that
// checksum, so a bumped lock never reuses an older script, and a run with a
// cached copy needs no network.
func (l Lock) Fetch(ctx context.Context, dir string) (string, error) {
	path := filepath.Join(dir, "rdma_topo-"+l.Script.SHA256[:12])
	if body, err := os.ReadFile(path); err == nil && l.checksum(body) == l.Script.SHA256 {
		return path, nil
	}
	body, err := l.download(ctx)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(path+".part", body, 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(path+".part", path)
}

// fetchAttempts and fetchBackoff bound the download: GitHub's raw host
// sometimes answers 5xx or stalls for a while, and a run shouldn't fail on
// one such answer or hang until the suite's timeout on one stall.
const fetchAttempts = 4

const fetchBackoff = time.Second

var fetchClient = &http.Client{Timeout: time.Minute}

func (l Lock) download(ctx context.Context) ([]byte, error) {
	var last error
	for attempt := 1; attempt <= fetchAttempts; attempt++ {
		body, err := l.get(ctx)
		if err == nil {
			if got := l.checksum(body); got != l.Script.SHA256 {
				// Not transient: another attempt would fetch the same bytes.
				return nil, fmt.Errorf("rdma_topo from %s has sha256 %s, the lock pins %s", l.Script.URL, got, l.Script.SHA256)
			}
			return body, nil
		}
		last = err
		if attempt == fetchAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * l.backoffStep()):
		}
	}
	return nil, fmt.Errorf("download rdma_topo after %d attempts: %w", fetchAttempts, last)
}

func (l Lock) backoffStep() time.Duration {
	if l.backoff > 0 {
		return l.backoff
	}
	return fetchBackoff
}

func (l Lock) get(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.Script.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		return nil, err
	}
	// The body is read in full or abandoned; a failed close changes neither.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", l.Script.URL, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func (l Lock) checksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Pair is one NIC-GPU pair `rdma_topo topology -j` lists: a ConnectX NIC's
// first function, the Data Direct DMA function paired with it, and the GPU
// under the same PCIe switch as that DMA function.
type Pair struct {
	NIC string `json:"rdma_nic_pf_bdf"`
	DMA string `json:"rdma_dma_bdf"`
	GPU string `json:"gpu_bdf"`
}

// ParseTopology parses the output of `rdma_topo topology -j` on a tree with
// Data Direct functions, where it lists NIC-GPU pairs. It rejects the NUMA
// shape, which would otherwise decode into empty pairs.
func ParseTopology(out []byte) ([]Pair, error) {
	if err := checkShape(out, "NIC-GPU pair", []string{"rdma_dma_bdf", "gpu_bdf"}, []string{"gpu_bdfs"}); err != nil {
		return nil, err
	}
	var pairs []Pair
	if err := json.Unmarshal(out, &pairs); err != nil {
		return nil, fmt.Errorf("parse rdma_topo topology -j: %w: %s", err, excerpt(out))
	}
	return pairs, nil
}

// NUMAComplex is one NUMA node as `rdma_topo topology -j` lists it on a tree
// whose GPUs sit directly on root ports and that has no Data Direct function:
// the GPUs and ConnectX functions on that node.
type NUMAComplex struct {
	Node int
	GPUs []string
	// NICs are the physical functions of the ConnectX NICs on the node.
	NICs []string
}

// ParseNUMATopology parses the output of `rdma_topo topology -j` on a tree it
// reads as NUMA-based. It rejects the pairs shape: decoded as complexes, each
// pair would become a complex with no GPU and one NIC function, on that NIC's
// own NUMA node.
func ParseNUMATopology(out []byte) ([]NUMAComplex, error) {
	if err := checkShape(out, "NUMA-based complex", []string{"numa_node", "gpu_bdfs"},
		[]string{"rdma_dma_bdf", "gpu_bdf"}); err != nil {
		return nil, err
	}
	var entries []struct {
		Node int      `json:"numa_node"`
		GPUs []string `json:"gpu_bdfs"`
		// rdma_topo lists a node's only NIC function on its own and several
		// by board and NIC.
		NIC    string `json:"rdma_nic_pf_bdf"`
		Boards []struct {
			NICs []struct {
				PFs []string `json:"pf_bdfs"`
			} `json:"nics"`
		} `json:"rdma_nic_boards"`
	}
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("parse rdma_topo topology -j: %w: %s", err, excerpt(out))
	}
	complexes := make([]NUMAComplex, 0, len(entries))
	for _, e := range entries {
		c := NUMAComplex{Node: e.Node, GPUs: e.GPUs}
		if e.NIC != "" {
			c.NICs = append(c.NICs, e.NIC)
		}
		for _, b := range e.Boards {
			for _, n := range b.NICs {
				c.NICs = append(c.NICs, n.PFs...)
			}
		}
		complexes = append(complexes, c)
	}
	return complexes, nil
}

// checkShape fails unless every entry of out has each key in need and none in
// deny. rdma_topo prints one shape per tree, and encoding/json leaves the keys
// an entry lacks at their zero values, so without this check one shape decodes
// as the other without an error.
func checkShape(out []byte, what string, need, deny []string) error {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(out, &entries); err != nil {
		return fmt.Errorf("parse rdma_topo topology -j: %w: %s", err, excerpt(out))
	}
	for i, e := range entries {
		for _, k := range need {
			if _, ok := e[k]; !ok {
				return fmt.Errorf("rdma_topo topology -j entry %d is not a %s: it has no %q: %s", i, what, k, excerpt(out))
			}
		}
		for _, k := range deny {
			if _, ok := e[k]; ok {
				return fmt.Errorf("rdma_topo topology -j entry %d is not a %s: it has %q: %s", i, what, k, excerpt(out))
			}
		}
	}
	return nil
}

// Topology runs `python3 -I script topology -j` on the PCI tree whose
// bus/pci/devices directory is devices, and parses the pairs it lists.
func Topology(ctx context.Context, script, devices string) ([]Pair, error) {
	out, err := topology(ctx, script, devices)
	if err != nil {
		return nil, err
	}
	return ParseTopology(out)
}

// NUMATopology runs `python3 -I script topology -j` on the PCI tree whose
// bus/pci/devices directory is devices, and parses the NUMA complexes it
// lists.
func NUMATopology(ctx context.Context, script, devices string) ([]NUMAComplex, error) {
	out, err := topology(ctx, script, devices)
	if err != nil {
		return nil, err
	}
	return ParseNUMATopology(out)
}

func topology(ctx context.Context, script, devices string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "python3", "-I", script, "topology", "-j")
	// rdma_topo reads RDMA_TOPO_DEVDIR in place of /sys/bus/pci/devices/ and
	// joins names onto it, so it needs the trailing slash.
	cmd.Env = append(os.Environ(), "RDMA_TOPO_DEVDIR="+strings.TrimSuffix(devices, "/")+"/")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// rdma_topo prints its own errors, such as a device without a sysfs
		// key it needs, to stdout.
		return nil, fmt.Errorf("rdma_topo topology on %s: %w: %s", devices, err,
			excerpt([]byte(stderr.String()+"\n"+string(out))))
	}
	return out, nil
}

// excerpt is out trimmed, and cut short enough to read in a failure message.
func excerpt(out []byte) string {
	const limit = 2000
	s := strings.TrimSpace(string(out))
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return s
}

// Problems lists every way pairs differ from what the node's NICs should give:
// one pair per slot in table, from that slot's NIC through its Data Direct
// function to the GPU table gives it, and no pair from any other NIC. A NIC's
// slot comes from the GB300 PF table at the address the node renders, as
// rdma_topo reads only the PCI tree, and never from Mokka's NIC declaration.
func Problems(n gb300.Node, pairs []Pair, table map[string]int) []string {
	var out []string
	seen := map[string]bool{}
	for _, pair := range pairs {
		nic := gb300.NormalizeBusID(pair.NIC)
		slot, ok := n.PFs[nic]
		if !ok {
			out = append(out, fmt.Sprintf("NIC %s (GPU %s) is not a GB300 scale-out PF", nic, pair.GPU))
			continue
		}
		if seen[slot] {
			out = append(out, fmt.Sprintf("slot %s is listed more than once", slot))
		}
		seen[slot] = true
		if dma := gb300.NormalizeBusID(pair.DMA); dma != n.DataDirect[slot] {
			out = append(out, fmt.Sprintf("NIC %s: Data Direct function %s, want %s", nic, dma, n.DataDirect[slot]))
		}
		if p := gpuProblem(n, nic, slot, pair.GPU, table); p != "" {
			out = append(out, p)
		}
	}
	for _, slot := range slices.Sorted(maps.Keys(table)) {
		if !seen[slot] {
			out = append(out, "no pair for slot "+slot)
		}
	}
	return out
}

// gpuProblem says how gpu differs from the GPU table pairs slot with, if it
// does, judging the GPU by the index the GB300 table gives its address.
func gpuProblem(n gb300.Node, nic, slot, gpu string, table map[string]int) string {
	index, paired := table[slot]
	if !paired {
		return fmt.Sprintf("NIC %s: slot %s has no GPU in the pairing table", nic, slot)
	}
	if p := n.GPUProblem(slot, gpu, index); p != "" {
		return "NIC " + nic + ": " + p
	}
	return ""
}

// NUMAProblems lists every way complexes differ from the NUMA groups n gives
// a vrnvl72 node: one complex per NUMA node, holding the GPUs and ConnectX-9
// functions on that node and nothing else. rdma_topo groups only ConnectX NIC
// functions, and v66.0 doesn't classify the BlueField-4 (15b3:a2df), so a
// BlueField-4 function in a complex is a problem too: a release that counts it
// as a ConnectX NIC fails here. Each address is placed by the vrnvl72 table at the address the
// node renders, as rdma_topo reads only the PCI tree, and never by Mokka's
// NIC declaration.
func NUMAProblems(n vrnvl72.NUMANode, complexes []NUMAComplex) []string {
	want := numaPlaces(n)
	var out []string
	listed, nodes := map[string]bool{}, map[int]bool{}
	for _, c := range complexes {
		if nodes[c.Node] {
			out = append(out, fmt.Sprintf("NUMA node %d is listed more than once", c.Node))
		}
		nodes[c.Node] = true
		for _, gpu := range c.GPUs {
			out = appendListing(out, want, listed, numaPlace{kindGPU, c.Node}, gpu)
		}
		for _, nic := range c.NICs {
			out = appendListing(out, want, listed, numaPlace{kindNIC, c.Node}, nic)
		}
	}
	return append(out, numaMissing(n, want, listed, nodes)...)
}

// numaPlace is a function's kind and NUMA node: as the vrnvl72 table gives
// them, or as rdma_topo lists the function, where the kind is kindGPU or
// kindNIC.
type numaPlace struct {
	kind string
	node int
}

// The kinds of function NUMAProblems names.
const (
	kindGPU        = "GPU"
	kindNIC        = "NIC"
	kindConnectX9  = "ConnectX-9"
	kindBlueField4 = "BlueField-4"
)

// numaPlaces is where n puts each of its functions, by address.
func numaPlaces(n vrnvl72.NUMANode) map[string]numaPlace {
	want := map[string]numaPlace{}
	for node, g := range n.Groups {
		for _, addr := range g.GPUs {
			want[addr] = numaPlace{kindGPU, node}
		}
		for _, addr := range g.ConnectX9 {
			want[addr] = numaPlace{kindConnectX9, node}
		}
		for _, addr := range g.BlueField4 {
			want[addr] = numaPlace{kindBlueField4, node}
		}
	}
	return want
}

// appendListing checks one function that rdma_topo lists: raw is its address
// as rdma_topo prints it, and got is its kind and NUMA node. It records the
// address in listed, and appends a problem to out if the function was already
// listed or is not where want places it.
func appendListing(out []string, want map[string]numaPlace, listed map[string]bool, got numaPlace, raw string) []string {
	addr := gb300.NormalizeBusID(raw)
	if listed[addr] {
		return append(out, fmt.Sprintf("%s %s is listed more than once", got.kind, addr))
	}
	listed[addr] = true
	if p := listingProblem(addr, got, want[addr]); p != "" {
		return append(out, p)
	}
	return out
}

// listingProblem says how the function at addr, which rdma_topo lists as got,
// differs from w, where the table places it, if it does. A function the table
// doesn't hold has a zero w, whose kind matches neither listing.
func listingProblem(addr string, got, w numaPlace) string {
	switch {
	case got.kind == kindNIC && w.kind == kindBlueField4:
		return fmt.Sprintf("BlueField-4 function %s is listed on NUMA node %d; the table expects rdma_topo "+
			"to leave BlueField-4 out", addr, got.node)
	case got.kind == kindGPU && w.kind != kindGPU:
		return fmt.Sprintf("GPU %s on NUMA node %d is not one of the tray's GPUs", addr, got.node)
	case got.kind == kindNIC && w.kind != kindConnectX9:
		return fmt.Sprintf("NIC %s on NUMA node %d is not one of the tray's ConnectX-9 functions", addr, got.node)
	case w.node != got.node:
		return fmt.Sprintf("%s %s is on NUMA node %d, want %d", w.kind, addr, got.node, w.node)
	}
	return ""
}

// numaMissing lists each NUMA node of n that no complex lists, and each GPU
// and ConnectX-9 function in want that no complex lists.
func numaMissing(n vrnvl72.NUMANode, want map[string]numaPlace, listed map[string]bool, nodes map[int]bool) []string {
	var out []string
	for _, node := range slices.Sorted(maps.Keys(n.Groups)) {
		if !nodes[node] {
			out = append(out, fmt.Sprintf("no complex for NUMA node %d", node))
		}
	}
	for _, addr := range slices.Sorted(maps.Keys(want)) {
		if w := want[addr]; w.kind != kindBlueField4 && !listed[addr] {
			out = append(out, fmt.Sprintf("%s %s (NUMA node %d) is not listed", w.kind, addr, w.node))
		}
	}
	return out
}
