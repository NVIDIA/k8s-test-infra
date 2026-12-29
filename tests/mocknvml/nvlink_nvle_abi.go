// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// nvlinkNvleTests drives the NVLE bring-up sequence through the C interface on
// the VR NVL72 profile with NVLE on: read each GPU's ALID and private info, set
// a key up between two GPUs, lock the remap table and mark the GPU ready. None
// of these structs carries a version, so a field landing at the wrong offset is
// only caught by reading it back through the C layout.
func nvlinkNvleTests(_ int) []testResult {
	const name = "nvlink_nvle"
	local, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return []testResult{{name + "/handle", false, nvml.ErrorString(ret)}}
	}
	remote, ret := nvml.DeviceGetHandleByIndex(1)
	if ret != nvml.SUCCESS {
		return []testResult{{name + "/handle", false, nvml.ErrorString(ret)}}
	}

	var results []testResult

	info, ret := local.GetNvLinkInfo_v3()
	results = append(results,
		expectReturn(name+"/info_v3", ret, nvml.SUCCESS),
		expectEqual(name+"/info_v3/enabled", info.IsNvleEnabled, uint32(1)),
		expectEqual(name+"/info_v3/not_ready", info.IsNvleReady, uint32(0)))

	localTable, ret := local.GetNvlinkRemapTableInfo_v1()
	results = append(results, expectReturn(name+"/remap", ret, nvml.SUCCESS))
	remoteTable, ret := remote.GetNvlinkRemapTableInfo_v1()
	results = append(results, expectReturn(name+"/remap/remote", ret, nvml.SUCCESS))
	results = append(results,
		expectEqual(name+"/remap/alid", localTable.Alid, uint32(0)),
		expectEqual(name+"/remap/remote_alid", remoteTable.Alid, uint32(1)),
		checkRemapTable(name+"/remap/entries", localTable))

	localPriv, ret := local.GetNvlinkNvlePrivateInfo_v1()
	results = append(results, expectReturn(name+"/private", ret, nvml.SUCCESS))
	remotePriv, ret := remote.GetNvlinkNvlePrivateInfo_v1()
	results = append(results, expectReturn(name+"/private/remote", ret, nvml.SUCCESS))
	results = append(results, checkPrivateInfo(name+"/private/size", localPriv, remotePriv))

	setup := nvml.NvlinkSetupNvleEncryptionKey_v1{
		LocalGpuAlid:             localTable.Alid,
		RemoteGpuAlid:            remoteTable.Alid,
		LocalGpuNvlePrivateInfo:  localPriv,
		RemoteGpuNvlePrivateInfo: remotePriv,
	}
	results = append(results,
		expectReturn(name+"/key", local.SetupNvlinkNvleEncryptionKey_v1(&setup), nvml.SUCCESS))
	swapped := setup
	swapped.RemoteGpuNvlePrivateInfo = localPriv
	results = append(results,
		expectReturn(name+"/key/wrong_blob", local.SetupNvlinkNvleEncryptionKey_v1(&swapped), nvml.ERROR_INVALID_ARGUMENT))

	lock := nvml.NvlinkLockRemapTable_v1{}
	results = append(results,
		expectReturn(name+"/lock", local.LockNvlinkRemapTable_v1(&lock), nvml.SUCCESS),
		expectEqual(name+"/lock/locked", lock.BRemapTableLocked, uint8(1)),
		expectEqual(name+"/lock/not_disabled", lock.BRemapTableLockDisabled, uint8(0)))

	results = append(results, expectReturn(name+"/ready",
		local.SetNvlinkNvleReady_v1(&nvml.NvlinkSetNvleReady_v1{BNvleReady: 1}), nvml.SUCCESS))
	info, ret = local.GetNvLinkInfo_v3()
	results = append(results,
		expectReturn(name+"/info_v3/after", ret, nvml.SUCCESS),
		expectEqual(name+"/info_v3/ready", info.IsNvleReady, uint32(1)))
	info, ret = remote.GetNvLinkInfo_v3()
	return append(results,
		expectReturn(name+"/info_v3/remote", ret, nvml.SUCCESS),
		expectEqual(name+"/info_v3/remote_not_ready", info.IsNvleReady, uint32(0)))
}

// checkRemapTable checks the table has one distinct entry per GPU and nothing
// written past its size.
func checkRemapTable(name string, table nvml.NvlinkGetRemapTableInfo_v1) testResult {
	if table.RemapTabSize == 0 || table.RemapTabSize > uint32(len(table.FlaRemapTabAddr)) {
		return testResult{name, false, fmt.Sprintf("size %d", table.RemapTabSize)}
	}
	n := table.RemapTabSize
	if n > 1 && table.FlaRemapTabAddr[0] == table.FlaRemapTabAddr[1] {
		return testResult{name, false, "entries are not distinct"}
	}
	if n < uint32(len(table.FlaRemapTabAddr)) && (table.FlaRemapTabAddr[n] != 0 || table.GpaRemapTabAddr[n] != 0) {
		return testResult{name, false, "entry written past remapTabSize"}
	}
	return testResult{name, true, fmt.Sprintf("%d entries", n)}
}

// checkPrivateInfo checks both blobs set a size within the buffer and differ.
func checkPrivateInfo(name string, a, b nvml.NvlinkNvlePrivateInfo_v1) testResult {
	if a.Size == 0 || a.Size > uint32(len(a.Data)) {
		return testResult{name, false, fmt.Sprintf("size %d", a.Size)}
	}
	if a == b {
		return testResult{name, false, "two GPUs report the same private info"}
	}
	return testResult{name, true, fmt.Sprintf("%d bytes", a.Size)}
}
