// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// twoDevices initializes an engine from cfg and returns its first two
// ConfigurableDevices, for pairwise P2P assertions.
func twoDevices(t *testing.T, cfg *Config) (*ConfigurableDevice, *ConfigurableDevice) {
	t.Helper()
	e := NewEngine(cfg)
	require.Equal(t, nvml.SUCCESS, e.Init(), "engine init")
	t.Cleanup(func() { _ = e.Shutdown() })

	h0, _ := e.DeviceGetHandleByIndex(0)
	h1, _ := e.DeviceGetHandleByIndex(1)
	cd0, ok0 := e.LookupDevice(h0).(*ConfigurableDevice)
	cd1, ok1 := e.LookupDevice(h1).(*ConfigurableDevice)
	require.True(t, ok0 && ok1, "expected ConfigurableDevice handles")
	return cd0, cd1
}

// TestGetP2PStatus_SwitchFabric is the unit-level guard for the
// `nvidia-smi topo -m` NV# regression: nvidia-smi renders an NV# cell only
// when nvmlDeviceGetP2PStatus reports the pair NVLink-P2P-OK. Switch-fanned
// GPUs (gb200-like) must therefore report OK between distinct GPUs and OK on
// the diagonal.
func TestGetP2PStatus_SwitchFabric(t *testing.T) {
	yaml := &YAMLConfig{
		System: SystemConfig{DriverVersion: "560.35.03", NumDevices: 2},
		NVLink: &NVLinkConfig{
			Version:              5,
			LinksPerGPU:          18,
			BandwidthPerLinkMbps: 53000,
			Switches: []NVSwitchConfig{
				{BDF: "0000:01:00.0"},
				{BDF: "0000:02:00.0"},
			},
		},
	}
	cd0, cd1 := twoDevices(t, &Config{NumDevices: 2, DriverVersion: "560.35.03", YAMLConfig: yaml})

	for _, idx := range []nvml.GpuP2PCapsIndex{nvml.P2P_CAPS_INDEX_NVLINK, nvml.P2P_CAPS_INDEX_READ} {
		status, ret := cd0.GetP2PStatus(cd1, idx)
		require.Equal(t, nvml.SUCCESS, ret, "P2PStatus(0,1,idx=%d) ret", idx)
		require.Equal(t, nvml.P2P_STATUS_OK, status, "P2PStatus(0,1,idx=%d) status", idx)
	}

	// Symmetric.
	status, ret := cd1.GetP2PStatus(cd0, nvml.P2P_CAPS_INDEX_NVLINK)
	require.Equal(t, nvml.SUCCESS, ret, "P2PStatus(1,0) ret")
	require.Equal(t, nvml.P2P_STATUS_OK, status, "P2PStatus(1,0) status")

	// Diagonal: a device is always P2P-OK with itself.
	status, ret = cd0.GetP2PStatus(cd0, nvml.P2P_CAPS_INDEX_NVLINK)
	require.Equal(t, nvml.SUCCESS, ret, "P2PStatus(0,0) ret")
	require.Equal(t, nvml.P2P_STATUS_OK, status, "P2PStatus(0,0) status")
}

// TestGetP2PStatus_NoNVLink verifies a profile without an NVLink fabric
// reports NOT_SUPPORTED between distinct GPUs, so nvidia-smi falls back to
// the PCIe path (no NV# cell) — the negative control (b200/t4/l40s).
func TestGetP2PStatus_NoNVLink(t *testing.T) {
	cfg := &Config{NumDevices: 2, DriverVersion: "550.0", YAMLConfig: &YAMLConfig{
		System: SystemConfig{DriverVersion: "550.0", NumDevices: 2},
	}}
	cd0, cd1 := twoDevices(t, cfg)

	status, ret := cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_NVLINK)
	require.Equal(t, nvml.SUCCESS, ret, "P2PStatus(0,1) no-nvlink ret")
	require.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, status, "P2PStatus(0,1) no-nvlink status")
}

func TestGetP2PStatus_PerCapabilityOverride(t *testing.T) {
	t.Parallel()

	yc := &YAMLConfig{
		Version: "1.0",
		System:  SystemConfig{DriverVersion: "580.65.06", NumDevices: 2},
		NVLink: &NVLinkConfig{
			Version:              4,
			LinksPerGPU:          18,
			BandwidthPerLinkMbps: 26562,
			Switches:             []NVSwitchConfig{{BDF: "0000:05:00.0"}},
		},
		P2PStatus: &P2PStatusConfig{
			Read:    "ok",
			Write:   "ok",
			NVLink:  "ok",
			Atomics: "chipset_not_supported",
			PCI:     "not_supported",
			Unknown: "ioh_topology_not_supported",
		},
	}
	require.NoError(t, validateYAMLConfig(yc))

	cd0, cd1 := twoDevices(t, &Config{NumDevices: 2, DriverVersion: "580.65.06", YAMLConfig: yc})

	want := map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
		nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_OK,
		nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_OK,
		nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_OK,
		nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_CHIPSET_NOT_SUPPORTED,
		nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_NOT_SUPPORTED,
		nvml.P2P_CAPS_INDEX_UNKNOWN: nvml.P2P_STATUS_IOH_TOPOLOGY_NOT_SUPPORTED,
	}

	for capIdx, wantStatus := range want {
		for _, pair := range []struct {
			name string
			a, b *ConfigurableDevice
		}{
			{"cross", cd0, cd1},
			{"self", cd0, cd0},
		} {
			status, ret := pair.a.GetP2PStatus(pair.b, capIdx)
			require.Equal(t, nvml.SUCCESS, ret, "%s cap=%d", pair.name, capIdx)
			require.Equal(t, wantStatus, status, "%s cap=%d", pair.name, capIdx)
		}
	}

	_, ret := cd0.GetP2PStatus(cd1, nvml.GpuP2PCapsIndex(99))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
}

func TestGetP2PStatus_SeparateRootComplexes(t *testing.T) {
	t.Parallel()

	yc := &YAMLConfig{
		Version: "1.0",
		System:  SystemConfig{DriverVersion: "580.65.06", NumDevices: 3},
		Devices: []DeviceOverride{
			{Index: 0, DeviceConfig: DeviceConfig{PCI: &PCIConfig{BusID: "0000:1A:00.0"}}},
			{Index: 1, DeviceConfig: DeviceConfig{PCI: &PCIConfig{BusID: "0000:1B:00.0"}}},
			{Index: 2, DeviceConfig: DeviceConfig{PCI: &PCIConfig{BusID: "0000:8A:00.0"}}},
		},
		NVLink: &NVLinkConfig{
			Version:              4,
			LinksPerGPU:          18,
			BandwidthPerLinkMbps: 26562,
			Switches:             []NVSwitchConfig{{BDF: "0000:05:00.0"}},
		},
		PCIeTopology: &PCIeTopologyConfig{
			RootComplexes: []RootComplexConfig{
				{ID: "pci0000:00", NUMANode: 0, Devices: []string{"0000:1A:00.0", "0000:1B:00.0"}},
				{ID: "pci0000:80", NUMANode: 1, Devices: []string{"0000:8A:00.0"}},
			},
		},
	}
	e := NewEngine(&Config{NumDevices: 3, DriverVersion: "580.65.06", YAMLConfig: yc})
	require.Equal(t, nvml.SUCCESS, e.Init())
	t.Cleanup(func() { _ = e.Shutdown() })

	h0, _ := e.DeviceGetHandleByIndex(0)
	h1, _ := e.DeviceGetHandleByIndex(1)
	h2, _ := e.DeviceGetHandleByIndex(2)
	cd0 := e.LookupDevice(h0).(*ConfigurableDevice)
	cd1 := e.LookupDevice(h1).(*ConfigurableDevice)
	cd2 := e.LookupDevice(h2).(*ConfigurableDevice)

	// Same root complex: PCI defaults to OK when NVLink is present.
	status, ret := cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_PCI)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_OK, status)

	// Separate root complexes: PCI defaults to NOT_SUPPORTED.
	status, ret = cd0.GetP2PStatus(cd2, nvml.P2P_CAPS_INDEX_PCI)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, status)

	for _, capIdx := range []nvml.GpuP2PCapsIndex{
		nvml.P2P_CAPS_INDEX_READ,
		nvml.P2P_CAPS_INDEX_WRITE,
		nvml.P2P_CAPS_INDEX_NVLINK,
		nvml.P2P_CAPS_INDEX_ATOMICS,
		nvml.P2P_CAPS_INDEX_UNKNOWN,
	} {
		status, ret := cd0.GetP2PStatus(cd2, capIdx)
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, nvml.P2P_STATUS_OK, status)
	}
}

func TestGetP2PStatus_OverrideWithoutNVLink(t *testing.T) {
	t.Parallel()

	yc := &YAMLConfig{
		Version: "1.0",
		System:  SystemConfig{DriverVersion: "580.65.06", NumDevices: 2},
		P2PStatus: &P2PStatusConfig{
			Read:  "ok",
			Write: "gpu_not_supported",
			PCI:   "disabled_by_regkey",
		},
	}
	cd0, cd1 := twoDevices(t, &Config{NumDevices: 2, DriverVersion: "580.65.06", YAMLConfig: yc})

	status, ret := cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_READ)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_OK, status)

	status, ret = cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_WRITE)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_GPU_NOT_SUPPORTED, status)

	status, ret = cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_PCI)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_DISABLED_BY_REGKEY, status)

	// Unset capability falls back to NOT_SUPPORTED without NVLink.
	status, ret = cd0.GetP2PStatus(cd1, nvml.P2P_CAPS_INDEX_NVLINK)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, status)
}

func TestValidateYAMLConfig_InvalidP2PStatus(t *testing.T) {
	t.Parallel()

	yc := &YAMLConfig{
		Version:   "1.0",
		System:    SystemConfig{DriverVersion: "580.65.06"},
		P2PStatus: &P2PStatusConfig{PCI: "bogus"},
	}
	err := validateYAMLConfig(yc)
	require.ErrorContains(t, err, "p2p_status.pci")
}

func TestGetP2PStatus_H100Profile(t *testing.T) {
	t.Parallel()

	paths := []string{
		filepath.Join("..", "configs", "mock-nvml-config-h100.yaml"),
		filepath.Join("..", "..", "..", "..", "deployments", "nvml-mock", "helm", "nvml-mock", "profiles", "h100.yaml"),
	}

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()

			yc, err := LoadYAMLConfig(path)
			require.NoError(t, err)

			e := NewEngine(&Config{NumDevices: len(yc.Devices), DriverVersion: yc.System.DriverVersion, YAMLConfig: yc})
			require.Equal(t, nvml.SUCCESS, e.Init())
			t.Cleanup(func() { _ = e.Shutdown() })

			h0, _ := e.DeviceGetHandleByIndex(0)
			h1, _ := e.DeviceGetHandleByIndex(1)
			h4, _ := e.DeviceGetHandleByIndex(4)
			d0 := e.LookupDevice(h0).(*ConfigurableDevice)
			d1 := e.LookupDevice(h1).(*ConfigurableDevice)
			d4 := e.LookupDevice(h4).(*ConfigurableDevice)

			// Self pair, same root complex (0,1), and cross root complex (0,4).
			for _, peer := range []*ConfigurableDevice{d0, d1, d4} {
				status, ret := d0.GetP2PStatus(peer, nvml.P2P_CAPS_INDEX_PCI)
				require.Equal(t, nvml.SUCCESS, ret)
				require.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, status)

				for _, capIdx := range []nvml.GpuP2PCapsIndex{
					nvml.P2P_CAPS_INDEX_READ,
					nvml.P2P_CAPS_INDEX_WRITE,
					nvml.P2P_CAPS_INDEX_NVLINK,
					nvml.P2P_CAPS_INDEX_ATOMICS,
					nvml.P2P_CAPS_INDEX_UNKNOWN,
				} {
					status, ret := d0.GetP2PStatus(peer, capIdx)
					require.Equal(t, nvml.SUCCESS, ret)
					require.Equal(t, nvml.P2P_STATUS_OK, status)
				}
			}
		})
	}
}
