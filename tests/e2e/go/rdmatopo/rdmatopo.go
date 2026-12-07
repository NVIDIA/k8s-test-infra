// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package rdmatopo runs rdma-core's rdma_topo against a node's rendered PCI
// tree and checks the NIC-to-GPU pairs it lists against the GB300 pairing
// table. It has no build tag, so its unit tests run with `go test ./...`.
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

// ParseTopology parses the output of `rdma_topo topology -j`.
func ParseTopology(out []byte) ([]Pair, error) {
	var pairs []Pair
	if err := json.Unmarshal(out, &pairs); err != nil {
		return nil, fmt.Errorf("parse rdma_topo topology -j: %w: %s", err, excerpt(out))
	}
	return pairs, nil
}

// Topology runs `python3 -I script topology -j` on the PCI tree whose
// bus/pci/devices directory is devices, and parses what it lists.
func Topology(ctx context.Context, script, devices string) ([]Pair, error) {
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
	return ParseTopology(out)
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
