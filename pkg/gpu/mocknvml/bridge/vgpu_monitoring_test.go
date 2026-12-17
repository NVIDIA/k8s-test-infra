// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/binary"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

const monitoringProfile = `
version: "1.0"
system:
  driver_version: "580.65.06"
  num_devices: 1
device_defaults:
  memory:
    total_bytes: 42949672960
  virtualization:
    mode: host_vgpu
    host_vgpu_mode: sriov
    vgpu:
%s
      types:
        - id: 474
          name: "NVIDIA A100-4C"
          framebuffer_mib: 4096
          max_instances: 10
%s
      instances:
        - type: "NVIDIA A100-4C"
          utilization: {sm: 40, memory: 25, encoder: 10, decoder: 5}
          accounting_mode: enabled
        - type: "NVIDIA A100-4C"
`

func newMonitoringEngine(t *testing.T, vgpuFields, typeFields string) *bridgeEngine {
	t.Helper()
	return newBridgeEngine(t, fmt.Sprintf(monitoringProfile, vgpuFields, typeFields))
}

func uintSample(v [8]byte) uint32 {
	return binary.NativeEndian.Uint32(v[:4])
}

// DCGM probes with a NULL buffer and accepts INSUFFICIENT_SIZE with the count,
// then reads each sample's values as unsigned ints. The bubble's clock stands
// still, so the last call cannot straddle a sample boundary and see a newer one.
func TestVgpuUtilization_TwoCallContract(t *testing.T) {
	synctest.Test(t, testVgpuUtilizationTwoCallContract)
}

func testVgpuUtilizationTwoCallContract(t *testing.T) {
	b := newMonitoringEngine(t, "", "")
	h := b.handle(t, 0)

	_, count, _, ret := vgpuUtilizationForTest(h, 0, 0)
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), ret)
	require.Equal(t, uint32(2), count)

	_, count, _, ret = vgpuUtilizationForTest(h, 0, 1)
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), ret, "two instances, room for one")
	require.Equal(t, uint32(2), count)

	valType, count, samples, ret := vgpuUtilizationForTest(h, 0, 2)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(2), count)
	require.Equal(t, nvml.VALUE_TYPE_UNSIGNED_INT, valType)
	busy, idle := samples[0], samples[1]
	require.Equal(t, uint32(1001), busy.VgpuInstance)
	require.Equal(t, []uint32{40, 25, 10, 5}, []uint32{
		uintSample(busy.SmUtil), uintSample(busy.MemUtil), uintSample(busy.EncUtil), uintSample(busy.DecUtil),
	})
	require.Equal(t, uint32(1002), idle.VgpuInstance)
	require.Equal(t, []uint32{0, 0, 0, 0}, []uint32{
		uintSample(idle.SmUtil), uintSample(idle.MemUtil), uintSample(idle.EncUtil), uintSample(idle.DecUtil),
	})
	require.NotZero(t, busy.TimeStamp)

	_, _, _, ret = vgpuUtilizationForTest(h, busy.TimeStamp, 2)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), ret, "nothing newer than the last sample read")
}

// The header requires INVALID_ARGUMENT for a buffer offered with no room in it,
// which DCGM's second call tolerates when the count it read was zero.
func TestVgpuUtilization_BufferWithZeroCount(t *testing.T) {
	b := newMonitoringEngine(t, "", "")
	for name, ret := range vgpuZeroCountBufferForTest(b.handle(t, 0)) {
		require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), ret, name)
	}
}

// Run in a bubble for the same reason as the two-call contract: the last call
// must not straddle a sample boundary.
func TestVgpuInstancesUtilizationInfo(t *testing.T) {
	synctest.Test(t, testVgpuInstancesUtilizationInfo)
}

func testVgpuInstancesUtilizationInfo(t *testing.T) {
	b := newMonitoringEngine(t, "", "")
	h := b.handle(t, 0)
	v1 := nvml.STRUCT_VERSION(nvml.VgpuInstancesUtilizationInfo_v1{}, 1)

	_, _, ret := vgpuInstancesUtilizationInfoForTest(h, v1+1, 0, 2)
	require.Equal(t, uint32(nvml.ERROR_ARGUMENT_VERSION_MISMATCH), ret)

	info, _, ret := vgpuInstancesUtilizationInfoForTest(h, v1, 0, 0)
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), ret)
	require.Equal(t, uint32(2), info.VgpuInstanceCount)

	info, _, ret = vgpuInstancesUtilizationInfoForTest(h, v1, 0, 1)
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), ret, "two instances, room for one")
	require.Equal(t, uint32(2), info.VgpuInstanceCount)

	info, samples, ret := vgpuInstancesUtilizationInfoForTest(h, v1, 0, 2)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(nvml.VALUE_TYPE_UNSIGNED_INT), info.SampleValType)
	require.Len(t, samples, 2)
	require.Equal(t, uint32(1001), samples[0].VgpuInstance)
	require.Equal(t, uint32(40), uintSample(samples[0].SmUtil))
	require.Equal(t, uint32(5), uintSample(samples[0].DecUtil))
	require.Zero(t, uintSample(samples[0].JpgUtil))
	require.Equal(t, uint32(1002), samples[1].VgpuInstance)

	_, _, ret = vgpuInstancesUtilizationInfoForTest(h, v1, samples[0].TimeStamp, 2)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), ret, "nothing newer than the last sample read")
}

// No process runs in a simulated guest, so both process lists are empty and
// DCGM's probe succeeds with count 0.
func TestVgpuProcessUtilization_IsEmpty(t *testing.T) {
	b := newMonitoringEngine(t, "", "")
	h := b.handle(t, 0)

	count, ret := vgpuProcessUtilizationForTest(h, 0)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Zero(t, count)

	v1 := nvml.STRUCT_VERSION(nvml.VgpuProcessesUtilizationInfo_v1{}, 1)
	count, ret = vgpuProcessesUtilizationInfoForTest(h, v1)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Zero(t, count)
	_, ret = vgpuProcessesUtilizationInfoForTest(h, 1)
	require.Equal(t, uint32(nvml.ERROR_ARGUMENT_VERSION_MISMATCH), ret)
}

func TestVgpuUtilization_BareMetalIsNotSupported(t *testing.T) {
	b := newBridgeEngine(t, fmt.Sprintf(slotTestConfig, slotBareMetalVirtualization))
	h := b.handle(t, 0)

	_, _, _, ret := vgpuUtilizationForTest(h, 0, 1)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret)
	_, ret = vgpuProcessUtilizationForTest(h, 0)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret)
}

func TestVgpuInstance_IdleSessions(t *testing.T) {
	newMonitoringEngine(t, "", "")

	enc, fbc, encRet, fbcRet := vgpuSessionCountsForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), encRet)
	require.Equal(t, uint32(nvml.SUCCESS), fbcRet)
	require.Zero(t, enc)
	require.Zero(t, fbc)

	_, _, encRet, fbcRet = vgpuSessionCountsForTest(1003)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), encRet)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), fbcRet)
}

// A setter and a later reader are usually two processes, so the capacity has
// to survive through the override document.
func TestVgpuInstance_EncoderCapacity(t *testing.T) {
	newMonitoringEngine(t, "", "")

	capacity, ret := vgpuEncoderCapacityForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(100), capacity)

	require.Equal(t, uint32(nvml.SUCCESS), vgpuSetEncoderCapacityForTest(1001, 40))
	capacity, ret = vgpuEncoderCapacityForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(40), capacity)
	capacity, ret = vgpuEncoderCapacityForTest(1002)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(100), capacity, "the other instance keeps its capacity")

	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), vgpuSetEncoderCapacityForTest(1001, 101))
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), vgpuSetEncoderCapacityForTest(0, 50))
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), vgpuSetEncoderCapacityForTest(1003, 50))
}

func TestVgpuInstance_GuestPciID(t *testing.T) {
	newMonitoringEngine(t, "", "")

	id, _, ret := vgpuGpuPciIDForTest(1001, nvml.DEVICE_PCI_BUS_ID_BUFFER_SIZE)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, "00000000:00:00.0", id, "NVML's answer while no guest driver runs")

	_, length, ret := vgpuGpuPciIDForTest(1001, 4)
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), ret)
	require.Equal(t, uint32(len("00000000:00:00.0")+1), length)
}

func TestVgpuInstance_MdevUUID(t *testing.T) {
	newMonitoringEngine(t, "", "")
	uuid, ret := vgpuMdevUUIDForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, uuid)

	newMonitoringEngine(t, "      hypervisor: vmware", "")
	_, ret = vgpuMdevUUIDForTest(1001)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), ret, "only KVM has mediated devices")
}

func TestVgpuInstance_LicenseStatusAgreesWithLicenseInfo(t *testing.T) {
	newMonitoringEngine(t, "", "")
	licensed, ret := vgpuLicenseStatusForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint32(1), licensed)
}

// The first instance's entry turns accounting on; the second is left at the
// default, off.
func TestVgpuInstance_AccountingFollowsTheMode(t *testing.T) {
	newMonitoringEngine(t, "", "")

	mode, ret := vgpuAccountingModeForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, nvml.FEATURE_ENABLED, mode)
	count, pidsRet, statsRet, clearRet := vgpuAccountingForTest(1001)
	require.Equal(t, uint32(nvml.SUCCESS), pidsRet)
	require.Zero(t, count)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), statsRet)
	require.Equal(t, uint32(nvml.SUCCESS), clearRet)

	mode, ret = vgpuAccountingModeForTest(1002)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, nvml.FEATURE_DISABLED, mode)
	_, pidsRet, statsRet, clearRet = vgpuAccountingForTest(1002)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), pidsRet)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), statsRet)
	require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), clearRet)
}

func TestVgpuType_HostSideDefaults(t *testing.T) {
	newMonitoringEngine(t, "", "")
	v1 := nvml.STRUCT_VERSION(nvml.VgpuTypeBar1Info_v1{}, 1)

	bar1, ret := vgpuTypeBAR1ForTest(474, v1)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint64(256), bar1)
	_, ret = vgpuTypeBAR1ForTest(474, 1)
	require.Equal(t, uint32(nvml.ERROR_ARGUMENT_VERSION_MISMATCH), ret)

	fb, ret := vgpuTypeFbReservationForTest(474)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Zero(t, fb)
	heap, ret := vgpuTypeGspHeapSizeForTest(474)
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Zero(t, heap)

	for capability, want := range map[nvml.VgpuCapability]uint32{
		nvml.VGPU_CAP_NVLINK_P2P:           0,
		nvml.VGPU_CAP_GPUDIRECT:            0,
		nvml.VGPU_CAP_MULTI_VGPU_EXCLUSIVE: 0,
		nvml.VGPU_CAP_EXCLUSIVE_TYPE:       1,
		nvml.VGPU_CAP_EXCLUSIVE_SIZE:       1,
	} {
		got, ret := vgpuTypeCapabilityForTest(474, capability)
		require.Equal(t, uint32(nvml.SUCCESS), ret)
		require.Equal(t, want, got, "capability %d", capability)
	}
	_, ret = vgpuTypeCapabilityForTest(474, nvml.VGPU_CAP_COUNT)
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), ret)
	_, ret = vgpuTypeCapabilityForTest(9999, nvml.VGPU_CAP_GPUDIRECT)
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), ret)
}

func TestVgpuType_HostSideFieldsFromTheProfile(t *testing.T) {
	newMonitoringEngine(t, "", `          bar1_mib: 8192
          fb_reservation_bytes: 104857600
          gsp_heap_bytes: 33554432
          capabilities: {gpudirect: true, exclusive_size: false}`)

	bar1, ret := vgpuTypeBAR1ForTest(474, nvml.STRUCT_VERSION(nvml.VgpuTypeBar1Info_v1{}, 1))
	require.Equal(t, uint32(nvml.SUCCESS), ret)
	require.Equal(t, uint64(8192), bar1)
	fb, _ := vgpuTypeFbReservationForTest(474)
	require.Equal(t, uint64(104857600), fb)
	heap, _ := vgpuTypeGspHeapSizeForTest(474)
	require.Equal(t, uint64(33554432), heap)
	got, _ := vgpuTypeCapabilityForTest(474, nvml.VGPU_CAP_GPUDIRECT)
	require.Equal(t, uint32(1), got)
	got, _ = vgpuTypeCapabilityForTest(474, nvml.VGPU_CAP_EXCLUSIVE_SIZE)
	require.Equal(t, uint32(0), got)
}
