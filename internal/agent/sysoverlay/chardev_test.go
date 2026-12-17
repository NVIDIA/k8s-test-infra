// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// charDevices renders two RDMA devices' character devices as the NIC tree
// and ib do: per device a verbs class link and a umad entry, and an issm
// entry for the first one.
func (f *fixture) charDevices() {
	f.t.Helper()
	f.rdmaDevice("mlx5_0")
	verbs := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandVerbsRelPath)
	f.mkdir(verbs)
	require.NoError(f.t, os.WriteFile(filepath.Join(verbs, "abi_version"), []byte("6\n"), 0o644))
	for i, device := range []string{"mlx5_0", "mlx5_1"} {
		uverbs := "uverbs" + string(rune('0'+i))
		f.render(filepath.Join(nicPath, "infiniband_verbs", uverbs, "ibdev"), device+"\n")
		require.NoError(f.t, os.Symlink("../../devices/"+nicPath+"/infiniband_verbs/"+uverbs, filepath.Join(verbs, uverbs)))
		f.madEntry("umad"+string(rune('0'+i)), device)
	}
	f.madEntry("issm0", "mlx5_0")
}

func (f *fixture) madEntry(entry, device string) {
	f.t.Helper()
	dir := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandMADRelPath, entry)
	f.mkdir(dir)
	for name, value := range map[string]string{"ibdev": device + "\n", "port": "1\n"} {
		require.NoError(f.t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644))
	}
	require.NoError(f.t, os.WriteFile(filepath.Join(filepath.Dir(dir), "abi_version"), []byte("5\n"), 0o644))
}

// staged lists the staging directory, which a retry may have cleared.
func (f *fixture) staged() []string {
	f.t.Helper()
	entries, err := os.ReadDir(f.host.RootPath(syslayer.StagingRelPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(f.t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (f *fixture) layerHas(rel string) bool {
	_, err := os.Lstat(f.layer(rel))
	return err == nil
}

var (
	umad0   = filepath.Join(syslayer.ClassInfinibandMADRelPath, "umad0")
	issm0   = filepath.Join(syslayer.ClassInfinibandMADRelPath, "issm0")
	umad1   = filepath.Join(syslayer.ClassInfinibandMADRelPath, "umad1")
	uverbs0 = filepath.Join(syslayer.ClassInfinibandVerbsRelPath, "uverbs0")
	uverbs1 = filepath.Join(syslayer.ClassInfinibandVerbsRelPath, "uverbs1")
)

// On a node that lacks the RDMA classes, a missing character device fault
// takes the device's umad, issm and uverbs entries out of the layer and
// leaves every other entry, the class files and the rendered tree as they
// are. A re-render keeps them out. Once the fault clears they come back
// whole, with nothing left in staging.
func TestAMissingCharDeviceFaultTakesTheDevicesEntriesOutOfTheLayer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.charDevices()
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	for _, rel := range []string{umad0, issm0, umad1, uverbs0, uverbs1} {
		require.True(t, f.layerHas(rel), rel)
	}

	f.setMissing("mlx5_0")
	sim.FollowNICFaults(t.Context())
	for _, rel := range []string{umad0, issm0, uverbs0} {
		require.False(t, f.layerHas(rel), "%s is mlx5_0's", rel)
		require.FileExists(t, filepath.Join(f.host.Root, "sys", rel, "ibdev"), "the rendered tree keeps %s", rel)
	}
	for _, rel := range []string{umad1, uverbs1,
		filepath.Join(syslayer.ClassInfinibandMADRelPath, "abi_version"),
		filepath.Join(syslayer.ClassInfinibandVerbsRelPath, "abi_version"),
		filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_0")} {
		require.True(t, f.layerHas(rel), "%s stays", rel)
	}
	require.FileExists(t, f.layer(filepath.Join(syslayer.DevicesRelPath, nicPath, "infiniband_verbs", "uverbs0", "ibdev")),
		"the verbs device itself stays below its function")

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.False(t, f.layerHas(umad0), "a re-render keeps the fault")
	require.False(t, f.layerHas(uverbs0), "a re-render keeps the fault")

	f.setMissing()
	sim.FollowNICFaults(t.Context())
	require.Equal(t, "mlx5_0\n", read(t, f.layer(filepath.Join(umad0, "ibdev"))))
	require.Equal(t, "1\n", read(t, f.layer(filepath.Join(issm0, "port"))))
	require.Equal(t, "mlx5_0\n", read(t, f.layer(filepath.Join(uverbs0, "ibdev"))))
	info, err := os.Stat(f.layer(umad0))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the entry comes back with the rendered mode")
	require.Empty(t, f.staged(), "nothing is left in staging")
}

// A fault in force when the agent starts keeps the entries out of the layer
// from the first pass, so a restart never shows them for a moment.
func TestAMissingCharDeviceFaultHoldsAcrossARestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.charDevices()
	f.setMissing("mlx5_1")
	require.NoError(t, f.simulator(true).Apply(t.Context(), nicNode()))
	require.False(t, f.layerHas(umad1))

	restarted := f.simulator(true)
	require.NoError(t, restarted.Apply(t.Context(), nicNode()))
	require.False(t, f.layerHas(umad1))
	require.False(t, f.layerHas(uverbs1))
	require.True(t, f.layerHas(umad0))
}

// An agent that stopped while it built an entry in staging leaves it there;
// the next agent clears staging before its first pass writes the layer.
func TestStagingLeftOverFromACrashIsCleared(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.charDevices()
	leftover := filepath.Join(f.host.RootPath(syslayer.StagingRelPath), "umad0123")
	require.NoError(t, os.MkdirAll(leftover, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(leftover, "ibdev"), []byte("mlx5_0\n"), 0o644))

	require.NoError(t, f.simulator(true).Apply(t.Context(), nicNode()))
	require.NoDirExists(t, leftover)
}

// An entry that fails to build in staging leaves nothing there and never
// reaches the layer.
func TestAnEntryThatFailsToBuildLeavesNothingInStaging(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	f := newFixture(t)
	f.charDevices()
	sim := f.newSimulator(true)
	src := filepath.Join(f.host.Root, "sys", umad0)
	unreadable := filepath.Join(src, "port")
	require.NoError(t, os.Chmod(unreadable, 0o000))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })

	dst := filepath.Join(t.TempDir(), "umad0")
	require.ErrorIs(t, sim.addEntry(src, dst), fs.ErrPermission)
	require.NoDirExists(t, dst)
	require.Empty(t, f.staged(), "the failed build is removed from staging")
}

// A class the node's kernel has is overlaid, not bound, so the layer keeps
// every entry there: the fault applier reports the fault as not applied.
func TestAClassTheNodeHasKeepsTheEntries(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.charDevices()
	f.nodeRDMA()
	f.nodeVerbs()
	f.setMissing("mlx5_0")
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.True(t, f.layerHas(uverbs0), "the node has infiniband_verbs")
	require.False(t, f.layerHas(umad0), "the node lacks infiniband_mad")
}

// Faults that leave the character devices alone, such as a growing counter
// that signals every second, don't serve the layer again.
func TestFollowsOnlyAChangeOfTheMissingCharDevices(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.charDevices()
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoError(t, os.RemoveAll(f.layer(umad1)))
	sim.FollowNICFaults(t.Context())
	require.False(t, f.layerHas(umad1), "the same faults: the layer is not served again")

	f.setMissing("mlx5_0")
	sim.FollowNICFaults(t.Context())
	require.True(t, f.layerHas(umad1))
	require.False(t, f.layerHas(umad0))
}
