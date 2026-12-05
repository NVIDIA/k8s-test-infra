// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

const (
	testCgroup      = "/sys/fs/cgroup/kubepods.slice/pod-a/ctr-1"
	testOtherCgroup = "/sys/fs/cgroup/kubepods.slice/pod-b/ctr-1"

	memoryLimitsTotal = 40 * 1024 * oneMiB
)

func memoryLimitsConfig() *DeviceConfig {
	return &DeviceConfig{
		Memory: &MemoryConfig{TotalBytes: memoryLimitsTotal, FreeBytes: memoryLimitsTotal},
		Processes: []ProcessConfig{
			{PID: 100, UsedMemoryMiB: 2048, Cgroup: testCgroup},
			{PID: 101, UsedMemoryMiB: 512, Cgroup: testCgroup + "/nested"},
			{PID: 200, UsedMemoryMiB: 1024, Cgroup: testOtherCgroup},
			{PID: 300, UsedMemoryMiB: 4096},
		},
	}
}

// TestSetMemoryLimits_RoundTripsThroughTheOverrideDocument separates a
// persisted write from one kept in the writing process: the container toolkit
// sets the limit from its hook, and whatever reads it back is another process.
func TestSetMemoryLimits_RoundTripsThroughTheOverrideDocument(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 10*1024*oneMiB, 20*1024*oneMiB))

	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.MemoryLimits_v1{
		NameSpace:   testCgroup,
		SoftLimit:   10 * 1024 * oneMiB,
		HardLimit:   20 * 1024 * oneMiB,
		CurrentUsed: (2048 + 512) * oneMiB,
	}, got, "used memory is what the cgroup's processes, nested ones included, hold on this GPU")
}

func TestSetMemoryLimits_KeepsEachNamespaceApart(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testOtherCgroup, 3*oneMiB, 4*oneMiB))

	first, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(oneMiB), first.SoftLimit)
	require.Equal(t, uint64(2*oneMiB), first.HardLimit)

	second, ret := dev.GetMemoryLimits_v1(testOtherCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(3*oneMiB), second.SoftLimit)
	require.Equal(t, uint64(4*oneMiB), second.HardLimit)
	require.Equal(t, uint64(1024*oneMiB), second.CurrentUsed)
}

// TestSetMemoryLimits_ReplacesTheWholeLimit guards the merge: a later write
// with no hard limit must not inherit the hard limit of the write before it.
func TestSetMemoryLimits_ReplacesTheWholeLimit(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 5*oneMiB, MemoryLimitMax))

	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(5*oneMiB), got.SoftLimit)
	require.Equal(t, MemoryLimitMax, got.HardLimit)
}

func TestGetMemoryLimits_NotFoundWithoutALimit(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	_, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	_, ret = dev.GetMemoryLimits_v1(testOtherCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "a limit on one cgroup says nothing about another")
}

// TestSetMemoryLimits_ClearRemovesTheLimit follows the header: a soft limit of
// 0 with the maximum hard limit clears the cgroup's limits.
func TestSetMemoryLimits_ClearRemovesTheLimit(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 0, MemoryLimitMax))

	_, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 3*oneMiB, 4*oneMiB))
	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(3*oneMiB), got.SoftLimit, "a cleared cgroup can be limited again")
}

// TestSetMemoryLimits_ClearOutranksTheProfile covers a limit the profile
// declares: deleting the override entry would let it come back through the
// merge.
func TestSetMemoryLimits_ClearOutranksTheProfile(t *testing.T) {
	persistSetterWrites(t)
	cfg := memoryLimitsConfig()
	hard := uint64(2 * oneMiB)
	cfg.MemoryLimits = map[string]*MemoryLimitConfig{testCgroup: {SoftLimitBytes: oneMiB, HardLimitBytes: &hard}}
	dev := newTestDeviceWithConfig(t, cfg)

	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(2*oneMiB), got.HardLimit)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup+"/", 0, MemoryLimitMax))
	_, ret = dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "a clear spelled with a trailing slash still outranks the profile")
}

// TestGetMemoryLimits_FindsADeclaredLimitSpelledDifferently covers a profile
// that names the cgroup with a trailing slash: the setter stores cleaned paths,
// but a declared key is whatever the author typed.
func TestGetMemoryLimits_FindsADeclaredLimitSpelledDifferently(t *testing.T) {
	persistSetterWrites(t)
	cfg := memoryLimitsConfig()
	hard := uint64(2 * oneMiB)
	cfg.MemoryLimits = map[string]*MemoryLimitConfig{testCgroup + "/": {SoftLimitBytes: oneMiB, HardLimitBytes: &hard}}
	dev := newTestDeviceWithConfig(t, cfg)

	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(2*oneMiB), got.HardLimit)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 3*oneMiB, 4*oneMiB))
	got, ret = dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64(4*oneMiB), got.HardLimit, "a limit set through NVML outranks the declared one")

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, 0, MemoryLimitMax))
	_, ret = dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "and so does a clear")
}

func TestMemoryLimits_NamespaceIsComparedAsAPath(t *testing.T) {
	persistSetterWrites(t)
	cfg := memoryLimitsConfig()
	cfg.Processes = append(cfg.Processes, ProcessConfig{PID: 102, UsedMemoryMiB: 256, Cgroup: testCgroup + "-sibling"})
	dev := newTestDeviceWithConfig(t, cfg)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup+"/", oneMiB, 2*oneMiB))

	got, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint64((2048+512)*oneMiB), got.CurrentUsed, "a sibling sharing the prefix is not nested")
}

func TestSetMemoryLimits_RejectsInvalidLimits(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	cases := map[string]struct {
		namespace  string
		soft, hard uint64
	}{
		"empty namespace":         {"", oneMiB, 2 * oneMiB},
		"soft above hard":         {testCgroup, 2 * oneMiB, oneMiB},
		"hard above total memory": {testCgroup, oneMiB, memoryLimitsTotal + 1},
		"soft above total memory": {testCgroup, memoryLimitsTotal + 1, MemoryLimitMax},
	}
	for name, tc := range cases {
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetMemoryLimits_v1(tc.namespace, tc.soft, tc.hard), name)
	}

	_, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "a refused write records nothing")
	_, ret = dev.GetMemoryLimits_v1("")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
}

func TestSetMemoryLimits_AcceptsTheWholeDevice(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, memoryLimitsTotal, memoryLimitsTotal))
}

// TestMemoryLimits_UnsupportedOnMIGHandles follows the header's note that MIG
// handles are not supported. The GPU the MIG device was carved from still is.
func TestMemoryLimits_UnsupportedOnMIGHandles(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, a100MIGConfig())
	enableMIG(t, dev)
	createSpanningCI(t, createOneSliceGI(t, dev))
	migDev, ret := dev.GetMigDeviceHandleByIndex(0)
	require.Equal(t, nvml.SUCCESS, ret)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, migDev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	_, ret = migDev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
}

// TestSetMemoryLimits_SucceedsWithNowhereToRecord keeps the toolkit's hook from
// failing container creation: an unrecorded limit only loses the read-back.
func TestSetMemoryLimits_SucceedsWithNowhereToRecord(t *testing.T) {
	dev := newTestDeviceWithConfig(t, memoryLimitsConfig())

	require.Equal(t, nvml.SUCCESS, dev.SetMemoryLimits_v1(testCgroup, oneMiB, 2*oneMiB))
	_, ret := dev.GetMemoryLimits_v1(testCgroup)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret)
}
