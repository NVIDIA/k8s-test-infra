// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/binary"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// driverWithStructuredEvents is the earliest driver seen exporting the
// structured GPU Operational Events API.
const driverWithStructuredEvents = "615.71.09"

const injectedXid = 48

// failureProfile configures every GPU to trip into mode on its first guarded
// call and raise xid, so a test picks which GPU trips.
func failureProfile(driverVersion, mode string, xid int) string {
	return profile(driverVersion, 2, ""+
		"  failure:\n"+
		"    mode: "+mode+"\n"+
		"    after_calls: 1\n"+
		"    xid:\n"+
		"      code: "+strconv.Itoa(xid)+"\n")
}

// xidProfile raises injectedXid while the GPU stays addressable.
func xidProfile(driverVersion string) string {
	return failureProfile(driverVersion, "ecc_uncorrectable", injectedXid)
}

// trip makes the one guarded call that trips a GPU's failure injector, which
// is what queues its configured Xid; a wait or a handle lookup never does.
// Passing the guard is all that counts, so the getter's own answer (these
// profiles have no thermal block) is not checked.
func trip(device *engine.ConfigurableDevice) {
	_, _ = device.GetTemperature(nvml.TEMPERATURE_GPU)
}

func newEventSet(t *testing.T) unsafe.Pointer {
	t.Helper()
	set, status := eventSetCreateForTest()
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.NotNil(t, set)
	t.Cleanup(func() { eventSetFreeForTest(set) })
	return set
}

func operationalEventConfig(uuid string) *nvml.GpuOperationalEventConfig_v1 {
	var config nvml.GpuOperationalEventConfig_v1
	for i := range len(uuid) {
		config.Uuid[i] = int8(uuid[i])
	}
	return &config
}

func subscribeStructured(t *testing.T, set unsafe.Pointer, uuid string) {
	t.Helper()
	require.Equal(t, uint32(nvml.SUCCESS),
		registerGpuOperationalEventsForTest(set, operationalEventConfig(uuid)))
}

// waitV3 polls once: every test queues its event before waiting.
func waitV3(set unsafe.Pointer) (nvml.EventSetWaitData_v3, uint32) {
	var params nvml.EventSetWaitData_v3
	status := eventSetWaitV3ForTest(set, &params)
	return params, status
}

func eventUUID(event nvml.EventSetWaitData_v3) string {
	var sb strings.Builder
	for _, c := range event.Uuid {
		if c == 0 {
			break
		}
		sb.WriteByte(byte(c))
	}
	return sb.String()
}

func contextCount(set unsafe.Pointer) (uint32, uint32) {
	var params nvml.GetContextCount_v1
	status := eventSetGetContextCountForTest(set, &params)
	return params.Count, status
}

func legacyXid(set unsafe.Pointer, index uint32) (uint32, uint32) {
	params := nvml.GetGpuOperationalEventContextLegacyXid_v1{Index: index}
	status := eventSetGetLegacyXidForTest(set, &params)
	return params.XidCode, status
}

// The path the API exists for: a consumer that opted a GPU into structured
// events sees the injected Xid as a GPU Operational Event and reads the code
// out of its legacy-Xid context record.
func TestGpuOperationalEvents_SubscriberGetsXidAsLegacyXidContext(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)
	uuid := b.uuid(t, 0)
	subscribeStructured(t, set, uuid)
	subscribeStructured(t, set, uuid) // repeating a subscription is a success

	trip(b.device(t, 0))
	event, status := waitV3(set)

	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT), event.DataType,
		"consumers branch on dataType to pick the format")
	require.Equal(t, uuid, eventUUID(event), "the event must name the GPU the Xid came from")
	require.Equal(t, uint64(nvml.EventTypeNone), event.EventType, "a structured event carries no event bit")
	require.Zero(t, event.EventData, "the Xid of a structured event lives in its context record")
	require.Equal(t, uint32(nvml.OPERATIONAL_EVENT_SEVERITY_FATAL), event.Severity)
	require.Equal(t, uint32(nvml.GPU_OPERATIONAL_EVENT_LOG_LEVEL_ERROR), event.LogLevel)
	require.Equal(t, uint32(nvml.OPERATIONAL_EVENT_GROUP_ATTR_SIMULATED), event.GroupAttributes,
		"an injected event must say it was simulated")
	require.Equal(t, uint8(1), event.GroupSize)
	require.NotZero(t, event.InstanceId, "consumers deduplicate on the sequence identifier")
	require.NotZero(t, event.TimestampUsec)
	require.Equal(t, nvmlNoMIGInstanceID, event.GpuInstanceId)
	require.Equal(t, nvmlNoMIGInstanceID, event.ComputeInstanceId)

	count, status := contextCount(set)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(1), count, "the event carries exactly its legacy-Xid record")

	info := nvml.GetContextInfo_v1{Index: 0}
	require.Equal(t, uint32(nvml.SUCCESS), eventSetGetContextInfoForTest(set, &info))
	require.Equal(t, uint32(nvml.GPU_OPERATIONAL_EVENT_CONTEXT_TYPE_LEGACY_XID), info.NvmlGpuOperationalEventContextType)
	require.Equal(t, uint32(4), info.DataSize)

	xid, status := legacyXid(set, 0)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(injectedXid), xid)

	// The Xid is delivered once, and a wait that returns no event leaves the
	// previous event's record in place.
	_, status = waitV3(set)
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), status)
	require.Equal(t, uint32(nvml.ERROR_TIMEOUT), eventSetWaitV2ForTest(eventSetWaitTestArgs{}, 0),
		"the legacy wait must not see the Xid a _v3 wait already delivered")
	xid, status = legacyXid(set, 0)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(injectedXid), xid)
}

func TestGpuOperationalEvents_ContextDataCopiesTheRawPayload(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)
	subscribeStructured(t, set, b.uuid(t, 0))
	trip(b.device(t, 0))
	_, status := waitV3(set)
	require.Equal(t, uint32(nvml.SUCCESS), status)

	sizeQuery := nvml.GetContextData_v1{Index: 0}
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), eventSetGetContextDataForTest(set, &sizeQuery),
		"a NULL buffer is a size query")
	require.Equal(t, uint32(4), sizeQuery.DataSize)

	short := make([]byte, 2)
	tooSmall := nvml.GetContextData_v1{Data: &short[0], Index: 0, DataSize: uint32(len(short))}
	require.Equal(t, uint32(nvml.ERROR_INSUFFICIENT_SIZE), eventSetGetContextDataForTest(set, &tooSmall))
	require.Equal(t, uint32(4), tooSmall.DataSize, "a short buffer is told the size it needs")
	require.Equal(t, []byte{0, 0}, short, "a short buffer must not be written")

	buffer := make([]byte, 16)
	fits := nvml.GetContextData_v1{Data: &buffer[0], Index: 0, DataSize: uint32(len(buffer))}
	require.Equal(t, uint32(nvml.SUCCESS), eventSetGetContextDataForTest(set, &fits))
	require.Equal(t, uint32(4), fits.DataSize, "dataSize reports what was written, not the buffer size")
	require.Equal(t, uint32(injectedXid), binary.NativeEndian.Uint32(buffer))

	outOfRange := nvml.GetContextData_v1{Index: 1}
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), eventSetGetContextDataForTest(set, &outOfRange))
}

// A set with no structured subscription for the GPU still works with the _v3
// wait: the Xid arrives in the event-bit format nvmlEventSetWait_v2 uses.
func TestGpuOperationalEvents_UnsubscribedGPUIsNormalizedToAnEventBit(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)
	uuid := b.uuid(t, 0)
	subscribeStructured(t, set, b.uuid(t, 1)) // a subscription names one GPU

	trip(b.device(t, 0))
	event, status := waitV3(set)

	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, nvml.EventSetWaitData_v3{
		DataType:          uint32(nvml.EVENT_DATA_TYPE_NVML_EVENT),
		Uuid:              operationalEventConfig(uuid).Uuid,
		EventType:         nvml.EventTypeXidCriticalError,
		EventData:         injectedXid,
		GpuInstanceId:     nvmlNoMIGInstanceID,
		ComputeInstanceId: nvmlNoMIGInstanceID,
	}, event, "every structured-only field must stay zero")

	count, status := contextCount(set)
	require.Equal(t, uint32(nvml.SUCCESS), status, "an event was returned, it just has no context records")
	require.Zero(t, count)
	_, status = legacyXid(set, 0)
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), status, "index 0 is out of range")
}

// Context records belong to the most recent event only, and so does every
// field of the parameter block: a C caller reuses one block across waits.
func TestGpuOperationalEvents_NextEventReplacesThePreviousOne(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)
	subscribeStructured(t, set, b.uuid(t, 0))
	var params nvml.EventSetWaitData_v3

	trip(b.device(t, 0))
	require.Equal(t, uint32(nvml.SUCCESS), eventSetWaitV3ForTest(set, &params))
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT), params.DataType)
	count, _ := contextCount(set)
	require.Equal(t, uint32(1), count)

	trip(b.device(t, 1))
	require.Equal(t, uint32(nvml.SUCCESS), eventSetWaitV3ForTest(set, &params))
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_NVML_EVENT), params.DataType)
	require.Zero(t, params.InstanceId, "a structured event's fields must not leak into an event-bit one")
	require.Zero(t, params.Severity)
	require.Zero(t, params.GroupAttributes)
	count, status := contextCount(set)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Zero(t, count, "the previous event's record must not outlive it")
}

// The case a health checker cares about most: the GPU drops off the bus, Xid
// 79 arrives, and only then do the waits turn into ERROR_GPU_IS_LOST. The
// event has to name the GPU even though every getter on it now fails.
func TestGpuOperationalEvents_FallenOffBusDeliversXid79ThenGPUIsLost(t *testing.T) {
	const fallenOffBusXid = 79
	b := newBridgeEngine(t, failureProfile(driverWithStructuredEvents, "fallen_off_bus", fallenOffBusXid))
	set := newEventSet(t)
	uuid := b.uuid(t, 0)
	subscribeStructured(t, set, uuid)

	trip(b.device(t, 0))
	event, status := waitV3(set)

	require.Equal(t, uint32(nvml.SUCCESS), status, "the Xid must be delivered before GPU_IS_LOST starts")
	require.Equal(t, uint32(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT), event.DataType,
		"losing the GPU must not lose its subscription")
	require.Equal(t, uuid, eventUUID(event), "the event must say which GPU was lost")
	xid, status := legacyXid(set, 0)
	require.Equal(t, uint32(nvml.SUCCESS), status)
	require.Equal(t, uint32(fallenOffBusXid), xid)

	_, status = waitV3(set)
	require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), status)
}

func TestGpuOperationalEvents_ContextIsNotFoundBeforeTheFirstEvent(t *testing.T) {
	newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)

	_, status := contextCount(set)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), status)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND),
		eventSetGetContextInfoForTest(set, &nvml.GetContextInfo_v1{}))
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND),
		eventSetGetContextDataForTest(set, &nvml.GetContextData_v1{}))
	_, status = legacyXid(set, 0)
	require.Equal(t, uint32(nvml.ERROR_NOT_FOUND), status)
}

func TestGpuOperationalEvents_RegisterValidatesTheConfig(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set := newEventSet(t)
	uuid := b.uuid(t, 0)

	unterminated := operationalEventConfig(uuid)
	for i := len(uuid); i < len(unterminated.Uuid); i++ {
		unterminated.Uuid[i] = 'x'
	}

	for _, tc := range []struct {
		name   string
		set    unsafe.Pointer
		config *nvml.GpuOperationalEventConfig_v1
	}{
		{"nil set", nil, operationalEventConfig(uuid)},
		{"nil config", set, nil},
		{"uuid without a terminator", set, unterminated},
		{"uuid of no GPU on the node", set, operationalEventConfig("GPU-00000000-0000-0000-0000-000000000000")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT),
				registerGpuOperationalEventsForTest(tc.set, tc.config))
		})
	}

}

// The API takes whole GPUs. The engine resolves a MIG device's UUID like any
// other, so the lookup alone would let one subscribe.
func TestGpuOperationalEvents_RegisterRejectsAMIGDevice(t *testing.T) {
	b := newBridgeEngine(t, strings.Replace(migDeclaredConfig, "550.163.01", driverWithStructuredEvents, 1))
	set := newEventSet(t)

	migHandle, ret := b.DeviceGetMigDeviceHandleByIndex(b.handle(t, 0), 0)
	require.Equal(t, nvml.SUCCESS, ret)
	migUUID, ret := b.LookupDevice(migHandle).GetUUID()
	require.Equal(t, nvml.SUCCESS, ret)
	require.True(t, strings.HasPrefix(migUUID, "MIG-"), "got %q", migUUID)
	_, ret = b.DeviceGetHandleByUUID(migUUID)
	require.Equal(t, nvml.SUCCESS, ret, "the MIG device must exist for the prefix to be what rejects it")

	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT),
		registerGpuOperationalEventsForTest(set, operationalEventConfig(migUUID)))
}

// A subscription names a GPU, so one that fell off the bus is reported the way
// every other call against it is.
func TestGpuOperationalEvents_RegisterReportsALostGPU(t *testing.T) {
	b := newBridgeEngine(t, profile(driverWithStructuredEvents, 2, ""))
	set := newEventSet(t)
	uuid := b.uuid(t, 0)
	// Resolved while healthy: the lookup itself fails once the GPU is lost.
	device := b.device(t, 0)

	b.fail(t, "lost")
	trip(device)

	require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST),
		registerGpuOperationalEventsForTest(set, operationalEventConfig(uuid)))
}

// Everything hanging off a set dies with it: a freed set is not a set.
func TestGpuOperationalEvents_FreedSetIsRejected(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithStructuredEvents))
	set, status := eventSetCreateForTest()
	require.Equal(t, uint32(nvml.SUCCESS), status)
	uuid := b.uuid(t, 0)
	subscribeStructured(t, set, uuid)
	require.Equal(t, uint32(nvml.SUCCESS), eventSetFreeForTest(set))

	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT),
		registerGpuOperationalEventsForTest(set, operationalEventConfig(uuid)))
	_, status = waitV3(set)
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), status)
	_, status = contextCount(set)
	require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), status)
}

// No driver before 615 exports the API, so a consumer on an older profile must
// find the symbols missing and fall back to nvmlEventSetWait_v2.
func TestGpuOperationalEvents_FunctionNotFoundBefore615(t *testing.T) {
	b := newBridgeEngine(t, xidProfile(driverWithHostname))
	set := newEventSet(t)
	const notFound = uint32(nvml.ERROR_FUNCTION_NOT_FOUND)

	require.Equal(t, notFound, registerGpuOperationalEventsForTest(set, operationalEventConfig(b.uuid(t, 0))))
	_, status := waitV3(set)
	require.Equal(t, notFound, status)
	_, status = contextCount(set)
	require.Equal(t, notFound, status)
	require.Equal(t, notFound, eventSetGetContextInfoForTest(set, &nvml.GetContextInfo_v1{}))
	require.Equal(t, notFound, eventSetGetContextDataForTest(set, &nvml.GetContextData_v1{}))
	_, status = legacyXid(set, 0)
	require.Equal(t, notFound, status)
}

// The test hooks, like go-nvml itself, lay its Go structs over the C ones, so
// a go-nvml bump that moves a field must fail here rather than corrupt a
// caller's struct. nvml_types.h pins the same sizes on the C side.
func TestGpuOperationalEventStructLayouts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		goSize   uintptr
		expected uintptr
	}{
		// uuid[96] + minLogLevel(4) + minSeverity(4).
		{"GpuOperationalEventConfig_v1", unsafe.Sizeof(nvml.GpuOperationalEventConfig_v1{}), 104},
		// timeoutMs(4) + dataType(4) + uuid[96] + sourceModule[16] + 6*8 +
		// 13*4 + groupSize(1) + groupIndex(1) + 2 trailing pad.
		{"EventSetWaitData_v3", unsafe.Sizeof(nvml.EventSetWaitData_v3{}), 224},
		{"GetContextCount_v1", unsafe.Sizeof(nvml.GetContextCount_v1{}), 4},
		// 4*4 + dataFormatVersion(2) + 2 trailing pad.
		{"GetContextInfo_v1", unsafe.Sizeof(nvml.GetContextInfo_v1{}), 20},
		// data(8) + index(4) + dataSize(4).
		{"GetContextData_v1", unsafe.Sizeof(nvml.GetContextData_v1{}), 16},
		{"GetGpuOperationalEventContextLegacyXid_v1", unsafe.Sizeof(nvml.GetGpuOperationalEventContextLegacyXid_v1{}), 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.expected, tc.goSize)
		})
	}
}
