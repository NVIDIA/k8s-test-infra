// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package pcibus

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
)

func testHost(t *testing.T) *host.Host {
	t.Helper()
	return host.New(t.TempDir())
}

// stateWithTopology returns a State carrying one root complex and one device,
// with the h100 profile's PCI identity words so rendered attribute files are
// checkable against real values.
func stateWithTopology() *agent.State {
	return &agent.State{
		NodeShape: agent.NodeShape{
			Topology: agent.PCIeTopology{
				RootComplexes: []agent.RootComplex{
					{ID: "pci0000:00", NUMANode: 0, DeviceBDFs: []string{"0000:07:00.0"}},
				},
			},
		},
		Devices: []agent.DeviceSpec{
			{
				Index:          0,
				PCIBusID:       "0000:07:00.0",
				PCIDeviceID:    0x233010DE,
				PCISubsystemID: 0x16C110DE,
			},
		},
	}
}

// ─── Stage ───────────────────────────────────────────────────────────────────

func TestStage_RendersTopology(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))
	require.False(t, sim.Ready(), "Stage does not publish the NFD feature file")

	// Renderer writes a /sys/bus/pci/devices/<bdf> symlink under h.Root.
	symlink := h.RootPath("sys/bus/pci/devices/0000:07:00.0")
	_, err := os.Lstat(symlink)
	require.NoError(t, err, "sysfs BDF symlink must exist")
}

func TestStage_NopWhenNoTopology(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})
	state := &agent.State{} // no topology, no devices

	require.NoError(t, sim.Stage(t.Context(), state))
	require.False(t, sim.Ready(), "Stage does not publish the NFD feature file")

	sysDir := h.RootPath("sys")
	_, err := os.Stat(sysDir)
	require.True(t, os.IsNotExist(err), "sys/ must not be created when topology is empty")
}

func TestStage_Idempotent(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})
	state := stateWithTopology()

	require.NoError(t, sim.Stage(t.Context(), state))
	require.NoError(t, sim.Stage(t.Context(), state), "second Stage must not error")
}

// stateOnSecondSocket places one GPU behind pci0000:40 on NUMA node 1, so a
// copy that defaults the root or the node to the first one is caught.
func stateOnSecondSocket() *agent.State {
	return &agent.State{
		NodeShape: agent.NodeShape{
			Topology: agent.PCIeTopology{
				RootComplexes: []agent.RootComplex{
					{ID: "pci0000:40", NUMANode: 1, DeviceBDFs: []string{"0000:4a:00.0"}},
				},
			},
		},
		Devices: []agent.DeviceSpec{
			{Index: 0, PCIBusID: "0000:4a:00.0", PCIDeviceID: 0x233010DE, PCISubsystemID: 0x16C110DE},
		},
	}
}

// A reader confined to the driver root must be able to resolve both the
// PCIe root from the BDF link and the NUMA node from the file behind it.
func TestStage_RendersTreeUnderDriverRoot(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateOnSecondSocket()))

	sysfs, ok := os.DirFS(h.RootPath("driver/sys")).(fs.ReadLinkFS)
	require.True(t, ok)

	target, err := fs.ReadLink(sysfs, "bus/pci/devices/0000:4a:00.0")
	require.NoError(t, err)
	require.Equal(t, "devices/pci0000:40/0000:4a:00.0",
		filepath.Clean(filepath.Join("bus/pci/devices", target)))

	numa, err := fs.ReadFile(sysfs, "bus/pci/devices/0000:4a:00.0/numa_node")
	require.NoError(t, err)
	require.Equal(t, "1", strings.TrimSpace(string(numa)))
}

func TestStage_EmptiesDriverRootTreeWhenTopologyGoes(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateOnSecondSocket()))
	require.NoError(t, sim.Stage(t.Context(), &agent.State{}))

	entries, err := os.ReadDir(h.RootPath("driver", pcisysfs.PCIDevicesRelPath))
	require.NoError(t, err)
	require.Empty(t, entries, "the driver root still lists a withdrawn GPU")
}

// ─── Discard ─────────────────────────────────────────────────────────────────

func TestDiscard_NopWhenNotReady(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Discard(t.Context()))
}

func TestDiscard_EmptiesSysTree(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))
	require.NoError(t, sim.Discard(t.Context()))

	for _, rel := range []string{pcisysfs.SysDevicesRelPath, pcisysfs.PCIDevicesRelPath} {
		entries, err := os.ReadDir(filepath.Join(h.Root, rel))
		require.NoError(t, err)
		require.Empty(t, entries, "%s still carries a discarded profile", rel)
	}
}

// The CDI spec names the two served directories as mount sources, so a consumer
// container that outlives an agent restart reads whatever those inodes hold. If
// Discard replaces them the container is left on the removed ones, reading an
// empty tree no restage can reach.
func TestDiscard_KeepsTheDirectoriesTheCDISpecMounts(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))

	for _, rel := range []string{pcisysfs.SysDevicesRelPath, pcisysfs.PCIDevicesRelPath} {
		path := filepath.Join(h.Root, rel)
		before, err := os.Stat(path)
		require.NoError(t, err)

		require.NoError(t, sim.Discard(t.Context()))

		after, err := os.Stat(path)
		require.NoError(t, err, "%s must outlive the teardown", rel)
		require.True(t, os.SameFile(before, after), "%s was replaced rather than emptied", rel)
	}
}

// A running DRA plugin holds the driver root's directories, so Discard empties
// the copy in place, as it does the CDI-served tree.
func TestDiscard_EmptiesDriverRootTreeInPlace(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateOnSecondSocket()))

	for _, rel := range []string{pcisysfs.SysDevicesRelPath, pcisysfs.PCIDevicesRelPath} {
		path := h.RootPath("driver", rel)
		before, err := os.Stat(path)
		require.NoError(t, err)

		require.NoError(t, sim.Discard(t.Context()))

		after, err := os.Stat(path)
		require.NoError(t, err, "%s must outlive the teardown", rel)
		require.True(t, os.SameFile(before, after), "%s was replaced rather than emptied", rel)

		entries, err := os.ReadDir(path)
		require.NoError(t, err)
		require.Empty(t, entries, "%s still carries a discarded profile", rel)
	}
}

func TestDiscard_SysGoneIsNotError(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))

	// Removing sys/ before Discard: a teardown with nothing left to tear down
	// must still succeed.
	require.NoError(t, os.RemoveAll(h.RootPath("sys")))
	require.NoError(t, sim.Discard(t.Context()))
}

// ─── Apply / Revoke ──────────────────────────────────────────────────────────

func TestApply_WritesNFDFeatureFile(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Apply(t.Context(), nil))
	require.True(t, sim.Ready())

	data, err := os.ReadFile(h.EtcPath(nfdFeatureFile))
	require.NoError(t, err)
	require.Equal(t, "pci-10de.present=true\n", string(data))
}

// A host without NFD gets no feature file and is still ready; by default Apply
// writes the file.
func TestApplySkipNFD(t *testing.T) {
	t.Parallel()

	t.Run("skipped", func(t *testing.T) {
		t.Parallel()
		h := testHost(t)
		sim := New(h, Options{SkipNFD: true})

		require.NoError(t, sim.Apply(t.Context(), nil))
		require.True(t, sim.Ready(), "the PCI surfaces are published without the file")
		require.NoFileExists(t, h.EtcPath(nfdFeatureFile))
	})

	t.Run("written", func(t *testing.T) {
		t.Parallel()
		h := testHost(t)
		sim := New(h, Options{SkipNFD: false})

		require.NoError(t, sim.Apply(t.Context(), nil))
		data, err := os.ReadFile(h.EtcPath(nfdFeatureFile))
		require.NoError(t, err)
		require.Contains(t, string(data), "pci-10de.present=true")
	})
}

func TestRevoke_RemovesNFDFile(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Apply(t.Context(), nil))
	require.NoError(t, sim.Revoke(t.Context()))

	_, err := os.Stat(h.EtcPath(nfdFeatureFile))
	require.True(t, os.IsNotExist(err), "NFD feature file must be removed")
}

func TestRevoke_IdempotentWhenFileAbsent(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Revoke(t.Context()), "Revoke on absent file must not error")
}

func TestApply_Idempotent(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Apply(t.Context(), nil))
	require.NoError(t, sim.Apply(t.Context(), nil), "second Apply must not error")
}

// ─── Ready ───────────────────────────────────────────────────────────────────

func TestReady_FalseBeforeStage(t *testing.T) {
	sim := New(testHost(t), Options{})
	require.False(t, sim.Ready())
}

func TestReady_TrueAfterApply(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))
	require.False(t, sim.Ready())
	require.NoError(t, sim.Apply(t.Context(), nil))
	require.True(t, sim.Ready())
}

func TestReady_SurvivesDiscard(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))
	require.NoError(t, sim.Apply(t.Context(), nil))
	require.True(t, sim.Ready())

	require.NoError(t, sim.Discard(t.Context()))
	// Discard removes staged artifacts but does not withdraw published ones;
	// Revoke runs first during teardown and clears readiness.
	require.True(t, sim.Ready(), "Discard does not reset ready flag")
}

// A stage with a move records it, with the declared domains it was chosen
// for; a later stage on the same host that moves nothing removes the record,
// so no capture undoes a move the node no longer makes.
func TestStage_RemovesThePCIDomainRecordWhenNothingMoves(t *testing.T) {
	h := testHost(t)
	sim := New(h, Options{})
	moved := stateWithTopology()
	require.NoError(t, pcidomain.Apply(moved, pcidomain.Map{0: 1}))
	moved.PCIDomains = agent.PCIDomainState{Remaps: []agent.PCIDomainRemap{{From: "0000", To: "0001", Reason: "the host uses it"}}}
	require.NoError(t, sim.Stage(t.Context(), moved))
	record := h.RootPath(pcidomain.RecordFile)
	require.Equal(t, pcidomain.Map{0: 1}, pcidomain.Recorded(record, []uint16{0}))

	require.NoError(t, sim.Stage(t.Context(), stateWithTopology()))
	require.NoFileExists(t, record)
}
