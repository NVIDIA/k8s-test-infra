// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package sysoverlay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/health"
	"github.com/NVIDIA/k8s-test-infra/internal/liveports"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/staginggate"
	"github.com/NVIDIA/k8s-test-infra/internal/syslayer"
)

// Synthetic PCI addresses: a GPU root complex and a NIC behind a switch.
const (
	gpuRC   = "pci0008:00"
	gpuBDF  = "0008:06:00.0"
	nicRC   = "pci0003:00"
	nicBDF  = "0003:03:00.0"
	nicPath = nicRC + "/0003:00:00.0/0003:01:00.0/0003:02:00.0/" + nicBDF
)

func nicNode() *agent.State {
	return &agent.State{NICs: nicstate.NICs{Instances: []nicstate.Instance{{}}}}
}

type fixture struct {
	t      *testing.T
	host   *host.Host
	mu     sync.Mutex // guards probed and refuse, which a retry reads
	probed int
	refuse error
	events *events
	lock   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, host: host.New(t.TempDir()), events: &events{}}
	// pcibus' rendered tree.
	f.render(filepath.Join(gpuRC, gpuBDF, "vendor"), "0x10de\n")
	f.render(filepath.Join(nicPath, "vendor"), "0x15b3\n")
	f.lookup(gpuBDF, gpuRC+"/"+gpuBDF)
	f.lookup(nicBDF, nicPath)
	// The node's own /sys: its devices and the kernel's entry for one port.
	f.mkdir(f.host.SysPath("devices/pci0000:00"))
	f.mkdir(f.host.SysPath(syslayer.NetRelPath, "enp3s0f0np0"))
	return f
}

func (f *fixture) simulator(enabled bool) *Simulator {
	sim := f.newSimulator(enabled)
	// Stops a pending retry before the temporary directory goes.
	f.t.Cleanup(func() { _ = sim.Discard(context.Background()) })
	return sim
}

func (f *fixture) newSimulator(enabled bool) *Simulator {
	return New(f.host, Options{Enabled: enabled, Events: f.events, ProbeRetry: time.Millisecond, StagingLockPath: f.lock, Probe: func(layer, node string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.probed++
		require.Equal(f.t, filepath.Join(syslayer.Dir(f.host.Root), "devices"), layer)
		require.Equal(f.t, f.host.SysPath("devices"), node)
		return f.refuse
	}})
}

func (f *fixture) setRefuse(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = err
}

func (f *fixture) render(rel, content string) {
	f.t.Helper()
	path := filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath, rel)
	f.mkdir(filepath.Dir(path))
	require.NoError(f.t, os.WriteFile(path, []byte(content), 0o644))
}

func (f *fixture) lookup(bdf, rel string) {
	f.t.Helper()
	dir := filepath.Join(f.host.Root, pcisysfs.PCIDevicesRelPath)
	f.mkdir(dir)
	require.NoError(f.t, os.Symlink("../../../devices/"+rel, filepath.Join(dir, bdf)))
}

func (f *fixture) ports(ports ...liveports.Port) {
	f.t.Helper()
	require.NoError(f.t, liveports.Write(liveports.Path(f.host.Root), ports))
}

func (f *fixture) mkdir(path string) {
	f.t.Helper()
	require.NoError(f.t, os.MkdirAll(path, 0o755))
}

func (f *fixture) layer(rel string) string { return filepath.Join(syslayer.Dir(f.host.Root), rel) }

// component is the sys-overlay entry the simulator put on its Board.
func component(sim *Simulator) health.Probe {
	var probe health.Probe
	sim.opts.Board.Merge(&probe)
	return probe.Components[name]
}

func port(name, function string) liveports.Port {
	return liveports.Port{Name: name, MAC: "02:00:00:00:00:01", Function: function}
}

func TestServesTheRenderedTreeAndEachLivePort(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.ports(port("enp3s0f0np0", nicBDF), port("enp3s0f1np1", "0003:03:00.1"))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))
	require.Equal(t, "0x10de\n", read(t, f.layer("devices/"+gpuRC+"/"+gpuBDF+"/vendor")))
	require.Equal(t, "0x15b3\n", read(t, f.layer("devices/"+nicPath+"/vendor")))
	require.NoDirExists(t, f.layer("devices/pci0000:00"), "the layer only adds: nothing of the node's is copied")
	link, err := os.Readlink(f.layer("bus/pci/devices/" + nicBDF))
	require.NoError(t, err)
	require.Equal(t, "../../../devices/"+nicPath, link)

	// The device link resolves, inside the layer, to the NIC wherever the
	// rendered tree put it.
	device := f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0", "device"))
	link, err = os.Readlink(device)
	require.NoError(t, err)
	require.Equal(t, "../../../"+nicPath, link)
	require.Equal(t, "0x15b3\n", read(t, filepath.Join(device, "vendor")))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f1np1")), "no interface on the node, so not listed")
	require.Equal(t, health.OK(), component(sim))
}

// An overlay keeps serving the old content of a lower entry that was
// deleted and created again, so a running consumer sees a change only if
// the layer changes it in place.
func TestChangesTheLayerInPlace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.ports(port("enp3s0f0np0", nicBDF))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	vendor := f.layer("devices/" + gpuRC + "/" + gpuBDF + "/vendor")
	before := inode(t, vendor)
	link := f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0", "device"))
	linkBefore := inode(t, link)
	unchanged := f.layer("devices/" + nicPath + "/vendor")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(unchanged, past, past))

	f.render(filepath.Join(gpuRC, gpuBDF, "vendor"), "0x10df\n")
	f.render(filepath.Join(gpuRC, "0008:07:00.0", "vendor"), "0x10de\n")
	require.NoError(t, sim.Apply(t.Context(), nicNode()))

	require.Equal(t, "0x10df\n", read(t, vendor))
	require.Equal(t, before, inode(t, vendor), "rewritten through the same inode")
	require.Equal(t, linkBefore, inode(t, link), "an unchanged link is left alone")
	info, err := os.Stat(unchanged)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(past), "a file whose content is right is not written again, so a reader never catches it mid-write")
	require.DirExists(t, f.layer("devices/"+gpuRC+"/0008:07:00.0"))

	// A function the renderer drops goes from the layer too.
	require.NoError(t, os.RemoveAll(filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath, gpuRC, "0008:07:00.0")))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer("devices/"+gpuRC+"/0008:07:00.0"))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, 1, f.probed, "the kernel is probed until it accepts once")
}

func TestReportsAPortWithoutItsFunction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mkdir(f.host.SysPath(syslayer.NetRelPath, "enp9s0f0np0"))
	f.ports(port("enp3s0f0np0", nicBDF), port("enp9s0f0np0", "0009:03:00.0"))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.DirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp9s0f0np0")))
	report := component(sim)
	require.False(t, report.OK, "a port without its device link degrades the surface")
	require.Equal(t, "no device link for enp9s0f0np0: the rendered tree lacks the PCI function", report.Reason)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"Warning " + ReasonUnlinked + ": selected containers see these ports without a device link: " + report.Reason}, f.events.list(), "one Event per change")
}

// A mount the runtime rejects fails the container, so the plugin gets no
// marker until the kernel accepts sysfs as an overlay lower layer. The
// simulator probes again by itself, without the agent restaging anything.
func TestReportsAKernelThatRefusesTheOverlay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	refused := errors.New("the kernel refuses /sys/devices as an overlay lower layer: invalid argument")
	f.setRefuse(refused)
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()), "a refused overlay never fails the agent")
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
	require.NoDirExists(t, f.layer("devices/"+gpuRC))
	require.Equal(t, health.Probe{Reason: refused.Error()}, component(sim))
	unavailable := "Warning " + ReasonUnavailable + ": selected containers get the node's /sys, without the simulated PCI tree: " + refused.Error()
	require.Equal(t, []string{unavailable}, f.events.list())

	f.setRefuse(nil)
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond)
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))
	require.DirExists(t, f.layer("devices/"+gpuRC))
	require.Equal(t, []string{unavailable, "Normal " + ReasonAvailable + ": selected containers get the merged /sys"}, f.events.list(), "one Event per change")
}

// A retry never copies the rendered tree while the agent restages it.
func TestRetryWaitsForStaging(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.lock = filepath.Join(t.TempDir(), staginggate.FileName)
	f.setRefuse(errors.New("refused"))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))

	staging, err := staginggate.Exclusive(t.Context(), f.lock)
	require.NoError(t, err)
	f.setRefuse(nil)
	time.Sleep(50 * time.Millisecond)
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root), "no retry while the agent stages")

	sim.mu.Lock()
	delay := sim.retry
	sim.mu.Unlock()
	require.Equal(t, 2*time.Millisecond, delay, "a busy gate is no refusal: only the one refusal doubled the delay")

	require.NoError(t, staging.Close())
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond)
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))
}

// The lookup links point into the root complexes, so a layer whose root
// complexes could not be copied gets neither the links nor the marker. The
// node reports it and tries again by itself; a marker from an earlier pass
// goes, because it would stand over a half-updated layer.
func TestNoMarkerWithoutTheRootComplexes(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permissions")
	}
	f := newFixture(t)
	unreadable := filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath, gpuRC, gpuBDF, "vendor")
	require.NoError(t, os.Chmod(unreadable, 0))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
	require.NoFileExists(t, f.layer("bus/pci/devices/"+gpuBDF))
	report := component(sim)
	require.False(t, report.OK)
	require.Contains(t, report.Reason, "copy the root complexes")
	require.Equal(t, []string{"Warning " + ReasonUnavailable + ": selected containers get the node's /sys, without the simulated PCI tree: " + report.Reason}, f.events.list())

	require.NoError(t, os.Chmod(unreadable, 0o644))
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond, "the retry serves the layer")
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))

	require.NoError(t, os.Chmod(unreadable, 0))
	require.NoError(t, sim.Apply(t.Context(), nicNode()), "a later pass that fails")
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root), "the marker from the earlier pass goes")
	require.NoError(t, os.Chmod(unreadable, 0o644))
}

// A Stage wave that fails can leave the rendered tree half written, and the
// agent then applies nothing, so a retry leaves the layer alone.
func TestNoRetryAfterAFailedStage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.setRefuse(errors.New("refused"))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoError(t, sim.Stage(t.Context(), nicNode()), "a wave the agent never applies")

	f.setRefuse(nil)
	time.Sleep(50 * time.Millisecond)
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
	require.NoDirExists(t, f.layer("devices/"+gpuRC))

	require.NoError(t, sim.Apply(t.Context(), nicNode()), "the next successful wave")
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))
}

// After the agent stops, a pending retry changes nothing.
func TestNoRetryAfterTheAgentStops(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.setRefuse(errors.New("refused"))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoError(t, sim.Discard(t.Context()))

	f.setRefuse(nil)
	time.Sleep(50 * time.Millisecond)
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
}

func TestOffWithoutNICSlotsOrWithTheGateOff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		enabled bool
		state   *agent.State
		reason  string
	}{
		{"gate off", false, nicNode(), "off: the NodeNetworkSurfaces feature gate is off"},
		{"GPU-only profile", true, &agent.State{}, "off: the profile declares no NIC slots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.ports(port("enp3s0f0np0", nicBDF))
			require.NoError(t, f.simulator(true).Apply(t.Context(), nicNode()))
			sim := f.simulator(tc.enabled)

			require.NoError(t, sim.Apply(t.Context(), tc.state))
			require.NoFileExists(t, syslayer.ReadyPath(f.host.Root), "without the marker the plugin mounts nothing")
			require.NoDirExists(t, f.layer("devices/"+gpuRC))
			require.NoFileExists(t, f.layer("bus/pci/devices/"+nicBDF))
			// Running consumers have these as lower layers.
			require.DirExists(t, f.layer("devices"))
			require.DirExists(t, f.layer("bus/pci/devices"))
			require.Equal(t, health.Probe{OK: true, Reason: tc.reason}, component(sim))
		})
	}
}

// The agent cannot tell an uninstall from a restart, and emptying the layer
// then filling it again would leave running consumers with the old content.
// The ports keep their directories too: the plugin may be mounting one, and
// it checks each port's interface on the node itself.
func TestDiscardKeepsTheLayerForRunningConsumers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.ports(port("enp3s0f0np0", nicBDF))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	vendor := f.layer("devices/" + gpuRC + "/" + gpuBDF + "/vendor")
	before := inode(t, vendor)

	lookup := f.layer(filepath.Join(syslayer.PCIDevicesRelPath, gpuBDF))
	target, err := os.Readlink(lookup)
	require.NoError(t, err)

	// A normal stop: everything stays as it is, through the same inodes.
	require.NoError(t, sim.Revoke(t.Context()))
	require.NoError(t, sim.Discard(t.Context()))
	require.Equal(t, before, inode(t, vendor), "Discard leaves the layer's files in place")
	require.Equal(t, "0x10de\n", read(t, vendor))
	after, err := os.Readlink(lookup)
	require.NoError(t, err)
	require.Equal(t, target, after)
	require.FileExists(t, syslayer.ReadyPath(f.host.Root))
	require.DirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")), "Discard leaves the port directories")

	require.NoError(t, f.simulator(true).Apply(t.Context(), nicNode()))
	require.Equal(t, before, inode(t, vendor), "the next start keeps the same entries")
	require.DirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")))
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return inodeOf(info)
}

type events struct {
	mu   sync.Mutex
	recs []string
}

func (e *events) Warning(reason, message string) { e.add("Warning", reason, message) }
func (e *events) Normal(reason, message string)  { e.add("Normal", reason, message) }

func (e *events) add(kind, reason, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recs = append(e.recs, kind+" "+reason+": "+message)
}

func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.recs...)
}

// A lookup link that cannot be written leaves the layer serving what it has,
// reported, and a retry writes the link without the agent applying again.
func TestRetriesWhatTheLayerMisses(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	f := newFixture(t)
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))

	const added = "0008:07:00.0"
	f.render(filepath.Join(gpuRC, added, "vendor"), "0x10de\n")
	f.lookup(added, gpuRC+"/"+added)
	lookups := f.layer(syslayer.PCIDevicesRelPath)
	require.NoError(t, os.Chmod(lookups, 0o555))
	t.Cleanup(func() { _ = os.Chmod(lookups, 0o755) })

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root), "the root complexes are whole, so the layer serves")
	report := component(sim)
	require.False(t, report.OK)
	require.Contains(t, report.Reason, "incomplete: ")
	require.Equal(t, []string{"Warning " + ReasonIncomplete + ": selected containers get the merged /sys without some entries: " + strings.TrimPrefix(report.Reason, "incomplete: ")}, f.events.list())

	require.NoError(t, os.Chmod(lookups, 0o755))
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond, "the retry writes the link")
	_, err := os.Readlink(filepath.Join(lookups, added))
	require.NoError(t, err)
}
