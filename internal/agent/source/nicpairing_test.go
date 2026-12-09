// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// Each network function pairs with the GPU its slot serves the way rdma_topo
// pairs them on a real node. On a slot with Data Direct, by the
// V3 its VPD shares with a Data Direct function, then by the GPU below the
// same PCIe switch as that function; on gb300 that pairing is crosswise, a NIC
// in one GPU's domain serving the other GPU. A slot without Data Direct, as
// on vrnvl72, whose capture puts each GPU and NIC in a root complex of its
// own, shares no switch with a GPU: it is local to its GPUs' NUMA node only.
// The expectation comes from the state's slot table, never from addresses
// written here.
func TestNICsPairWithTheirGPUsByV3(t *testing.T) {
	for _, tc := range []struct{ profile, configurations string }{
		{"gb300", "[]"},
		{"gb300", ethMultiplane},
		{"vrnvl72", "[]"},
	} {
		t.Run(tc.profile+tc.configurations, func(t *testing.T) {
			state, h := stageNode(t, tc.profile, tc.configurations, true)
			devices := h.RootPath("sys/bus/pci/devices")
			vpdOf := func(bdf string) map[string]string {
				t.Helper()
				path := filepath.Join(devices, bdf, "vpd")
				info, err := os.Stat(path)
				require.NoError(t, err, bdf)
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "%s: vpd is root's alone, as the kernel has it", bdf)
				b, err := os.ReadFile(path)
				require.NoError(t, err)
				return decodeVPD(t, b)
			}
			sysDevices, err := filepath.EvalSymlinks(h.RootPath("sys/devices"))
			require.NoError(t, err)
			realPath := func(bdf string) []string {
				t.Helper()
				p, err := filepath.EvalSymlinks(filepath.Join(devices, bdf))
				require.NoError(t, err, bdf)
				rel, err := filepath.Rel(sysDevices, p)
				require.NoError(t, err)
				return strings.Split(rel, "/")
			}

			dataDirect := map[string]string{}  // V3 -> Data Direct function
			hasDataDirect := map[string]bool{} // slot -> it has one
			for _, f := range state.NICs.Functions {
				if f.Type == "dataDirect" {
					dataDirect[vpdOf(f.Address)["V3"]] = f.Address
					hasDataDirect[f.Slot] = true
				}
			}
			slotGPUs := map[string][]int32{}
			for _, in := range state.NICs.Instances {
				slotGPUs[in.Slot] = in.GPUs
			}

			byV3, byNUMA := 0, 0
			for _, f := range state.NICs.Functions {
				if f.Type != "network" || len(slotGPUs[f.Slot]) == 0 {
					continue
				}
				if !hasDataDirect[f.Slot] {
					requireSharesNUMA(t, devices, state.NICs.GPUs, f, slotGPUs[f.Slot])
					byNUMA++
					continue
				}
				dd, ok := dataDirect[vpdOf(f.Address)["V3"]]
				require.True(t, ok, "%s (slot %s) shares its V3 with no Data Direct function", f.Address, f.Slot)
				gpu := gpuBelowTheSwitchOf(realPath(dd), state.NICs.GPUs, realPath)
				require.NotNil(t, gpu, "%s pairs by V3 with %s, which shares a switch with no GPU", f.Address, dd)
				require.Contains(t, slotGPUs[f.Slot], gpu.Index, "%s (slot %s) pairs with GPU %d", f.Address, f.Slot, gpu.Index)
				byV3++
			}
			if tc.profile == "gb300" {
				require.NotZero(t, byV3, "gb300 pairs its ConnectX-8s through Data Direct")
			} else {
				require.NotZero(t, byNUMA, "%s's NICs share their GPUs' NUMA node", tc.profile)
			}
		})
	}
}

// requireSharesNUMA checks the function f shows the NUMA node of each GPU its
// slot serves, in the tree rendered at devices.
func requireSharesNUMA(t *testing.T, devices string, gpus []nicstate.GPU, f nicstate.Function, serves []int32) {
	t.Helper()
	numaOf := func(bdf string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(devices, strings.ToLower(bdf), "numa_node"))
		require.NoError(t, err, bdf)
		return strings.TrimSpace(string(b))
	}
	for _, g := range gpus {
		if slices.Contains(serves, g.Index) {
			require.Equal(t, numaOf(g.Address), numaOf(f.Address), "%s (slot %s) and GPU %d", f.Address, f.Slot, g.Index)
		}
	}
}

// gpuBelowTheSwitchOf is the GPU that shares a PCIe switch with the function
// at path: their paths part below the root port, as rdma_topo requires.
func gpuBelowTheSwitchOf(path []string, gpus []nicstate.GPU, realPath func(string) []string) *nicstate.GPU {
	for i := range gpus {
		g := realPath(strings.ToLower(gpus[i].Address))
		common := 0
		for common < min(len(g), len(path)) && g[common] == path[common] {
			common++
		}
		// path[0] is the root complex and path[1] the root port.
		if common > 2 && !slices.Equal(g, path) {
			return &gpus[i]
		}
	}
	return nil
}

// decodeVPD reads a vpd file as lspci and rdma_topo do: the identifier string
// as "name", then the read-only keywords, checking the RV checksum on the way.
func decodeVPD(t *testing.T, b []byte) map[string]string {
	t.Helper()
	require.GreaterOrEqual(t, len(b), 3)
	require.Equal(t, byte(0x82), b[0], "identifier string tag")
	n := int(b[1]) | int(b[2])<<8
	out := map[string]string{"name": string(b[3 : 3+n])}
	i := 3 + n
	require.Equal(t, byte(0x90), b[i], "read-only resource tag")
	end := i + 3 + (int(b[i+1]) | int(b[i+2])<<8)
	for i += 3; i < end; {
		k, l := string(b[i:i+2]), int(b[i+2])
		if k == "RV" {
			var sum byte
			for _, c := range b[:i+4] {
				sum += c
			}
			require.Zero(t, sum, "RV checksum")
		} else {
			out[k] = string(b[i+3 : i+3+l])
		}
		i += 3 + l
	}
	require.Equal(t, byte(0x78), b[end], "end tag")
	return out
}

// On every slotted profile, each bridge's bus range holds the buses of the
// functions below it, nests in its parent's and leaves its siblings', empty
// switch ports included, so a consumer that builds the tree from bus numbers
// alone, as lspci -t can, builds the one sysfs shows.
func TestNICTreeBusRangesNest(t *testing.T) {
	for _, profile := range []string{"gb300", "vrnvl72"} {
		t.Run(profile, func(t *testing.T) {
			_, h := stageNode(t, profile, "[]", true)
			devices := filepath.Join(h.Root, "sys/devices")
			roots, err := os.ReadDir(devices)
			require.NoError(t, err)
			for _, rc := range roots {
				requireBusesNest(t, filepath.Join(devices, rc.Name()), 0, 0xff)
			}
		})
	}
}

// requireBusesNest checks the functions in dir, which sit on buses lo to hi,
// and the bridges among them, recursively.
func requireBusesNest(t *testing.T, dir string, lo, hi byte) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var ranges [][2]byte
	for _, e := range entries {
		cfg, err := os.ReadFile(filepath.Join(dir, e.Name(), "config"))
		if err != nil {
			continue // not a function: an attribute or a class directory
		}
		// The bus comes from the address: in a type 0 header 0x18 is BAR2.
		parsed, err := strconv.ParseUint(e.Name()[5:7], 16, 8)
		require.NoError(t, err, e.Name())
		addrBus := byte(parsed)
		require.Truef(t, lo <= addrBus && addrBus <= hi, "%s: bus %02x outside %02x-%02x", e.Name(), addrBus, lo, hi)
		if cfg[0x0e]&0x7f != 1 {
			continue
		}
		bus := cfg[0x18]
		require.Equalf(t, addrBus, bus, "%s: primary bus", e.Name())
		sec, sub := cfg[0x19], cfg[0x1a]
		require.Truef(t, bus < sec && sec <= sub && sub <= hi, "%s: buses %02x-%02x below primary %02x within %02x-%02x",
			e.Name(), sec, sub, bus, lo, hi)
		for _, r := range ranges {
			require.Truef(t, sub < r[0] || sec > r[1], "%s: buses %02x-%02x overlap a sibling's %02x-%02x", e.Name(), sec, sub, r[0], r[1])
		}
		ranges = append(ranges, [2]byte{sec, sub})
		requireBusesNest(t, filepath.Join(dir, e.Name()), sec, sub)
	}
}

// Every root port a shipped profile declares carries its captured PCI IDs: one
// without renders with the renderer's NVIDIA default, device 0000.
func TestShippedRootPortsDeclareTheirIDs(t *testing.T) {
	for _, profile := range []string{"gb300", "vrnvl72"} {
		state, h := stageNode(t, profile, "[]", true)
		require.NotEmpty(t, state.NICs.RootPorts, profile)
		for _, rp := range state.NICs.RootPorts {
			require.NotNil(t, rp.ID, "%s: root port %s", profile, rp.Address)
			dev := filepath.Join(h.Root, "sys/bus/pci/devices", rp.Address)
			for _, f := range []struct{ file, want string }{{"device", rp.ID.DeviceID}, {"vendor", rp.ID.VendorID}} {
				got, err := os.ReadFile(filepath.Join(dev, f.file))
				require.NoError(t, err)
				require.Equal(t, "0x"+f.want+"\n", string(got), "%s: root port %s %s", profile, rp.Address, f.file)
			}
		}
	}
}
