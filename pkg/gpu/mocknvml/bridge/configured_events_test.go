// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// writeOverride replaces the runtime override document, the file
// nvml-mock-ctl writes and a test harness may write directly.
func (b *bridgeEngine) writeOverride(t *testing.T, doc string) {
	t.Helper()
	require.NoError(t, os.WriteFile(b.overridePath, []byte(doc), 0o600))
}

// The case #1384 asks for: a test picks the GPU instance and compute instance
// an injected Xid names, so a consumer can attribute it to one MIG device.
func TestEventSetWait_ConfiguredXidCarriesInstanceIDs(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 2, ""))
	b.writeOverride(t, `version: 1
devices:
  "1":
    events:
      - id: mig-xid
        type: xid_critical_error
        data: 45
        gpu_instance_id: 3
        compute_instance_id: 1
`)

	got := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), got.status, "a configured event must be delivered without any other call")
	require.Equal(t, b.handle(t, 1), got.device, "the event must name the GPU it was configured on")
	require.Equal(t, uint64(nvml.EventTypeXidCriticalError), got.eventType)
	require.Equal(t, uint64(45), got.eventData)
	require.Equal(t, uint32(3), got.gpuInstanceID)
	require.Equal(t, uint32(1), got.computeInstanceID)
}

// An event that names no instance is a whole-GPU event: NVML's 0xFFFFFFFF
// sentinel, never GI 0 / CI 0, which name a real MIG device.
func TestEventSetWait_ConfiguredXidDefaultsToWholeGPU(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	b.writeOverride(t, `version: 1
devices:
  "0":
    events:
      - {id: gpu-xid, type: xid_critical_error, data: 79}
`)

	got := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), got.status)
	require.Equal(t, uint64(79), got.eventData)
	require.Equal(t, nvmlNoMIGInstanceID, got.gpuInstanceID)
	require.Equal(t, nvmlNoMIGInstanceID, got.computeInstanceID)
}

// Each id is delivered once per process, in list order, one per wait. A
// rewritten list delivers only its new ids, and nvmlShutdown/nvmlInit does
// not replay what was already delivered.
func TestEventSetWait_ConfiguredEventsDeliveredOncePerID(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	b.writeOverride(t, `version: 1
devices:
  "0":
    events:
      - {id: a, type: xid_critical_error, data: 43}
      - {id: b, type: xid_critical_error, data: 48}
`)

	first := eventSetWaitV2DeliveryForTest(0)
	second := eventSetWaitV2DeliveryForTest(0)
	third := eventSetWaitV2DeliveryForTest(0)
	require.Equal(t, uint32(nvml.SUCCESS), first.status)
	require.Equal(t, uint64(43), first.eventData, "events arrive in list order")
	require.Equal(t, uint32(nvml.SUCCESS), second.status)
	require.Equal(t, uint64(48), second.eventData)
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), third.status, "a delivered id is not delivered again")

	b.writeOverride(t, `version: 1
devices:
  "0":
    events:
      - {id: a, type: xid_critical_error, data: 43}
      - {id: b, type: xid_critical_error, data: 48}
      - {id: c, type: xid_critical_error, data: 79}
`)
	appended := eventSetWaitV2DeliveryForTest(0)
	require.Equal(t, uint32(nvml.SUCCESS), appended.status)
	require.Equal(t, uint64(79), appended.eventData, "only the new id is delivered")
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), eventSetWaitV2DeliveryForTest(0).status)

	require.Equal(t, nvml.SUCCESS, b.Shutdown())
	require.Equal(t, nvml.SUCCESS, b.Init())
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), eventSetWaitV2DeliveryForTest(0).status,
		"re-initializing NVML must not replay delivered events")
}

// An event in the `all:` bucket is raised once on every GPU.
func TestEventSetWait_AllBucketEventReachesEveryGPU(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 2, ""))
	b.writeOverride(t, `version: 1
all:
  events:
    - {id: node-wide, type: xid_critical_error, data: 31}
`)

	first := eventSetWaitV2DeliveryForTest(0)
	second := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), first.status)
	require.Equal(t, uint32(nvml.SUCCESS), second.status)
	require.Equal(t, b.handle(t, 0), first.device)
	require.Equal(t, b.handle(t, 1), second.device)
	require.Equal(t, uint64(31), first.eventData)
	require.Equal(t, uint64(31), second.eventData)
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), eventSetWaitV2DeliveryForTest(0).status)
}

// A per-device profile entry raises its events on its GPU alone, once the
// consumer waits: a GPU that boots with an Xid pending.
func TestEventSetWait_EventFromPerDeviceProfileEntry(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 2, "")+
		"devices:\n  - index: 1\n    events:\n      - {id: boot, type: xid_critical_error, data: 119}\n")

	got := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), got.status)
	require.Equal(t, b.handle(t, 1), got.device)
	require.Equal(t, uint64(119), got.eventData)
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), eventSetWaitV2DeliveryForTest(0).status)
}

// A wait-only client sees a configured Xid on a GPU that is already lost, then
// ERROR_GPU_IS_LOST, the order #746 set for the failure-injection Xid.
func TestEventSetWait_ConfiguredXidPrecedesLostGPU(t *testing.T) {
	newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, "")).writeOverride(t, `version: 1
devices:
  "0":
    failure:
      mode: fallen_off_bus
    events:
      - {id: fell-off, type: xid_critical_error, data: 79}
`)

	first := eventSetWaitV2DeliveryForTest(0)
	second := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), first.status)
	require.Equal(t, uint64(79), first.eventData)
	require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), second.status)
}

// On one GPU the Xid of a tripped failure is delivered before the listed
// events.
func TestEventSetWait_TrippedXidPrecedesConfiguredEvents(t *testing.T) {
	b := newBridgeEngine(t, profile(driverBeforeSystemEvents, 1, ""))
	b.writeOverride(t, `version: 1
devices:
  "0":
    events:
      - {id: listed, type: xid_critical_error, data: 79}
    failure:
      mode: ecc_uncorrectable
      xid: {code: 48}
`)
	trip(b.device(t, 0))

	first := eventSetWaitV2DeliveryForTest(0)
	second := eventSetWaitV2DeliveryForTest(0)

	require.Equal(t, uint32(nvml.SUCCESS), first.status)
	require.Equal(t, uint64(48), first.eventData)
	require.Equal(t, uint32(nvml.SUCCESS), second.status)
	require.Equal(t, uint64(79), second.eventData)
}

// The _v3 wait carries the configured instance ids in both of its formats: a
// structured event for a subscribed GPU, the event bit for any other.
func TestGpuOperationalEvents_ConfiguredXidCarriesInstanceIDs(t *testing.T) {
	b := newBridgeEngine(t, profile(driverWithStructuredEvents, 2, ""))
	set := newEventSet(t)
	subscribeStructured(t, set, b.uuid(t, 0))
	b.writeOverride(t, `version: 1
devices:
  "0":
    events:
      - {id: structured, type: xid_critical_error, data: 45, gpu_instance_id: 2, compute_instance_id: 0}
  "1":
    events:
      - {id: event-bit, type: xid_critical_error, data: 94, gpu_instance_id: 5, compute_instance_id: 4}
`)

	structured, status := waitV3(set)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT), structured.DataType)
	require.Equal(t, b.uuid(t, 0), eventUUID(structured))
	require.Equal(t, uint32(2), structured.GpuInstanceId)
	require.Equal(t, uint32(0), structured.ComputeInstanceId, "CI 0 is a real compute instance, not a default")
	xid, status := legacyXid(set, 0)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(45), xid)

	eventBit, status := waitV3(set)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_NVML_EVENT), eventBit.DataType)
	require.Equal(t, b.uuid(t, 1), eventUUID(eventBit))
	require.Equal(t, uint64(nvml.EventTypeXidCriticalError), eventBit.EventType)
	require.Equal(t, uint64(94), eventBit.EventData)
	require.Equal(t, uint32(5), eventBit.GpuInstanceId)
	require.Equal(t, uint32(4), eventBit.ComputeInstanceId)
}
