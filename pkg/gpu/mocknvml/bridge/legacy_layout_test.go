// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// A binary built against an old header allocates the struct that header
// declared, so these sizes are the old headers' and must not follow go-nvml's
// current types.
func TestLegacyLayouts_MatchTheirHeaders(t *testing.T) {
	t.Parallel()
	require.Equal(t, map[string]uintptr{
		"ProcessInfo_v1":         unsafe.Sizeof(nvml.ProcessInfo_v1{}),
		"PciInfo":                52,
		"EventData":              24,
		"DeviceAttributes":       24,
		"ComputeInstanceInfo":    24,
		"VgpuLicenseInfo":        20,
		"GridLicensableFeatures": 416,
	}, legacyLayoutSizesForTest())
}

const legacyProcessesProfile = `version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 1
devices:
  - index: 0
    pci:
      bus_id: "0000:3B:00.0"
    processes:
      - {pid: 4242, type: "C", used_memory_mib: 1024}
      - {pid: 4343, type: "G", used_memory_mib: 512}
      - {pid: 4444, type: "M", used_memory_mib: 256}
`

func TestLegacyRunningProcesses_WriteSixteenByteEntries(t *testing.T) {
	b := newBridgeEngine(t, legacyProcessesProfile)
	h := b.handle(t, 0)
	for kind, want := range map[string]struct {
		pid uint32
		mib uint64
	}{
		"compute":  {4242, 1024},
		"graphics": {4343, 512},
		"mps":      {4444, 256},
	} {
		t.Run(kind, func(t *testing.T) {
			pid, used, count, ret, intact := legacyRunningProcessForTest(h, kind)
			require.Equal(t, uint32(nvml.SUCCESS), ret)
			require.True(t, intact, "wrote past a one-entry nvmlProcessInfo_v1_t array")
			require.Equal(t, uint32(1), count)
			require.Equal(t, want.pid, pid)
			require.Equal(t, want.mib<<20, used)
		})
	}
}

func TestLegacyPciInfo_WritesTheNVML8Struct(t *testing.T) {
	b := newBridgeEngine(t, legacyProcessesProfile)
	h := b.handle(t, 0)
	want, ret := b.device(t, 0).GetPciInfo()
	require.Equal(t, nvml.SUCCESS, ret)

	for name, v2 := range map[string]bool{"unversioned": false, "v2": true} {
		t.Run(name, func(t *testing.T) {
			got, ret, intact := legacyPciInfoForTest(h, v2)
			require.Equal(t, uint32(nvml.SUCCESS), ret)
			require.True(t, intact, "wrote past the 52-byte legacy nvmlPciInfo_t")
			require.Equal(t, legacyPciInfoResult{
				busID:          "0000:3B:00.0",
				domain:         want.Domain,
				bus:            want.Bus,
				device:         want.Device,
				pciDeviceID:    want.PciDeviceId,
				pciSubSystemID: want.PciSubSystemId,
			}, got)
		})
	}
}

func TestLegacyNvLinkRemotePciInfo_WritesTheNVML8Struct(t *testing.T) {
	b := newBridgeEngine(t, `version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 1
nvlink:
  links_per_gpu: 6
  links:
    - {link: 0, state: active, remote_pci_bus_id: "0000:3B:00.0"}
`)
	got, ret, intact := legacyNvLinkRemotePciInfoForTest(b.handle(t, 0), 0)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.True(t, intact, "wrote past the 52-byte legacy nvmlPciInfo_t")
	require.Equal(t, "0000:3B:00.0", got.busID)
	require.Equal(t, uint32(0x3B), got.bus)
}

func TestLegacyMIGInfo_WritesTheNVML11Structs(t *testing.T) {
	device := bootMIGEngine(t, migOffConfig, filepath.Join(t.TempDir(), "overrides.yaml"))
	ret, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.SUCCESS, ret)
	gi, ret := migCreateGpuInstance(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)
	ci, ret := migCreateComputeInstance(gi, nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)

	t.Run("ComputeInstanceGetInfo", func(t *testing.T) {
		want, _, _, ret := engine.GetEngine().ComputeInstanceGetInfo(ci)
		require.Equal(t, nvml.SUCCESS, ret)

		got, r, intact := legacyComputeInstanceInfoForTest(ci)
		require.Equal(t, uint32(nvml.SUCCESS), r)
		require.True(t, intact, "wrote the placement past the 24-byte legacy nvmlComputeInstanceInfo_t")
		require.Equal(t, device, got.device)
		require.Equal(t, gi, got.gpuInstance)
		require.Equal(t, want.Id, got.id)
		require.Equal(t, want.ProfileId, got.profileID)
	})

	t.Run("DeviceGetAttributes", func(t *testing.T) {
		migDevice, ret := engine.GetEngine().DeviceGetMigDeviceHandleByIndex(device, 0)
		require.Equal(t, nvml.SUCCESS, ret)
		want, ret := lookupConfigurableForTest(migDevice).GetAttributes()
		require.Equal(t, nvml.SUCCESS, ret)

		got, r, intact := legacyDeviceAttributesForTest(migDevice)
		require.Equal(t, uint32(nvml.SUCCESS), r)
		require.True(t, intact, "wrote the slice counts past the 24-byte legacy nvmlDeviceAttributes_t")
		require.Equal(t, [6]uint32{
			want.MultiprocessorCount, want.SharedCopyEngineCount, want.SharedDecoderCount,
			want.SharedEncoderCount, want.SharedJpegCount, want.SharedOfaCount,
		}, got)
	})
}

func TestLegacyVgpuInstanceLicenseInfo_WritesTheNVML11Struct(t *testing.T) {
	b := newBridgeEngine(t, `version: "1.0"
system:
  driver_version: "580.65.06"
  num_devices: 1
device_defaults:
  memory:
    total_bytes: 42949672960
  virtualization:
`+slotHostVirtualization+"\n")
	ids, ret := b.device(t, 0).VgpuActiveInstanceIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.NotEmpty(t, ids)

	licensed, status, r, intact := legacyVgpuLicenseInfoForTest(ids[0])
	require.Equal(t, uint32(nvml.SUCCESS), r)
	require.True(t, intact, "wrote currentState past the 20-byte legacy nvmlVgpuLicenseInfo_t")
	require.Equal(t, uint8(1), licensed)
	require.Equal(t, uint8(nvml.GRID_LICENSE_EXPIRY_PERMANENT), status)
}

func TestLegacyGridLicensableFeatures_WritesTheNVML9Struct(t *testing.T) {
	b := newBridgeEngine(t, `version: "1.0"
system:
  driver_version: "580.65.06"
  num_devices: 1
device_defaults:
  virtualization:
`+slotGuestVirtualization+"\n")

	got, ret, intact := legacyGridLicensableFeaturesForTest(b.handle(t, 0))
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.True(t, intact, "wrote past the 416-byte legacy nvmlGridLicensableFeatures_t")
	require.Equal(t, legacyGridFeaturesResult{
		supported:    1,
		count:        1,
		featureCode:  uint32(nvml.GRID_LICENSE_FEATURE_CODE_VGPU),
		featureState: 1,
	}, got)
}
