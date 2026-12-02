// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

const (
	memoryLimitsCgroup = "/sys/fs/cgroup/kubepods.slice/pod-a/ctr-1"
	// memoryLimitsSentinel marks an output field the export did not write.
	memoryLimitsSentinel uint64 = 0xA5A5A5A5

	gib = 1 << 30
)

func memoryLimitsProfile() string {
	return profile(driverBeforeSystemEvents, 2,
		"  memory:\n"+
			"    total_bytes: 42949672960\n"+
			"  processes:\n"+
			"    - pid: 100\n"+
			"      used_memory_mib: 2048\n"+
			"      cgroup: "+memoryLimitsCgroup+"\n"+
			"    - pid: 200\n"+
			"      used_memory_mib: 1024\n")
}

// TestMemoryLimits_RoundTripThroughTheCStructs drives the pair the way the
// toolkit's hook and a reader do: across the C structs, through the override
// document the bridge's own writer records in.
func TestMemoryLimits_RoundTripThroughTheCStructs(t *testing.T) {
	b := newBridgeEngine(t, memoryLimitsProfile())
	handle := b.handle(t, 0)

	require.Equal(t, uint32(nvml.SUCCESS), memoryLimitsSetForTest(handle, memoryLimitsCgroup, 10*gib, 20*gib))

	soft, hard, used, status := memoryLimitsGetForTest(handle, memoryLimitsCgroup, memoryLimitsSentinel)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint64(10*gib), soft)
	require.Equal(t, uint64(20*gib), hard)
	require.Equal(t, uint64(2*gib), used)

	_, _, _, status = memoryLimitsGetForTest(b.handle(t, 1), memoryLimitsCgroup, memoryLimitsSentinel)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), status, "a limit belongs to the device it was set on")
}

func TestMemoryLimits_ClearReadsBackNotFoundAndWritesNothing(t *testing.T) {
	b := newBridgeEngine(t, memoryLimitsProfile())
	handle := b.handle(t, 0)

	require.Equal(t, uint32(nvml.SUCCESS), memoryLimitsSetForTest(handle, memoryLimitsCgroup, gib, gib))
	require.Equal(t, uint32(nvml.SUCCESS), memoryLimitsSetForTest(handle, memoryLimitsCgroup, 0, math.MaxUint64))

	soft, hard, used, status := memoryLimitsGetForTest(handle, memoryLimitsCgroup, memoryLimitsSentinel)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), status)
	require.Equal(t, []uint64{memoryLimitsSentinel, memoryLimitsSentinel, memoryLimitsSentinel},
		[]uint64{soft, hard, used}, "a failed read leaves the caller's struct alone")
}

func TestMemoryLimits_RejectNilArguments(t *testing.T) {
	b := newBridgeEngine(t, memoryLimitsProfile())

	set, get, setNoNamespace, getNoNamespace := memoryLimitsNilArgumentsForTest(b.handle(t, 0))
	for name, status := range map[string]uint32{
		"set, nil limits": set, "get, nil limits": get,
		"set, nil namespace": setNoNamespace, "get, nil namespace": getNoNamespace,
	} {
		require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), status, name)
	}
}

// TestGetMemoryLimitsLayout_MatchesGoNVML pins the hand-copied C struct to the
// one go-nvml passes: a drifted offset would hand callers another field's value.
func TestGetMemoryLimitsLayout_MatchesGoNVML(t *testing.T) {
	t.Parallel()
	var want nvml.GetMemoryLimits_v1

	size, soft, hard, used := getMemoryLimitsLayoutForTest()
	require.Equal(t, unsafe.Sizeof(want), size)
	require.Equal(t, unsafe.Offsetof(want.SoftLimit), soft)
	require.Equal(t, unsafe.Offsetof(want.HardLimit), hard)
	require.Equal(t, unsafe.Offsetof(want.CurrentUsed), used)
}
