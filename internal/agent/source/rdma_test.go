// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package source

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/agent"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/host"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/ib"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcibus"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/pcidomain"
	"github.com/NVIDIA/k8s-test-infra/internal/agent/rdmasource"
	ibconfig "github.com/NVIDIA/k8s-test-infra/internal/ib/config"
	"github.com/NVIDIA/k8s-test-infra/internal/ib/daemon"
	ibsysfs "github.com/NVIDIA/k8s-test-infra/internal/ib/sysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/ibroot"
	nicstate "github.com/NVIDIA/k8s-test-infra/internal/nic/state"
	"github.com/NVIDIA/k8s-test-infra/internal/nicsysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/pcisysfs"
	"github.com/NVIDIA/k8s-test-infra/internal/rdmadev"
)

// node is a running node agent's two simulators that write the NIC tree,
// and the enrichers that decide what they render.
type node struct {
	h      *host.Host
	pci    *pcibus.Simulator
	ib     *ib.Simulator
	enrich []agent.Enricher
}

// boot starts a node agent on root: fresh simulators, as after a restart.
// gate is the NodeNetworkSurfaces feature gate, which the pcidomain enricher
// reads, as in the agent.
func boot(prefix string, gate bool) *node {
	h := host.New(prefix)
	return &node{
		h: h, pci: pcibus.New(h, pcibus.Options{}), ib: ib.New(h, ib.Options{Mode: ib.ModeSysfs}),
		enrich: []agent.Enricher{pcidomain.NewEnricher(h, pcidomain.Options{NetworkSurfaces: gate}), rdmasource.NewEnricher(true)},
	}
}

// reconcile runs one reconcile as the agent does: both Stages concurrently,
// then, on the barrier, the daemon hook (Start and Run first, Reload after).
func (n *node) reconcile(t *testing.T, state *agent.State, first bool) {
	t.Helper()
	for _, e := range n.enrich {
		require.NoError(t, e.Enrich(t.Context(), state))
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Go(func() { errs[0] = n.pci.Stage(t.Context(), state) })
	wg.Go(func() { errs[1] = n.ib.Stage(t.Context(), state) })
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	if first {
		require.NoError(t, n.ib.Start(t.Context(), state)) // the SM sweep
		require.NoError(t, n.ib.Run(t.Context()))          // sysfs mode: returns
	} else {
		require.NoError(t, n.ib.Reload(t.Context(), state))
	}
}

func gb300State(t *testing.T, configurations string) *agent.State {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	state, err := compileState(assembledDocument(t, "gb300", configurations), filepath.Join(chartDir, "profiles", "gb300.yaml"))
	require.NoError(t, err)
	require.Empty(t, state.NICError)
	require.True(t, state.NICsDeclared)
	state.Node.NodeName = "node-a"
	return state
}

// profileState compiles a chart profile as its node agent named node-a does.
func profileState(t *testing.T, profile string) *agent.State {
	t.Helper()
	t.Setenv("NODE_NAME", "node-a")
	state, err := compileState(assembledDocument(t, profile, "[]"), filepath.Join(chartDir, "profiles", profile+".yaml"))
	require.NoError(t, err)
	state.Node.NodeName = "node-a"
	return state
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.TrimSpace(string(b))
}

func classNames(t *testing.T, root, class string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, class))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// uverbs are the names of n verbs devices.
func uverbs(n int) []string {
	if n == 0 {
		return nil
	}
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, "uverbs"+strconv.Itoa(i))
	}
	return out
}

// requireVerbsDevices checks that sys/class/infiniband_verbs holds one link
// per RDMA device, uverbsN for the Nth in the state's order, to a verbs
// device on that device's PCI function, as the kernel places it, and the
// class-wide abi_version beside them.
func requireVerbsDevices(t *testing.T, root string, state *agent.State) {
	t.Helper()
	require.Equal(t, "6", read(t, filepath.Join(root, nicsysfs.ClassVerbs, nicsysfs.ABIVersion)))
	for i, d := range state.NICs.Devices {
		name := "uverbs" + strconv.Itoa(i)
		link := filepath.Join(root, nicsysfs.ClassVerbs, name)
		fi, err := os.Lstat(link)
		require.NoError(t, err, name)
		require.NotZero(t, fi.Mode()&fs.ModeSymlink, "%s is a class link", name)
		target, err := filepath.EvalSymlinks(link)
		require.NoError(t, err, name)
		fn, err := filepath.EvalSymlinks(filepath.Join(root, pcisysfs.PCIDevicesRelPath, d.Function))
		require.NoError(t, err, d.Function)
		require.Equal(t, filepath.Join(fn, "infiniband_verbs", name), target, "%s sits on %s's function", name, d.Name)
		dev, err := filepath.EvalSymlinks(filepath.Join(link, "device"))
		require.NoError(t, err, name)
		require.Equal(t, fn, dev, "%s device link", name)
		require.Equal(t, d.Name, read(t, filepath.Join(link, "ibdev")))
		require.Equal(t, "1", read(t, filepath.Join(link, "abi_version")))
		require.Equal(t, rdmadev.Verbs(i).String(), read(t, filepath.Join(link, "dev")), "the number of the device file ib stages")
	}
}

// requireDeviceLinks checks that each RDMA device's and netdev's device link
// resolves to the function the state declares it on, not merely to some
// function: every function and bridge has a vendor file.
func requireDeviceLinks(t *testing.T, root string, state *agent.State) {
	t.Helper()
	check := func(class, name, function string) {
		t.Helper()
		got, err := filepath.EvalSymlinks(filepath.Join(root, class, name, "device"))
		require.NoError(t, err, "%s/%s", class, name)
		want, err := filepath.EvalSymlinks(filepath.Join(root, pcisysfs.PCIDevicesRelPath, function))
		require.NoError(t, err, "%s/%s: function %s", class, name, function)
		require.Equal(t, want, got, "%s/%s device link", class, name)
	}
	for _, d := range state.NICs.Devices {
		check(nicsysfs.ClassInfiniband, d.Name, d.Function)
	}
	for _, d := range state.NICs.Netdevs {
		check(nicsysfs.ClassNet, d.Name, d.Function)
	}
}

// On a node on its NIC slots, ib and mock-ib work on the tree pcibus
// renders: one port per declared device, InfiniBand ports with the LID the
// subnet manager sweep gave them and the port GUID from GID 0, RoCE ports
// with none, and the device classes ib renders for them. The legacy root
// shows the same devices to the agent container's tools.
func TestRDMADevicesOnTheirNICsServeIBAndTheDaemon(t *testing.T) {
	for name, cfg := range map[string]string{"ib-default": "[]", "eth-multiplane": ethMultiplane} {
		t.Run(name, func(t *testing.T) {
			state := gb300State(t, cfg)
			n := boot(t.TempDir(), true)
			n.reconcile(t, state, true)
			ibPorts := requireNodeServesIB(t, n, state)
			if name == "ib-default" {
				require.Positive(t, ibPorts, "gb300's default runs InfiniBand")
			}
		})
	}
}

// requireNodeServesIB checks that ib and mock-ib work on the tree pcibus
// rendered on n for state: one port per declared device, InfiniBand ports
// with the LID the subnet manager sweep gave them and the port GUID from
// GID 0, RoCE ports with none, the device classes ib renders for them, and a
// legacy root that shows the same devices to the agent container's tools.
func requireNodeServesIB(t *testing.T, n *node, state *agent.State) (ibPorts int) {
	t.Helper()
	root := n.h.Root

	ports, err := ibsysfs.Scan(root)
	require.NoError(t, err)
	require.Len(t, ports, len(state.NICs.Devices))
	for _, p := range ports {
		d := state.NICs.Devices[slices.IndexFunc(state.NICs.Devices, func(d nicstateDevice) bool { return d.Name == p.CAName })]
		require.NotEmpty(t, p.PortGUID, p.CAName)
		require.NotEmpty(t, p.NodeGUID, p.CAName)
		require.NotEmpty(t, p.DefaultGID, p.CAName)
		if d.Ports[0].Technology == v1alpha1.NICTechnologyIB {
			ibPorts++
			require.NotZero(t, d.Ports[0].Planes, "%s is a multi-plane port", p.CAName)
			require.NotZero(t, p.LID, "%s has no LID after the SM sweep", p.CAName)
			require.Equal(t, strings.ReplaceAll(d.NodeGUID, ":", ""), strings.ReplaceAll(p.PortGUID, ":", ""))
		} else {
			require.Zero(t, p.LID, "%s is RoCE", p.CAName)
		}
	}

	srv, err := daemon.NewServer(daemon.Config{SocketPath: filepath.Join(t.TempDir(), "s.sock"), IBRoot: root})
	require.NoError(t, err)
	require.NotNil(t, srv)

	// The verbs devices, on their NICs' functions, and ib's device
	// classes, one per device and port.
	require.Len(t, classNames(t, root, nicsysfs.ClassVerbs), len(state.NICs.Devices)+1) // + abi_version
	requireVerbsDevices(t, root, state)
	umad, issm := 0, 0
	for _, e := range classNames(t, root, "sys/class/infiniband_mad") {
		switch {
		case strings.HasPrefix(e, "umad"):
			umad++
		case strings.HasPrefix(e, "issm"):
			issm++
		}
	}
	require.Equal(t, len(state.NICs.Devices), umad)
	// A multi-plane port has no subnet-management interface of its own,
	// so ib_umad gives it no issm.
	require.Zero(t, issm)
	// The agent container's tools read the legacy root, which shows
	// the same devices.
	legacy := n.h.RootPath(ibroot.LegacyRelPath)
	require.ElementsMatch(t, classNames(t, root, nicsysfs.ClassInfiniband), classNames(t, legacy, nicsysfs.ClassInfiniband))
	legacyPorts, err := ibsysfs.Scan(legacy)
	require.NoError(t, err)
	require.ElementsMatch(t, ports, legacyPorts)
	require.Equal(t, ibroot.NICSlots, ibroot.Read(root))
	requireDeviceLinks(t, root, state)
	// Every class entry is a link into the PCI tree, none a legacy directory.
	for _, e := range classNames(t, root, nicsysfs.ClassInfiniband) {
		fi, err := os.Lstat(filepath.Join(root, nicsysfs.ClassInfiniband, e))
		require.NoError(t, err)
		require.NotZero(t, fi.Mode()&fs.ModeSymlink, e)
	}
	return ibPorts
}

// A value a run-time writer set stays across a config change, an agent
// restart and a NIC configuration change that leaves its device as it was,
// and resets when the device changes, even under the same name.
// gb300On is gb300State with only the NICs in slots: the device names stay
// the ones the whole node resolves, and the tree has fewer files to write,
// which keeps tests that boot many nodes fast on slow filesystems.
func gb300On(t *testing.T, configurations string, slots ...string) *agent.State {
	t.Helper()
	state := gb300State(t, configurations)
	drop := func(slot string) bool { return !slices.Contains(slots, slot) }
	state.NICs.Instances = slices.DeleteFunc(state.NICs.Instances, func(i nicstateInstance) bool { return drop(i.Slot) })
	state.NICs.Functions = slices.DeleteFunc(state.NICs.Functions, func(f nicstateFunction) bool { return drop(f.Slot) })
	state.NICs.Bridges = slices.DeleteFunc(state.NICs.Bridges, func(b nicstateBridge) bool { return drop(b.Slot) })
	state.NICs.Devices = slices.DeleteFunc(state.NICs.Devices, func(d nicstateDevice) bool { return drop(d.Slot) })
	state.NICs.Netdevs = slices.DeleteFunc(state.NICs.Netdevs, func(d nicstateNetdev) bool { return drop(d.Slot) })
	// A GPU below a switch port that went sits where nothing says otherwise.
	for i, g := range state.NICs.GPUs {
		if !slices.ContainsFunc(state.NICs.Bridges, func(b nicstateBridge) bool { return b.Address == g.Parent }) &&
			!slices.ContainsFunc(state.NICs.RootPorts, func(r nicstate.RootPort) bool { return r.Address == g.Parent }) {
			state.NICs.GPUs[i].Parent = ""
		}
	}
	return state
}

func TestRDMARuntimeValuesSurviveARerender(t *testing.T) {
	// Each case renders only the NICs it checks: nic0's InfiniBand
	// mlx5_0, the BlueField-3 (frontend0) for a RoCE GID, and the NICs a
	// configuration change renames.
	ib := func(t *testing.T) *agent.State { return gb300On(t, "[]", "nic0", "frontend0") }
	const (
		lid  = "0x1234"
		gid  = "0000:0000:0000:0000:0000:ffff:0a00:0001"
		ctr  = "42"
		roce = "mlx5_4" // BlueField-3 PF0, RoCE, in the InfiniBand default
	)
	write := func(t *testing.T, root string) {
		t.Helper()
		require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.RDMA, "mlx5_0", "ports/1/lid", lid))
		require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.RDMA, roce, "ports/1/gids/2", gid))
		require.NoError(t, nicsysfs.WriteRuntime(root, nicsysfs.RDMA, "mlx5_0", "ports/1/counters/port_xmit_data", ctr))
	}
	runtime := func(t *testing.T, root string) (string, string, string) {
		t.Helper()
		ib := filepath.Join(root, nicsysfs.ClassInfiniband)
		return read(t, filepath.Join(ib, "mlx5_0/ports/1/lid")),
			read(t, filepath.Join(ib, roce, "ports/1/gids/2")),
			read(t, filepath.Join(ib, "mlx5_0/ports/1/counters/port_xmit_data"))
	}

	t.Run("writer rules", func(t *testing.T) {
		n := boot(t.TempDir(), true)
		n.reconcile(t, gb300On(t, "[]", "nic0"), true)
		require.ErrorContains(t, nicsysfs.WriteRuntime(n.h.Root, nicsysfs.RDMA, "mlx5_0", "node_guid", "x"), "not a run-time value")
		require.ErrorIs(t, nicsysfs.WriteRuntime(n.h.Root, nicsysfs.RDMA, "mlx5_99", "ports/1/lid", "0x1"), nicsysfs.ErrNotRendered)
		require.ErrorIs(t, nicsysfs.WriteRuntime(n.h.Root, nicsysfs.RDMA, "mlx5_0", "ports/1/gids/200", gid), nicsysfs.ErrNotRendered)
	})

	t.Run("config change", func(t *testing.T) {
		n := boot(t.TempDir(), true)
		state := ib(t)
		n.reconcile(t, state, true)
		write(t, n.h.Root)
		// An edit that changes nothing about the NICs: the legacy block,
		// which a slotted node ignores, and a GPU attribute.
		state.Generation++
		state.NodeShape.Network.FWVersion = "99.99.9999"
		state.Devices[0].Name += " (edited)"
		ino := func(rel string) os.FileInfo {
			fi, err := os.Stat(filepath.Join(n.h.Root, nicsysfs.ClassInfiniband, rel))
			require.NoError(t, err)
			return fi
		}
		guid, lidFile := ino("mlx5_0/node_guid"), ino("mlx5_0/ports/1/lid")
		n.reconcile(t, state, false)
		require.True(t, os.SameFile(guid, ino("mlx5_0/node_guid")), "an unchanged attribute is not rewritten")
		require.True(t, os.SameFile(lidFile, ino("mlx5_0/ports/1/lid")), "nor is a kept run-time value")
		l, g, c := runtime(t, n.h.Root)
		require.Equal(t, [3]string{lid, gid, ctr}, [3]string{l, g, c})
	})

	// A crash: the agent stops without Discard and the next one starts on
	// the tree it left.
	t.Run("agent restart", func(t *testing.T) {
		prefix := t.TempDir()
		n := boot(prefix, true)
		n.reconcile(t, ib(t), true)
		write(t, n.h.Root)
		n = boot(prefix, true)
		n.reconcile(t, ib(t), true)
		l, g, c := runtime(t, n.h.Root)
		require.Equal(t, [3]string{lid, gid, ctr}, [3]string{l, g, c})
	})

	// A pod restart: Discard clears the tree and keeps the run-time values,
	// and the next agent gives them back.
	t.Run("graceful restart", func(t *testing.T) {
		prefix := t.TempDir()
		n := boot(prefix, true)
		n.reconcile(t, ib(t), true)
		write(t, n.h.Root)
		require.NoError(t, n.pci.Discard(t.Context()))
		require.NoError(t, n.ib.Discard(t.Context()))
		n = boot(prefix, true)
		n.reconcile(t, ib(t), true)
		l, g, c := runtime(t, n.h.Root)
		require.Equal(t, [3]string{lid, gid, ctr}, [3]string{l, g, c})
	})

	t.Run("NIC configuration change", func(t *testing.T) {
		prefix := t.TempDir()
		n := boot(prefix, true)
		root := n.h.Root
		renamed := []string{"nic0", "nic1", "nic2", "frontend0"}
		n.reconcile(t, gb300On(t, "[]", renamed...), true)
		write(t, n.h.Root)
		ibDir := filepath.Join(root, nicsysfs.ClassInfiniband)
		oldLID2 := read(t, filepath.Join(ibDir, "mlx5_2/ports/1/lid"))

		// nic1 goes Ethernet: four RoCE PFs. nic0 is untouched and keeps
		// its name; nic2 and nic3 keep their PFs under new names; the
		// BlueField-3 moves from mlx5_4 to mlx5_7.
		state := gb300On(t, "[{slots: [nic1], configuration: eth-multiplane}]", renamed...)
		n.reconcile(t, state, false)

		require.Equal(t, lid, read(t, filepath.Join(ibDir, "mlx5_0/ports/1/lid")), "nic0 is the same device")
		require.Equal(t, ctr, read(t, filepath.Join(ibDir, "mlx5_0/ports/1/counters/port_xmit_data")))
		// mlx5_1 was nic1's InfiniBand device, now its RoCE PF0: a new device.
		require.Equal(t, "0x0", read(t, filepath.Join(ibDir, "mlx5_1/ports/1/lid")))
		require.Equal(t, "Ethernet", read(t, filepath.Join(ibDir, "mlx5_1/ports/1/link_layer")))
		// nic2's device renamed mlx5_2 -> mlx5_5: a new directory, swept again.
		require.NotEqual(t, "0x0", oldLID2)
		require.NotEqual(t, "0x0", read(t, filepath.Join(ibDir, "mlx5_5/ports/1/lid")))
		// The BlueField-3's PF0 renamed mlx5_4 -> mlx5_7: its run-time GID is
		// gone with the old name, and mlx5_4 is now a ConnectX-8 PF.
		require.Equal(t, "0000:0000:0000:0000:0000:0000:0000:0000", read(t, filepath.Join(ibDir, "mlx5_7/ports/1/gids/2")))
		require.Equal(t, "0000:0000:0000:0000:0000:0000:0000:0000", read(t, filepath.Join(ibDir, "mlx5_4/ports/1/gids/2")))
	})

	t.Run("restart with a NIC configuration change", func(t *testing.T) {
		prefix := t.TempDir()
		n := boot(prefix, true)
		root := n.h.Root
		n.reconcile(t, ib(t), true)
		write(t, root)
		n = boot(prefix, true)
		n.reconcile(t, gb300On(t, "[{slots: [nic1], configuration: eth-multiplane}]", "nic0", "nic1"), true)
		ibDir := filepath.Join(root, nicsysfs.ClassInfiniband)
		require.Equal(t, lid, read(t, filepath.Join(ibDir, "mlx5_0/ports/1/lid")))
		require.Equal(t, "0x0", read(t, filepath.Join(ibDir, "mlx5_1/ports/1/lid")))
	})

	t.Run("same name, new identity", func(t *testing.T) {
		// All four ConnectX-8 slots go Ethernet in place: mlx5_0 stays on
		// 0000:03:00.0 under the same name, but is a RoCE device now. Its
		// LID seed is 0x0 either way, so only the identity in the seed
		// record tells the merge to reset it.
		prefix := t.TempDir()
		n := boot(prefix, true)
		root := n.h.Root
		n.reconcile(t, ib(t), true)
		write(t, root)
		n.reconcile(t, gb300On(t, ethMultiplane, "nic0", "frontend0"), false)
		ibDir := filepath.Join(root, nicsysfs.ClassInfiniband)
		require.Equal(t, "Ethernet", read(t, filepath.Join(ibDir, "mlx5_0/ports/1/link_layer")))
		require.Equal(t, "0x0", read(t, filepath.Join(ibDir, "mlx5_0/ports/1/lid")))
		require.Equal(t, "0", read(t, filepath.Join(ibDir, "mlx5_0/ports/1/counters/port_xmit_data")))
	})
}

// A node on the legacy path, a profile without NIC slots or gb300 with the
// gate off, renders exactly today's standalone tree in its ib directory, and
// pcibus renders no RDMA device or netdev in the overlay root.
func TestRDMALegacyPathUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		gate          bool
	}{{"h100", "h100", true}, {"gb200", "gb200", true}, {"gb300 with the gate off", "gb300", false}} {
		t.Run(tc.name, func(t *testing.T) {
			state := profileState(t, tc.profile)
			n := boot(t.TempDir(), tc.gate)
			n.reconcile(t, state, true)
			require.NotEqual(t, agent.RDMASourceNICSlots, state.RDMASource)

			// The standalone render of the same block, as before M1.
			old := t.TempDir()
			net := state.NodeShape.Network
			var gpus []ibsysfs.PCIFunction
			var occupied []string
			numa := map[string]int{}
			for _, rc := range state.PCITopology() {
				for _, bdf := range rc.DeviceBDFs {
					numa[bdf] = rc.NUMANode
					occupied = append(occupied, bdf)
				}
			}
			for _, d := range state.Devices {
				if nn, ok := numa[strings.ToLower(d.PCIBusID)]; ok {
					gpus = append(gpus, ibsysfs.PCIFunction{Address: strings.ToLower(d.PCIBusID), NUMANode: nn})
				}
			}
			require.NoError(t, ibsysfs.Render(ibsysfs.Options{
				IB: ibconfig.Infiniband{
					Enabled: net.IBEnabled, HCAType: net.HCAType, FWVersion: net.FWVersion, HWRev: net.HWRev, BoardID: net.BoardID,
					NodeDescTemplate: net.NodeDescTemplate, LinkLayer: net.LinkLayer, RateGbps: net.RateGbps, PortState: net.PortState,
					PhysState: net.PhysState, HCACountOverride: net.HCACount, GUIDPrefix: net.GUIDPrefix,
				},
				NodeName: "node-a", RootDir: old, GPUs: gpus, Occupied: occupied,
			}))
			require.Equal(t, snapshot(t, old), snapshot(t, n.h.RootPath(ibroot.LegacyRelPath)))
			require.NotEmpty(t, classNames(t, n.h.RootPath(ibroot.LegacyRelPath), nicsysfs.ClassInfiniband))
			for _, dir := range []string{nicsysfs.ClassInfiniband, nicsysfs.ClassNet, nicsysfs.SeedsRelPath} {
				require.NoFileExists(t, n.h.RootPath(dir), "pcibus stays out of a node on the legacy path")
				require.NoDirExists(t, n.h.RootPath(dir), "pcibus stays out of a node on the legacy path")
			}
			require.Equal(t, ibroot.Legacy, ibroot.Read(n.h.Root))
			// A missing source reads as legacy, so the legacy path writes none.
			require.NoFileExists(t, n.h.RootPath(ibroot.File))
		})
	}
}

// snapshot is every file and link below dir with its contents or target.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.Type()&fs.ModeSymlink != 0 {
			l, _ := os.Readlink(p)
			out[rel] = "-> " + l
			return nil
		}
		b, _ := os.ReadFile(p)
		out[rel] = string(b)
		return nil
	})
	return out
}

// Each RDMA device and netdev appears once in its function and once as a
// class link, and the two leave together: a NIC removed, fewer devices, a
// declaration that fails open, and slots dropped from the profile.
func TestRDMAEntriesAndClassLinksPruneTogether(t *testing.T) {
	// bijection checks that every class link resolves to an entry
	// directory in a PCI function, and every such directory has a link.
	bijection := func(t *testing.T, root string, wantRDMA, wantNet []string) {
		t.Helper()
		for _, c := range []struct {
			class, sub string
			want       []string
		}{
			{nicsysfs.ClassInfiniband, "infiniband", wantRDMA},
			{nicsysfs.ClassNet, "net", wantNet},
			{nicsysfs.ClassVerbs, "infiniband_verbs", uverbs(len(wantRDMA))},
		} {
			links := slices.DeleteFunc(classNames(t, root, c.class), func(n string) bool { return n == nicsysfs.ABIVersion })
			slices.Sort(links)
			want := slices.Clone(c.want)
			slices.Sort(want)
			require.Equal(t, want, links, c.class)
			var dirs []string
			_ = filepath.WalkDir(filepath.Join(root, "sys/devices"), func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() && filepath.Base(filepath.Dir(p)) == c.sub && strings.Contains(p, "/pci") {
					dirs = append(dirs, filepath.Base(p))
					return filepath.SkipDir
				}
				return err
			})
			slices.Sort(dirs)
			require.Equal(t, want, dirs, "PCI-side %s entries", c.sub)
			for _, l := range links {
				fi, err := os.Stat(filepath.Join(root, c.class, l, "device", "vendor"))
				require.NoError(t, err, "%s/%s resolves to its function", c.class, l)
				require.True(t, fi.Mode().IsRegular())
			}
		}
	}
	names := func(state *agent.State) ([]string, []string) {
		r := make([]string, 0, len(state.NICs.Devices))
		n := make([]string, 0, len(state.NICs.Netdevs))
		for _, d := range state.NICs.Devices {
			r = append(r, d.Name)
		}
		for _, d := range state.NICs.Netdevs {
			n = append(n, d.Name)
		}
		return r, n
	}

	n := boot(t.TempDir(), true)
	root := n.h.Root
	eth := gb300State(t, ethMultiplane)
	n.reconcile(t, eth, true)
	r, nd := names(eth)
	require.Len(t, r, 18)
	bijection(t, root, r, nd)
	requireDeviceLinks(t, root, eth)
	requireVerbsDevices(t, root, eth)

	t.Run("a NIC removed", func(t *testing.T) {
		state := gb300State(t, ethMultiplane)
		drop := func(slot string) bool { return slot == "frontend0" }
		state.NICs.Instances = slices.DeleteFunc(state.NICs.Instances, func(i nicstateInstance) bool { return drop(i.Slot) })
		state.NICs.Functions = slices.DeleteFunc(state.NICs.Functions, func(f nicstateFunction) bool { return drop(f.Slot) })
		state.NICs.Bridges = slices.DeleteFunc(state.NICs.Bridges, func(b nicstateBridge) bool { return drop(b.Slot) })
		state.NICs.Devices = slices.DeleteFunc(state.NICs.Devices, func(d nicstateDevice) bool { return drop(d.Slot) })
		state.NICs.Netdevs = slices.DeleteFunc(state.NICs.Netdevs, func(d nicstateNetdev) bool { return drop(d.Slot) })
		n.reconcile(t, state, false)
		r, nd := names(state)
		require.Len(t, r, 16)
		bijection(t, root, r, nd)
		requireDeviceLinks(t, root, state)
		requireVerbsDevices(t, root, state)
		_, err := os.Lstat(filepath.Join(root, "sys/bus/pci/devices/0016:01:00.0"))
		require.True(t, os.IsNotExist(err), "the PF went too")
		require.NotContains(t, classNames(t, root, "sys/class/infiniband_verbs"), "uverbs16")
	})

	t.Run("fewer devices on the same NICs", func(t *testing.T) {
		state := gb300State(t, "[]")
		n.reconcile(t, state, false)
		r, nd := names(state)
		require.Len(t, r, 6)
		bijection(t, root, r, nd)
		requireDeviceLinks(t, root, state)
	})

	t.Run("declaration fails open: no NICs, no legacy shape", func(t *testing.T) {
		state := gb300State(t, "[]")
		state.NICs = nicstateNICs{RootPorts: state.NICs.RootPorts, GPUs: state.NICs.GPUs}
		state.NICError = "synthetic"
		n.reconcile(t, state, false)
		bijection(t, root, nil, nil)
		requireDeviceLinks(t, root, state)
		require.True(t, state.NodeShape.Network.IBEnabled, "the legacy block is still there")
		require.Empty(t, classNames(t, root, "sys/class/infiniband_verbs"))
	})

	t.Run("slots dropped from the profile: legacy takes over", func(t *testing.T) {
		n.reconcile(t, gb300State(t, ethMultiplane), false)
		state := gb300State(t, "[]")
		state.NICsDeclared = false
		state.NICs = nicstateNICs{}
		n.reconcile(t, state, false)
		require.Equal(t, agent.RDMASourceLegacy, state.RDMASource)
		bijection(t, root, nil, nil)
		requireDeviceLinks(t, root, state)
		require.NoDirExists(t, filepath.Join(root, nicsysfs.ClassInfiniband))
		legacy := filepath.Join(root, ibroot.LegacyRelPath)
		for _, e := range classNames(t, legacy, nicsysfs.ClassInfiniband) {
			fi, err := os.Lstat(filepath.Join(legacy, nicsysfs.ClassInfiniband, e))
			require.NoError(t, err)
			require.True(t, fi.IsDir(), "%s is a legacy directory", e)
		}
		require.Len(t, classNames(t, legacy, nicsysfs.ClassInfiniband), state.NodeShape.Network.HCACount)
		require.Empty(t, classNames(t, root, "sys/class/infiniband_verbs"), "the NIC slots' device classes went")
		// And back again.
		eth := gb300State(t, ethMultiplane)
		n.reconcile(t, eth, false)
		r, nd := names(eth)
		bijection(t, root, r, nd)
		requireDeviceLinks(t, root, eth)
	})
}

type (
	nicstateNICs     = nicstate.NICs
	nicstateDevice   = nicstate.RDMADevice
	nicstateNetdev   = nicstate.Netdev
	nicstateFunction = nicstate.Function
	nicstateBridge   = nicstate.Bridge
	nicstateInstance = nicstate.Instance
)

// With the InfiniBand mock tier off, a node on its NIC slots shows no RDMA
// devices, as the legacy path shows none, and keeps its netdevs. Restarting
// with the tier off takes the devices a previous start rendered.
func TestRDMAOffTierShowsNoRDMADevices(t *testing.T) {
	prefix := t.TempDir()
	h := host.New(prefix)
	boot(prefix, true).reconcile(t, gb300State(t, "[]"), true)
	require.NotEmpty(t, classNames(t, h.Root, nicsysfs.ClassInfiniband))

	n := &node{h: h, pci: pcibus.New(h, pcibus.Options{}), ib: ib.New(h, ib.Options{Mode: ib.ModeOff}),
		enrich: []agent.Enricher{pcidomain.NewEnricher(h, pcidomain.Options{NetworkSurfaces: true}), rdmasource.NewEnricher(false)}}
	state := gb300State(t, "[]")
	for _, e := range n.enrich {
		require.NoError(t, e.Enrich(t.Context(), state))
	}
	require.Equal(t, agent.RDMASourceNICSlots, state.RDMASource)
	require.NoError(t, n.pci.Stage(t.Context(), state))
	require.NoError(t, n.ib.Stage(t.Context(), state))

	require.Empty(t, classNames(t, h.Root, nicsysfs.ClassInfiniband))
	require.NotEmpty(t, classNames(t, h.Root, nicsysfs.ClassNet))
	for _, dir := range []string{"sys/class/infiniband_verbs", "sys/class/infiniband_mad", "dev/infiniband"} {
		require.Empty(t, classNames(t, h.Root, dir), dir)
	}
	require.NoError(t, filepath.WalkDir(h.Root+"/sys/devices", func(p string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		require.False(t, d.IsDir() && d.Name() == "infiniband", "%s: an RDMA device directory is left on a function", p)
		return nil
	}))
}

// An agent restarted with the gate off, on a node that rendered RDMA devices
// on its NIC slots, leaves the overlay root as a node that never had the gate
// has, apart from state/: the seeds and kept values stay, so run-time values
// come back when the gate turns on again.
func TestRDMAGateTurnedOffLeavesNoTrace(t *testing.T) {
	prefix := t.TempDir()
	boot(prefix, true).reconcile(t, gb300State(t, "[]"), true)
	n := boot(prefix, false) // a crash: no Discard, so the legacy Stage clears
	n.reconcile(t, profileState(t, "gb300"), true)
	never := boot(t.TempDir(), false)
	never.reconcile(t, profileState(t, "gb300"), true)

	outsideState := func(root string) map[string]string {
		out := snapshot(t, root)
		for rel := range out {
			if strings.HasPrefix(rel, "state/") {
				delete(out, rel)
			}
		}
		return out
	}
	require.Equal(t, outsideState(never.h.Root), outsideState(n.h.Root))
	require.NoDirExists(t, n.h.RootPath("dev"), "an empty dev goes with dev/infiniband")
	require.FileExists(t, n.h.RootPath(nicsysfs.SeedsRelPath), "the seeds stay for the gate's return")
}

// The agent's teardown takes the record the NRI plugin reads, so containers
// are no longer pointed at a tree nobody keeps.
func TestTeardownTakesTheSourceRecord(t *testing.T) {
	n := boot(t.TempDir(), true)
	n.reconcile(t, gb300State(t, "[]"), true)
	require.Equal(t, ibroot.NICSlots, ibroot.Read(n.h.Root))
	require.NoError(t, n.ib.Discard(t.Context()))
	require.Equal(t, ibroot.Legacy, ibroot.Read(n.h.Root), "containers are no longer pointed at the NIC slots' tree")
	require.NoFileExists(t, n.h.RootPath(ibroot.File))
}

// The node image decides whether ib_umad loads: gb300's does, so each device
// gets its umad entries and rdma-ndd's node_desc; vrnvl72's doesn't,
// so the node has no infiniband_mad class and every node_desc is empty, as the
// captures show.
func TestUMADFollowsTheNodeImage(t *testing.T) {
	for _, tc := range []struct {
		profile string
		umad    bool
	}{{"gb300", true}, {"vrnvl72", false}} {
		t.Run(tc.profile, func(t *testing.T) {
			state := profileState(t, tc.profile)
			require.Empty(t, state.NICError)
			require.NotEmpty(t, state.NICs.Devices)
			require.Equal(t, tc.umad, state.NICs.RDMA.UMAD, "the profile's software.rdma.umad")
			n := boot(t.TempDir(), true)
			n.reconcile(t, state, true)
			root := n.h.Root

			mad := filepath.Join(root, "sys/class/infiniband_mad")
			if !tc.umad {
				require.NoDirExists(t, mad)
			} else {
				require.NotEmpty(t, classNames(t, root, "sys/class/infiniband_mad"))
			}
			for _, d := range state.NICs.Devices {
				want := ""
				if tc.umad {
					want = "node-a " + d.Name
				}
				require.Equal(t, want, strings.TrimSpace(read(t, filepath.Join(root, nicsysfs.ClassInfiniband, d.Name, "node_desc"))), d.Name)
			}
		})
	}
}

// vrInfiniBand runs vrnvl72's ConnectX-9 slots on InfiniBand.
const vrInfiniBand = "[{slots: [nic0, nic1, nic2, nic3, nic4, nic5, nic6, nic7], configuration: ib-xdr-4plane}]"

// vrInfiniBandDocuments are vrnvl72's config document with its ConnectX-9
// NICs on InfiniBand and an image that loads ib_umad and ib_ipoib, as the
// chart renders it from nics.configurations and nics.rdma, and assembled by
// hand.
func vrInfiniBandDocuments(t *testing.T) map[string]func() []byte {
	t.Helper()
	docs := documents(t, "vrnvl72", vrInfiniBand,
		"--set", "nics.configurations[0].slots={nic0,nic1,nic2,nic3,nic4,nic5,nic6,nic7}",
		"--set", "nics.configurations[0].configuration=ib-xdr-4plane",
		"--set", "nics.rdma.umad=true", "--set", "nics.rdma.ipoib=true")
	assembled := docs["assembled"]
	docs["assembled"] = func() []byte {
		const captured = "rdma: {umad: false, ipoib: false}"
		doc := assembled()
		require.Equal(t, 1, bytes.Count(doc, []byte(captured)), "vrnvl72's software.rdma moved")
		return bytes.Replace(doc, []byte(captured), []byte("rdma: {umad: true, ipoib: true}"), 1)
	}
	return docs
}

// TestVRNVL72RendersInfiniBand renders vrnvl72's ConnectX-9 NICs on
// InfiniBand: an InfiniBand RDMA device per NIC at 800 Gb/sec (4X XDR), a
// umad file per port and no issm file, as a multi-plane port has no
// subnet-management interface of its own, and an IPoIB sysfs entry (type 32)
// per InfiniBand port, while the BlueField-4's ports stay Ethernet.
func TestVRNVL72RendersInfiniBand(t *testing.T) {
	for source, doc := range vrInfiniBandDocuments(t) {
		t.Run(source, func(t *testing.T) {
			t.Setenv("NODE_NAME", "node-a")
			state, err := compileState(doc(), filepath.Join(chartDir, "profiles", "vrnvl72.yaml"))
			require.NoError(t, err)
			require.Empty(t, state.NICError)
			state.Node.NodeName = "node-a"
			require.True(t, state.NICs.RDMA.UMAD)
			require.True(t, state.NICs.RDMA.IPoIB)

			n := boot(t.TempDir(), true)
			n.reconcile(t, state, true)
			root := n.h.Root
			class := filepath.Join(root, nicsysfs.ClassInfiniband)
			ibPorts := 0
			for _, d := range state.NICs.Devices {
				port := filepath.Join(class, d.Name, "ports", "1")
				if d.Ports[0].Technology != v1alpha1.NICTechnologyIB {
					require.Equal(t, "Ethernet", read(t, filepath.Join(port, "link_layer")), d.Name)
					continue
				}
				ibPorts++
				require.NotZero(t, d.Ports[0].Planes, "%s is a multi-plane port", d.Name)
				require.Equal(t, "InfiniBand", read(t, filepath.Join(port, "link_layer")), d.Name)
				require.Equal(t, "800 Gb/sec (4X XDR)", read(t, filepath.Join(port, "rate")), d.Name)
				require.Equal(t, "0xa751ec48", read(t, filepath.Join(port, "cap_mask")), d.Name)
				netdev := filepath.Join(root, nicsysfs.ClassNet, d.Ports[0].Netdev)
				require.Equal(t, "32", read(t, filepath.Join(netdev, "type")), "%s's IPoIB netdev %s", d.Name, d.Ports[0].Netdev)
			}
			require.Equal(t, 8, ibPorts, "one InfiniBand port per ConnectX-9")
			requireNodeServesIB(t, n, state)
		})
	}
}
