// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/hostnic/fakehost"
)

func readStaged(t *testing.T, dir, bdf, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, bdf, name))
	require.NoError(t, err)
	return string(b)
}

// Each bound function gets its slot's NUMA node and its directory, read from
// the node's /sys; a slot without a NUMA node, or a function without a
// numa_node file, gets none.
func TestNUMAOverridesComeFromTheNodesSys(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, fakehost.Write(h.SysPath(), fakehost.FourNICs()))
	require.NoError(t, os.Remove(h.SysPath("devices/pci0000:00/0000:00:1c.1/0000:06:00.1/numa_node")))
	s := &Simulator{host: h}
	fn := func(bdf, rp string) agent.HostFunction {
		return agent.HostFunction{Address: bdf, Link: "../../../devices/pci0000:00/" + rp + "/" + bdf}
	}
	state := &agent.State{HostNICs: []agent.HostNIC{
		{Slot: "nic0", NUMANode: 0, Functions: []agent.HostFunction{fn("0000:05:00.0", "0000:00:1c.0"), fn("0000:05:00.1", "0000:00:1c.0")}},
		{Slot: "nic1", NUMANode: 1, Functions: []agent.HostFunction{fn("0000:06:00.0", "0000:00:1c.1"), fn("0000:06:00.1", "0000:00:1c.1")}},
		{Slot: "nic2", NUMANode: -1, Functions: []agent.HostFunction{fn("0000:07:00.0", "0000:00:1c.2")}},
		{Slot: "nic3", NUMANode: 1, Functions: []agent.HostFunction{
			{Address: "0000:08:00.0", Link: "../../../../etc"},
			// Inside /sys, with a numa_node, but not below /sys/devices.
			{Address: "0000:08:00.1", Link: "../../../class/fake/x"},
		}},
	}}
	require.NoError(t, os.MkdirAll(h.SysPath("class/fake/x"), 0o755))
	require.NoError(t, os.WriteFile(h.SysPath("class/fake/x/numa_node"), []byte("-1\n"), 0o644))
	require.Equal(t, map[string]numaOverride{
		"0000:05:00.0": {Node: 0, Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"},
		"0000:05:00.1": {Node: 0, Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.1"},
		"0000:06:00.0": {Node: 1, Dir: "devices/pci0000:00/0000:00:1c.1/0000:06:00.0"},
	}, s.numaOverrides(state))
}

// The directory holds the overrides. A changed node is written through the
// same inode, so a container that bound the file reads it. An override that
// goes first loses its directory record, so the plugin binds it no more but
// a bind it already handed out still has its source, then goes entirely once
// its grace is over, however many waves come before.
func TestNUMAOverridesAreWrittenInPlaceAndPruned(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "sys-numa")
	require.NoError(t, writeNUMAOverrides(dir, nil, t0))
	require.NoDirExists(t, dir, "a node that binds no NIC gets nothing")

	a := numaOverride{Node: 0, Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"}
	b := numaOverride{Node: 1, Dir: "devices/pci0000:00/0000:00:1c.2/0000:07:00.0"}
	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:05:00.0": a, "0000:07:00.0": b}, t0))
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"))
	require.Equal(t, a.Dir+"\n", readStaged(t, dir, "0000:05:00.0", "dir"))
	require.Equal(t, "1\n", readStaged(t, dir, "0000:07:00.0", "numa_node"))
	before := inode(t, filepath.Join(dir, "0000:07:00.0", "numa_node"))

	b.Node = 0
	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:07:00.0": b}, t0))
	require.Equal(t, "0\n", readStaged(t, dir, "0000:07:00.0", "numa_node"))
	require.Equal(t, before, inode(t, filepath.Join(dir, "0000:07:00.0", "numa_node")), "rewritten in place")
	require.NoFileExists(t, filepath.Join(dir, "0000:05:00.0", "dir"), "an unbound NIC's override is retired")
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"), "a retired override keeps its bind source for one wave")

	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:07:00.0": b}, t0.Add(retiredNUMAOverrideGrace-time.Second)))
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"), "a wave within the grace keeps the bind source")
	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:07:00.0": b}, t0.Add(retiredNUMAOverrideGrace)))
	require.NoDirExists(t, filepath.Join(dir, "0000:05:00.0"), "a retired override goes once its grace is over")

	later := t0.Add(2 * retiredNUMAOverrideGrace)
	require.NoError(t, writeNUMAOverrides(dir, nil, later))
	require.FileExists(t, filepath.Join(dir, "0000:07:00.0", "numa_node"))
	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:07:00.0": b}, later), "back within its grace")
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", "retired"))
	require.NoError(t, writeNUMAOverrides(dir, nil, later))
	require.NoError(t, writeNUMAOverrides(dir, nil, later.Add(retiredNUMAOverrideGrace)))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// A value that can't be written takes the function's directory record with
// it, so the plugin binds neither a stale value nor a missing one.
func TestANUMAOverrideWithoutItsValueHasNoRecord(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "sys-numa")
	o := numaOverride{Node: 1, Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0"}
	require.NoError(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:05:00.0": o}, time.Now()))
	require.FileExists(t, filepath.Join(dir, "0000:05:00.0", "dir"))

	value := filepath.Join(dir, "0000:05:00.0", "numa_node")
	require.NoError(t, os.Remove(value))
	require.NoError(t, os.Mkdir(value, 0o755)) // the rewrite fails
	require.Error(t, writeNUMAOverrides(dir, map[string]numaOverride{"0000:05:00.0": o}, time.Now()))
	require.NoFileExists(t, filepath.Join(dir, "0000:05:00.0", "dir"))
}
