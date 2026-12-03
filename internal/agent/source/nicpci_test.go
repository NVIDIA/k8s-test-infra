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
)

// ethMultiplane runs all four ConnectX-8 slots of gb300 in eth-multiplane.
const ethMultiplane = "[{slots: [nic0, nic1, nic2, nic3], configuration: eth-multiplane}]"

// stageNode compiles a chart profile, as its node agent named node-a does,
// and stages pcibus for it under a fresh root, with the NIC functions
// rendered when nics is set.
func stageNode(t *testing.T, profile, configurations string, nics bool) (*agent.State, *host.Host) {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	state, err := compileState(assembledDocument(t, profile, configurations), filepath.Join(chartDir, "profiles", profile+".yaml"))
	require.NoError(t, err)
	require.Empty(t, state.NICError)
	h := host.New(t.TempDir())
	require.NoError(t, pcibus.New(h, pcibus.Options{NICs: nics}).Stage(t.Context(), state))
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
				require.Equal(t, "../../../devices/"+f.RootComplex+"/"+f.Address, link,
					"%s sits in the root complex the state names", f.Address)
			}

			// GPUs render as before, now bound to nvidia in their own directory.
			for _, d := range state.Devices {
				bdf := strings.ToLower(d.PCIBusID)
				driver, err := os.Readlink(filepath.Join(root, "sys/bus/pci/devices", bdf, "driver"))
				require.NoError(t, err, bdf)
				require.Equal(t, "nvidia", filepath.Base(driver), bdf)
			}
		})
	}
}

// With the NodeNetworkSurfaces gate off, a slotted profile's tree holds its
// GPUs and NVSwitches alone, as before the gate existed.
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
}

// Turning the gate off on a node that rendered NICs puts its PCI tree back as
// a node that never turned it on renders it: no NIC functions, drivers or
// kernel files.
func TestNICFunctionsLeaveWhenTheGateTurnsOff(t *testing.T) {
	state, h := stageNode(t, "gb300", "[]", true)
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
