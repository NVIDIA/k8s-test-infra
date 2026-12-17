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

// Each bound function gets its slot's NUMA node, its vpd where Mokka gives
// the slot its V3, and its directory, read from the node's /sys; a slot
// without either, or a file the function doesn't have, gets none.
func TestFunctionOverridesComeFromTheNodesSys(t *testing.T) {
	t.Parallel()
	h := host.New(t.TempDir())
	require.NoError(t, fakehost.Write(h.SysPath(), fakehost.FourNICs()))
	require.NoError(t, os.Remove(h.SysPath("devices/pci0000:00/0000:00:1c.1/0000:06:00.1/numa_node")))
	require.NoError(t, os.Remove(h.SysPath("devices/pci0000:00/0000:00:1c.2/0000:07:00.1/vpd")))
	s := &Simulator{host: h}
	fn := func(bdf, rp string, vpd []byte) agent.HostFunction {
		return agent.HostFunction{Address: bdf, Link: "../../../devices/pci0000:00/" + rp + "/" + bdf, VPD: vpd}
	}
	vpd := []byte("vpd with Mokka's V3")
	state := &agent.State{HostNICs: []agent.HostNIC{
		{Slot: "nic0", NUMANode: 0, Functions: []agent.HostFunction{fn("0000:05:00.0", "0000:00:1c.0", nil), fn("0000:05:00.1", "0000:00:1c.0", nil)}},
		{Slot: "nic1", NUMANode: 1, Functions: []agent.HostFunction{fn("0000:06:00.0", "0000:00:1c.1", nil), fn("0000:06:00.1", "0000:00:1c.1", nil)}},
		{Slot: "nic2", NUMANode: -1, MokkaV3: true, Functions: []agent.HostFunction{fn("0000:07:00.0", "0000:00:1c.2", vpd), fn("0000:07:00.1", "0000:00:1c.2", vpd)}},
		{Slot: "nic3", NUMANode: 1, Functions: []agent.HostFunction{
			{Address: "0000:08:00.0", Link: "../../../../etc"},
			// Inside /sys, with a numa_node, but not below /sys/devices.
			{Address: "0000:08:00.1", Link: "../../../class/fake/x"},
		}},
	}}
	require.NoError(t, os.MkdirAll(h.SysPath("class/fake/x"), 0o755))
	require.NoError(t, os.WriteFile(h.SysPath("class/fake/x/numa_node"), []byte("-1\n"), 0o644))
	numa := func(n string) map[string][]byte { return map[string][]byte{"numa_node": []byte(n + "\n")} }
	require.Equal(t, map[string]functionOverride{
		"0000:05:00.0": {Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0", Files: numa("0")},
		"0000:05:00.1": {Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.1", Files: numa("0")},
		"0000:06:00.0": {Dir: "devices/pci0000:00/0000:00:1c.1/0000:06:00.0", Files: numa("1")},
		"0000:07:00.0": {Dir: "devices/pci0000:00/0000:00:1c.2/0000:07:00.0", Files: map[string][]byte{"vpd": vpd}},
	}, s.functionOverrides(state))
}

// The directory holds the overrides. A changed file is written through the
// same inode, so a container that bound it reads the new content. What goes
// first leaves the record, so the plugin binds it no more but a bind it
// already handed out still has its source, then goes entirely once its
// grace is over, however many waves come before.
func TestFunctionOverridesAreWrittenInPlaceAndPruned(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "sys-overrides")
	require.NoError(t, writeFunctionOverrides(dir, nil, t0))
	require.NoDirExists(t, dir, "a node that binds no NIC gets nothing")

	a := functionOverride{Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0", Files: map[string][]byte{"numa_node": []byte("0\n")}}
	b := functionOverride{Dir: "devices/pci0000:00/0000:00:1c.2/0000:07:00.0",
		Files: map[string][]byte{"numa_node": []byte("1\n"), "vpd": []byte("vpd-1")}}
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:05:00.0": a, "0000:07:00.0": b}, t0))
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"))
	require.Equal(t, a.Dir+"\nnuma_node\n", readStaged(t, dir, "0000:05:00.0", "bind"))
	require.Equal(t, b.Dir+"\nnuma_node\nvpd\n", readStaged(t, dir, "0000:07:00.0", "bind"))
	require.Equal(t, "vpd-1", readStaged(t, dir, "0000:07:00.0", "vpd"))
	info, err := os.Stat(filepath.Join(dir, "0000:07:00.0", "vpd"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "vpd is root's only, as the kernel's")
	before := inode(t, filepath.Join(dir, "0000:07:00.0", "vpd"))

	b.Files["vpd"] = []byte("vpd-2")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, t0))
	require.Equal(t, "vpd-2", readStaged(t, dir, "0000:07:00.0", "vpd"))
	require.Equal(t, before, inode(t, filepath.Join(dir, "0000:07:00.0", "vpd")), "rewritten in place")
	require.NoFileExists(t, filepath.Join(dir, "0000:05:00.0", "bind"), "an unbound NIC's override is retired")
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"), "a retired override keeps its bind source")

	t1 := t0.Add(retiredOverrideGrace - time.Second)
	delete(b.Files, "vpd")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, t1))
	require.Equal(t, "0\n", readStaged(t, dir, "0000:05:00.0", "numa_node"), "a wave within the grace keeps the bind source")
	require.Equal(t, b.Dir+"\nnuma_node\n", readStaged(t, dir, "0000:07:00.0", "bind"), "a dropped file leaves the record")
	require.FileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"), "and keeps its bind source")

	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, t0.Add(retiredOverrideGrace)))
	require.NoDirExists(t, filepath.Join(dir, "0000:05:00.0"), "a retired override goes once its grace is over")
	require.FileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"), "a retired file keeps its own grace")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, t1.Add(retiredOverrideGrace)))
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"), "then goes")
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"+retiredSuffix))

	later := t0.Add(3 * retiredOverrideGrace)
	b.Files["vpd"] = []byte("vpd-3")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, later))
	delete(b.Files, "vpd")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, later))
	b.Files["vpd"] = []byte("vpd-4")
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, later), "a file back within its grace")
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"+retiredSuffix))
	require.Equal(t, b.Dir+"\nnuma_node\nvpd\n", readStaged(t, dir, "0000:07:00.0", "bind"))

	require.NoError(t, writeFunctionOverrides(dir, nil, later))
	require.FileExists(t, filepath.Join(dir, "0000:07:00.0", "numa_node"))
	numaOnly := functionOverride{Dir: b.Dir, Files: map[string][]byte{"numa_node": b.Files["numa_node"]}}
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": numaOnly}, later),
		"back within its grace with fewer files")
	require.FileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"), "a file the retired record listed keeps its grace")
	require.Equal(t, b.Dir+"\nnuma_node\n", readStaged(t, dir, "0000:07:00.0", "bind"))
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": numaOnly}, later.Add(retiredOverrideGrace)))
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", "vpd"))
	last := later.Add(2 * retiredOverrideGrace)
	require.NoError(t, writeFunctionOverrides(dir, nil, last))
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:07:00.0": b}, last), "an override back within its grace")
	require.NoFileExists(t, filepath.Join(dir, "0000:07:00.0", retiredMarker))
	require.NoError(t, writeFunctionOverrides(dir, nil, last))
	require.NoError(t, writeFunctionOverrides(dir, nil, last.Add(retiredOverrideGrace)))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// A file that can't be written leaves the record, which then lists only
// what was written, so the plugin binds neither a stale file nor a missing
// one; with nothing written there is no record.
func TestAFunctionOverrideWithoutItsFileHasNoRecordOfIt(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "sys-overrides")
	o := functionOverride{Dir: "devices/pci0000:00/0000:00:1c.0/0000:05:00.0",
		Files: map[string][]byte{"numa_node": []byte("1\n"), "vpd": []byte("vpd")}}
	require.NoError(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:05:00.0": o}, time.Now()))
	require.Equal(t, o.Dir+"\nnuma_node\nvpd\n", readStaged(t, dir, "0000:05:00.0", "bind"))

	vpd := filepath.Join(dir, "0000:05:00.0", "vpd")
	require.NoError(t, os.Remove(vpd))
	require.NoError(t, os.Mkdir(vpd, 0o755)) // the rewrite fails
	require.Error(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:05:00.0": o}, time.Now()))
	require.Equal(t, o.Dir+"\nnuma_node\n", readStaged(t, dir, "0000:05:00.0", "bind"))

	numa := filepath.Join(dir, "0000:05:00.0", "numa_node")
	require.NoError(t, os.Remove(numa))
	require.NoError(t, os.Mkdir(numa, 0o755))
	require.Error(t, writeFunctionOverrides(dir, map[string]functionOverride{"0000:05:00.0": o}, time.Now()))
	require.NoFileExists(t, filepath.Join(dir, "0000:05:00.0", "bind"))
}
