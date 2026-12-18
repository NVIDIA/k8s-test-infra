// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package main provides NVML's structured GPU Operational Events API.
//
// This is the successor to nvmlDeviceRegisterEvents + nvmlEventSetWait_v2 on
// the same event set: nvmlEventSetWait_v3 returns either the classic event bit
// or a structured event, and a structured event carries context records the
// caller reads back from the set.
//
// The mock has one source of events, the Xid a `failure.xid:` block injects,
// and it is claimed once whichever wait asks first. What a _v3 wait makes of
// it depends on the set: a GPU the set subscribed with
// nvmlEventSetRegisterGpuOperationalEvents_v1 reports a structured event whose
// single context record is the legacy Xid; any other GPU reports the event bit
// nvmlEventSetWait_v2 would have, with no context records. NVML allows the
// same incident to raise both formats, but a consumer must already cope with
// receiving only one, and delivering once keeps the injected Xid count exact.
package main

/*
#include "nvml_types.h"
*/
import "C"

import (
	"bytes"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// eventSets is kept here rather than in the engine because a set does not
// depend on one: nvmlEventSetCreate succeeds whatever state the engine is in,
// as nvidia-smi requires of it, so the set's state cannot wait for an engine.
var eventSets = newEventSetRegistry()

// operationalEventSequence numbers structured events. Consumers deduplicate on
// instanceId, so it must never repeat within the process, and never be 0,
// which NVML reserves for event-bit events.
var operationalEventSequence atomic.Uint64

// gpuUUIDPrefix is what NVML requires a subscription's UUID to start with: the
// API takes whole GPUs, not MIG devices.
const gpuUUIDPrefix = "GPU-"

//export nvmlEventSetRegisterGpuOperationalEvents_v1
func nvmlEventSetRegisterGpuOperationalEvents_v1(eventSet C.nvmlEventSet_t, config *C.nvmlGpuOperationalEventConfig_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetRegisterGpuOperationalEvents_v1"); !ok {
		return ret
	}
	if eventSet == nil || config == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	uuid, ok := terminatedCString(unsafe.Pointer(&config.uuid[0]), len(config.uuid))
	if !ok || !strings.HasPrefix(uuid, gpuUUIDPrefix) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	// The lookup is what tells a lost GPU (ERROR_GPU_IS_LOST) from one that
	// was never there, which NVML reports as a bad config rather than
	// NOT_FOUND.
	switch _, ret := engine.GetEngine().DeviceGetHandleByUUID(uuid); ret {
	case nvml.SUCCESS:
	case nvml.ERROR_NOT_FOUND:
		return C.NVML_ERROR_INVALID_ARGUMENT
	default:
		return toReturn(ret)
	}
	// minLogLevel and minSeverity are thresholds, and an injected Xid is
	// reported at the highest level NVML names for each, so no filter a
	// consumer can express hides it. There is nothing to store for them.
	if !eventSets.subscribe(unsafe.Pointer(eventSet), uuid) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return C.NVML_SUCCESS
}

// terminatedCString reads a string out of a fixed-size C array. ok is false
// when the array holds no terminator, which NVML rejects instead of guessing
// where the string ends.
func terminatedCString(buf unsafe.Pointer, size int) (s string, ok bool) {
	raw := unsafe.Slice((*byte)(buf), size)
	end := bytes.IndexByte(raw, 0)
	if end < 0 {
		return "", false
	}
	return string(raw[:end]), true
}

// xidDeviceUUID names the GPU an injected Xid came from. It reads the UUID
// past the failure guard: the Xid of a lost GPU still has to say which GPU was
// lost, and the guarded getter would answer ERROR_GPU_IS_LOST instead. Empty
// is NVML's own "unavailable".
func xidDeviceUUID(handle unsafe.Pointer) string {
	dev := engine.GetEngine().LookupConfigurableDevice(handle)
	if dev == nil {
		return ""
	}
	return dev.UUID
}

// pollPendingXidV3 is pollPendingXid for the _v3 parameter block: it claims
// the next injected Xid, writes it in the format the set asked for, and leaves
// the event's context records on the set.
func pollPendingXidV3(set unsafe.Pointer, params *C.nvmlEventSetWait_v3_t) bool {
	event, ok := pendingXidClaim()
	if !ok {
		return false
	}
	ev := newPendingXid(event)
	uuid := xidDeviceUUID(event.Handle)

	// A caller reuses the block across waits, so every output is rewritten:
	// a field left over from a structured event would misdescribe an
	// event-bit one.
	*params = C.nvmlEventSetWait_v3_t{timeoutMs: params.timeoutMs}
	// The zeroed last byte stays the terminator.
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&params.uuid[0])), len(params.uuid)-1), uuid)
	params.gpuInstanceId = C.uint(ev.gpuInstanceID)
	params.computeInstanceId = C.uint(ev.computeInstanceID)

	if !eventSets.subscribed(set, uuid) {
		params.dataType = C.uint(nvml.EVENT_DATA_TYPE_NVML_EVENT)
		params.eventType = C.NVML_EVENT_TYPE_XID_CRITICAL_ERROR
		params.eventData = C.ulonglong(ev.xid)
		eventSets.recordEvent(set, nil)
		return true
	}

	sequence := C.ulonglong(operationalEventSequence.Add(1))
	params.dataType = C.uint(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT)
	params.eventType = C.ulonglong(nvml.EventTypeNone)
	// Each Xid is its own group of one.
	params.groupCursor = sequence
	params.instanceId = sequence
	params.groupSize = 1
	params.attributes = C.uint(nvml.OPERATIONAL_EVENT_ATTR_PRIMARY)
	params.groupAttributes = C.uint(nvml.OPERATIONAL_EVENT_GROUP_ATTR_SIMULATED)
	params.timestampUsec = C.ulonglong(time.Now().UnixMicro())
	// The classic path reports every injected Xid as a critical error; these
	// are the structured equivalents.
	params.severity = C.uint(nvml.OPERATIONAL_EVENT_SEVERITY_FATAL)
	params.logLevel = C.uint(nvml.GPU_OPERATIONAL_EVENT_LOG_LEVEL_ERROR)
	eventSets.recordEvent(set, []eventContext{legacyXidContext(uint32(ev.xid))})
	return true
}

//export nvmlEventSetWait_v3
func nvmlEventSetWait_v3(set C.nvmlEventSet_t, params *C.nvmlEventSetWait_v3_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetWait_v3"); !ok {
		return ret
	}
	token := unsafe.Pointer(set)
	// Fail fast instead of after the timeout: a set that is not live has
	// nowhere to keep the event's context records.
	if params == nil || !eventSets.contains(token) {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return waitForEvent(params.timeoutMs, func() bool { return pollPendingXidV3(token, params) })
}

//export nvmlEventSetGetContextCount_v1
func nvmlEventSetGetContextCount_v1(set C.nvmlEventSet_t, params *C.nvmlEventSetGetContextCount_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetGetContextCount_v1"); !ok {
		return ret
	}
	if params == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	contexts, ret := eventSets.lastContexts(unsafe.Pointer(set))
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	params.count = C.uint(len(contexts))
	return C.NVML_SUCCESS
}

//export nvmlEventSetGetContextInfo_v1
func nvmlEventSetGetContextInfo_v1(set C.nvmlEventSet_t, params *C.nvmlEventSetGetContextInfo_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetGetContextInfo_v1"); !ok {
		return ret
	}
	if params == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	record, ret := eventSets.contextAt(unsafe.Pointer(set), uint32(params.index))
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	params.nvmlGpuOperationalEventContextType = C.uint(record.contextType)
	params.sourceEventContextType = C.uint(record.sourceType)
	params.dataSize = C.uint(len(record.data))
	params.dataFormatVersion = C.ushort(record.formatVersion)
	return C.NVML_SUCCESS
}

//export nvmlEventSetGetContextData_v1
func nvmlEventSetGetContextData_v1(set C.nvmlEventSet_t, params *C.nvmlEventSetGetContextData_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetGetContextData_v1"); !ok {
		return ret
	}
	if params == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	record, ret := eventSets.contextAt(unsafe.Pointer(set), uint32(params.index))
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	// dataSize always comes back as the payload's size: what a size query
	// (NULL data) and a short buffer need, and what a copy wrote.
	available := params.dataSize
	params.dataSize = C.uint(len(record.data))
	if len(record.data) == 0 {
		return C.NVML_SUCCESS
	}
	if params.data == nil || available < params.dataSize {
		return C.NVML_ERROR_INSUFFICIENT_SIZE
	}
	copy(unsafe.Slice((*byte)(params.data), len(record.data)), record.data)
	return C.NVML_SUCCESS
}

//export nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1
func nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1(set C.nvmlEventSet_t, params *C.nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1_t) C.nvmlReturn_t {
	if ret, ok := bridgeVersionCheck("nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1"); !ok {
		return ret
	}
	if params == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	record, ret := eventSets.contextAt(unsafe.Pointer(set), uint32(params.index))
	if ret != nvml.SUCCESS {
		return toReturn(ret)
	}
	xid, ok := record.legacyXid()
	if !ok {
		return C.NVML_ERROR_NOT_FOUND
	}
	params.xidCode = C.uint(xid)
	return C.NVML_SUCCESS
}

// Test hooks. A _test.go file cannot name the C structs these exports take, so
// each hook passes go-nvml's Go mirror of the struct straight through — the
// same bytes go-nvml hands the real library.

func eventSetCreateForTest() (set unsafe.Pointer, status uint32) {
	var created C.nvmlEventSet_t
	status = uint32(nvmlEventSetCreate(&created))
	return unsafe.Pointer(created), status
}

func eventSetFreeForTest(set unsafe.Pointer) uint32 {
	return uint32(nvmlEventSetFree(C.nvmlEventSet_t(set)))
}

func registerGpuOperationalEventsForTest(set unsafe.Pointer, config *nvml.GpuOperationalEventConfig_v1) uint32 {
	return uint32(nvmlEventSetRegisterGpuOperationalEvents_v1(
		C.nvmlEventSet_t(set), (*C.nvmlGpuOperationalEventConfig_v1_t)(unsafe.Pointer(config))))
}

func eventSetWaitV3ForTest(set unsafe.Pointer, params *nvml.EventSetWaitData_v3) uint32 {
	return uint32(nvmlEventSetWait_v3(
		C.nvmlEventSet_t(set), (*C.nvmlEventSetWait_v3_t)(unsafe.Pointer(params))))
}

func eventSetGetContextCountForTest(set unsafe.Pointer, params *nvml.GetContextCount_v1) uint32 {
	return uint32(nvmlEventSetGetContextCount_v1(
		C.nvmlEventSet_t(set), (*C.nvmlEventSetGetContextCount_v1_t)(unsafe.Pointer(params))))
}

func eventSetGetContextInfoForTest(set unsafe.Pointer, params *nvml.GetContextInfo_v1) uint32 {
	return uint32(nvmlEventSetGetContextInfo_v1(
		C.nvmlEventSet_t(set), (*C.nvmlEventSetGetContextInfo_v1_t)(unsafe.Pointer(params))))
}

func eventSetGetContextDataForTest(set unsafe.Pointer, params *nvml.GetContextData_v1) uint32 {
	return uint32(nvmlEventSetGetContextData_v1(
		C.nvmlEventSet_t(set), (*C.nvmlEventSetGetContextData_v1_t)(unsafe.Pointer(params))))
}

func eventSetGetLegacyXidForTest(set unsafe.Pointer, params *nvml.GetGpuOperationalEventContextLegacyXid_v1) uint32 {
	return uint32(nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1(
		C.nvmlEventSet_t(set), (*C.nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1_t)(unsafe.Pointer(params))))
}
