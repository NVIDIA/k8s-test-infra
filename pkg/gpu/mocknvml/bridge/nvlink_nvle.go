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

// Package main provides the NVML NVLink encryption (NVLE) bring-up and remap
// table exports. The engine decides every answer; these only move it in and
// out of the C structs, none of which carries a version field.
package main

/*
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

#include "nvml_types.h"
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

//export nvmlDeviceGetNvLinkInfo_v3
func nvmlDeviceGetNvLinkInfo_v3(device C.nvmlDevice_t, info *C.nvmlNvLinkInfo_v3_t) C.nvmlReturn_t {
	if info == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetNvLinkInfo_v3"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	nvlinkInfo, ready, ret := dev.GetMockNvLinkInfoV3()
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	*info = C.nvmlNvLinkInfo_v3_t{}
	if nvlinkInfo.NvleEnabled {
		info.isNvleEnabled = 1
	}
	writeNvlinkFirmwareInfo(&info.firmwareInfo, nvlinkInfo.Firmware)
	if ready {
		info.isNvleReady = 1
	}
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetNvlinkNvleReady_v1
func nvmlDeviceSetNvlinkNvleReady_v1(device C.nvmlDevice_t, setNvleReady *C.nvmlNvlinkSetNvleReady_v1_t) C.nvmlReturn_t {
	if setNvleReady == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceSetNvlinkNvleReady_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return toReturn(dev.SetMockNvlinkNvleReady(setNvleReady.bNvleReady != 0))
}

//export nvmlDeviceGetNvlinkNvlePrivateInfo_v1
func nvmlDeviceGetNvlinkNvlePrivateInfo_v1(device C.nvmlDevice_t, privateInfo *C.nvmlNvlinkNvlePrivateInfo_v1_t) C.nvmlReturn_t {
	if privateInfo == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetNvlinkNvlePrivateInfo_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	blob, ret := dev.GetMockNvlinkNvlePrivateInfo()
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	writeNvlePrivateInfo(privateInfo, blob)
	return C.NVML_SUCCESS
}

//export nvmlDeviceSetupNvlinkNvleEncryptionKey_v1
func nvmlDeviceSetupNvlinkNvleEncryptionKey_v1(device C.nvmlDevice_t, encryptionKey *C.nvmlNvlinkSetupNvleEncryptionKey_v1_t) C.nvmlReturn_t {
	if encryptionKey == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceSetupNvlinkNvleEncryptionKey_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	local, ok := readNvlePrivateInfo(&encryptionKey.localGpuNvlePrivateInfo)
	if !ok {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	remote, ok := readNvlePrivateInfo(&encryptionKey.remoteGpuNvlePrivateInfo)
	if !ok {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return toReturn(dev.SetupMockNvlinkNvleEncryptionKey(engine.NvlinkNvleKeySetup{
		LocalAlid:     uint32(encryptionKey.localGpuAlid),
		RemoteAlid:    uint32(encryptionKey.remoteGpuAlid),
		LocalPrivate:  local,
		RemotePrivate: remote,
	}))
}

//export nvmlDeviceGetNvlinkRemapTableInfo_v1
func nvmlDeviceGetNvlinkRemapTableInfo_v1(device C.nvmlDevice_t, remapTableInfo *C.nvmlNvlinkGetRemapTableInfo_v1_t) C.nvmlReturn_t {
	if remapTableInfo == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceGetNvlinkRemapTableInfo_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	table, ret := dev.GetMockNvlinkRemapTableInfo()
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	*remapTableInfo = C.nvmlNvlinkGetRemapTableInfo_v1_t{}
	remapTableInfo.alid = C.uint(table.Alid)
	// The engine caps the table at the struct's capacity; the bound here
	// keeps a future engine change from writing past the caller's buffer.
	n := min(len(table.Fla), len(table.Gpa), C.NVML_NVLINK_MAX_REMAP_TABLE_ENTRIES_V2)
	for i := range n {
		remapTableInfo.flaRemapTabAddr[i] = C.uint(table.Fla[i])
		remapTableInfo.gpaRemapTabAddr[i] = C.uint(table.Gpa[i])
	}
	remapTableInfo.remapTabSize = C.uint(n)
	return C.NVML_SUCCESS
}

//export nvmlDeviceLockNvlinkRemapTable_v1
func nvmlDeviceLockNvlinkRemapTable_v1(device C.nvmlDevice_t, remapTableLockInfo *C.nvmlNvlinkLockRemapTable_v1_t) C.nvmlReturn_t {
	if remapTableLockInfo == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	if ret, ok := bridgeVersionCheck("nvmlDeviceLockNvlinkRemapTable_v1"); !ok {
		return ret
	}
	dev := engine.GetEngine().LookupConfigurableDevice(unsafe.Pointer(device.handle))
	if dev == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	locked, lockDisabled, ret := dev.LockMockNvlinkRemapTable()
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	*remapTableLockInfo = C.nvmlNvlinkLockRemapTable_v1_t{}
	if locked {
		remapTableLockInfo.bRemapTableLocked = 1
	}
	if lockDisabled {
		remapTableLockInfo.bRemapTableLockDisabled = 1
	}
	return C.NVML_SUCCESS
}

// writeNvlePrivateInfo copies an engine blob into the caller's struct. The
// engine's blob is far below the buffer; truncating keeps a longer one from
// running past it.
func writeNvlePrivateInfo(dst *C.nvmlNvlinkNvlePrivateInfo_v1_t, blob []byte) {
	*dst = C.nvmlNvlinkNvlePrivateInfo_v1_t{}
	n := min(len(blob), C.NVML_NVLINK_NVLE_PRIVATE_INFO_SIZE)
	for i := range n {
		dst.data[i] = C.uchar(blob[i])
	}
	dst.size = C.uint(n)
}

// readNvlePrivateInfo reads the valid bytes of a caller's private info, or
// reports a size the buffer cannot hold.
func readNvlePrivateInfo(src *C.nvmlNvlinkNvlePrivateInfo_v1_t) ([]byte, bool) {
	size := int(src.size)
	if size > C.NVML_NVLINK_NVLE_PRIVATE_INFO_SIZE {
		return nil, false
	}
	blob := make([]byte, size)
	for i := range size {
		blob[i] = byte(src.data[i])
	}
	return blob, true
}
