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
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The scripts read a node's /sys and /dev, so only a capture shows what they
// print; here each must at least parse.
func TestNICScriptsParse(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"rdma-sysfs": rdmaSysfsScript, "rdma-counters": rdmaCountersScript, "rdma-char-devices": rdmaCharDevicesScript,
		"pci-nic-sysfs": pciNICSysfsScript, "pci-vpd": pciVPDScript, "pci-vpd-keywords": pciVPDKeywordsScript, "sys-module-rdma": sysModuleRDMAScript,
		"net-ecn-qos": netECNQoSScript, "net-ethtool": netEthtoolScript, "net-ethtool-m": netEthtoolModuleScript,
		"devlink-eswitch": devlinkEswitchScript, "fw-mlxconfig": fwMLXConfigScript, "fw-flint": fwFlintScript,
		"cable-mlxlink": cableMLXLinkScript, "lldp-neighbors": lldpNeighborsScript, "lldp-frames": lldpFramesScript,
		"host-verbs-stack": hostVerbsScript, "kernel-log": kernelLogScript, "rdma-topo": rdmaTopoRun,
	} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s: %s", name, out)
	}
}

// vpdBytes builds vital product data: the product name, one read-only keyword
// section ending in a checksum, and the end tag.
func vpdBytes(name string, fields [][2]string) []byte {
	b := []byte{0x82, byte(len(name)), 0}
	b = append(b, name...)
	var ro []byte
	for _, f := range append(fields, [2]string{"RV", "\x00"}) {
		ro = append(ro, f[0][0], f[0][1], byte(len(f[1])))
		ro = append(ro, f[1]...)
	}
	b = append(b, 0x90, byte(len(ro)), byte(len(ro)>>8))
	return append(append(b, ro...), 0x78)
}

var testVPD = vpdBytes("ConnectX-8 C8280Z  ", [][2]string{
	{"PN", "900-9X86E-00CX-ST0"}, {"EC", "A6"}, {"SN", "MT0000X00001"},
	{"V3", "0123456789abcdef0123456789abcdef"}, {"VA", "MLX:MN=MLNX"}, {"ZZ", "x"},
})

// runVPDAwk feeds vpd to vpdAwk as od -An -tu1 prints it.
func runVPDAwk(t *testing.T, vpd []byte, args ...string) string {
	t.Helper()
	var od strings.Builder
	for i, v := range vpd {
		if i%16 == 0 && i > 0 {
			od.WriteString("\n")
		}
		fmt.Fprintf(&od, " %3d", v)
	}
	cmd := exec.Command("awk", append(args, vpdAwk)...)
	cmd.Stdin = strings.NewReader(od.String() + "\n")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func TestVPDIsPrintedAsLSPCIPrintsIt(t *testing.T) {
	t.Parallel()
	require.Equal(t, `Product Name: ConnectX-8 C8280Z
[PN] Part number: 900-9X86E-00CX-ST0
[EC] Engineering changes: A6
[SN] Serial number: MT0000X00001
[V3] Vendor specific: 0123456789abcdef0123456789abcdef
[VA] Vendor specific: MLX:MN=MLNX
[ZZ] Unknown: x
`, runVPDAwk(t, testVPD))
}

// pci-vpd.txt keeps every keyword of a function on one line.
func TestVPDKeywordsArePrintedOnOneLine(t *testing.T) {
	t.Parallel()
	require.Equal(t, "name=ConnectX-8 C8280Z | PN=900-9X86E-00CX-ST0 | EC=A6 | SN=MT0000X00001 | "+
		"V3=0123456789abcdef0123456789abcdef | VA=MLX:MN=MLNX | ZZ=x\n", runVPDAwk(t, testVPD, "-v", "oneline=1"))
	require.Equal(t, "\n", runVPDAwk(t, []byte{0xff, 0xff, 0xff, 0xff}, "-v", "oneline=1"), "a VPD that isn't one prints no field")
}

// The Data Direct and QUERY_VUID lines come at NIC probe, early in the log; the
// lines after them past the limit must not push them out.
func TestKernelLogKeepsDataDirectLinesPastTheLimit(t *testing.T) {
	t.Parallel()
	var in, want strings.Builder
	for i := 1; i <= 400; i++ {
		line := fmt.Sprintf("[%d.0] mlx5_core 0000:03:00.0: link event %d", i, i)
		switch i {
		case 5:
			line = "[5.0] mlx5_core 0000:03:00.0: QUERY_VUID failed, status bad parameter(0x3)"
		case 7:
			line = "[7.0] mlx5_core 0000:03:00.0: Data Direct is not supported"
		}
		in.WriteString(line + "\n")
		if i == 5 || i == 7 || i > 100 {
			want.WriteString(line + "\n")
		}
	}
	cmd := exec.Command("awk", kernelLogAwk)
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, want.String(), string(out))
}

// fakeLLDPD adds an lldpd process to a fake /proc: its name, the control
// socket its network namespace lists, and its root, where the socket is
// bound.
func fakeLLDPD(t *testing.T, proc, pid, root, socket string) {
	t.Helper()
	dir := filepath.Join(proc, pid)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "net"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte("lldpd\n"), 0o600))
	unix := "Num       RefCount Protocol Flags    Type St Inode Path\n" +
		"0000000000000000: 00000002 00000000 00010000 0001 01 4242 " + socket + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "net", "unix"), []byte(unix), 0o600))
	require.NoError(t, os.Symlink(root, filepath.Join(dir, "root")))
	path := filepath.Join(root, socket)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
}

// runLLDPNeighbors runs lldpNeighborsScript against a fake /proc and node
// root, with no lldpcli or lldpctl on its path, and returns its standard
// error, which names the socket it chose.
func runLLDPNeighbors(t *testing.T, proc, node string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	for _, tool := range []string{"sh", "awk", "sort", "stat"} {
		path, err := exec.LookPath(tool)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(path, filepath.Join(bin, tool)))
	}
	script := strings.NewReplacer("/proc/[0-9]*", proc+"/[0-9]*", "/host", node).Replace(lldpNeighborsScript)
	cmd := exec.Command(filepath.Join(bin, "sh"))
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = []string{"PATH=" + bin}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	require.Error(t, cmd.Run(), "without a client the script skips")
	return stderr.String()
}

// A container's lldpd in a network namespace of its own lists its own
// neighbours, so the daemon in the node's root is read when there is one,
// wherever it comes in /proc; another daemon only when there is none.
func TestLLDPNeighborsPreferTheDaemonInTheNodesRoot(t *testing.T) {
	t.Parallel()
	if exec.Command("stat", "-L", "-c", "%d:%i", "/").Run() != nil {
		t.Skip("needs GNU stat, as on the node")
	}
	// A socket's path is capped at 104 bytes on Darwin, which t.TempDir's
	// name, made from the test's, would pass.
	dir, err := os.MkdirTemp("", "lldp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	node, container := filepath.Join(dir, "n"), filepath.Join(dir, "c")
	proc := filepath.Join(dir, "proc")
	fakeLLDPD(t, proc, "100", container, "/run/c/lldpd.socket")
	require.Contains(t, runLLDPNeighbors(t, proc, node), "lldpd listens on /run/c/lldpd.socket,",
		"with no daemon in the node's root, another is read")

	fakeLLDPD(t, proc, "200", node, "/run/lldpd/lldpd.socket")
	require.Contains(t, runLLDPNeighbors(t, proc, node), "lldpd listens on /run/lldpd/lldpd.socket,")
}
