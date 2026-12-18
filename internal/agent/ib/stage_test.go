// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package ib

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
)

// testNetwork is a fully-resolved shape, as FileSource.compileNetwork produces.
func testNetwork() agent.NetworkShape {
	return agent.NetworkShape{
		IBEnabled:        true,
		HCACount:         2,
		HCAType:          "MT4129",
		FWVersion:        "28.40.1000",
		HWRev:            "0x0",
		BoardID:          "MT_0000000838",
		NodeDescTemplate: "{node_name} mlx5_{idx}",
		LinkLayer:        "InfiniBand",
		RateGbps:         400,
		PortState:        "ACTIVE",
		PhysState:        "LinkUp",
		GUIDPrefix:       "9b88c2:0300:ab",
	}
}

func testState(net agent.NetworkShape) *agent.State {
	return &agent.State{
		Node:      agent.NodeMeta{NodeName: "node-0"},
		NodeShape: agent.NodeShape{NumGPUs: 2, Network: net},
	}
}

func newTestHost(t *testing.T) *host.Host {
	t.Helper()
	return host.New(t.TempDir())
}

// isolateSources points the image-path package vars at empty temp dirs so a
// test never depends on what the machine running it happens to have installed.
func isolateSources(t *testing.T) {
	t.Helper()
	empty := t.TempDir()
	t.Cleanup(func(orig ...string) func() {
		return func() {
			toolBundleRoot, shimGlob, verbsConfDir, checkFabric = orig[0], orig[1], orig[2], orig[3]
		}
	}(toolBundleRoot, shimGlob, verbsConfDir, checkFabric))

	toolBundleRoot = filepath.Join(empty, "nvml-mock-ib")
	shimGlob = filepath.Join(empty, "lib", "libibmock*.so*")
	verbsConfDir = filepath.Join(empty, "libibverbs.d")
	checkFabric = filepath.Join(empty, "check-fabric")
}

func TestStage_RendersSysfsTree(t *testing.T) {
	isolateSources(t)
	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})

	require.NoError(t, s.Stage(t.Context(), testState(testNetwork())))
	require.True(t, s.Ready())

	ca := h.RootPath("ib/sys/class/infiniband/mlx5_0")
	for _, attr := range []string{"node_type", "fw_ver", "board_id", "node_desc", "hw_rev"} {
		require.FileExists(t, filepath.Join(ca, attr))
	}
	for _, attr := range []string{"state", "phys_state", "rate", "lid"} {
		require.FileExists(t, filepath.Join(ca, "ports/1", attr))
	}
	for _, dir := range []string{"gids", "pkeys", "counters", "gid_attrs"} {
		require.DirExists(t, filepath.Join(ca, "ports/1", dir))
	}

	// HCACount drives how many CAs appear, independent of GPU count.
	require.DirExists(t, h.RootPath("ib/sys/class/infiniband/mlx5_1"))
	require.NoDirExists(t, h.RootPath("ib/sys/class/infiniband/mlx5_2"))
}

func TestStage_ProfileValuesReachSysfs(t *testing.T) {
	isolateSources(t)
	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})

	require.NoError(t, s.Stage(t.Context(), testState(testNetwork())))

	ca := h.RootPath("ib/sys/class/infiniband/mlx5_0")
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(ca, rel))
		require.NoError(t, err)
		return string(b)
	}
	require.Contains(t, read("fw_ver"), "28.40.1000")
	require.Contains(t, read("board_id"), "MT_0000000838")
	require.Contains(t, read("node_desc"), "node-0")
	require.Contains(t, read("ports/1/state"), "ACTIVE")
	require.Contains(t, read("ports/1/phys_state"), "LinkUp")
}

func TestStage_PlacesHCAsBesideTheirGPUs(t *testing.T) {
	isolateSources(t)
	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})

	state := testState(testNetwork())
	state.Devices = []agent.DeviceSpec{{PCIBusID: "0000:07:00.0"}, {PCIBusID: "0000:87:00.0"}}
	state.Switches = []agent.SwitchSpec{{PCIBusID: "0000:08:00.0"}}
	state.NodeShape.Topology.RootComplexes = []agent.RootComplex{
		{ID: "pci0000:00", NUMANode: 0, DeviceBDFs: []string{"0000:07:00.0", "0000:08:00.0"}},
		{ID: "pci0000:80", NUMANode: 1, DeviceBDFs: []string{"0000:87:00.0"}},
	}
	require.NoError(t, s.Stage(t.Context(), state))

	read := func(rel string) string {
		b, err := os.ReadFile(h.RootPath("ib/sys/class/infiniband", rel))
		require.NoError(t, err)
		return string(b)
	}
	// The switch holds the bus after GPU 0, so its HCA takes the next one.
	require.Contains(t, read("mlx5_0/device/uevent"), "PCI_SLOT_NAME=0000:09:00.0\n")
	require.Equal(t, "0\n", read("mlx5_0/device/numa_node"))
	require.Contains(t, read("mlx5_1/device/uevent"), "PCI_SLOT_NAME=0000:88:00.0\n")
	require.Equal(t, "1\n", read("mlx5_1/device/numa_node"))
}

func TestStage_IsIdempotent(t *testing.T) {
	isolateSources(t)
	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})
	state := testState(testNetwork())

	require.NoError(t, s.Stage(t.Context(), state))
	first := snapshotTree(t, h.RootPath("ib"))

	require.NoError(t, s.Stage(t.Context(), state))
	require.Equal(t, first, snapshotTree(t, h.RootPath("ib")))
}

func TestStage_DisabledTierStagesShimsOnly(t *testing.T) {
	cases := []struct {
		name string
		mode Mode
		net  agent.NetworkShape
	}{
		{"mode off", ModeOff, testNetwork()},
		{"ib disabled in profile", ModeFull, agent.NetworkShape{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateSources(t)
			seedImageSources(t)
			h := newTestHost(t)
			s := New(h, Options{Mode: c.mode})

			require.NoError(t, s.Stage(t.Context(), testState(c.net)))
			require.True(t, s.Ready(), "a no-op stage is still ready")

			// The root is created but left empty, masking any real host IB.
			require.DirExists(t, h.RootPath("ib"))
			require.NoDirExists(t, h.RootPath("ib/sys/class/infiniband"))

			// The NRI plugin preloads the shims whatever the tier, so they have
			// to resolve here too. The tools they serve stay behind.
			require.FileExists(t, h.RootPath("driver/usr/local/lib/libibmockumad.so.1"))
			require.NoFileExists(t, h.RootPath("driver/usr/bin/ibstat"))
		})
	}
}

func TestStage_CopiesToolsShimsAndConfig(t *testing.T) {
	isolateSources(t)
	seedImageSources(t)

	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})
	require.NoError(t, s.Stage(t.Context(), testState(testNetwork())))

	require.FileExists(t, h.RootPath("driver/usr/bin/ibstat"))
	require.FileExists(t, h.RootPath("driver/usr/lib64/libibmad.so.5"))
	require.FileExists(t, h.RootPath("driver/usr/local/lib/libibmockumad.so.1"))
	require.FileExists(t, h.RootPath("driver/etc/libibverbs.d/mlx5.driver"))
	require.FileExists(t, h.RootPath("driver/usr/bin/check-fabric"))
}

// An unpacked release keeps the image layout under its payload root: the tools,
// their libraries, the shims and check-fabric are staged from there, and
// discarding reads the same bundle to find what it staged.
func TestStage_CopiesFromPayloadRoot(t *testing.T) {
	t.Parallel()
	h := newTestHost(t)
	h.Payload = t.TempDir()
	// ibswitches is no fallback tool, so only the bundle stages or removes it.
	staged := map[string]string{
		"usr/local/nvml-mock-ib/bin/ibswitches":      "driver/usr/bin/ibswitches",
		"usr/local/nvml-mock-ib/lib64/libibmad.so.5": "driver/usr/lib64/libibmad.so.5",
		"usr/local/lib/libibmockumad.so.1":           "driver/usr/local/lib/libibmockumad.so.1",
		"usr/local/bin/check-fabric":                 "driver/usr/bin/check-fabric",
	}
	for src := range staged {
		path := filepath.Join(h.Payload, src)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(src), 0o755))
	}

	require.NoError(t, stageIBTools(h))
	require.NoError(t, stageIBShims(h))
	require.NoError(t, stageCheckFabric(h))

	for src, dst := range staged {
		data, err := os.ReadFile(h.RootPath(dst))
		require.NoError(t, err, dst)
		require.Equal(t, src, string(data), dst)
	}

	require.NoError(t, discardTools(h))
	require.NoFileExists(t, h.RootPath("driver/usr/bin/ibswitches"))
	require.NoFileExists(t, h.RootPath("driver/usr/lib64/libibmad.so.5"))
}

// Absent image sources are not an error: images are built without the IB stack.
func TestStage_ToleratesMissingImageSources(t *testing.T) {
	isolateSources(t)
	h := newTestHost(t)
	s := New(h, Options{Mode: ModeSysfs})

	require.NoError(t, s.Stage(t.Context(), testState(testNetwork())))
	require.True(t, s.Ready())
	require.NoFileExists(t, h.RootPath("driver/usr/bin/check-fabric"))
}

// seedImageSources fabricates the container-image layout bundle-ib-tools.sh
// produces, so the copy paths are exercised without a real IB install.
func seedImageSources(t *testing.T) {
	t.Helper()
	write := func(path string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("elf"), 0o755))
	}
	write(filepath.Join(toolBundleRoot, "bin", "ibstat"))
	write(filepath.Join(toolBundleRoot, "bin", "iblinkinfo"))
	write(filepath.Join(toolBundleRoot, "lib64", "libibmad.so.5"))
	write(filepath.Join(filepath.Dir(shimGlob), "libibmockumad.so.1"))
	write(filepath.Join(verbsConfDir, "mlx5.driver"))
	write(checkFabric)
}

// snapshotTree maps every file under root to its contents and every link to its
// target, so an idempotency check compares bytes rather than mtimes.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(p)
			out[rel] = "-> " + target
			return linkErr
		}
		b, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		out[rel] = string(b)
		return nil
	}))
	return out
}

// A profile that turns InfiniBand off has to take the HCAs and tools an earlier
// profile staged with it; the tree sits on a host mount that outlives the edit.
func TestStage_RetractsWhenProfileDisablesIB(t *testing.T) {
	isolateSources(t)
	seedImageSources(t)

	h := newTestHost(t)
	s := New(h, Options{Mode: ModeFull, SocketPath: filepath.Join(t.TempDir(), "s.sock")})
	ctx := t.Context()

	require.NoError(t, s.Stage(ctx, testState(testNetwork())))
	require.DirExists(t, h.RootPath("ib/sys/class/infiniband/mlx5_0"))
	require.FileExists(t, h.RootPath("driver/usr/bin/ibstat"))

	require.NoError(t, s.Stage(ctx, testState(agent.NetworkShape{})))

	require.NoDirExists(t, h.RootPath("ib/sys/class/infiniband"))
	require.NoFileExists(t, h.RootPath("driver/usr/bin/ibstat"))
	require.NoFileExists(t, h.RootPath("driver/usr/lib64/libibmad.so.5"))
	require.NoFileExists(t, h.RootPath("driver/usr/bin/check-fabric"))
	require.NoDirExists(t, h.RootPath("driver/etc/libibverbs.d"))

	// The shims and the empty root outlive the retraction: the NRI plugin
	// preloads the shims on every tier, and an empty root masks any real host IB.
	require.DirExists(t, h.RootPath("ib"))
	require.FileExists(t, h.RootPath("driver/usr/local/lib/libibmockumad.so.1"))
}

// Retraction has to release the daemon too, or readiness waits forever on one
// serving HCAs the profile no longer declares.
func TestStage_RetractionReleasesTheDaemon(t *testing.T) {
	isolateSources(t)
	seedImageSources(t)

	h := newTestHost(t)
	s := New(h, Options{Mode: ModeFull, SocketPath: filepath.Join(t.TempDir(), "s.sock")})
	ctx := t.Context()

	require.NoError(t, s.Stage(ctx, testState(testNetwork())))
	require.True(t, s.daemonExpected(), "a declared fabric expects the daemon")
	require.False(t, s.Ready(), "readiness waits on a daemon that has not started")

	require.NoError(t, s.Stage(ctx, testState(agent.NetworkShape{})))
	require.NoError(t, s.Reload(ctx, testState(agent.NetworkShape{})))

	require.False(t, s.daemonExpected(), "a retracted fabric expects no daemon")
	require.Len(t, s.restart, 1, "the running daemon must be signalled to stop")
	require.True(t, s.Ready(), "readiness must not wait on a daemon that should not run")
}

// ModeOff is the other half of the tier gate: the chart can select it on a
// profile that does declare InfiniBand, and then nothing may be rendered.
func TestStage_ModeOffRendersNothingForEnabledProfile(t *testing.T) {
	isolateSources(t)
	seedImageSources(t)

	h := newTestHost(t)
	s := New(h, Options{Mode: ModeOff})

	require.NoError(t, s.Stage(t.Context(), testState(testNetwork())))

	require.NoDirExists(t, h.RootPath("ib/sys/class/infiniband"))
	require.NoFileExists(t, h.RootPath("driver/usr/bin/ibstat"))
	require.FileExists(t, h.RootPath("driver/usr/local/lib/libibmockumad.so.1"))
}
