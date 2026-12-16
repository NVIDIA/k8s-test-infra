// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/nic/faults"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
)

// nicRootDir renders a node's NIC tree with two RoCE ports, each with an
// Ethernet interface; identifiers are synthetic.
func nicRootDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dirs := map[string]string{}
	nics := &nicstate.NICs{}
	for i := range 2 {
		fn := fmt.Sprintf("0000:0%d:00.0", i+1)
		dirs[fn] = fmt.Sprintf("sys/devices/pci0000:00/0000:00:0%d.0/%s", i+1, fn)
		require.NoError(t, os.MkdirAll(filepath.Join(root, dirs[fn]), 0o755))
		netdev := fmt.Sprintf("enp%ds0f0np0", i+1)
		nics.Devices = append(nics.Devices, nicstate.RDMADevice{
			Name: fmt.Sprintf("mlx5_%d", i), Function: fn, NodeType: "1: CA", NodeGUID: fmt.Sprintf("0000:0000:0000:000%d", i+1),
			Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyRoCE, Width: 4, LaneSpeed: "NDR", CapMask: "0x0", Netdev: netdev}},
		})
		nics.Netdevs = append(nics.Netdevs, nicstate.Netdev{
			Name: netdev, Function: fn, LinkLayer: nicstate.LinkLayerEthernet, Address: fmt.Sprintf("02:00:00:00:00:0%d", i+1),
		})
	}
	require.NoError(t, nicsysfs.Render(nicsysfs.Options{Root: root, NICs: nics, Dirs: dirs}))
	return root
}

func runNIC(t *testing.T, root string, args ...string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(append([]string{"nic", "--root", root}, args...), &out, &errb)
	return out.String(), errb.String(), code
}

func loadFaults(t *testing.T, root string) *faults.Doc {
	t.Helper()
	d, err := faults.Load(filepath.Join(root, faults.RelPath))
	require.NoError(t, err)
	return d
}

func TestNICPortDownAndUp(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)

	out, errOut, code := runNIC(t, root, "port", "--device", "mlx5_1", "--port", "1", "--state", "down")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: mlx5_1 port 1 down\n", out)
	require.Equal(t, []faults.PortFault{{Device: "mlx5_1", Port: 1, State: faults.PortDown}}, loadFaults(t, root).Ports)

	out, _, code = runNIC(t, root, "port", "--device", "mlx5_1", "--state", "up")
	require.Equal(t, 0, code)
	require.Equal(t, "ok: mlx5_1 port 1 up\n", out)
	require.NoFileExists(t, filepath.Join(root, faults.RelPath), "no fault left, no document")

	_, _, code = runNIC(t, root, "port", "--device", "mlx5_1", "--state", "up")
	require.Equal(t, 0, code, "bringing up a port that is up is not an error")
}

func TestNICNetdevDownAndUp(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)

	out, errOut, code := runNIC(t, root, "netdev", "--name", "enp2s0f0np0", "--operstate", "down")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: interface enp2s0f0np0 down\n", out)
	require.Equal(t, []faults.NetdevFault{{Name: "enp2s0f0np0", OperState: faults.OperDown}}, loadFaults(t, root).Netdevs)

	_, _, code = runNIC(t, root, "netdev", "--name", "enp2s0f0np0", "--operstate", "up")
	require.Equal(t, 0, code)
	require.True(t, loadFaults(t, root).Empty())
}

// A name the node doesn't show, or a state the command doesn't know, is a
// usage error, and nothing is written.
func TestNICRejectsWhatTheNodeDoesntHave(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	for _, args := range [][]string{
		{"port", "--device", "mlx5_7", "--state", "down"},
		{"port", "--device", "mlx5_0", "--port", "2", "--state", "down"},
		{"port", "--device", "mlx5_0", "--port", "0", "--state", "down"},
		{"port", "--device", "../infiniband/mlx5_0", "--state", "down"},
		{"port", "--device", "mlx5_7", "--state", "up"},
		{"port", "--device", "mlx5_0", "--state", "polling"},
		{"port", "--device", "mlx5_0"},
		{"port", "--state", "down"},
		{"port", "--device", "mlx5_0", "--state", "down", "extra"},
		{"netdev", "--name", "eth9", "--operstate", "down"},
		{"netdev", "--name", "enp1s0f0np0", "--operstate", "dormant"},
		{"status", "extra"},
		{},
		{"bogus"},
	} {
		_, errOut, code := runNIC(t, root, args...)
		require.Equalf(t, exitUsage, code, "%v: %s", args, errOut)
	}
	require.NoFileExists(t, filepath.Join(root, faults.RelPath))
}

func TestNICStatus(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	out, _, code := runNIC(t, root, "status")
	require.Equal(t, 0, code)
	require.Equal(t, "no NIC faults\n", out)

	_, _, code = runNIC(t, root, "port", "--device", "mlx5_0", "--state", "down")
	require.Equal(t, 0, code)
	_, _, code = runNIC(t, root, "netdev", "--name", "enp2s0f0np0", "--operstate", "down")
	require.Equal(t, 0, code)
	// The agent has applied the interface fault, not yet the port fault.
	require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.Netdev, "enp2s0f0np0", "operstate", "down"))

	out, _, code = runNIC(t, root, "status")
	require.Equal(t, 0, code)
	require.Contains(t, out, "mlx5_0 port 1: down, not applied yet")
	require.Contains(t, out, "interface enp2s0f0np0: down, applied")

	// A fault for a NIC the node no longer shows says so.
	require.NoError(t, os.RemoveAll(filepath.Join(root, nicsysfs.ClassNet, "enp2s0f0np0")))
	out, _, code = runNIC(t, root, "status")
	require.Equal(t, 0, code)
	require.Contains(t, out, "interface enp2s0f0np0: down, not applied: not on this node")
}

// A document a newer Mokka wrote is refused by its version, and clear
// removes it without reading it.
func TestNICClearRemovesANewerDocument(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	path := filepath.Join(root, faults.RelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("version: 3\nmissingCharDevices:\n  - device: mlx5_0\n"), 0o644))

	_, errOut, code := runNIC(t, root, "port", "--device", "mlx5_0", "--state", "down")
	require.Equal(t, exitFailure, code)
	require.Contains(t, errOut, "newer than this Mokka reads")
	require.Contains(t, errOut, "nic clear")
	_, _, code = runNIC(t, root, "status")
	require.Equal(t, exitFailure, code)

	out, errOut, code := runNIC(t, root, "clear")
	require.Equalf(t, 0, code, "stderr: %s", errOut)
	require.Equal(t, "ok: NIC faults cleared\n", out)
	require.NoFileExists(t, path)
	_, _, code = runNIC(t, root, "clear")
	require.Equal(t, 0, code, "clearing nothing is not an error")
}

// Concurrent invocations serialize on the document's lock, so none loses
// another's fault.
func TestNICConcurrentEditsKeepEveryFault(t *testing.T) {
	t.Parallel()
	root := nicRootDir(t)
	var wg sync.WaitGroup
	for _, args := range [][]string{
		{"port", "--device", "mlx5_0", "--state", "down"},
		{"port", "--device", "mlx5_1", "--state", "down"},
		{"netdev", "--name", "enp1s0f0np0", "--operstate", "down"},
		{"netdev", "--name", "enp2s0f0np0", "--operstate", "down"},
	} {
		wg.Go(func() {
			var out, errb bytes.Buffer
			if code := run(append([]string{"nic", "--root", root}, args...), &out, &errb); code != 0 {
				t.Errorf("%v exited %d: %s", args, code, errb.String())
			}
		})
	}
	wg.Wait()
	d := loadFaults(t, root)
	require.Len(t, d.Ports, 2)
	require.Len(t, d.Netdevs, 2)
}
