// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func TestVgpuHost_InstancesAreIdleByDefault(t *testing.T) {
	t.Parallel()
	e := newVgpuEngine(t, 1, vgpuHostVirtualization(2))

	inst, ret := e.VgpuInstance(1002)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, VGPUUtilizationConfig{}, inst.Utilization)
	require.Equal(t, uint32(100), inst.EncoderCapacity)
	require.Equal(t, nvml.FEATURE_DISABLED, inst.AccountingMode())
	require.Equal(t, "00000000:00:00.0", inst.GuestPciID())
	require.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, inst.MdevUUID)
	require.NotEqual(t, inst.UUID, inst.MdevUUID, "the mdev UUID has its own salt")
	require.NotEqual(t, inst.VMID, inst.MdevUUID)
}

func TestVgpuHost_TypeOverridesHostSideFields(t *testing.T) {
	t.Parallel()
	on, off := true, false
	virt := vgpuHostVirtualization(1)
	virt.VGPU.Types[0].BAR1MiB = 8192
	virt.VGPU.Types[0].FBReservationBytes = 100 << 20
	virt.VGPU.Types[0].GSPHeapBytes = 32 << 20
	virt.VGPU.Types[0].Capabilities = &VGPUTypeCapabilities{GPUDirect: &on, ExclusiveSize: &off}
	e := newVgpuEngine(t, 1, virt)

	got, ret := e.VgpuType(474)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(8192), got.BAR1MiB)
	require.Equal(t, uint64(100<<20), got.FBReservationBytes)
	require.Equal(t, uint64(32<<20), got.GSPHeapBytes)
	require.Equal(t, [nvml.VGPU_CAP_COUNT]bool{
		nvml.VGPU_CAP_GPUDIRECT:      true,
		nvml.VGPU_CAP_EXCLUSIVE_TYPE: true,
	}, got.Capabilities, "an unset capability keeps its default")
}

func TestVgpuHost_InstanceEntryCarriesItsState(t *testing.T) {
	t.Parallel()
	virt := vgpuHostVirtualization(2)
	util := &VGPUUtilizationConfig{SM: 40, Memory: 25, Encoder: 10, Decoder: 5}
	virt.VGPU.Instances = []VGPUInstanceConfig{
		{Type: "NVIDIA A100-4C", Utilization: util, AccountingMode: "enabled"},
		{Type: "NVIDIA A100-4C"},
	}
	e := newVgpuEngine(t, 1, virt)

	busy, ret := e.VgpuInstance(1001)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, *util, busy.Utilization)
	require.Equal(t, nvml.FEATURE_ENABLED, busy.AccountingMode())

	idle, ret := e.VgpuInstance(1002)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, VGPUUtilizationConfig{}, idle.Utilization)
	require.Equal(t, nvml.FEATURE_DISABLED, idle.AccountingMode())

	d := vgpuDevice(t, e, 0)
	samples, _, ret := d.VgpuUtilization(0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, samples, 2)
	require.Equal(t, *util, samples[0].Utilization, "the list and the lookup agree")
}

// Only KVM has mediated devices.
func TestVgpuHost_MdevUUIDFollowsTheHypervisor(t *testing.T) {
	t.Parallel()
	for hypervisor, wantMdev := range map[string]bool{"": true, "kvm": true, "vmware": false} {
		virt := vgpuHostVirtualization(1)
		virt.VGPU.Hypervisor = hypervisor
		inst, ret := newVgpuEngine(t, 1, virt).VgpuInstance(1001)
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, wantMdev, inst.MdevUUID != "", "hypervisor %q", hypervisor)
	}
}

func TestVgpuHost_AccountingFollowsTheMode(t *testing.T) {
	t.Parallel()
	off := VgpuInstance{}
	_, ret := off.AccountingPids()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = off.AccountingStats(1)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, off.ClearAccountingPids())

	on := VgpuInstance{AccountingEnabled: true}
	pids, ret := on.AccountingPids()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, pids, "no process runs in a simulated guest")
	_, ret = on.AccountingStats(1)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret)
	require.Equal(t, nvml.SUCCESS, on.ClearAccountingPids())
}

// A poller hands back the timestamp it was given, and must not see the same
// sample twice.
// The bubble's clock stands still between the two calls, which would
// otherwise straddle a sample boundary now and then and see a newer sample.
func TestVgpuHost_UtilizationSamplesAfterLastSeen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testVgpuHostUtilizationSamplesAfterLastSeen)
}

func testVgpuHostUtilizationSamplesAfterLastSeen(t *testing.T) {
	d := vgpuDevice(t, newVgpuEngine(t, 1, vgpuHostVirtualization(3)), 0)

	samples, ts, ret := d.VgpuUtilization(0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, samples, 3, "one sample per running instance")
	require.NotZero(t, ts)
	require.LessOrEqual(t, ts, uint64(time.Now().UnixMicro()))

	again, _, ret := d.VgpuUtilization(ts)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "no sample is newer than the last one read")
	require.Empty(t, again)
}

// With nothing running there are no samples to miss: the call succeeds empty,
// as the header documents for an instance count of zero.
func TestVgpuHost_UtilizationWithNoInstances(t *testing.T) {
	t.Parallel()
	virt := vgpuHostVirtualization(1)
	virt.VGPU.Instances = nil
	d := vgpuDevice(t, newVgpuEngine(t, 1, virt), 0)

	samples, _, ret := d.VgpuUtilization(0)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, samples)
}

func TestVgpuHost_UtilizationOnABareMetalGPU(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, nil), 0)
	_, _, ret := d.VgpuUtilization(0)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
}

// A setter and a later reader are usually two processes, so the write must
// round-trip through the override document.
func TestSetVgpuEncoderCapacity_RoundTripsThroughTheOverrideDocument(t *testing.T) {
	persistSetterWrites(t)
	e := newVgpuEngine(t, 2, vgpuHostVirtualization(2))

	require.Equal(t, nvml.SUCCESS, e.SetVgpuEncoderCapacity(2001, 30))

	inst, ret := e.VgpuInstance(2001)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(30), inst.EncoderCapacity)
	other, ret := e.VgpuInstance(2002)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(100), other.EncoderCapacity, "the other instances keep theirs")

	require.Equal(t, nvml.SUCCESS, e.SetVgpuEncoderCapacity(2002, 0))
	inst, ret = e.VgpuInstance(2001)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(30), inst.EncoderCapacity, "a second write leaves the first alone")
	other, ret = e.VgpuInstance(2002)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(0), other.EncoderCapacity)
}

// A runtime override skips the profile's validation, so the engine guards the
// values itself.
func TestVgpuHost_RuntimeEncoderCapacityOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overrides.yaml")
	now := time.Unix(0, 0)
	configOverrides = newConfigOverrideStoreAt(func() string { return path }, func() time.Time { return now })
	t.Cleanup(resetConfigOverrideStoreForTesting)
	e := newVgpuEngine(t, 1, vgpuHostVirtualization(2))

	require.NoError(t, os.WriteFile(path, []byte(`version: 1
all:
  virtualization:
    vgpu:
      encoder_capacity: {"1001": 150, "1002": 40, "1009": 10}
`), 0o600))
	now = now.Add(2 * time.Second)

	inst, ret := e.VgpuInstance(1001)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(100), inst.EncoderCapacity, "a capacity above 100 is ignored")
	inst, ret = e.VgpuInstance(1002)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(40), inst.EncoderCapacity, "a valid entry beside it still applies")
}

func TestSetVgpuEncoderCapacity_Rejects(t *testing.T) {
	persistSetterWrites(t)
	e := newVgpuEngine(t, 1, vgpuHostVirtualization(1))

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, e.SetVgpuEncoderCapacity(1001, 101))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, e.SetVgpuEncoderCapacity(0, 50))
	require.Equal(t, nvml.ERROR_NOT_FOUND, e.SetVgpuEncoderCapacity(1002, 50))
}
