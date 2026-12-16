// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package collect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Files whose identifiers are encoded, so scrub decodes them by name before
// it can replace them.
const (
	// LLDPNeighborsFile holds lldpcli's JSON, where a switch's name is a key.
	LLDPNeighborsFile = "lldp-neighbors.json"
	// LLDPFramesFile holds one raw LLDP data unit per port, as tcpdump -xx
	// prints it: every TLV value as hex.
	LLDPFramesFile = "lldp-frames.txt"
	// RDMATopoDumpFile holds `rdma_topo dump`: each PCI function's config
	// space and vital product data, compressed and base64-encoded.
	RDMATopoDumpFile = "rdma-topo-dump.json"
	// PCIVPDFile lists every VPD keyword of each PCI function, one function
	// a line, as name=value fields.
	PCIVPDFile = "pci-vpd.txt"
)

// scriptPin is a script to download and the SHA-256 it must have.
type scriptPin struct{ url, sha256 string }

// rdmaTopoPin is the rdma_topo script the e2e tools image pins (the e2e-tools
// stage of deployments/nvml-mock/Dockerfile), so a capture runs the version
// the e2e checks Mokka against. It is a copy of the pin, not a read of it:
// mokka-capture runs outside the repository, and Go embeds no file from
// outside the package. TestRDMATopoPinMatchesTheImage keeps the two equal.
var rdmaTopoPin = scriptPin{
	url:    "https://raw.githubusercontent.com/linux-rdma/rdma-core/0fa90c60fbc274edb3495f30c1afd02b3f5fd38e/kernel-boot/rdma_topo",
	sha256: "8c008f46d0ba162aee690c9a08ff6101a6f916d61311bb860e57612ccf269d8d",
}

// rdmaTopoMaxSize bounds the download; the script is about 70 KB.
const rdmaTopoMaxSize = 1 << 20

var scriptClient = &http.Client{Timeout: time.Minute}

// rdmaTopoScript returns the pinned rdma_topo, read from -rdma-topo or
// downloaded once per run on this machine, never on the node: the nodes need
// no egress, and the script reaches them on standard input. A copy whose
// checksum differs from the pin is an error, never run.
func (c *collector) rdmaTopoScript() ([]byte, error) {
	if c.rdmaTopo == nil && c.rdmaTopoErr == nil {
		c.rdmaTopo, c.rdmaTopoErr = c.loadRDMATopo()
	}
	return c.rdmaTopo, c.rdmaTopoErr
}

func (c *collector) loadRDMATopo() ([]byte, error) {
	var body []byte
	var err error
	src := c.cfg.rdmaTopo
	if src != "" {
		body, err = os.ReadFile(src)
	} else {
		src = c.rdmaTopoPin.url
		body, err = download(c.ctx, src)
	}
	if err != nil {
		return nil, fmt.Errorf("rdma_topo: %w", err)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != c.rdmaTopoPin.sha256 {
		return nil, fmt.Errorf("rdma_topo from %s has sha256 %s, the pin is %s", src, got, c.rdmaTopoPin.sha256)
	}
	return body, nil
}

func download(ctx context.Context, url string) ([]byte, error) {
	if url == "" {
		return nil, errors.New("no URL to download from")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := scriptClient.Do(req)
	if err != nil {
		return nil, err
	}
	// The body is read in full or abandoned; a failed close changes neither.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, rdmaTopoMaxSize))
}

// rdmaTopoRun runs the script it reads on standard input with python3, the
// pod's or else the node's, with the arguments after it. -I keeps the
// script's environment and the working directory out of Python's path.
const rdmaTopoRun = skipNote + `if command -v python3 >/dev/null 2>&1; then py=python3
elif [ -x /host/usr/bin/python3 ]; then py="chroot /host python3"
else skip "python3 not found in the pod or on the node"
fi
`

// rdmaTopoRuns are the rdma_topo commands a capture records, the dump first:
// it keeps each PCI function's config space and VPD, so topology and check
// can be run again offline with -F. Only commands that read are listed; the
// script's others write ACS settings. check exits non-zero when it finds a
// problem, which is a finding, so its exit status is recorded, not failed on;
// so is topology's, which fails on a platform it doesn't know.
var rdmaTopoRuns = []struct {
	file       string
	args       []string
	statusData bool
}{
	{RDMATopoDumpFile, []string{"dump"}, false},
	{"rdma-topo-topology.txt", []string{"topology"}, true},
	{"rdma-topo-topology.json", []string{"topology", "-j"}, false},
	{"rdma-topo-check.txt", []string{"check"}, true},
}

// captureRDMATopo runs the pinned rdma_topo on the node, or notes for each of
// its files why it didn't. Without a dump it still records what sysfs gives.
func (c *collector) captureRDMATopo() {
	script, err := c.rdmaTopoScript()
	// An interrupted run leaves an earlier run's files alone: the download
	// failed on the cancelled run, which says nothing about the script.
	if c.ctx.Err() != nil {
		return
	}
	dumped := false
	for _, r := range rdmaTopoRuns {
		if err != nil {
			c.captureText(r.file, "", fmt.Errorf("skipped: %w", err))
			continue
		}
		run := rdmaTopoRun + `exec $py -I - "$@"`
		if r.statusData {
			run = rdmaTopoRun + `$py -I - "$@"
s=$?
[ $s = 0 ] || echo "rdma_topo $* exited with status $s"
exit 0`
		}
		argv := append([]string{"sh", "-c", run, "sh"}, r.args...)
		ok := c.capture(r.file, bytes.NewReader(script), c.hostStdin(argv...)...)
		dumped = dumped || (ok && r.file == RDMATopoDumpFile)
	}
	if !dumped {
		c.capturePCISysfs()
	}
}
