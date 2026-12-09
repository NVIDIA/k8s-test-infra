// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// A port that kept its LID across a re-enumeration may hold the LID the sweep
// would give another port: that port takes a free LID of the bucket instead.
func TestSweepLIDsNeverRepeatsAKeptLID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	port := func(dev, lid string) {
		dir := filepath.Join(root, nicsysfs.ClassInfiniband, dev, "ports", "1")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "lid"), []byte(lid+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sm_lid"), []byte("0x0000\n"), 0o644))
	}
	// mlx5_1 kept the LID the sweep gives mlx5_0.
	port("mlx5_0", "0x0000")
	port("mlx5_1", "0x0010")
	port("mlx5_2", "0x0000")

	s := &Simulator{}
	s.ibRootPath.Store(&root)
	s.sweep.Store(&[]sweepPort{
		{device: "mlx5_0", port: 1, lid: 0x10},
		{device: "mlx5_1", port: 1, lid: 0x11},
		{device: "mlx5_2", port: 1, lid: 0x12},
	})
	s.sweepLIDs()

	got := map[string]string{}
	for _, dev := range []string{"mlx5_0", "mlx5_1", "mlx5_2"} {
		v, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, dev, "ports/1/lid")
		require.NoError(t, err)
		got[dev] = v
	}
	require.Equal(t, map[string]string{"mlx5_0": "0x0011", "mlx5_1": "0x0010", "mlx5_2": "0x0012"}, got)
	sm, err := nicsysfs.ReadRuntime(root, nicsysfs.RDMA, "mlx5_0", "ports/1/sm_lid")
	require.NoError(t, err)
	require.Equal(t, smLID, sm)
}

// Reordering a device's ports changes what mock-ib advertises for each, so the
// shape that restarts it changes too.
func TestNICShapeFollowsPortIdentity(t *testing.T) {
	t.Parallel()
	dev := func(guid1, guid2 string) []nicstate.RDMADevice {
		return []nicstate.RDMADevice{{Name: "mlx5_0", NodeGUID: "a:b:c:d", Ports: []nicstate.Port{
			{Number: 1, Technology: v1alpha1.NICTechnologyIB, GUID: guid1, GIDs: []nicstate.GID{{Index: 0, Address: "fe80::" + guid1}}},
			{Number: 2, Technology: v1alpha1.NICTechnologyIB, GUID: guid2, GIDs: []nicstate.GID{{Index: 0, Address: "fe80::" + guid2}}},
		}}}
	}
	require.NotEqual(t, nicShape(dev("1", "2")), nicShape(dev("2", "1")))
}

// A device pcibus leaves out is not swept, and the others keep the LIDs they
// have with it.
func TestSweepPortsSkipsAnUnplacedDevice(t *testing.T) {
	t.Parallel()
	ib := func(name string) nicstate.RDMADevice {
		return nicstate.RDMADevice{Name: name, Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB}}}
	}
	state := &agent.State{NICs: nicstate.NICs{Devices: []nicstate.RDMADevice{ib("mlx5_0"), ib("mlx5_1"), ib("mlx5_2")}}}
	state.Node.NodeName = "node-a"
	// The legacy tree's LIDs for node-a's ports 0 and 2 of 3, read once from
	// a run; counted over the two placed ports alone they would be 0x7126
	// and 0x7127.
	require.Equal(t, []sweepPort{{device: "mlx5_0", port: 1, lid: 0x7009}, {device: "mlx5_2", port: 1, lid: 0x700b}},
		sweepPorts(state, []nicstate.RDMADevice{ib("mlx5_0"), ib("mlx5_2")}, true))
	require.Empty(t, sweepPorts(state, state.NICs.Devices, false))
}

// ib_umad gives a port an issm only where the driver reports a
// subnet-management interface: an InfiniBand port without planes. A
// multi-plane InfiniBand port and a RoCE one have none.
func TestClassDevicesGiveAnSMIOnlyToInfiniBandWithoutPlanes(t *testing.T) {
	t.Parallel()
	devs := []nicstate.RDMADevice{
		{Name: "mlx5_0", Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB}}},
		{Name: "mlx5_1", Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyIB, Planes: 4}}},
		{Name: "mlx5_2", Ports: []nicstate.Port{{Number: 1, Technology: v1alpha1.NICTechnologyRoCE}}},
	}
	require.Equal(t, []sysfs.ClassDevice{
		{Name: "mlx5_0", Ports: []sysfs.ClassPort{{Number: 1, SMI: true}}},
		{Name: "mlx5_1", Ports: []sysfs.ClassPort{{Number: 1}}},
		{Name: "mlx5_2", Ports: []sysfs.ClassPort{{Number: 1}}},
	}, classDevices(devs))
}

// The device files take Mokka's major only where the kernel has no driver on
// it, and fail open: a kernel that has one, or whose /proc/devices can't be
// read, gets none, and /readyz says why without failing the node. Once the
// major is free again, the files come back and the reason goes.
func TestDeviceFilesOnlyWhereTheKernelLeavesTheMajorFree(t *testing.T) {
	t.Parallel()
	prefix := t.TempDir()
	h := host.New(prefix)
	made := map[string]rdmadev.Number{}
	s := New(h, Options{Mode: ModeSysfs, Mknod: func(path string, n rdmadev.Number, _ os.FileMode) error {
		made[filepath.Base(path)] = n
		return os.WriteFile(path, nil, 0o600)
	}})
	devices := []sysfs.ClassDevice{{Name: "mlx5_0", Ports: []sysfs.ClassPort{{Number: 1, SMI: true}}}}
	files := func() []string {
		entries, err := os.ReadDir(h.RootPath("dev/infiniband"))
		require.NoError(t, err)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}

	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.Empty(t, files())
	require.Contains(t, s.Reason(), "no RDMA device files: cannot tell whether the kernel uses character major 120")

	procDevices := filepath.Join(prefix, "proc/devices")
	require.NoError(t, os.MkdirAll(filepath.Dir(procDevices), 0o755))
	require.NoError(t, os.WriteFile(procDevices, []byte("Character devices:\n 10 misc\n120 local\n\nBlock devices:\n"), 0o644))
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.Empty(t, files())
	require.Equal(t, "no RDMA device files: the kernel has a character driver on major 120, which they would take", s.Reason())
	require.NoError(t, s.leaveNICSlots())
	require.Empty(t, s.Reason(), "a node that left its NIC slots has no device files to lack")
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})

	require.NoError(t, os.WriteFile(procDevices, []byte("Character devices:\n 10 misc\n231 infiniband_verbs\n"), 0o644))
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.ElementsMatch(t, []string{"rdma_cm", "uverbs0"}, files())
	require.Equal(t, map[string]rdmadev.Number{"rdma_cm": rdmadev.RDMACM, "uverbs0": rdmadev.Verbs(0)}, made)
	require.Empty(t, s.Reason())
}

// The NRI plugin's placeholders are made only on a node that stages its
// RDMA device files, kept on every later render, bounded, and forgotten
// with the device files: on a kernel that uses Mokka's major, and when the
// node leaves its NIC slots.
func TestRDMAPlaceholdersLiveWithTheDeviceFiles(t *testing.T) {
	t.Parallel()
	prefix := t.TempDir()
	h := host.New(prefix)
	made := map[string]rdmadev.Number{}
	refuse := ""
	s := New(h, Options{Mode: ModeSysfs, Mknod: func(path string, n rdmadev.Number, _ os.FileMode) error {
		if filepath.Base(path) == refuse {
			return errors.New("mknod refused")
		}
		made[filepath.Base(path)] = n
		return os.WriteFile(path, nil, 0o600)
	}})
	devices := []sysfs.ClassDevice{{Name: "mlx5_0", Ports: []sysfs.ClassPort{{Number: 1}}}}
	files := func() []string {
		entries, err := os.ReadDir(h.RootPath("dev/infiniband"))
		require.NoError(t, err)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	procDevices := filepath.Join(prefix, "proc/devices")
	require.NoError(t, os.MkdirAll(filepath.Dir(procDevices), 0o755))
	setMajor := func(used bool) {
		body := "Character devices:\n 10 misc\n"
		if used {
			body += "120 local\n"
		}
		require.NoError(t, os.WriteFile(procDevices, []byte(body), 0o644))
	}

	require.ErrorContains(t, s.MakeRDMAPlaceholders([]string{"umad0"}), "stages no RDMA device files", "before the first render")

	setMajor(false)
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.NoError(t, s.MakeRDMAPlaceholders([]string{"umad0", "issm0"}))
	require.Equal(t, rdmadev.Placeholder, made["umad0"])
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.ElementsMatch(t, []string{"rdma_cm", "uverbs0", "umad0", "issm0"}, files(), "a render keeps the placeholders")

	// A request that fails part way keeps what it made, as another container
	// may bind it without asking: the plugin falls back for the requesting
	// container only.
	refuse = "umad1"
	require.ErrorContains(t, s.MakeRDMAPlaceholders([]string{"issm1", "umad1"}), "mknod refused")
	require.Contains(t, s.placeholders.names, "issm1")
	require.NotContains(t, s.placeholders.names, "umad1")
	refuse = ""
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.ElementsMatch(t, []string{"rdma_cm", "uverbs0", "umad0", "issm0", "issm1"}, files(), "a render keeps what a failed request made")
	// A name that isn't a file name is never kept, even where the path it
	// leads to exists.
	require.Error(t, s.MakeRDMAPlaceholders([]string{"../infiniband"}))
	require.NotContains(t, s.placeholders.names, "../infiniband")

	many := make([]string, 0, maxPlaceholders)
	for i := range maxPlaceholders {
		many = append(many, fmt.Sprintf("x%d", i))
	}
	require.ErrorContains(t, s.MakeRDMAPlaceholders(many[:maxPlaceholders-2]), "limit of 256")
	require.NoError(t, s.MakeRDMAPlaceholders(many[:maxPlaceholders-3]), "the names it keeps count once")
	require.NoError(t, s.MakeRDMAPlaceholders([]string{"umad0"}))

	setMajor(true)
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.Empty(t, files())
	require.ErrorContains(t, s.MakeRDMAPlaceholders([]string{"umad0"}), "stages no RDMA device files")
	setMajor(false)
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.ElementsMatch(t, []string{"rdma_cm", "uverbs0"}, files(), "placeholders went with the device files")

	require.NoError(t, s.MakeRDMAPlaceholders([]string{"umad0"}))
	require.NoError(t, s.leaveNICSlots())
	require.ErrorContains(t, s.MakeRDMAPlaceholders([]string{"umad0"}), "stages no RDMA device files", "a node off its NIC slots")
	s.stageDeviceFiles(h.Root, devices, sysfs.UMAD{})
	require.ElementsMatch(t, []string{"rdma_cm", "uverbs0"}, files())
}
