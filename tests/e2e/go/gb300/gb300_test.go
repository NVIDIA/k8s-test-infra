// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package gb300

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// captureDir is the GB300 Ethernet tray capture the tables come from.
var captureDir = filepath.Join("..", "..", "..", "hardware-captures", "gb300-roce", "node-a")

func TestPairsMatchTheCapture(t *testing.T) {
	t.Parallel()
	want := map[string]struct{ nic, gpu string }{
		"nic0": {"0000:03:00.0", "0009:06:00.0"},
		"nic1": {"0002:03:00.0", "0008:06:00.0"},
		"nic2": {"0010:03:00.0", "0019:06:00.0"},
		"nic3": {"0012:03:00.0", "0018:06:00.0"},
	}
	require.Len(t, Pairs, len(want))
	for slot, w := range want {
		require.Equal(t, GPUs[w.gpu], Pairs[slot], "slot %s: the table's GPU index", slot)
		require.Equal(t, slot, PFs[w.nic], "slot %s: its first PF", slot)
	}

	class, gpus := captureFunctions(t, filepath.Join(captureDir, "pci-all-functions.txt"))
	byBusOrder := map[string]int{}
	for i, addr := range gpus {
		byBusOrder[addr] = i
	}
	require.Equal(t, byBusOrder, GPUs, "GPU indices are the capture's bus order")

	v3 := captureV3(t, filepath.Join(captureDir, "pci-vpd-fields.txt"))
	for slot, w := range want {
		require.Equal(t, []string{w.gpu}, dataDirectGPUs(w.nic, class, gpus, v3), "slot %s: NIC %s pairs with", slot, w.nic)
	}
}

func TestPFsMatchTheCapture(t *testing.T) {
	t.Parallel()
	class, _ := captureFunctions(t, filepath.Join(captureDir, "pci-all-functions.txt"))
	const connectX8 = "0x15b3/0x1023/0x020000"
	var pfs []string
	for addr, c := range class {
		if c == connectX8 {
			pfs = append(pfs, addr)
		}
	}
	require.ElementsMatch(t, pfs, slices.Collect(maps.Keys(PFs)))
	for addr, slot := range PFs {
		device, _, _ := strings.Cut(addr, ".")
		require.Equal(t, slot, PFs[device+".0"], "PF %s is on its NIC's slot", addr)
	}
}

func TestDataDirectMatchesTheCapture(t *testing.T) {
	t.Parallel()
	class, _ := captureFunctions(t, filepath.Join(captureDir, "pci-all-functions.txt"))
	v3 := captureV3(t, filepath.Join(captureDir, "pci-vpd-fields.txt"))
	require.Len(t, DataDirect, len(Pairs))
	for addr, slot := range PFs {
		if !strings.HasSuffix(addr, ".0") {
			continue
		}
		dma := DataDirect[slot]
		require.Equal(t, "0x15b3/0x2100/0x080100", class[dma], "slot %s: %s is a Data Direct function", slot, dma)
		require.Equal(t, v3[addr], v3[dma], "slot %s: NIC %s and %s share a V3 key", slot, addr, dma)
		domain, _, _ := strings.Cut(dma, ":")
		for gpu, index := range GPUs {
			if strings.HasPrefix(gpu, domain+":") {
				require.Equal(t, Pairs[slot], index, "slot %s: %s serves GPU %s", slot, dma, gpu)
			}
		}
	}
}

// Every table follows a move: a host that uses a GPU's domain moves that GPU
// and the Data Direct function in its domain as well as the NICs.
func TestNewNodeMovesDomains(t *testing.T) {
	t.Parallel()
	n := NewNode(map[string]string{"0000": "0001", "0009": "0029"})
	require.Equal(t, "nic0", n.PFs["0001:03:00.2"])
	require.NotContains(t, n.PFs, "0000:03:00.2")
	require.Equal(t, "nic1", n.PFs["0002:03:00.3"])
	require.Len(t, n.PFs, len(PFs))
	require.Equal(t, 1, n.GPUs["0029:06:00.0"])
	require.NotContains(t, n.GPUs, "0009:06:00.0")
	require.Equal(t, 0, n.GPUs["0008:06:00.0"])
	require.Equal(t, "0029:03:00.0", n.DataDirect["nic0"])
	require.Equal(t, "0008:03:00.0", n.DataDirect["nic1"])
}

func TestGPUProblemMatchesAnyDomainWidth(t *testing.T) {
	t.Parallel()
	n := NewNode(nil)
	require.Empty(t, n.GPUProblem("nic0", "00000009:06:00.0", 1))
	require.Equal(t, "slot nic0: GPU 1 at 0009:06:00.0, want GPU 0", n.GPUProblem("nic0", "0009:06:00.0", 0))
	require.Equal(t, "slot nic0: GPU at 0019:07:00.0 is not one of the node's GB300 GPUs", n.GPUProblem("nic0", "0019:07:00.0", 1))
}

func TestNormalizeBusID(t *testing.T) {
	t.Parallel()
	require.Equal(t, "0009:06:00.0", NormalizeBusID(" 00000009:06:00.0 "))
	require.Equal(t, "000a:06:00.0", NormalizeBusID("000A:06:00.0"))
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

// captureFunctions reads pci-all-functions.txt: each function's
// vendor/device/class, and the NVIDIA GPUs in bus order.
func captureFunctions(t *testing.T, path string) (map[string]string, []string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	class := map[string]string{}
	var gpus []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Fields(line)
		attrs := map[string]string{}
		for _, kv := range f[1:] {
			k, v, _ := strings.Cut(kv, "=")
			attrs[k] = v
		}
		class[f[0]] = attrs["vendor"] + "/" + attrs["device"] + "/" + attrs["class"]
		if attrs["vendor"] == "0x10de" && strings.HasPrefix(attrs["class"], "0x0302") {
			gpus = append(gpus, f[0])
		}
	}
	slices.Sort(gpus)
	return class, gpus
}

// captureV3 reads each function's VPD V3 key from pci-vpd-fields.txt.
func captureV3(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	v3 := map[string]string{}
	var addr string
	for _, line := range strings.Split(string(data), "\n") {
		if a, ok := strings.CutPrefix(line, "== "); ok {
			addr = a
		} else if key, ok := strings.CutPrefix(line, "[V3] Vendor specific: "); ok {
			v3[addr] = key
		}
	}
	return v3
}

// dataDirectGPUs is the GPUs in the domain of each Data Direct function that
// shares nic's V3 key.
func dataDirectGPUs(nic string, class map[string]string, gpus []string, v3 map[string]string) []string {
	const dataDirect = "0x15b3/0x2100/0x080100"
	var out []string
	for dma, key := range v3 {
		if class[dma] != dataDirect || key != v3[nic] {
			continue
		}
		domain, _, _ := strings.Cut(dma, ":")
		for _, gpu := range gpus {
			if strings.HasPrefix(gpu, domain+":") {
				out = append(out, gpu)
			}
		}
	}
	return out
}
