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
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/NVIDIA/k8s-test-infra/internal/capture/cmdline"
)

// The capture runs the rdma_topo the e2e runs: the pin is a copy of the lock.
func TestRDMATopoPinMatchesTheImage(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deployments", "nvml-mock", "Dockerfile"))
	require.NoError(t, err)
	arg := func(name string) string {
		m := regexp.MustCompile(`(?m)^ARG ` + name + `=(\S+)$`).FindStringSubmatch(string(raw))
		require.NotNil(t, m, "ARG %s in the Dockerfile", name)
		return m[1]
	}
	require.Equal(t, "https://raw.githubusercontent.com/linux-rdma/rdma-core/"+arg("RDMA_TOPO_COMMIT")+"/kernel-boot/rdma_topo",
		rdmaTopoPin.url)
	require.Equal(t, arg("RDMA_TOPO_SHA256"), rdmaTopoPin.sha256)
}

const fakeRDMATopo = "#!/usr/bin/env python3\nprint('rdma_topo')\n"

func pinOf(url, script string) scriptPin {
	sum := sha256.Sum256([]byte(script))
	return scriptPin{url: url, sha256: hex.EncodeToString(sum[:])}
}

func runWithPin(kubectl string, pin scriptPin, args ...string) int {
	root := &cli.Command{Name: "mokka-capture", Commands: []*cli.Command{newCommand(kubectl, pin)}}
	return cmdline.Run(context.Background(), root, append([]string{"collect"}, args...), io.Discard, io.Discard)
}

// The script is downloaded on this machine once per run and reaches the node
// on standard input, so the node needs no egress.
func TestRDMATopoRunsThePinnedScriptOnTheNode(t *testing.T) {
	dir, log, kubectl := setup(t, "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, fakeRDMATopo)
	}))
	defer srv.Close()
	out := filepath.Join(dir, "capture")
	require.Equal(t, 0, runWithPin(kubectl, pinOf(srv.URL, fakeRDMATopo),
		"-out", out, "-exec-in", "ns/driver-daemonset", "network", "node-a", "node-b"))

	require.Equal(t, int32(1), requests.Load(), "one download serves every node")
	got := calls(t, log)
	for _, args := range []string{"dump", "topology", "topology -j", "check"} {
		require.Equal(t, 2, strings.Count(got, " sh "+args+"\n"), "rdma_topo %s runs once per node", args)
	}
	stdin, err := os.ReadFile(log + ".stdin")
	require.NoError(t, err)
	require.Equal(t, fakeRDMATopo, string(stdin))
	for _, f := range []string{RDMATopoDumpFile, "rdma-topo-topology.txt", "rdma-topo-topology.json", "rdma-topo-check.txt"} {
		require.FileExists(t, filepath.Join(out, "node-a", f))
	}
	errs, err := os.ReadFile(filepath.Join(out, "node-a", "errors.log"))
	if err == nil {
		require.NotContains(t, string(errs), "rdma-topo")
	}
	require.NoFileExists(t, filepath.Join(out, "node-a", PCISysfsDumpFile), "the dump has what sysfs gives")
}

// A copy whose checksum differs from the pin is never run; each file gets a
// note saying why.
func TestRDMATopoWithAnotherChecksumIsNotRun(t *testing.T) {
	dir, log, kubectl := setup(t, "")
	local := filepath.Join(dir, "rdma_topo")
	require.NoError(t, os.WriteFile(local, []byte(fakeRDMATopo+"# changed\n"), 0o600))
	out := filepath.Join(dir, "capture")
	require.Equal(t, 0, runWithPin(kubectl, pinOf("", fakeRDMATopo),
		"-out", out, "-rdma-topo", local, "-exec-in", "ns/driver-daemonset", "network", "node-a"))

	require.NotContains(t, calls(t, log), "-I -")
	errs, err := os.ReadFile(filepath.Join(out, "node-a", "errors.log"))
	require.NoError(t, err)
	require.Contains(t, string(errs), "skipped: rdma_topo from "+local+" has sha256 ")
	require.Contains(t, string(errs), ", the pin is "+pinOf("", fakeRDMATopo).sha256+"\nFAILED: "+RDMATopoDumpFile+"\n")
	require.Contains(t, string(errs), "FAILED: rdma-topo-check.txt\n")

	// Without a dump, what sysfs gives is still recorded.
	stdin, err := os.ReadFile(log + ".stdin")
	require.NoError(t, err)
	require.Equal(t, pciSysfsScript, string(stdin), "the sysfs listing runs last")
	dump, err := os.ReadFile(filepath.Join(out, "node-a", PCISysfsDumpFile))
	require.NoError(t, err)
	require.Equal(t, "[]", string(dump), "the fake node lists no function")
	require.NotContains(t, string(errs), "FAILED: "+PCISysfsDumpFile)
}

// partialListingKubectl answers the sysfs listing with the start of one, then
// fails, as a pod killed halfway does, and passes every other call to $REAL.
const partialListingKubectl = `#!/bin/sh
case " $* " in *" sh -s "*)
  in=$(cat)
  case "$in" in *"realpath="*)
    printf '%s' "$PARTIAL"
    echo "command terminated with exit code 137" >&2
    exit 1;;
  esac
  printf '%s' "$in" | exec "$REAL" "$@";;
esac
exec "$REAL" "$@"
`

// A listing cut short holds raw VPD and config space as hex, which scrub
// can't decode, so the file is emptied and marked failed.
func TestPartialSysfsListingIsNotKept(t *testing.T) {
	dir, _, plain := setup(t, "")
	kubectl := filepath.Join(dir, "kubectl-partial")
	require.NoError(t, os.WriteFile(kubectl, []byte(partialListingKubectl), 0o755)) //nolint:gosec // an executable test double
	t.Setenv("REAL", plain)
	// Invented bytes: a product name and a serial number keyword.
	t.Setenv("PARTIAL", "== 0006:01:00.0\nrealpath=/sys/devices/pci0006:00/0006:00:00.0/0006:01:00.0\n"+
		"config=b3152310\nvpd=820300414243900800534e055a5a303031\n")
	out := filepath.Join(dir, "capture")
	require.Equal(t, 0, runCLI(kubectl, "-out", out, "-exec-in", "ns/driver-daemonset", "network", "node-a"))

	dump, err := os.ReadFile(filepath.Join(out, "node-a", PCISysfsDumpFile))
	require.NoError(t, err)
	require.Empty(t, string(dump))
	errs, err := os.ReadFile(filepath.Join(out, "node-a", "errors.log"))
	require.NoError(t, err)
	require.Contains(t, string(errs), "FAILED: "+PCISysfsDumpFile+"\n")
}

// A run interrupted before the listing leaves an earlier run's dump in the
// same directory as it was.
func TestInterruptedRunKeepsAnEarlierSysfsDump(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, PCISysfsDumpFile)
	require.NoError(t, os.WriteFile(path, []byte("[]"), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &collector{ctx: ctx, stderr: io.Discard, kubectl: "kubectl", dir: dir}
	c.capturePCISysfs()
	dump, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "[]", string(dump))
}

// A run interrupted before rdma_topo, such as during the LLDP frame wait,
// leaves an earlier run's rdma_topo files as they were: the download fails
// on the cancelled run, which is no reason to empty them.
func TestInterruptedRunKeepsEarlierRDMATopoFiles(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, fakeRDMATopo)
	}))
	defer srv.Close()
	dir := t.TempDir()
	for _, r := range rdmaTopoRuns {
		require.NoError(t, os.WriteFile(filepath.Join(dir, r.file), []byte("earlier"), 0o600))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &collector{ctx: ctx, stderr: io.Discard, kubectl: "kubectl", dir: dir, rdmaTopoPin: pinOf(srv.URL, fakeRDMATopo)}
	c.captureRDMATopo()
	for _, r := range rdmaTopoRuns {
		got, err := os.ReadFile(filepath.Join(dir, r.file))
		require.NoError(t, err)
		require.Equal(t, "earlier", string(got), r.file)
	}
	require.NoFileExists(t, filepath.Join(dir, "errors.log"), "an interrupt is no failure")
}

// -rdma-topo runs a local copy, for a machine that can't download it.
func TestRDMATopoRunsALocalCopyWithThePinnedChecksum(t *testing.T) {
	dir, log, kubectl := setup(t, "")
	local := filepath.Join(dir, "rdma_topo")
	require.NoError(t, os.WriteFile(local, []byte(fakeRDMATopo), 0o600))
	out := filepath.Join(dir, "capture")
	require.Equal(t, 0, runWithPin(kubectl, pinOf("", fakeRDMATopo),
		"-out", out, "-rdma-topo", local, "-exec-in", "ns/driver-daemonset", "network", "node-a"))
	require.Contains(t, calls(t, log), "sh check\n")
	stdin, err := os.ReadFile(log + ".stdin")
	require.NoError(t, err)
	require.Equal(t, fakeRDMATopo, string(stdin))
}

// sysfsListing is pciSysfsScript's output for a NIC function with VPD, a
// GPU without an IOMMU group, and a performance counter rdma_topo leaves out.
const sysfsListing = `== 0008:06:00.0
realpath=/sys/devices/pci0008:00/0008:00:00.0/0008:06:00.0
modalias=pci:v000010DEd00002941sv000010DEsd00002046bc03sc02i00
numa_node=1
subsystem.drm=renderD128 card1 
config=de104129
== 0006:01:00.0
realpath=/sys/devices/pci0006:00/0006:00:00.0/0006:01:00.0
iommu_group=12
modalias=pci:v000015B3d00001023sv000015B3sd00000027bc02sc00i00
numa_node=0
subsystem.infiniband=mlx5_0 
subsystem.net=enP6p1s0f0np0 
config=b3152310
vpd=8203004142437800
== 0000:00:01.0
realpath=/sys/devices/pci0000:00/0000:00:01.0
modalias=pci:v00001234d00005678sv00000000sd00000000bc11sc01i00
config=34127856
`

// The listing becomes rdma_topo's dump: functions sorted by bus ID, fields in
// its order, config space and VPD compressed and encoded, a missing link null.
func TestSysfsListingBecomesAnRDMATopoDump(t *testing.T) {
	t.Parallel()
	out, err := sysfsDump([]byte(sysfsListing))
	require.NoError(t, err)
	var devices []map[string]any
	require.NoError(t, json.Unmarshal(out, &devices))
	require.Len(t, devices, 2, "the performance counter is left out")

	decode := func(v any) string {
		z, err := base64.StdEncoding.DecodeString(v.(string))
		require.NoError(t, err)
		zr, err := zlib.NewReader(bytes.NewReader(z))
		require.NoError(t, err)
		b, err := io.ReadAll(zr)
		require.NoError(t, err)
		return hex.EncodeToString(b)
	}
	nic, gpu := devices[0], devices[1]
	require.Equal(t, "/sys/devices/pci0006:00/0006:00:00.0/0006:01:00.0", nic["realpath"])
	require.Equal(t, "b3152310", decode(nic["config"]))
	require.Equal(t, "8203004142437800", decode(nic["vpd"]))
	require.InDelta(t, 12, nic["iommu_group"], 0)
	require.Equal(t, map[string]any{"infiniband": []any{"mlx5_0"}, "net": []any{"enP6p1s0f0np0"}}, nic["subsystems"])
	require.Nil(t, gpu["iommu_group"])
	require.NotContains(t, gpu, "vpd")
	require.Equal(t, map[string]any{"drm": []any{"card1", "renderD128"}}, gpu["subsystems"])
	require.True(t, strings.HasPrefix(string(out), "[\n    {\n        \"realpath\": "), "indented as rdma_topo writes it")

	_, err = sysfsDump([]byte("== 0006:01:00.0\nrealpath=/sys/devices/x\n"))
	require.ErrorContains(t, err, "no realpath, config or modalias")
}
