// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/rdmasource"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
)

// ethMultiplane runs all four ConnectX-8 slots of gb300 in eth-multiplane.
const ethMultiplane = "[{slots: [nic0, nic1, nic2, nic3], configuration: eth-multiplane}]"

// stageNode compiles a chart profile, as its node agent named node-a does,
// and stages pcibus for it under a fresh root, with the network surfaces
// (NIC functions and kernel files) when nics is set, as the pcidomain
// enricher sets them on a slotted node with the gate on.
func stageNode(t *testing.T, profile, configurations string, nics bool) (*agent.State, *host.Host) {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	state, err := compileState(assembledDocument(t, profile, configurations), filepath.Join(chartDir, "profiles", profile+".yaml"))
	require.NoError(t, err)
	require.Empty(t, state.NICError)
	h := host.New(t.TempDir())
	state.NetworkSurfaces = nics
	require.NoError(t, rdmasource.NewEnricher(nics, true, "").Enrich(t.Context(), state))
	require.NoError(t, pcibus.New(h, pcibus.Options{}).Stage(t.Context(), state))
	return state, h
}

// Every chart profile with NIC slots shows each NIC function the state
// resolves, with its IDs, class, revision, NUMA node and driver, as
// lspci -nn -d 15b3: and lspci -k read them.
func TestNICFunctionsRenderOnEverySlottedProfile(t *testing.T) {
	for _, tc := range []struct{ profile, configurations string }{
		{"gb300", "[]"},
		{"gb300", ethMultiplane},
		{"vrnvl72", "[]"},
	} {
		t.Run(tc.profile+tc.configurations, func(t *testing.T) {
			state, h := stageNode(t, tc.profile, tc.configurations, true)
			root := h.Root
			require.NotEmpty(t, state.NICs.Functions)

			for _, f := range state.NICs.Functions {
				dev := filepath.Join(root, "sys/bus/pci/devices", f.Address)
				read := func(name string) string {
					t.Helper()
					b, err := os.ReadFile(filepath.Join(dev, name))
					require.NoError(t, err, "%s %s", f.Address, name)
					return strings.TrimSpace(string(b))
				}
				require.Equal(t, "0x"+f.PCI.VendorID, read("vendor"), f.Address)
				require.Equal(t, "0x"+f.PCI.DeviceID, read("device"), f.Address)
				require.Equal(t, "0x"+f.Subsystem.VendorID, read("subsystem_vendor"), f.Address)
				require.Equal(t, "0x"+f.Subsystem.DeviceID, read("subsystem_device"), f.Address)
				require.Equal(t, f.Class, read("class"), f.Address)
				if f.Revision != "" {
					require.Equal(t, f.Revision, read("revision"), f.Address)
				}
				require.Equal(t, strconv.Itoa(int(f.NUMANode)), read("numa_node"), f.Address)
				require.Contains(t, read("modalias"), "pci:v0000"+strings.ToUpper(f.PCI.VendorID), f.Address)
				require.Contains(t, read("uevent"), "DRIVER="+f.Driver+"\n", f.Address)

				driver, err := os.Readlink(filepath.Join(dev, "driver"))
				require.NoError(t, err, f.Address)
				require.Equal(t, f.Driver, filepath.Base(driver), f.Address)
				require.FileExists(t, filepath.Join(root, "sys/bus/pci/drivers", f.Driver, f.Address, "vendor"),
					"%s resolves through its driver's directory", f.Address)

				link, err := os.Readlink(dev)
				require.NoError(t, err, f.Address)
				require.Equal(t, "../../../"+treePath(t, &state.NICs, f.Address), link,
					"%s sits below the parents the state names", f.Address)
			}

			// GPUs sit below the port the state names, bound to nvidia.
			for _, d := range state.Devices {
				bdf := strings.ToLower(d.PCIBusID)
				driver, err := os.Readlink(filepath.Join(root, "sys/bus/pci/devices", bdf, "driver"))
				require.NoError(t, err, bdf)
				require.Equal(t, "nvidia", filepath.Base(driver), bdf)
				link, err := os.Readlink(filepath.Join(root, "sys/bus/pci/devices", bdf))
				require.NoError(t, err, bdf)
				require.Equal(t, "../../../"+treePath(t, &state.NICs, bdf), link)
			}
			entries, err := os.ReadDir(filepath.Join(root, "sys/bus/pci/devices"))
			require.NoError(t, err)
			require.Len(t, entries, len(state.Devices)+nicTreeSize(&state.NICs))
		})
	}
}

// gb300's NIC functions read as its capture
// (tests/hardware-captures/gb300-ib/node-a/pci-nic-sysfs.txt) shows them: one
// row per kind, written out rather than taken from the resolver, so a wrong
// value in a NIC profile fails here.
func TestGB300NICFunctionsMatchTheCapture(t *testing.T) {
	_, h := stageNode(t, "gb300", "[]", true)
	for _, row := range []struct {
		kind, address string
		files         map[string]string
		driver        string
	}{
		{"ConnectX-8 PF", "0000:03:00.0", map[string]string{
			"vendor": "0x15b3", "device": "0x1023", "subsystem_vendor": "0x15b3", "subsystem_device": "0x0208",
			"class": "0x020700", "revision": "0x00", "numa_node": "0",
			"modalias": "pci:v000015B3d00001023sv000015B3sd00000208bc02sc07i00",
		}, "mlx5_core"},
		{"Data Direct", "0008:03:00.0", map[string]string{
			"vendor": "0x15b3", "device": "0x2100", "subsystem_vendor": "0x15b3", "subsystem_device": "0x0208",
			"class": "0x080100", "revision": "0x00", "numa_node": "0",
			"modalias": "pci:v000015B3d00002100sv000015B3sd00000208bc08sc01i00",
		}, "mlx5_ib"},
		{"BlueField-3 PF", "0016:01:00.0", map[string]string{
			"vendor": "0x15b3", "device": "0xa2dc", "subsystem_vendor": "0x15b3", "subsystem_device": "0x0041",
			"class": "0x020000", "revision": "0x01", "numa_node": "1",
			"modalias": "pci:v000015B3d0000A2DCsv000015B3sd00000041bc02sc00i00",
		}, "mlx5_core"},
		{"BlueField-3 SoC management", "0016:01:00.2", map[string]string{
			"vendor": "0x15b3", "device": "0xc2d5", "subsystem_vendor": "0x15b3", "subsystem_device": "0x0041",
			"class": "0x080100", "revision": "0x01", "numa_node": "1",
			"modalias": "pci:v000015B3d0000C2D5sv000015B3sd00000041bc08sc01i00",
		}, "vfio-pci"},
	} {
		dev := filepath.Join(h.Root, "sys/bus/pci/devices", row.address)
		for name, want := range row.files {
			b, err := os.ReadFile(filepath.Join(dev, name))
			require.NoError(t, err, "%s %s", row.kind, name)
			require.Equal(t, want, strings.TrimSpace(string(b)), "%s %s", row.kind, name)
		}
		driver, err := os.Readlink(filepath.Join(dev, "driver"))
		require.NoError(t, err, row.kind)
		require.Equal(t, row.driver, filepath.Base(driver), row.kind)
	}
}

// treePath is where the NIC state puts the function at addr in the rendered
// tree, below sys/: its root complex, then its parents from the root bus down.
func treePath(t *testing.T, nics *nicstate.NICs, addr string) string {
	t.Helper()
	parent, rc := map[string]string{}, map[string]string{}
	for _, rp := range nics.RootPorts {
		rc[rp.Address] = rp.RootComplex
	}
	for _, b := range nics.Bridges {
		parent[b.Address], rc[b.Address] = b.Parent, b.RootComplex
	}
	for _, f := range nics.Functions {
		parent[f.Address], rc[f.Address] = f.Parent, f.RootComplex
	}
	for _, g := range nics.GPUs {
		parent[strings.ToLower(g.Address)], rc[strings.ToLower(g.Address)] = g.Parent, g.RootComplex
	}
	addr = strings.ToLower(addr)
	require.Contains(t, rc, addr)
	path := []string{addr}
	for p := parent[addr]; p != ""; p = parent[p] {
		require.Equal(t, rc[addr], rc[p], "%s and its parent %s", addr, p)
		path = append([]string{p}, path...)
	}
	return "devices/" + rc[addr] + "/" + strings.Join(path, "/")
}

// nicTreeSize is how many PCI functions the NIC tree adds: root ports,
// switch ports and NIC functions.
func nicTreeSize(nics *nicstate.NICs) int {
	return len(nics.RootPorts) + len(nics.Bridges) + len(nics.Functions)
}

// With the NodeNetworkSurfaces gate off, a slotted profile's tree holds its
// GPUs and NVSwitches alone, without the files the kernel adds.
func TestNICFunctionsStayOutWithTheGateOff(t *testing.T) {
	state, h := stageNode(t, "gb300", "[]", false)
	root := h.Root
	require.NotEmpty(t, state.NICs.Functions, "the state still resolves the NICs")

	entries, err := os.ReadDir(filepath.Join(root, "sys/bus/pci/devices"))
	require.NoError(t, err)
	require.Len(t, entries, len(state.Devices))
	for _, f := range state.NICs.Functions {
		require.NoFileExists(t, filepath.Join(root, "sys/bus/pci/devices", f.Address))
	}
	require.NoDirExists(t, filepath.Join(root, "sys/bus/pci/drivers/mlx5_core"))
	for _, d := range state.Devices {
		dev := filepath.Join(root, "sys/bus/pci/devices", strings.ToLower(d.PCIBusID))
		require.FileExists(t, filepath.Join(dev, "vendor"))
		for _, name := range []string{"modalias", "uevent", "subsystem", "driver"} {
			_, err := os.Lstat(filepath.Join(dev, name))
			require.True(t, os.IsNotExist(err), "%s has %s with the gate off", d.PCIBusID, name)
		}
	}
}

// Turning the gate off on a node that rendered NICs puts its PCI tree back as
// a node that never turned it on renders it: no NIC functions, drivers or
// kernel files.
func TestNICFunctionsLeaveWhenTheGateTurnsOff(t *testing.T) {
	state, h := stageNode(t, "gb300", "[]", true)
	state.NetworkSurfaces = false
	require.NoError(t, rdmasource.NewEnricher(false, true, "").Enrich(t.Context(), state))
	require.NoError(t, pcibus.New(h, pcibus.Options{}).Stage(t.Context(), state))
	_, never := stageNode(t, "gb300", "[]", false)

	require.Equal(t, sysTree(t, never.Root), sysTree(t, h.Root))
	require.NoDirExists(t, filepath.Join(h.Root, "sys/bus/pci/drivers/mlx5_core"))
}

// sysTree lists every path under root/sys with its symlink target, if any.
func sysTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	sys := filepath.Join(root, "sys")
	require.NoError(t, filepath.WalkDir(sys, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sys, path)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			rel += " -> " + target
		}
		paths = append(paths, rel)
		return nil
	}))
	return paths
}

// ResolveNICs gives what the node agent resolves from the same document.
func TestResolveNICsMatchesTheAgent(t *testing.T) {
	t.Setenv("NODE_NAME", "node-a")
	doc := assembledDocument(t, "gb300", ethMultiplane)
	state, err := compileState(doc, filepath.Join(chartDir, "profiles", "gb300.yaml"))
	require.NoError(t, err)

	nics, err := ResolveNICs(doc, "node-a")
	require.NoError(t, err)
	require.Equal(t, state.NICs, nics)

	_, err = ResolveNICs(append(doc, "\nnic_configurations: [{slots: [nic9], configuration: x}]\n"...), "node-a")
	require.Error(t, err, "a declaration the agent ignores is an error")
}
