// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// nvleProfile is a two-GPU Blackwell node with NVLE fully on: NVLink, the
// nvle_enabled switch, and CC with the NVLE multi-GPU mode.
func nvleProfile() *YAMLConfig {
	return &YAMLConfig{
		System:         SystemConfig{DriverVersion: "620.10", NumDevices: 2},
		DeviceDefaults: DeviceConfig{Architecture: "blackwell"},
		NVLink:         &NVLinkConfig{Version: 5, LinksPerGPU: 18, NvleEnabled: true},
		ConfidentialCompute: &ConfidentialComputeConfig{
			Mode:         "on",
			MultiGPUMode: "nvle",
		},
	}
}

// nvleDevices starts an engine on profile and returns its GPUs.
//
// No t.Parallel() in its callers: Init()/Shutdown() drive engine-wide state.
func nvleDevices(t *testing.T, profile *YAMLConfig, domain NVLinkDomainPlacement) []*ConfigurableDevice {
	t.Helper()
	cfg := &Config{
		NumDevices:    profile.System.NumDevices,
		DriverVersion: profile.System.DriverVersion,
		YAMLConfig:    profile,
		NVLinkDomain:  domain,
	}
	e := NewEngine(cfg)
	require.Equal(t, nvml.SUCCESS, e.Init(), "engine init")
	t.Cleanup(func() { _ = e.Shutdown() })

	devs := make([]*ConfigurableDevice, cfg.NumDevices)
	for i := range devs {
		handle, ret := e.DeviceGetHandleByIndex(i)
		require.Equal(t, nvml.SUCCESS, ret, "handle %d", i)
		devs[i] = e.LookupConfigurableDevice(handle)
		require.NotNil(t, devs[i], "device %d", i)
	}
	return devs
}

func TestNvle_NotSupportedUnlessFullyOn(t *testing.T) {
	cases := map[string]struct {
		mutate func(*YAMLConfig)
		domain NVLinkDomainPlacement
		v3     nvml.Return
	}{
		"no NVLink": {
			mutate: func(p *YAMLConfig) { p.NVLink = nil },
			v3:     nvml.ERROR_NOT_SUPPORTED,
		},
		"nvle_enabled false": {
			mutate: func(p *YAMLConfig) { p.NVLink.NvleEnabled = false },
			v3:     nvml.SUCCESS,
		},
		"CC off": {
			mutate: func(p *YAMLConfig) { p.ConfidentialCompute = nil },
			v3:     nvml.SUCCESS,
		},
		"multi_gpu_mode none": {
			mutate: func(p *YAMLConfig) { p.ConfidentialCompute.MultiGPUMode = "none" },
			v3:     nvml.SUCCESS,
		},
		"multi_gpu_mode unset": {
			mutate: func(p *YAMLConfig) { p.ConfidentialCompute.MultiGPUMode = "" },
			v3:     nvml.SUCCESS,
		},
		"multi_gpu_mode protected": {
			mutate: func(p *YAMLConfig) {
				p.DeviceDefaults.Architecture = "hopper"
				p.ConfidentialCompute = &ConfidentialComputeConfig{Mode: "off", MultiGPUMode: "protected_pcie"}
			},
			v3: nvml.SUCCESS,
		},
		// 513 nodes need 4104 ALIDs, more than the 4096-entry remap table.
		"clique larger than the remap table": {
			mutate: func(*YAMLConfig) {},
			domain: NVLinkDomainPlacement{Nodes: 513, Position: 512},
			v3:     nvml.SUCCESS,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			persistSetterWrites(t)
			profile := nvleProfile()
			tc.mutate(profile)
			dev := nvleDevices(t, profile, tc.domain)[0]

			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetMockNvlinkNvleReady(true), "set ready")
			_, ret := dev.GetMockNvlinkNvlePrivateInfo()
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "private info")
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED,
				dev.SetupMockNvlinkNvleEncryptionKey(NvlinkNvleKeySetup{RemoteAlid: 1}), "key setup")
			_, ret = dev.GetMockNvlinkRemapTableInfo()
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "remap table")
			_, _, ret = dev.LockMockNvlinkRemapTable()
			require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "lock remap table")

			// v3 answers wherever the GPU has NVLink, and is never ready with
			// NVLE off.
			_, ready, ret := dev.GetMockNvLinkInfoV3()
			require.Equal(t, tc.v3, ret, "v3")
			require.False(t, ready, "NVLE off is never ready")
		})
	}
}

func TestNvle_ReadyRoundTrip(t *testing.T) {
	persistSetterWrites(t)
	devs := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})

	info, ready, ret := devs[0].GetMockNvLinkInfoV3()
	require.Equal(t, nvml.SUCCESS, ret)
	require.True(t, info.NvleEnabled, "enabled")
	require.False(t, ready, "a GPU comes up not ready")

	require.Equal(t, nvml.SUCCESS, devs[0].SetMockNvlinkNvleReady(true))
	_, ready, ret = devs[0].GetMockNvLinkInfoV3()
	require.Equal(t, nvml.SUCCESS, ret)
	require.True(t, ready, "ready after set")

	_, ready, _ = devs[1].GetMockNvLinkInfoV3()
	require.False(t, ready, "the flag is per GPU")

	require.Equal(t, nvml.SUCCESS, devs[0].SetMockNvlinkNvleReady(false))
	_, ready, _ = devs[0].GetMockNvLinkInfoV3()
	require.False(t, ready, "cleared")
}

func TestNvle_PrivateInfoIsDeterministicPerGPU(t *testing.T) {
	persistSetterWrites(t)
	devs := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})

	a, ret := devs[0].GetMockNvlinkNvlePrivateInfo()
	require.Equal(t, nvml.SUCCESS, ret)
	require.NotEmpty(t, a)
	require.LessOrEqual(t, len(a), NvlinkNvlePrivateInfoMaxSize)

	again, _ := devs[0].GetMockNvlinkNvlePrivateInfo()
	require.Equal(t, a, again, "stable across calls")

	b, _ := devs[1].GetMockNvlinkNvlePrivateInfo()
	require.NotEqual(t, a, b, "distinct per GPU")
}

func TestNvle_RemapTableCoversTheDomain(t *testing.T) {
	persistSetterWrites(t)

	local := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})
	table, ret := local[1].GetMockNvlinkRemapTableInfo()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(1), table.Alid, "ALID of GPU 1 on a lone node")
	require.Equal(t, uint32(MaxDevices), table.Size, "one block of ALIDs for the node")
	require.Len(t, table.Fla, MaxDevices)
	require.Len(t, table.Gpa, MaxDevices)
	require.NotEqual(t, table.Fla[0], table.Fla[1], "entries are distinct")
}

func TestNvle_RemapTableSpansTheClique(t *testing.T) {
	persistSetterWrites(t)

	devs := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{Nodes: 4, Position: 2})
	table, ret := devs[1].GetMockNvlinkRemapTableInfo()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(2*MaxDevices+1), table.Alid, "node 2 of the clique, GPU 1")
	require.Equal(t, uint32(4*MaxDevices), table.Size, "one block of ALIDs per node of the clique")
}

// Nodes of one clique can carry different GPU counts; their ALIDs must still
// not collide, because each node only knows its own count.
func TestNvle_AlidsDoNotOverlapAcrossGPUCounts(t *testing.T) {
	persistSetterWrites(t)

	eight := nvleProfile()
	eight.System.NumDevices = 8
	wide := nvleDevices(t, eight, NVLinkDomainPlacement{Nodes: 2, Position: 0})
	last, ret := wide[7].GetMockNvlinkRemapTableInfo()
	require.Equal(t, nvml.SUCCESS, ret)

	narrow := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{Nodes: 2, Position: 1})
	first, ret := narrow[0].GetMockNvlinkRemapTableInfo()
	require.Equal(t, nvml.SUCCESS, ret)

	require.Equal(t, uint32(7), last.Alid, "last GPU of the 8-GPU node")
	require.Equal(t, uint32(8), first.Alid, "first GPU of the 2-GPU node follows the first node's block")
	require.Equal(t, uint32(16), last.Size, "the first node's table spans both nodes")
	require.Equal(t, uint32(16), first.Size, "the second node's table spans both nodes")
}

func TestNvle_LockRemapTablePersists(t *testing.T) {
	persistSetterWrites(t)
	devs := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})

	require.False(t, devs[0].cfg().NVLinkRemapTableLocked, "unlocked at boot")
	locked, disabled, ret := devs[0].LockMockNvlinkRemapTable()
	require.Equal(t, nvml.SUCCESS, ret)
	require.True(t, locked, "locked")
	require.False(t, disabled, "locking is never disabled")
	require.True(t, devs[0].cfg().NVLinkRemapTableLocked, "recorded")
	require.False(t, devs[1].cfg().NVLinkRemapTableLocked, "per GPU")

	locked, _, ret = devs[0].LockMockNvlinkRemapTable()
	require.Equal(t, nvml.SUCCESS, ret, "locking twice succeeds")
	require.True(t, locked)
}

func TestNvle_EncryptionKeySetup(t *testing.T) {
	persistSetterWrites(t)
	devs := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{Nodes: 2, Position: 0})
	local, _ := devs[0].GetMockNvlinkNvlePrivateInfo()
	peer, _ := devs[1].GetMockNvlinkNvlePrivateInfo()

	// GPU 0 of the second node: the first ALID of its block, a blob this node
	// cannot derive but whose ALID prefix it can check.
	const offNodeAlid = MaxDevices
	offNode := make([]byte, len(local))
	binary.BigEndian.PutUint32(offNode, offNodeAlid)
	// An ALID of this node's block that no GPU carries.
	missing := make([]byte, len(local))
	binary.BigEndian.PutUint32(missing, 2)

	valid := NvlinkNvleKeySetup{LocalAlid: 0, RemoteAlid: 1, LocalPrivate: local, RemotePrivate: peer}
	invalid := map[string]func(s *NvlinkNvleKeySetup){
		"local ALID of another GPU":  func(s *NvlinkNvleKeySetup) { s.LocalAlid = 1 },
		"local blob of another GPU":  func(s *NvlinkNvleKeySetup) { s.LocalPrivate = peer },
		"remote is the local GPU":    func(s *NvlinkNvleKeySetup) { s.RemoteAlid, s.RemotePrivate = 0, local },
		"remote outside the domain":  func(s *NvlinkNvleKeySetup) { s.RemoteAlid = 2 * MaxDevices },
		"remote blob of another GPU": func(s *NvlinkNvleKeySetup) { s.RemotePrivate = local },
		"off-node blob of another ALID": func(s *NvlinkNvleKeySetup) {
			s.RemoteAlid, s.RemotePrivate = offNodeAlid+1, offNode
		},
		"on-node ALID without a GPU": func(s *NvlinkNvleKeySetup) {
			s.RemoteAlid, s.RemotePrivate = 2, missing
		},
		"empty remote blob": func(s *NvlinkNvleKeySetup) { s.RemotePrivate = nil },
	}
	for name, mutate := range invalid {
		s := valid
		mutate(&s)
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, devs[0].SetupMockNvlinkNvleEncryptionKey(s), name)
	}
	require.Empty(t, devs[0].cfg().NVLinkNvleKeyPeers, "nothing recorded for a refused setup")

	require.Equal(t, nvml.SUCCESS, devs[0].SetupMockNvlinkNvleEncryptionKey(valid), "on-node peer")
	offNodeSetup := valid
	offNodeSetup.RemoteAlid, offNodeSetup.RemotePrivate = offNodeAlid, offNode
	require.Equal(t, nvml.SUCCESS, devs[0].SetupMockNvlinkNvleEncryptionKey(offNodeSetup), "off-node peer")
	require.Equal(t, nvml.SUCCESS, devs[0].SetupMockNvlinkNvleEncryptionKey(valid), "repeat setup")

	require.Equal(t, []uint32{1, offNodeAlid}, devs[0].cfg().NVLinkNvleKeyPeers, "recorded once per peer")
	require.Empty(t, devs[1].cfg().NVLinkNvleKeyPeers, "per GPU")
}

func TestNvle_SettersDeclineWithoutAWriter(t *testing.T) {
	dev := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})[0]
	local, _ := dev.GetMockNvlinkNvlePrivateInfo()
	peer, ok := dev.nvlePeerPrivateInfo(1)
	require.True(t, ok, "GPU 1 has a UUID")

	require.Equal(t, nvml.ERROR_NO_PERMISSION, dev.SetMockNvlinkNvleReady(true), "ready")
	_, _, ret := dev.LockMockNvlinkRemapTable()
	require.Equal(t, nvml.ERROR_NO_PERMISSION, ret, "lock")
	require.Equal(t, nvml.ERROR_NO_PERMISSION, dev.SetupMockNvlinkNvleEncryptionKey(NvlinkNvleKeySetup{
		LocalAlid: 0, RemoteAlid: 1, LocalPrivate: local, RemotePrivate: peer,
	}), "key setup")
}

// A bring-up service reads back what it just set while other threads poll the
// same GPU; the poller's refresh must not hide the setter's own write from it.
func TestNvle_SettersReadBackUnderConcurrentPolling(t *testing.T) {
	persistSetterWrites(t)
	dev := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})[0]

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _ = dev.GetMockNvLinkInfoV3()
				}
			}
		}()
	}
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})

	for i := range 200 {
		want := i%2 == 0
		require.Equal(t, nvml.SUCCESS, dev.SetMockNvlinkNvleReady(want))
		_, ready, ret := dev.GetMockNvLinkInfoV3()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, want, ready, "round %d: read back the ready flag just set", i)

		locked, _, ret := dev.LockMockNvlinkRemapTable()
		require.Equal(t, nvml.SUCCESS, ret)
		require.True(t, locked, "round %d: a successful lock reports locked", i)
	}
}

// A reader that snapshotted an older generation before a setter wrote and
// applied a newer one must not rewind the device back to the older state when
// it later acquires the refresh lock.
func TestNvle_StaleSnapshotDoesNotRewindReady(t *testing.T) {
	persistSetterWrites(t)
	dev := nvleDevices(t, nvleProfile(), NVLinkDomainPlacement{})[0]

	require.Equal(t, nvml.SUCCESS, dev.SetMockNvlinkNvleReady(true))
	staleGen, staleDoc := configOverrides.snapshot()

	require.Equal(t, nvml.SUCCESS, dev.SetMockNvlinkNvleReady(false))
	afterGen := dev.appliedGen.Load()
	require.Greater(t, afterGen, staleGen)

	dev.refreshMu.Lock()
	dev.refreshLocked(staleGen, staleDoc)
	dev.refreshMu.Unlock()

	require.Equal(t, afterGen, dev.appliedGen.Load(), "appliedGen must not move backwards")
	_, ready, ret := dev.GetMockNvLinkInfoV3()
	require.Equal(t, nvml.SUCCESS, ret)
	require.False(t, ready, "stale snapshot must not restore ready=true")
}

// NVLE domain placement is gated on nvlink.multi_node, independent of whether
// the profile carries device_defaults.fabric.
func TestNvle_TopologyPlacementFollowsMultiNode(t *testing.T) {
	const topologyYAML = `
version: 1
domains:
  - uuid: "00000000-0000-0000-0000-0000000000ab"
    cliques:
      - id: 5
        nodes: [nodeA, nodeB]
`
	loadNode := func(t *testing.T, configPath, topoPath, nodeName string) (*Config, *ConfigurableDevice) {
		t.Helper()
		ClearConfigCache()
		t.Cleanup(ClearConfigCache)
		t.Setenv("MOCK_NVML_CONFIG", configPath)
		t.Setenv("MOCK_TOPOLOGY_CONFIG", topoPath)
		t.Setenv("NODE_NAME", nodeName)

		cfg := LoadConfig()
		e := NewEngine(cfg)
		require.Equal(t, nvml.SUCCESS, e.Init(), "engine init for %s", nodeName)
		t.Cleanup(func() { _ = e.Shutdown() })

		handle, ret := e.DeviceGetHandleByIndex(0)
		require.Equal(t, nvml.SUCCESS, ret)
		dev := e.LookupConfigurableDevice(handle)
		require.NotNil(t, dev)
		return cfg, dev
	}

	t.Run("multi_node true without fabric defaults", func(t *testing.T) {
		persistSetterWrites(t)
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		topoPath := filepath.Join(dir, "topology.yaml")
		require.NoError(t, os.WriteFile(topoPath, []byte(topologyYAML), 0o644))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
version: "1.0"
system:
  driver_version: "620.10"
  num_devices: 2
device_defaults:
  architecture: blackwell
nvlink:
  version: 5
  links_per_gpu: 18
  multi_node: true
  nvle_enabled: true
confidential_compute:
  mode: "on"
  multi_gpu_mode: nvle
`), 0o644))

		cfgA, devA := loadNode(t, cfgPath, topoPath, "nodeA")
		require.Nil(t, cfgA.YAMLConfig.DeviceDefaults.Fabric, "fabric defaults must not be synthesized")
		tableA, ret := devA.GetMockNvlinkRemapTableInfo()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, uint32(0), tableA.Alid)
		require.Equal(t, uint32(16), tableA.Size)
		privA, ret := devA.GetMockNvlinkNvlePrivateInfo()
		require.Equal(t, nvml.SUCCESS, ret)

		cfgB, devB := loadNode(t, cfgPath, topoPath, "nodeB")
		require.Nil(t, cfgB.YAMLConfig.DeviceDefaults.Fabric, "fabric defaults must not be synthesized")
		tableB, ret := devB.GetMockNvlinkRemapTableInfo()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, uint32(8), tableB.Alid)
		require.Equal(t, uint32(16), tableB.Size)
		privB, ret := devB.GetMockNvlinkNvlePrivateInfo()
		require.Equal(t, nvml.SUCCESS, ret)

		require.Equal(t, nvml.SUCCESS, devA.SetupMockNvlinkNvleEncryptionKey(NvlinkNvleKeySetup{
			LocalAlid:     0,
			RemoteAlid:    8,
			LocalPrivate:  privA,
			RemotePrivate: privB,
		}), "cross-node key setup succeeds across distinct ALIDs")
	})

	t.Run("multi_node false with fabric defaults", func(t *testing.T) {
		persistSetterWrites(t)
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		topoPath := filepath.Join(dir, "topology.yaml")
		require.NoError(t, os.WriteFile(topoPath, []byte(topologyYAML), 0o644))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
version: "1.0"
system:
  driver_version: "620.10"
  num_devices: 2
device_defaults:
  architecture: blackwell
  fabric:
    cluster_uuid: "00000000-0000-0000-0000-000000000000"
    clique_id: 0
nvlink:
  version: 5
  links_per_gpu: 18
  multi_node: false
  nvle_enabled: true
confidential_compute:
  mode: "on"
  multi_gpu_mode: nvle
`), 0o644))

		cfgA, devA := loadNode(t, cfgPath, topoPath, "nodeA")
		require.Equal(t, uint32(5), cfgA.YAMLConfig.DeviceDefaults.Fabric.CliqueID)
		tableA, ret := devA.GetMockNvlinkRemapTableInfo()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, uint32(0), tableA.Alid)
		require.Equal(t, uint32(8), tableA.Size)
		privA, ret := devA.GetMockNvlinkNvlePrivateInfo()
		require.Equal(t, nvml.SUCCESS, ret)

		cfgB, devB := loadNode(t, cfgPath, topoPath, "nodeB")
		require.Equal(t, uint32(5), cfgB.YAMLConfig.DeviceDefaults.Fabric.CliqueID)
		tableB, ret := devB.GetMockNvlinkRemapTableInfo()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, uint32(0), tableB.Alid)
		require.Equal(t, uint32(8), tableB.Size)

		remoteBlob := make([]byte, len(privA))
		binary.BigEndian.PutUint32(remoteBlob, 8)
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, devA.SetupMockNvlinkNvleEncryptionKey(NvlinkNvleKeySetup{
			LocalAlid:     0,
			RemoteAlid:    8,
			LocalPrivate:  privA,
			RemotePrivate: remoteBlob,
		}), "cross-node key setup must fail on a single-node NVLink board")
	})
}
