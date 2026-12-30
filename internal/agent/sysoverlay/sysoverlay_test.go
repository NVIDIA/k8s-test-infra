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
	// The NIC's second port function, which some tests render.
	nicBDF1  = "0003:03:00.1"
	nicPath1 = nicRC + "/0003:00:00.0/0003:01:00.0/0003:02:00.0/" + nicBDF1
)

// Synthetic boot IDs: the node's current boot and an earlier one.
const (
	thisBoot    = "11111111-2222-3333-4444-555555555555"
	anotherBoot = "66666666-7777-8888-9999-000000000000"
)

func nicNode() *agent.State {
	return &agent.State{NetworkSurfaces: true, NICs: nicstate.NICs{Instances: []nicstate.Instance{{}}}}
}

type fixture struct {
	discovery bool
	t         *testing.T
	host      *host.Host
	mu        sync.Mutex // guards probed and refuse, which a retry reads
	probed    int
	refuse    error
	events    *events
	lock      string
	// load stands in for modprobe; nil loads no module.
	load func(module string) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, host: host.New(t.TempDir()), events: &events{}}
	// pcibus' rendered tree.
	f.render(filepath.Join(gpuRC, gpuBDF, "vendor"), "0x10de\n")
	f.render(filepath.Join(nicPath, "vendor"), "0x15b3\n")
	f.lookup(gpuBDF, gpuRC+"/"+gpuBDF)
	f.lookup(nicBDF, nicPath)
	f.driver("mlx5_core", nicBDF, nicPath)
	f.netdev(nicPath, "enp3s0f0np0")
	// The node's own /sys: its devices, its PCI bus and the kernel's entry
	// for one port.
	f.mkdir(f.host.SysPath("devices/pci0000:00"))
	f.mkdir(f.host.SysPath(syslayer.PCIDevicesRelPath))
	f.mkdir(f.host.SysPath(syslayer.PCIDriversRelPath))
	f.iface("enp3s0f0np0")
	// The node's boot ID.
	bootID := f.host.ProcPath(syslayer.BootIDRelPath)
	f.mkdir(filepath.Dir(bootID))
	require.NoError(t, os.WriteFile(bootID, []byte(thisBoot+"\n"), 0o644))
	return f
}

func (f *fixture) simulator(enabled bool) *Simulator {
	sim := f.newSimulator(enabled)
	// Stops a pending retry before the temporary directory goes.
	f.t.Cleanup(func() { _ = sim.Discard(context.Background()) })
	return sim
}

func (f *fixture) newSimulator(enabled bool) *Simulator {
	sim, err := New(f.host, Options{PCIDiscovery: f.discovery, Enabled: enabled, Events: f.events, Board: health.NewBoard(), ProbeRetry: time.Millisecond, StagingLockPath: f.lock, LoadModule: f.load, Probe: func(layer, node string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.probed++
		require.Equal(f.t, filepath.Join(syslayer.Dir(f.host.Root), "devices"), layer)
		require.Equal(f.t, f.host.SysPath("devices"), node)
		return f.refuse
	}})
	require.NoError(f.t, err)
	return sim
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

func (f *fixture) driver(driver, bdf, rel string) {
	f.t.Helper()
	dir := filepath.Join(f.host.Root, pcisysfs.PCIDriversRelPath, driver)
	f.mkdir(dir)
	require.NoError(f.t, os.Symlink("../../../../devices/"+rel, filepath.Join(dir, bdf)))
}

// netdev renders a port's netdev directory in its function and its class
// link, as the NIC tree does.
func (f *fixture) netdev(function, port string) {
	f.t.Helper()
	f.render(filepath.Join(function, "net", port, "address"), "02:00:00:00:00:01\n")
	f.classNet(function, port)
}

// classNet renders a port's class link without netdev's address file, for a
// port whose netdev directory has other files, such as an IPoIB port's type,
// or isn't rendered yet.
func (f *fixture) classNet(function, port string) {
	f.t.Helper()
	dir := filepath.Join(f.host.Root, "sys", syslayer.ClassNetRelPath)
	f.mkdir(dir)
	require.NoError(f.t, os.Symlink("../../devices/"+function+"/net/"+port, filepath.Join(dir, port)))
}

func (f *fixture) ports(ports ...liveports.Port) {
	f.t.Helper()
	require.NoError(f.t, liveports.Write(liveports.Path(f.host.Root), ports))
}

// iface makes the node's interface for a simulated port, with the alias
// netdev gives it.
func (f *fixture) iface(name string) {
	f.t.Helper()
	dir := f.host.SysPath(syslayer.NetRelPath, name)
	f.mkdir(dir)
	require.NoError(f.t, os.WriteFile(filepath.Join(dir, syslayer.AliasName), []byte(syslayer.PortAlias+"\n"), 0o644))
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
	link, err = os.Readlink(f.layer("bus/pci/drivers/mlx5_core/" + nicBDF))
	require.NoError(t, err)
	require.Equal(t, "../../../../devices/"+nicPath, link, "the function's driver link has its driver directory")
	require.Equal(t, thisBoot+"\n", read(t, syslayer.ReadyPath(f.host.Root)), "the marker names the boot whose kernel accepted the overlay")

	// The device link resolves, inside the layer, to the NIC wherever the
	// rendered tree put it.
	device := f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0", "device"))
	link, err = os.Readlink(device)
	require.NoError(t, err)
	require.Equal(t, "../../../"+nicPath, link)
	require.Equal(t, "0x15b3\n", read(t, filepath.Join(device, "vendor")))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f1np1")), "no interface on the node, so no mount point for the plugin")
	require.Equal(t, health.Probe{Reason: "no device link for enp3s0f1np1 (no interface on the node)"}, component(sim),
		"a listed port left without its link degrades the surface")
}

// While the agent is down, another link can take a port's name. Its kernel
// entry is not the port's, so it gets no device link.
func TestNoDeviceLinkOverAnotherLinkWithAPortsName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const taken = "enp3s0f1np1"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.netdev(nicPath1, "enp3s0f1np1")
	f.mkdir(f.host.SysPath(syslayer.NetRelPath, taken))
	f.ports(port("enp3s0f0np0", nicBDF), port(taken, nicBDF1))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, taken)))
	require.Equal(t, health.Probe{Reason: "no device link for " + taken + " (the interface on the node is not Mokka's)"}, component(sim))
}

// A simulator without a Board would leave /readyz without its component,
// and every test would still pass, so construction fails instead.
func TestABoardIsRequired(t *testing.T) {
	t.Parallel()
	_, err := New(host.New(t.TempDir()), Options{Enabled: true})
	require.ErrorContains(t, err, "Board is required")
}

// netdev re-creates a lost port outside any reconcile. Until its interface
// is back, the port is reported; the retry links it once it is.
func TestLinksAPortWhoseInterfaceComesBackLater(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const late = "enp3s0f1np1"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.netdev(nicPath1, "enp3s0f1np1")
	f.ports(port("enp3s0f0np0", nicBDF), port(late, nicBDF1))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{Reason: "no device link for " + late + " (no interface on the node)"}, component(sim))

	f.iface(late)
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond, "the retry links the port")
	link, err := os.Readlink(f.layer(filepath.Join(syslayer.NetRelPath, late, syslayer.DeviceLinkName)))
	require.NoError(t, err)
	require.Equal(t, "../../../"+nicPath1, link)
}

// Every Apply reads the ports file again, so a reconcile links a port the
// file did not list before, and unlinks one it no longer lists.
func TestEachApplyFollowsThePortsFile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const added = "enp3s0f1np1"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.netdev(nicPath1, "enp3s0f1np1")
	f.iface(added)
	f.ports(port("enp3s0f0np0", nicBDF))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, added)))

	f.ports(port("enp3s0f0np0", nicBDF), port(added, nicBDF1))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.FileExists(t, f.layer(filepath.Join(syslayer.NetRelPath, added, syslayer.DeviceLinkName, "vendor")))

	f.ports()
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")), "a port gone from the file loses its link")
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, added)))
	require.DirExists(t, f.layer(syslayer.NetRelPath), "the directory stays: running consumers have it as a lower layer")
	require.Equal(t, health.OK(), component(sim))
}

// netdev changes the ports file outside a reconcile when a port moves or
// comes back. Following the file links a port it now lists and unlinks one it
// no longer lists, with no Apply; after a Stage wave the agent didn't apply,
// following it changes nothing.
func TestFollowsTheLivePortsWithoutAnApply(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const added = "enp3s0f1np1"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.netdev(nicPath1, "enp3s0f1np1")
	f.iface(added)
	f.ports(port("enp3s0f0np0", nicBDF))
	sim := f.simulator(true)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, added)))

	f.ports(port("enp3s0f0np0", nicBDF), port(added, nicBDF1))
	sim.FollowLivePorts(t.Context())
	require.FileExists(t, f.layer(filepath.Join(syslayer.NetRelPath, added, syslayer.DeviceLinkName, "vendor")))

	f.ports(port(added, nicBDF1))
	sim.FollowLivePorts(t.Context())
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")), "a port gone from the file loses its link")
	require.Equal(t, health.OK(), component(sim))

	require.NoError(t, sim.Stage(t.Context(), nicNode()), "a wave the agent never applies")
	f.ports(port("enp3s0f0np0", nicBDF), port(added, nicBDF1))
	sim.FollowLivePorts(t.Context())
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")), "the rendered tree may be half written")
}

// A node that doesn't serve the layer keeps it empty when the ports change.
func TestFollowingTheLivePortsKeepsAWithdrawnLayerEmpty(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.ports(port("enp3s0f0np0", nicBDF))
	sim := f.simulator(false)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	before := component(sim)

	sim.FollowLivePorts(t.Context())
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")))
	require.Equal(t, before, component(sim))
}

// Each simulated port's class link leads into its function's net/<port>, as
// a physical NIC's does, so a consumer that reads the PCI function from the
// link's target finds it. A port keeps its link while it is not live, as
// when a DRA driver moves it into a pod or the agent restarts, so the link
// is there before the port's interface comes back. A port whose name a link
// of the node's own holds gets none, and a port the NIC tree no longer
// renders loses its link.
func TestLinksEachRenderedPortsClassEntryIntoItsFunction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const second, away, taken = "enp3s0f1np1", "enp3s0f2np2", "enp3s0f3np3"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.netdev(nicPath1, second)
	f.netdev(nicPath1, away)
	f.netdev(nicPath1, taken)
	f.iface(second)
	// A live port has the node's own class entry, as every real tap does.
	f.mkdir(f.host.SysPath(syslayer.ClassNetRelPath, second))
	require.NoError(t, os.WriteFile(f.host.SysPath(syslayer.NetRelPath, second, "tun_flags"), []byte("0x1002\n"), 0o644))
	f.mkdir(f.host.SysPath(syslayer.ClassNetRelPath, taken))
	f.mkdir(f.host.SysPath(syslayer.NetRelPath, taken))
	// An InfiniBand port's IPoIB netdev, which the node doesn't have.
	const ipoib = "ibp3s0f4"
	f.render(filepath.Join(nicPath1, "net", ipoib, "type"), "32\n")
	f.classNet(nicPath1, ipoib)
	// A tap netdev re-creates, before it sets the alias back.
	const repairing = "enp3s0f5np5"
	f.netdev(nicPath1, repairing)
	f.mkdir(f.host.SysPath(syslayer.ClassNetRelPath, repairing))
	f.mkdir(f.host.SysPath(syslayer.NetRelPath, repairing))
	require.NoError(t, os.WriteFile(f.host.SysPath(syslayer.NetRelPath, repairing, "tun_flags"), []byte("0x1002\n"), 0o644))
	f.ports(port("enp3s0f0np0", nicBDF), port(second, nicBDF1))
	sim := f.simulator(true)
	classLink := func(name string) string { return f.layer(filepath.Join(syslayer.ClassNetRelPath, name)) }

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	for name, fn := range map[string]string{"enp3s0f0np0": nicPath, second: nicPath1, away: nicPath1} {
		target, err := os.Readlink(classLink(name))
		require.NoError(t, err, name)
		require.Equal(t, "../../devices/"+fn+"/net/"+name, target, "the link ends in the port's PCI function")
		require.Equal(t, "02:00:00:00:00:01\n", read(t, filepath.Join(classLink(name), "address")), "the link resolves inside the layer")
	}
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, away)), "a port that is not live has no device link")
	require.NoFileExists(t, classLink(taken), "the node's own link with a port's name shows")
	require.NoFileExists(t, classLink(ipoib), "an IPoIB netdev the node doesn't have is not listed")
	require.FileExists(t, classLink(repairing), "a tap without its alias yet is still the port")

	// netdev takes a port it finds in another network namespace out of the
	// file: it loses its device link and keeps its class link.
	f.ports(port("enp3s0f0np0", nicBDF))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, second)))
	target, err := os.Readlink(classLink(second))
	require.NoError(t, err)
	require.Equal(t, "../../devices/"+nicPath1+"/net/"+second, target)

	// A port the NIC tree no longer renders loses its class link.
	require.NoError(t, os.RemoveAll(filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath, nicPath1, "net", away)))
	require.NoError(t, os.Remove(filepath.Join(f.host.Root, "sys", syslayer.ClassNetRelPath, away)))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, classLink(away))
	require.FileExists(t, classLink(second))
}

// A class link the NIC tree rendered before its netdev directory is not
// copied, as it would lead to nothing: the layer serves without it, the
// surface is incomplete, and a retry copies it once the directory is there.
func TestRetriesAPortWithoutItsNetdevDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.lock = filepath.Join(t.TempDir(), staginggate.FileName)
	const late = "enp3s0f1np1"
	f.lookup(nicBDF1, nicPath1)
	f.render(filepath.Join(nicPath1, "vendor"), "0x15b3\n")
	f.classNet(nicPath1, late)
	f.iface(late)
	f.ports(port("enp3s0f0np0", nicBDF), port(late, nicBDF1))
	sim := f.simulator(true)

	state := nicNode()
	state.Devices = []agent.DeviceSpec{{PCIBusID: gpuBDF}}
	sim.FinishStage(state)
	require.NoError(t, sim.Apply(t.Context(), state))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root), "the layer serves without the class link")
	require.FileExists(t, f.layer(filepath.Join(syslayer.NetRelPath, late, syslayer.DeviceLinkName, "vendor")))
	require.NoFileExists(t, f.layer(filepath.Join(syslayer.ClassNetRelPath, late)))
	require.Equal(t, health.Probe{Reason: "incomplete: class/net/" + late + ": its class link target is not in the layer: ../../devices/" + nicPath1 + "/net/" + late}, component(sim))

	// The agent renders the NIC tree under the exclusive staging lock, so a
	// retry never copies the netdev directory before its files.
	staging, err := staginggate.Exclusive(t.Context(), f.lock)
	require.NoError(t, err)
	f.render(filepath.Join(nicPath1, "net", late, "address"), "02:00:00:00:00:01\n")
	require.NoError(t, staging.Close())
	require.Eventually(t, func() bool { c := component(sim); return c.OK && c.Reason == "" }, 5*time.Second, time.Millisecond, "the retry links the port")
	require.FileExists(t, f.layer(filepath.Join(syslayer.ClassNetRelPath, late, "address")))
}

// A lookup link that leaves the rendered devices would make the device link
// point outside the layer, so the port is reported rather than linked.
func TestNoDeviceLinkOutsideTheRenderedDevices(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const bdf = "0003:03:00.1"
	dir := filepath.Join(f.host.Root, pcisysfs.PCIDevicesRelPath)
	require.NoError(t, os.Symlink("../../x", filepath.Join(dir, bdf)))
	// Where the link leads exists in the layer, so only the refusal keeps
	// the port from a device link outside devices/.
	outside, err := filepath.Rel(filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath), filepath.Join(dir, "../../x"))
	require.NoError(t, err)
	f.mkdir(filepath.Join(f.layer(syslayer.DevicesRelPath), outside))
	f.iface("enp3s0f1np1")
	f.ports(port("enp3s0f0np0", nicBDF), port("enp3s0f1np1", bdf))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f1np1")))
	require.Equal(t, health.Probe{Reason: "no device link for enp3s0f1np1 (the rendered tree lacks its PCI function)"}, component(sim))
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
	f.iface("enp9s0f0np0")
	f.ports(port("enp3s0f0np0", nicBDF), port("enp9s0f0np0", "0009:03:00.0"))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.DirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp9s0f0np0")))
	report := component(sim)
	require.False(t, report.OK, "a port without its device link degrades the surface")
	require.Equal(t, "no device link for enp9s0f0np0 (the rendered tree lacks its PCI function)", report.Reason)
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
	// The agent stages before the first retry can fire, so every retry finds
	// the gate busy.
	staging, err := staginggate.Exclusive(t.Context(), f.lock)
	require.NoError(t, err)
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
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
			f.rdmaDevice("mlx5_0")
			f.verbsDevice("uverbs0")
			f.nodeRDMA("mlx5_0")
			require.NoError(t, f.simulator(true).Apply(t.Context(), nicNode()))
			require.FileExists(t, f.layer("class/infiniband/mlx5_0/node_type"))
			require.FileExists(t, f.layer("class/infiniband_verbs/uverbs0/ibdev"))
			require.FileExists(t, f.layer("class/net/enp3s0f0np0/address"))
			sim := f.simulator(tc.enabled)

			require.NoError(t, sim.Apply(t.Context(), tc.state))
			require.NoFileExists(t, syslayer.ReadyPath(f.host.Root), "without the marker the plugin mounts nothing")
			require.NoDirExists(t, f.layer("devices/"+gpuRC))
			require.NoFileExists(t, f.layer("bus/pci/devices/"+nicBDF))
			require.NoDirExists(t, f.layer("bus/pci/drivers/mlx5_core"))
			require.NoFileExists(t, f.layer("class/infiniband/mlx5_0"))
			require.NoFileExists(t, f.layer("class/infiniband_verbs/uverbs0"))
			require.NoFileExists(t, f.layer("class/net/enp3s0f0np0"))
			// Running consumers have these as lower layers.
			require.DirExists(t, f.layer("devices"))
			require.DirExists(t, f.layer("bus/pci/devices"))
			require.DirExists(t, f.layer("bus/pci/drivers"))
			require.DirExists(t, f.layer("class/infiniband"))
			require.DirExists(t, f.layer("class/infiniband_verbs"))
			require.DirExists(t, f.layer("class/net"))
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

// The plugin trusts the marker only in the boot it names, so a marker left
// from another boot, or by an agent that wrote no boot ID, is rewritten; the
// kernel is probed again anyway, since the agent restarted with the node.
func TestRewritesAMarkerFromAnotherBoot(t *testing.T) {
	t.Parallel()
	for _, old := range []string{anotherBoot + "\n", "", "sysfs accepted as an overlay lower layer\n"} {
		f := newFixture(t)
		f.mkdir(syslayer.Dir(f.host.Root))
		require.NoError(t, os.WriteFile(syslayer.ReadyPath(f.host.Root), []byte(old), 0o644))
		sim := f.simulator(true)

		require.NoError(t, sim.Apply(t.Context(), nicNode()))
		require.Equal(t, thisBoot+"\n", read(t, syslayer.ReadyPath(f.host.Root)), "old marker %q", old)
		require.Equal(t, health.OK(), component(sim))
	}
}

// Without the node's boot ID the plugin could not tell the marker's boot,
// so the agent writes none and reports why.
func TestNoMarkerWithoutTheBootID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, os.Remove(f.host.ProcPath(syslayer.BootIDRelPath)))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, syslayer.ReadyPath(f.host.Root))
	report := component(sim)
	require.False(t, report.OK)
	require.Contains(t, report.Reason, "read the node's boot ID")
}

// A node without a PCI bus in its /sys, such as some microVMs, has no lower
// layer or mount point for the bus/pci overlays, and a mount the runtime
// rejects fails the container, so it serves none; a marker from an earlier
// pass goes.
func TestOffOnANodeWithoutAPCIBus(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{syslayer.PCIDevicesRelPath, syslayer.PCIDriversRelPath} {
		f := newFixture(t)
		sim := f.simulator(true)
		require.NoError(t, sim.Apply(t.Context(), nicNode()))
		require.FileExists(t, syslayer.ReadyPath(f.host.Root))

		require.NoError(t, os.RemoveAll(f.host.SysPath(rel)))
		require.NoError(t, sim.Apply(t.Context(), nicNode()))
		require.NoFileExists(t, syslayer.ReadyPath(f.host.Root), "without the marker the plugin mounts nothing")
		require.Equal(t, health.Probe{OK: true, Reason: "off: the node has no /sys/" + rel}, component(sim))
		require.NoDirExists(t, f.layer("devices/"+gpuRC), "the layer is emptied as on the other off paths")
	}
}

// A port name goes into the plugin's lowerdir= option, where a comma would
// start the next option, so the agent lists no port named so.
func TestNoPortWhoseNameSplitsTheMountOptions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iface("a,b")
	f.ports(port("enp3s0f0np0", nicBDF), port("a,b", nicBDF))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.DirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "enp3s0f0np0")))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.NetRelPath, "a,b")))
	require.Equal(t, health.OK(), component(sim))
}

// rdmaDevice renders a simulated RDMA device in the NIC's function and its
// class link, as the NIC tree does.
func (f *fixture) rdmaDevice(device string) {
	f.t.Helper()
	f.render(filepath.Join(nicPath, "infiniband", device, "node_type"), "1: CA\n")
	class := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandRelPath)
	f.mkdir(class)
	require.NoError(f.t, os.Symlink("../../devices/"+nicPath+"/infiniband/"+device, filepath.Join(class, device)))
}

// verbsDevice renders a simulated verbs device in the NIC's function and its
// class link, with the class's own abi_version file, as the NIC tree does.
func (f *fixture) verbsDevice(device string) {
	f.t.Helper()
	f.render(filepath.Join(nicPath, "infiniband_verbs", device, "ibdev"), "mlx5_0\n")
	class := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandVerbsRelPath)
	f.mkdir(class)
	require.NoError(f.t, os.WriteFile(filepath.Join(class, "abi_version"), []byte("6\n"), 0o644))
	require.NoError(f.t, os.Symlink("../../devices/"+nicPath+"/infiniband_verbs/"+device, filepath.Join(class, device)))
}

// nodeRDMA gives the node's /sys its RDMA class directory, as ib_core
// creates it, with the node's own devices.
func (f *fixture) nodeRDMA(devices ...string) {
	f.t.Helper()
	f.nodeClass(syslayer.ClassInfinibandRelPath, "infiniband", devices...)
}

// nodeVerbs gives the node's /sys its verbs class directory, as ib_uverbs
// creates it, with the node's own verbs devices and the kernel's abi_version.
func (f *fixture) nodeVerbs(devices ...string) {
	f.t.Helper()
	f.nodeClass(syslayer.ClassInfinibandVerbsRelPath, "infiniband_verbs", devices...)
	require.NoError(f.t, os.WriteFile(f.host.SysPath(syslayer.ClassInfinibandVerbsRelPath, "abi_version"), []byte("6\n"), 0o644))
}

func (f *fixture) nodeClass(class, subdir string, devices ...string) {
	f.t.Helper()
	dir := f.host.SysPath(class)
	f.mkdir(dir)
	for _, device := range devices {
		require.NoError(f.t, os.Symlink("../../devices/pci0000:00/0000:01:00.0/"+subdir+"/"+device, filepath.Join(dir, device)))
	}
}

func TestServesTheSimulatedRDMAClass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	f.nodeRDMA("mlx5_4")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	link := f.layer(filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_0"))
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "../../devices/"+nicPath+"/infiniband/mlx5_0", target)
	require.Equal(t, "1: CA\n", read(t, filepath.Join(link, "node_type")), "the class link resolves inside the layer")
	require.Equal(t, health.OK(), component(sim), "the node's own devices have other names")

	require.NoError(t, os.Remove(filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandRelPath, "mlx5_0")))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, link, "a device the NIC tree no longer renders leaves the layer")
	require.DirExists(t, f.layer(syslayer.ClassInfinibandRelPath), "the directory stays: running consumers have it as a lower layer")
}

// On a node with its own ConnectX, such as a cloud VM whose NIC is mlx5_0,
// the node's mlx5_0 and the simulated mlx5_0 share a name. In a selected
// container the simulated one wins, which is the point: the component stays
// up and names the node's devices that are hidden, with a Warning Event.
func TestReportsTheNodesRDMADevicesASimulatedOneHides(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	f.rdmaDevice("mlx5_1")
	f.nodeRDMA("mlx5_1", "mlx5_0", "mlx5_2")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{OK: true, Reason: "selected containers see simulated RDMA devices in place of the node's own mlx5_0, mlx5_1"}, component(sim))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root), "a name clash does not withdraw the layer")
	require.FileExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_0", "node_type")))
	require.Contains(t, f.events.list(), "Warning "+ReasonRDMAClash+": selected containers see simulated RDMA devices in place of the node's own mlx5_0, mlx5_1")

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Len(t, f.events.list(), 1, "an unchanged clash records no new Event")
}

// A kernel without ib_core has no /sys/class/infiniband, so the plugin has
// no mount point for the class overlay. That is noted without degrading the
// surface: selected containers still find the devices by their functions.
func TestNotesANodeWithoutTheRDMAClass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband (loading RDMA modules is off); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))

	f.nodeRDMA()
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.OK(), component(sim), "once the kernel has the class, the note goes")
}

// A class link that leaves the simulated devices would show a node entry
// under a simulated name, so it is left out and reported.
func TestNoRDMAClassLinkOutsideTheSimulatedDevices(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.nodeRDMA()
	class := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandRelPath)
	f.mkdir(class)
	require.NoError(t, os.Symlink("../../bus/pci/devices/"+nicBDF, filepath.Join(class, "mlx5_9")))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_9")))
	require.Equal(t, health.Probe{Reason: "incomplete: class/infiniband/mlx5_9: its class link points outside the simulated devices: ../../bus/pci/devices/" + nicBDF}, component(sim))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root), "the root complexes are whole, so the layer serves without it")
}

// The verbs devices follow the same rule in their own class. A node with
// ib_core but without ib_uverbs has no verbs class to stack over, so the
// layer carries the rendered abi_version, without which libibverbs lists no
// device. Once the node has the class, its abi_version is the kernel's and
// shows through, and is no clash.
func TestServesTheSimulatedVerbsClass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	f.verbsDevice("uverbs1")
	f.nodeRDMA()
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	link := f.layer(filepath.Join(syslayer.ClassInfinibandVerbsRelPath, "uverbs0"))
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "../../devices/"+nicPath+"/infiniband_verbs/uverbs0", target)
	require.Equal(t, "mlx5_0\n", read(t, filepath.Join(link, "ibdev")))
	abi := f.layer(filepath.Join(syslayer.ClassInfinibandVerbsRelPath, "abi_version"))
	require.Equal(t, "6\n", read(t, abi), "a node without the class gets the rendered class file")
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband_verbs (loading RDMA modules is off); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))

	f.nodeVerbs("uverbs1", "uverbs7")
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, abi, "the class file is the kernel's once the node has the class")
	require.Equal(t, health.Probe{OK: true, Reason: "selected containers see simulated RDMA devices in place of the node's own uverbs1"}, component(sim),
		"only a device's name clashes, not the class file both have")
}

// madPort renders an ib_umad class entry as ib does, a directory with the
// port's device, port number and device file number, and the class's
// abi_version.
func (f *fixture) madPort(entry, dev string) {
	f.t.Helper()
	dir := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandMADRelPath, entry)
	f.mkdir(dir)
	for name, value := range map[string]string{"ibdev": "mlx5_0\n", "port": "1\n", "dev": dev + "\n"} {
		require.NoError(f.t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644))
	}
	require.NoError(f.t, os.WriteFile(filepath.Join(filepath.Dir(dir), "abi_version"), []byte("5\n"), 0o644))
}

// ib_umad's class entries go into the layer as ib renders them, since dranet
// finds a device's umad and issm files through them; ib_umad is loaded where
// the node lacks the class, and a node's own entry of the same name is a
// clash like any other.
func TestServesTheSimulatedMADClass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, nil)
	f.rdmaDevice("mlx5_0")
	f.madPort("umad0", "120:0")
	f.madPort("issm0", "120:64")
	f.nodeRDMA()
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"ib_umad"}, l.loaded)
	require.Equal(t, "120:64\n", read(t, f.layer(filepath.Join(syslayer.ClassInfinibandMADRelPath, "issm0", "dev"))))
	require.Equal(t, "mlx5_0\n", read(t, f.layer(filepath.Join(syslayer.ClassInfinibandMADRelPath, "umad0", "ibdev"))))
	require.FileExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandMADRelPath, "abi_version")), "the node still lacks the class")

	f.nodeClass(syslayer.ClassInfinibandMADRelPath, "infiniband_mad", "umad0")
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoFileExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandMADRelPath, "abi_version")), "the kernel's once the node has the class")
	require.Equal(t, health.Probe{OK: true, Reason: "selected containers see simulated RDMA devices in place of the node's own umad0"}, component(sim))

	require.NoError(t, os.RemoveAll(filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandMADRelPath, "issm0")))
	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.NoDirExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandMADRelPath, "issm0")), "an entry ib no longer renders leaves the layer")
}

func TestNotesEachRDMAClassTheNodeLacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband or /sys/class/infiniband_verbs (loading RDMA modules is off); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))
}

// A degraded surface leads with what is missing and keeps the notes after it.
func TestADegradedSurfaceKeepsTheRDMANotes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	f.nodeRDMA("mlx5_0")
	f.ports(port("enp3s0f1np1", nicBDF1))
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{Reason: "no device link for enp3s0f1np1 (no interface on the node); " +
		"selected containers see simulated RDMA devices in place of the node's own mlx5_0"}, component(sim))
}

// loader stands in for modprobe: it records each module it loads and, as
// the kernel does, gives the node the module's class directory.
type loader struct {
	f    *fixture
	fail map[string]error
	// silent modules load without adding their class.
	silent map[string]bool
	loaded []string
}

func (l *loader) load(module string) error {
	l.loaded = append(l.loaded, module)
	if err := l.fail[module]; err != nil {
		return err
	}
	if l.silent[module] {
		return nil
	}
	switch module {
	case "ib_core":
		l.f.nodeRDMA()
	case "ib_uverbs":
		l.f.nodeVerbs()
	}
	return nil
}

func withLoader(f *fixture, fail map[string]error) *loader {
	l := &loader{f: f, fail: fail}
	f.load = l.load
	return l
}

// A node without RDMA hardware, such as a cloud VM, has neither class until
// the agent loads ib_core and ib_uverbs; then the plugin stacks both.
func TestLoadsTheRDMAModulesTheNodeLacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, nil)
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"ib_core", "ib_uverbs"}, l.loaded, "ib_core first: ib_uverbs needs it")
	require.Equal(t, health.OK(), component(sim))
	require.DirExists(t, f.host.SysPath(syslayer.ClassInfinibandVerbsRelPath))

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Len(t, l.loaded, 2, "a loaded module is not loaded again")
}

// Only a class that has simulated entries and that the node lacks gets its
// module loaded.
func TestLoadsOnlyTheModulesOfMissingSimulatedClasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		want  []string
	}{
		{"the node has both classes", func(f *fixture) {
			f.rdmaDevice("mlx5_0")
			f.verbsDevice("uverbs0")
			f.nodeRDMA()
			f.nodeVerbs()
		}, nil},
		{"the node has the RDMA class only", func(f *fixture) {
			f.rdmaDevice("mlx5_0")
			f.verbsDevice("uverbs0")
			f.nodeRDMA()
		}, []string{"ib_uverbs"}},
		{"no simulated RDMA devices", func(*fixture) {}, nil},
		{"simulated RDMA devices without verbs", func(f *fixture) { f.rdmaDevice("mlx5_0") }, []string{"ib_core"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			l := withLoader(f, nil)
			tc.setup(f)
			sim := f.simulator(true)

			require.NoError(t, sim.Apply(t.Context(), nicNode()))
			require.Equal(t, tc.want, l.loaded)
			require.Equal(t, health.OK(), component(sim))
		})
	}
}

// A node agent whose modprobe fails, as on a kernel that does not ship the
// modules, keeps the surface up and says why the class is missing. It tries
// once: the next pass does not run modprobe again.
func TestAFailedModuleLoadKeepsTheNote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, map[string]error{"ib_uverbs": errors.New("modprobe ib_uverbs: exit status 1: modprobe: FATAL: Module ib_uverbs not found")})
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband_verbs (modprobe ib_uverbs: exit status 1: modprobe: FATAL: Module ib_uverbs not found); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))
	require.FileExists(t, syslayer.ReadyPath(f.host.Root), "a failed load does not withdraw the layer")

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"ib_core", "ib_uverbs"}, l.loaded, "a failed module is tried once")
	require.Contains(t, component(sim).Reason, "modprobe ib_uverbs")
}

// A modprobe that exits 0 but leaves the node without the class is a note
// too: the class is still missing, and the reason says so.
func TestAModuleLoadedWithoutItsClassKeepsTheNote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, nil)
	l.silent = map[string]bool{"ib_uverbs": true}
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"ib_core", "ib_uverbs"}, l.loaded)
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband_verbs (ib_uverbs loaded without it); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))
}

// Docker Desktop's kernel has no RDMA support: ib_core is not there to load,
// and ib_uverbs, which needs it, is not tried. The note gives modprobe's one
// reason for both classes.
func TestAKernelWithoutRDMAGivesOneReason(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, map[string]error{"ib_core": errors.New("modprobe ib_core: exit status 1: modprobe: FATAL: Module ib_core not found in directory /lib/modules/6.10.14-linuxkit")})
	f.rdmaDevice("mlx5_0")
	f.verbsDevice("uverbs0")
	sim := f.simulator(true)

	require.NoError(t, sim.Apply(t.Context(), nicNode()))
	require.Equal(t, []string{"ib_core"}, l.loaded)
	require.Equal(t, health.Probe{OK: true, Reason: "the node's kernel has no /sys/class/infiniband or /sys/class/infiniband_verbs (modprobe ib_core: exit status 1: modprobe: FATAL: Module ib_core not found in directory /lib/modules/6.10.14-linuxkit); selected containers get the simulated classes through an overlay of /sys/class"}, component(sim))
}

// With the gate off, or on a profile without NIC slots, the node agent loads
// nothing.
func TestNoModuleLoadWhileOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	l := withLoader(f, nil)
	f.rdmaDevice("mlx5_0")

	require.NoError(t, f.simulator(false).Apply(t.Context(), nicNode()))
	require.NoError(t, f.simulator(true).Apply(t.Context(), &agent.State{}))
	require.Empty(t, l.loaded)
}

// hostNIC links one of the node's own functions, with its RDMA device, into
// the rendered tree through the node's root complex, as pcisysfs.HostLink
// does, and returns the node's file the layer must leave alone.
func (f *fixture) hostNIC() string {
	f.t.Helper()
	const fn = "pci0000:00/0000:00:1c.0/0000:05:00.0"
	nodeType := f.host.SysPath("devices", fn, "infiniband/mlx5_7/node_type")
	f.mkdir(filepath.Dir(nodeType))
	require.NoError(f.t, os.WriteFile(nodeType, []byte("1: CA\n"), 0o644))
	f.nodeRDMA("mlx5_7")
	require.NoError(f.t, os.Symlink(f.host.SysPath("devices/pci0000:00"), filepath.Join(f.host.Root, pcisysfs.SysDevicesRelPath, "pci0000:00")))
	f.lookup("0000:05:00.0", fn)
	class := filepath.Join(f.host.Root, "sys", syslayer.ClassInfinibandRelPath)
	f.mkdir(class)
	require.NoError(f.t, os.Symlink("../../devices/"+fn+"/infiniband/mlx5_7", filepath.Join(class, "mlx5_7")))
	return nodeType
}

// A function the tree links to the node's own is the kernel's: the layer
// copies none of it, drops a copy it made before, and its RDMA device is no
// clash, so selected containers see the node's entries.
func TestLeavesHostLinkedFunctionsToTheNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rdmaDevice("mlx5_0")
	nodeType := f.hostNIC()
	f.mkdir(f.layer("devices/pci0000:00/0000:00:1c.0"))
	f.mkdir(f.layer("bus/pci/devices"))
	require.NoError(t, os.Symlink("../../../devices/pci0000:00/0000:00:1c.0", f.layer("bus/pci/devices/0000:05:00.0")))
	sim := f.simulator(true)

	for range 2 {
		require.NoError(t, sim.Apply(t.Context(), nicNode()))
		require.Equal(t, health.OK(), component(sim))
		for _, rel := range []string{"devices/pci0000:00", "bus/pci/devices/0000:05:00.0"} {
			_, err := os.Lstat(f.layer(rel))
			require.ErrorIs(t, err, os.ErrNotExist, rel)
		}
		_, err := os.Lstat(f.layer(filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_7")))
		require.ErrorIs(t, err, os.ErrNotExist)
		require.FileExists(t, f.layer(filepath.Join(syslayer.ClassInfinibandRelPath, "mlx5_0", "node_type")))
		require.FileExists(t, f.layer("devices/"+gpuRC+"/"+gpuBDF+"/vendor"))
		require.Equal(t, "1: CA\n", read(t, nodeType))
	}
}

// A class whose only entries are host devices the tree links to simulates
// nothing, so the node loads no module for it; a simulated entry beside
// them does.
func TestAClassOfHostEntriesOnlyIsNotRendered(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.hostNIC()
	sim := f.simulator(true)

	simulated, err := sim.renderedClass(syslayer.ClassInfinibandRelPath)
	require.NoError(t, err)
	require.False(t, simulated)

	f.rdmaDevice("mlx5_0")
	simulated, err = sim.renderedClass(syslayer.ClassInfinibandRelPath)
	require.NoError(t, err)
	require.True(t, simulated)
}
