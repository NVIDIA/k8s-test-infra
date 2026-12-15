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

// Package main provides NVML event set implementations.
//
// nvidia-smi calls nvmlEventSetCreate during initialization and fails
// if it returns an error, so the create/free/register stubs must always
// succeed. The nvmlEventSetWait revisions are wired through to the engine's failure
// injector: when a device trips with a `failure.xid:` block configured,
// the next wait call returns NVML_SUCCESS with the configured Xid in
// the standard nvmlEventData_t structure (NVML_EVENT_TYPE_XID_CRITICAL_ERROR).
// Real NVML clients (dcgm-exporter, the device plugin's health monitor)
// see the Xid through the API designed for it instead of having to
// scrape it out of an overloaded ViolationTime field.
//
// After a lost / fallen_off_bus device has tripped, and after any
// configured Xid has been delivered once, subsequent waits return
// NVML_ERROR_GPU_IS_LOST immediately — matching real NVML after Xid 79,
// and without blocking for the timeout. Clients (the DRA driver,
// dcgm-exporter) already back off on that error. A wait never trips the
// injector; it only observes a device that some other guarded call has
// already lost.
//
// With no event pending and no lost device they block for the caller's
// timeout, as real NVML does: clients loop on the wait with no sleep of
// their own.
package main

/*
#include <stdlib.h>
#include "nvml_types.h"
*/
import "C"

import (
	"time"
	"unsafe"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// waitPollInterval bounds how long a blocking wait sits before re-checking for
// an injected Xid, trading delivery latency against wakeups.
const waitPollInterval = 100 * time.Millisecond

//export nvmlEventSetCreate
func nvmlEventSetCreate(set *C.nvmlEventSet_t) C.nvmlReturn_t {
	if set == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	p := C.malloc(1)
	if p == nil {
		return C.NVML_ERROR_MEMORY
	}
	eventSets.add(p)
	*set = C.nvmlEventSet_t(p)
	return C.NVML_SUCCESS
}

//export nvmlEventSetFree
func nvmlEventSetFree(set C.nvmlEventSet_t) C.nvmlReturn_t {
	if set != nil {
		eventSets.remove(unsafe.Pointer(set))
		C.free(unsafe.Pointer(set))
	}
	return C.NVML_SUCCESS
}

//
//export nvmlDeviceRegisterEvents
//nolint:revive // cgo //export ABI: params keep their NVML names for the generated C header
func nvmlDeviceRegisterEvents(device C.nvmlDevice_t, eventTypes C.ulonglong, set C.nvmlEventSet_t) C.nvmlReturn_t {
	return C.NVML_SUCCESS
}

//
//export nvmlDeviceGetSupportedEventTypes
//nolint:revive // cgo //export ABI: params keep their NVML names for the generated C header
func nvmlDeviceGetSupportedEventTypes(device C.nvmlDevice_t, eventTypes *C.ulonglong) C.nvmlReturn_t {
	if eventTypes == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	// Advertise XID_CRITICAL_ERROR as supported so consumers (dcgm-exporter,
	// device-plugin health monitor) actually register for the event class
	// the failure injector emits. Returning 0 here would cause well-behaved
	// callers to skip RegisterEvents entirely and never observe the Xid we
	// surface from nvmlEventSetWait_v2 below.
	*eventTypes = C.NVML_EVENT_TYPE_XID_CRITICAL_ERROR
	return C.NVML_SUCCESS
}

// pendingXidClaim is the engine call pollPendingXid consults. A variable only
// so tests can drive delivery without the engine singleton.
var pendingXidClaim = func() (engine.PendingEvent, bool) {
	return engine.GetEngine().PendingEvent()
}

// anyDeviceLost is the engine call waitForXid consults to fail a wait with
// NVML_ERROR_GPU_IS_LOST. A variable only so tests can drive it without
// the engine singleton.
var anyDeviceLost = func() bool {
	return engine.GetEngine().AnyDeviceLost()
}

// pendingXid is the payload of the next undelivered Xid critical error
// (produced by failure injection or listed under `events:`): the fields every
// nvmlEventData_t layout shares, plus the instance ids the current one adds.
type pendingXid struct {
	device            C.nvmlDevice_t
	xid               uint64
	gpuInstanceID     uint32
	computeInstanceID uint32
}

// pollPendingXid claims the next pending Xid and hands it to fill, which
// writes it in the caller's layout. Returns true when an event was delivered.
func pollPendingXid(fill func(pendingXid)) bool {
	event, ok := pendingXidClaim()
	if !ok {
		return false
	}
	fill(newPendingXid(event))
	return true
}

// newPendingXid converts a claimed event into the bridge's payload.
func newPendingXid(event engine.PendingEvent) pendingXid {
	ev := pendingXid{
		xid:               event.Data,
		gpuInstanceID:     instanceIDOrWholeGPU(event.GPUInstanceID),
		computeInstanceID: instanceIDOrWholeGPU(event.ComputeInstanceID),
	}
	// The engine returns the C block it allocated for this device, so this
	// is the same pointer-to-pointer conversion device.go's handle lookup
	// helpers do.
	ev.device.handle = (*C.struct_nvmlDevice_st)(event.Handle)
	return ev
}

// instanceIDOrWholeGPU reports an instance id the event leaves unset as
// 0xFFFFFFFF. Real NVML reports that for both instance ids on events that are
// not scoped to a MIG instance. Consumers such as the DRA driver and the
// device plugin key off that sentinel to attribute the Xid to the whole GPU;
// (0, 0) would name MIG GI 0 / CI 0 instead and be dropped on a GPU without
// MIG enabled.
func instanceIDOrWholeGPU(id *uint32) uint32 {
	if id == nil {
		return nvmlNoMIGInstanceID
	}
	return *id
}

func fillEventData(data *C.nvmlEventData_t) func(pendingXid) {
	return func(ev pendingXid) {
		*data = C.nvmlEventData_t{
			device:            ev.device,
			eventType:         C.NVML_EVENT_TYPE_XID_CRITICAL_ERROR,
			eventData:         C.ulonglong(ev.xid),
			gpuInstanceId:     C.uint(ev.gpuInstanceID),
			computeInstanceId: C.uint(ev.computeInstanceID),
		}
	}
}

// fillLegacyEventData writes the unversioned wait's payload, which ends before
// the instance ids: writing them would run 8 bytes past the caller's struct.
func fillLegacyEventData(data *C.nvmlLegacyEventData_t) func(pendingXid) {
	return func(ev pendingXid) {
		*data = C.nvmlLegacyEventData_t{
			device:    ev.device,
			eventType: C.NVML_EVENT_TYPE_XID_CRITICAL_ERROR,
			eventData: C.ulonglong(ev.xid),
		}
	}
}

// waitForDelivery blocks until deliver reports an event or timeout elapses,
// re-checking every pollInterval. Free of C types so the blocking contract is
// unit-testable. Returning early would spin the caller's health loop.
func waitForDelivery(timeout, pollInterval time.Duration, deliver func() bool) bool {
	delivered, _ := waitForDeliveryOrAbort(timeout, pollInterval, deliver, nil)
	return delivered
}

// waitForDeliveryOrAbort is waitForDelivery plus an abort check (lost GPU)
// after every poll. abort==true returns immediately without waiting out the
// timeout, matching real nvmlEventSetWait after a device is lost. A pending
// event still wins: deliver is checked first so a configured Xid 79 is
// handed to the caller before ERROR_GPU_IS_LOST starts.
func waitForDeliveryOrAbort(timeout, pollInterval time.Duration, deliver, abort func() bool) (delivered, aborted bool) {
	if delivered, aborted = pollDeliverOrAbort(deliver, abort); delivered || aborted {
		return delivered, aborted
	}
	// Zero timeout is a non-blocking poll.
	if timeout <= 0 {
		return false, false
	}
	return pollUntil(timeout, clampPollInterval(pollInterval), deliver, abort)
}

func clampPollInterval(pollInterval time.Duration) time.Duration {
	// A non-positive interval would spin the loop below without ever sleeping.
	if pollInterval <= 0 {
		return waitPollInterval
	}
	return pollInterval
}

// pollUntil sleeps until deliver or abort fires, or timeout elapses.
func pollUntil(timeout, pollInterval time.Duration, deliver, abort func() bool) (delivered, aborted bool) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			// A Xid that lands after the deadline is a TIMEOUT. A lost GPU
			// observed at the same instant is ERROR_GPU_IS_LOST: real NVML
			// does not wait out the timeout for that error.
			return false, abort != nil && abort()
		}
		if remaining > pollInterval {
			remaining = pollInterval
		}
		time.Sleep(remaining)
		if delivered, aborted = pollDeliverOrAbort(deliver, abort); delivered || aborted {
			return delivered, aborted
		}
	}
}

func pollDeliverOrAbort(deliver, abort func() bool) (delivered, aborted bool) {
	if deliver != nil && deliver() {
		return true, false
	}
	if abort != nil && abort() {
		return false, true
	}
	return false, false
}

// waitForXid mirrors real nvmlEventSetWait semantics: NVML_SUCCESS as soon as
// an injected Xid is pending, NVML_ERROR_GPU_IS_LOST immediately if a device
// has already tripped into lost / fallen_off_bus (and no Xid remains),
// otherwise NVML_ERROR_TIMEOUT after blocking for up to timeoutms. fill is nil
// when the caller passed no payload.
func waitForXid(set C.nvmlEventSet_t, fill func(pendingXid), timeoutms C.uint) C.nvmlReturn_t {
	// NVML rejects a NULL set or payload; fail fast instead of after the timeout.
	if set == nil || fill == nil {
		return C.NVML_ERROR_INVALID_ARGUMENT
	}
	return waitForEvent(timeoutms, func() bool { return pollPendingXid(fill) })
}

// waitForEvent is the wait every nvmlEventSetWait version shares; deliver
// writes a pending event into that version's own payload.
func waitForEvent(timeoutms C.uint, deliver func() bool) C.nvmlReturn_t {
	delivered, aborted := waitForDeliveryOrAbort(
		time.Duration(timeoutms)*time.Millisecond,
		waitPollInterval,
		deliver,
		anyDeviceLost,
	)
	if delivered {
		return C.NVML_SUCCESS
	}
	if aborted {
		return C.NVML_ERROR_GPU_IS_LOST
	}
	return C.NVML_ERROR_TIMEOUT
}

//export nvmlEventSetWait_v1
func nvmlEventSetWait_v1(set C.nvmlEventSet_t, data *C.nvmlEventData_t, timeoutms C.uint) C.nvmlReturn_t {
	return nvmlEventSetWait_v2(set, data, timeoutms)
}

//export nvmlEventSetWait_v2
func nvmlEventSetWait_v2(set C.nvmlEventSet_t, data *C.nvmlEventData_t, timeoutms C.uint) C.nvmlReturn_t {
	if data == nil {
		return waitForXid(set, nil, timeoutms)
	}
	return waitForXid(set, fillEventData(data), timeoutms)
}

//export nvmlEventSetWait
func nvmlEventSetWait(set C.nvmlEventSet_t, data *C.nvmlLegacyEventData_t, timeoutms C.uint) C.nvmlReturn_t {
	if data == nil {
		return waitForXid(set, nil, timeoutms)
	}
	return waitForXid(set, fillLegacyEventData(data), timeoutms)
}

// eventSetWaitTestArgs selects which of the wait's pointer arguments are NULL,
// so tests can cover the rejection paths without naming C types.
type eventSetWaitTestArgs struct {
	nilSet  bool
	nilData bool
}

// Test files cannot construct an nvmlEventSet_t or an nvmlEventData_t (no cgo
// in _test.go), so these hooks drive the exported entry points, allocating both
// the way a real caller does unless args asks for a NULL.
func eventSetWaitV1ForTest(args eventSetWaitTestArgs, timeoutms uint32) uint32 {
	return eventSetWaitForTest(nvmlEventSetWait_v1, args, timeoutms)
}

func eventSetWaitV2ForTest(args eventSetWaitTestArgs, timeoutms uint32) uint32 {
	return eventSetWaitForTest(nvmlEventSetWait_v2, args, timeoutms)
}

func eventSetWaitUnversionedForTest(args eventSetWaitTestArgs, timeoutms uint32) uint32 {
	return eventSetWaitForTest(nvmlEventSetWait, args, timeoutms)
}

func eventSetWaitForTest[D any](
	wait func(C.nvmlEventSet_t, *D, C.uint) C.nvmlReturn_t,
	args eventSetWaitTestArgs,
	timeoutms uint32,
) uint32 {
	var set C.nvmlEventSet_t
	if !args.nilSet {
		if ret := nvmlEventSetCreate(&set); ret != C.NVML_SUCCESS {
			return uint32(ret)
		}
		defer nvmlEventSetFree(set)
	}
	var data D
	payload := &data
	if args.nilData {
		payload = nil
	}
	return uint32(wait(set, payload, C.uint(timeoutms)))
}

// xidDelivery is what the bridge wrote into the caller's nvmlEventData_t.
type xidDelivery struct {
	status            uint32
	eventType         uint64
	eventData         uint64
	gpuInstanceID     uint32
	computeInstanceID uint32
	deviceSet         bool
	claimCount        int
}

// eventSetWaitWithPendingXidForTest stubs the engine claim with one pending Xid
// and drives the exported wait, covering the delivery branch and its payload.
// availableAfter delays the claim, for the already-parked case.
func eventSetWaitWithPendingXidForTest(xid uint64, timeoutms uint32, availableAfter time.Duration) xidDelivery {
	// Stands in for the engine's per-device C block; the bridge only copies the
	// pointer through, so any valid allocation proves the wiring.
	handle := C.malloc(1)
	defer C.free(handle)

	var out xidDelivery
	available := time.Now().Add(availableAfter)
	claimed := false

	restore := pendingXidClaim
	pendingXidClaim = func() (engine.PendingEvent, bool) {
		out.claimCount++
		if claimed || time.Now().Before(available) {
			return engine.PendingEvent{}, false
		}
		claimed = true
		return engine.PendingEvent{Handle: handle, Data: xid}, true
	}
	defer func() { pendingXidClaim = restore }()

	var set C.nvmlEventSet_t
	if ret := nvmlEventSetCreate(&set); ret != C.NVML_SUCCESS {
		out.status = uint32(ret)
		return out
	}
	defer nvmlEventSetFree(set)

	var data C.nvmlEventData_t
	out.status = uint32(nvmlEventSetWait_v2(set, &data, C.uint(timeoutms)))
	out.eventType = uint64(data.eventType)
	out.eventData = uint64(data.eventData)
	out.gpuInstanceID = uint32(data.gpuInstanceId)
	out.computeInstanceID = uint32(data.computeInstanceId)
	out.deviceSet = unsafe.Pointer(data.device.handle) == handle
	return out
}

// legacyEventDataSizeForTest is the unversioned wait's payload size, which a
// caller built against the old header allocates.
func legacyEventDataSizeForTest() uintptr {
	return unsafe.Sizeof(C.nvmlLegacyEventData_t{})
}

// eventSetWaitUnversionedWithPendingXidForTest delivers one pending Xid through
// the unversioned wait into a legacy-sized payload followed by guard bytes,
// and reports whether the guard survived: the current payload is 8 bytes
// longer, and the unversioned wait must not write them.
func eventSetWaitUnversionedWithPendingXidForTest(xid uint64) (out xidDelivery, tailIntact bool) {
	handle := C.malloc(1)
	defer C.free(handle)

	restore := pendingXidClaim
	claimed := false
	pendingXidClaim = func() (engine.PendingEvent, bool) {
		out.claimCount++
		if claimed {
			return engine.PendingEvent{}, false
		}
		claimed = true
		return engine.PendingEvent{Handle: handle, Data: xid}, true
	}
	defer func() { pendingXidClaim = restore }()

	var set C.nvmlEventSet_t
	if ret := nvmlEventSetCreate(&set); ret != C.NVML_SUCCESS {
		out.status = uint32(ret)
		return out, false
	}
	defer nvmlEventSetFree(set)

	const guard = 0xA5
	legacySize := unsafe.Sizeof(C.nvmlLegacyEventData_t{})
	bufSize := unsafe.Sizeof(C.nvmlEventData_t{})
	buf := C.malloc(C.size_t(bufSize))
	defer C.free(buf)
	raw := unsafe.Slice((*byte)(buf), bufSize)
	for i := range raw {
		raw[i] = guard
	}

	data := (*C.nvmlLegacyEventData_t)(buf)
	out.status = uint32(nvmlEventSetWait(set, data, 0))
	out.eventType = uint64(data.eventType)
	out.eventData = uint64(data.eventData)
	out.deviceSet = unsafe.Pointer(data.device.handle) == handle
	tailIntact = true
	for _, b := range raw[legacySize:] {
		tailIntact = tailIntact && b == guard
	}
	return out, tailIntact
}

// eventSetWaitWhenLostForTest stubs the engine so no Xid is pending and
// anyDeviceLost becomes true after lostAfter, then drives the wait.
func eventSetWaitWhenLostForTest(
	wait func(eventSetWaitTestArgs, uint32) uint32,
	timeoutms uint32,
	lostAfter time.Duration,
) uint32 {
	restoreClaim := pendingXidClaim
	restoreLost := anyDeviceLost
	pendingXidClaim = func() (engine.PendingEvent, bool) {
		return engine.PendingEvent{}, false
	}
	available := time.Now().Add(lostAfter)
	anyDeviceLost = func() bool {
		return !time.Now().Before(available)
	}
	defer func() {
		pendingXidClaim = restoreClaim
		anyDeviceLost = restoreLost
	}()
	return wait(eventSetWaitTestArgs{}, timeoutms)
}

// eventSetWaitWithPendingXidAndLostForTest stubs a single pending Xid while
// the device is already lost, then drives two waits: the first must deliver
// the Xid, the second must return GPU_IS_LOST.
func eventSetWaitWithPendingXidAndLostForTest(xid uint64, timeoutms uint32) (first xidDelivery, second uint32) {
	handle := C.malloc(1)
	defer C.free(handle)

	claimed := false
	restoreClaim := pendingXidClaim
	restoreLost := anyDeviceLost
	pendingXidClaim = func() (engine.PendingEvent, bool) {
		first.claimCount++
		if claimed {
			return engine.PendingEvent{}, false
		}
		claimed = true
		return engine.PendingEvent{Handle: handle, Data: xid}, true
	}
	anyDeviceLost = func() bool { return true }
	defer func() {
		pendingXidClaim = restoreClaim
		anyDeviceLost = restoreLost
	}()

	var set C.nvmlEventSet_t
	if ret := nvmlEventSetCreate(&set); ret != C.NVML_SUCCESS {
		first.status = uint32(ret)
		return first, 0
	}
	defer nvmlEventSetFree(set)

	var data C.nvmlEventData_t
	first.status = uint32(nvmlEventSetWait_v2(set, &data, C.uint(timeoutms)))
	first.eventType = uint64(data.eventType)
	first.eventData = uint64(data.eventData)
	first.gpuInstanceID = uint32(data.gpuInstanceId)
	first.computeInstanceID = uint32(data.computeInstanceId)
	first.deviceSet = unsafe.Pointer(data.device.handle) == handle

	var data2 C.nvmlEventData_t
	second = uint32(nvmlEventSetWait_v2(set, &data2, C.uint(timeoutms)))
	return first, second
}
