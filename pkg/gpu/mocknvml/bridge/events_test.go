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

package main

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// schedulerSlack absorbs wakeup jitter on a loaded CI machine. Every timing
// assertion below is one-sided, so this need not encode precise timing.
const schedulerSlack = 500 * time.Millisecond

// An already-pending Xid must not be delayed by the poll interval.
func TestWaitForDelivery_DeliversPendingEventImmediately(t *testing.T) {
	var calls atomic.Int32
	start := time.Now()
	delivered := waitForDelivery(5*time.Second, time.Second, func() bool {
		calls.Add(1)
		return true
	})
	elapsed := time.Since(start)

	require.True(t, delivered, "pending event must be reported as delivered")
	require.Equal(t, int32(1), calls.Load(), "pending event must be taken on the first poll")
	require.Less(t, elapsed, time.Second, "a pending event must not wait for the poll interval")
}

// Regression guard for the busy-spin that pinned a CPU core in
// nvidia-device-plugin: an idle wait must consume the whole timeout, no more,
// with a bounded number of polls.
func TestWaitForDelivery_BlocksForRequestedTimeoutWhenIdle(t *testing.T) {
	const (
		timeout      = 200 * time.Millisecond
		pollInterval = 20 * time.Millisecond
	)

	var calls atomic.Int32
	start := time.Now()
	delivered := waitForDelivery(timeout, pollInterval, func() bool {
		calls.Add(1)
		return false
	})
	elapsed := time.Since(start)

	require.False(t, delivered, "no event was pending, so nothing may be delivered")
	require.GreaterOrEqual(t, elapsed, timeout, "an idle wait must block for the full timeout")
	require.Less(t, elapsed, timeout+schedulerSlack,
		"an idle wait must return at the timeout, not block past it")

	// One poll per interval, plus the fast-path poll and a short final sleep.
	maxCalls := int32(timeout/pollInterval) + 3
	require.LessOrEqual(t, calls.Load(), maxCalls,
		"idle wait polled %d times (max %d) — it is spinning instead of sleeping",
		calls.Load(), maxCalls)
}

// A non-positive interval must still sleep between polls, not spin.
func TestWaitForDelivery_ClampsNonPositivePollInterval(t *testing.T) {
	const timeout = 250 * time.Millisecond

	for _, pollInterval := range []time.Duration{0, -time.Second} {
		t.Run(pollInterval.String(), func(t *testing.T) {
			var calls atomic.Int32
			start := time.Now()
			delivered := waitForDelivery(timeout, pollInterval, func() bool {
				calls.Add(1)
				return false
			})
			elapsed := time.Since(start)

			require.False(t, delivered)
			require.GreaterOrEqual(t, elapsed, timeout, "an idle wait must block for the full timeout")
			require.Less(t, elapsed, timeout+schedulerSlack,
				"an idle wait must return at the timeout, not block past it")

			// Clamped to waitPollInterval; a spin polls orders of magnitude more.
			maxCalls := int32(timeout/waitPollInterval) + 3
			require.LessOrEqual(t, calls.Load(), maxCalls,
				"polled %d times (max %d) — interval %s was not clamped",
				calls.Load(), maxCalls, pollInterval)
		})
	}
}

// Fault injection must stay responsive: the event is raised while the wait is
// already parked, and latency is measured from the injection itself.
func TestWaitForDelivery_DeliversWithinOnePollOfInjection(t *testing.T) {
	const (
		timeout      = 30 * time.Second
		pollInterval = 20 * time.Millisecond
		injectAfter  = 100 * time.Millisecond
	)

	var pending atomic.Bool
	var injectedAtNanos atomic.Int64

	go func() {
		time.Sleep(injectAfter)
		// Timestamp before visibility, so latency can never be negative.
		injectedAtNanos.Store(time.Now().UnixNano())
		pending.Store(true)
	}()

	delivered := waitForDelivery(timeout, pollInterval, pending.Load)
	returnedAt := time.Now()

	require.True(t, delivered, "an event injected mid-wait must be delivered")
	injectedAt := injectedAtNanos.Load()
	require.NotZero(t, injectedAt, "event must have been injected while the wait was parked")

	latency := returnedAt.Sub(time.Unix(0, injectedAt))
	require.LessOrEqual(t, latency, pollInterval+schedulerSlack,
		"delivery took %s after injection; must be within one poll interval", latency)
}

// As in real NVML, a zero timeout means "check and return", not "block".
func TestWaitForDelivery_ZeroTimeoutIsNonBlockingPoll(t *testing.T) {
	var calls atomic.Int32
	start := time.Now()
	delivered := waitForDelivery(0, time.Second, func() bool {
		calls.Add(1)
		return false
	})
	elapsed := time.Since(start)

	require.False(t, delivered)
	require.Equal(t, int32(1), calls.Load(), "zero timeout must poll exactly once")
	require.Less(t, elapsed, schedulerSlack, "zero timeout must not block")
}

// A lost GPU aborts before the first sleep, so the wait does not consume the
// caller's timeout the way an idle TIMEOUT does.
func TestWaitForDeliveryOrAbort_AbortsImmediately(t *testing.T) {
	var deliverCalls, abortCalls atomic.Int32
	start := time.Now()
	delivered, aborted := waitForDeliveryOrAbort(5*time.Second, time.Second, func() bool {
		deliverCalls.Add(1)
		return false
	}, func() bool {
		abortCalls.Add(1)
		return true
	})
	elapsed := time.Since(start)

	require.False(t, delivered)
	require.True(t, aborted)
	require.Equal(t, int32(1), deliverCalls.Load(), "deliver must still be polled first")
	require.Equal(t, int32(1), abortCalls.Load(), "abort must be taken on the first poll")
	require.Less(t, elapsed, time.Second, "an abort must not wait for the poll interval")
}

// A pending Xid must be delivered even when the device is already lost, so
// callers see Xid 79 before ERROR_GPU_IS_LOST starts.
func TestWaitForDeliveryOrAbort_PendingEventBeatsAbort(t *testing.T) {
	var abortCalls atomic.Int32
	delivered, aborted := waitForDeliveryOrAbort(5*time.Second, time.Second, func() bool {
		return true
	}, func() bool {
		abortCalls.Add(1)
		return true
	})

	require.True(t, delivered)
	require.False(t, aborted)
	require.Zero(t, abortCalls.Load(), "abort must not run when deliver already succeeded")
}

// eventSetWaits lists every version of the wait, so a check that holds for all
// of them is written once. setup readies what a version needs before it can
// be called at all.
var eventSetWaits = []struct {
	version string
	setup   func(t *testing.T)
	wait    func(args eventSetWaitTestArgs, timeoutms uint32) uint32
}{
	{"unversioned", func(*testing.T) {}, eventSetWaitUnversionedForTest},
	{"v1", func(*testing.T) {}, eventSetWaitV1ForTest},
	{"v2", func(*testing.T) {}, eventSetWaitV2ForTest},
	// _v3 exists from driver 615 only, so it needs an engine declaring one.
	{"v3", func(t *testing.T) { newBridgeEngine(t, profile(driverWithStructuredEvents, 1, "")) }, eventSetWaitV3WithArgs},
}

// eventSetWaitV3WithArgs gives the _v3 wait the call shape of the older ones,
// whose timeout is an argument rather than a field of the payload.
func eventSetWaitV3WithArgs(args eventSetWaitTestArgs, timeoutms uint32) uint32 {
	var set unsafe.Pointer
	if !args.nilSet {
		created, status := eventSetCreateForTest()
		if status != uint32(nvml.SUCCESS) {
			return status
		}
		defer eventSetFreeForTest(created)
		set = created
	}
	params := &nvml.EventSetWaitData_v3{TimeoutMs: timeoutms}
	if args.nilData {
		params = nil
	}
	return eventSetWaitV3ForTest(set, params)
}

// eventSetWaitV3WithPendingXid is eventSetWaitWithPendingXidForTest for the
// _v3 wait. The stubbed claim names no device, so the Xid arrives in the
// event-bit format, where the payload fields mean what they do in _v2.
func eventSetWaitV3WithPendingXid(xid uint64, timeoutms uint32, availableAfter time.Duration) xidDelivery {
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
		return engine.PendingEvent{Data: xid}, true
	}
	defer func() { pendingXidClaim = restore }()

	set, status := eventSetCreateForTest()
	if status != uint32(nvml.SUCCESS) {
		out.status = status
		return out
	}
	defer eventSetFreeForTest(set)

	params := nvml.EventSetWaitData_v3{TimeoutMs: timeoutms}
	out.status = eventSetWaitV3ForTest(set, &params)
	out.eventType = params.EventType
	out.eventData = params.EventData
	out.gpuInstanceID = params.GpuInstanceId
	out.computeInstanceID = params.ComputeInstanceId
	return out
}

// A NULL set or payload must fail fast with INVALID_ARGUMENT, as real NVML
// does, not wait out the timeout and report TIMEOUT.
func TestEventSetWait_RejectsNilArguments(t *testing.T) {
	for _, version := range eventSetWaits {
		for _, tc := range []struct {
			name string
			args eventSetWaitTestArgs
		}{
			{"nil event data", eventSetWaitTestArgs{nilData: true}},
			{"nil event set", eventSetWaitTestArgs{nilSet: true}},
			{"both nil", eventSetWaitTestArgs{nilSet: true, nilData: true}},
		} {
			t.Run(version.version+"/"+tc.name, func(t *testing.T) {
				version.setup(t)
				start := time.Now()
				ret := version.wait(tc.args, 10_000)
				elapsed := time.Since(start)

				require.Equal(t, uint32(nvml.ERROR_INVALID_ARGUMENT), ret,
					"a NULL argument must be rejected")
				require.Less(t, elapsed, schedulerSlack,
					"an invalid call must not wait out the timeout")
			})
		}
	}
}

// A pending Xid must return SUCCESS with the full payload filled in, not just
// "not a timeout".
func TestEventSetWait_DeliversPendingXid(t *testing.T) {
	const xid = 79

	got := eventSetWaitWithPendingXidForTest(xid, 10_000, 0)

	require.Equal(t, uint32(nvml.SUCCESS), got.status, "a pending Xid must be reported as SUCCESS")
	require.Equal(t, uint64(nvml.EventTypeXidCriticalError), got.eventType,
		"clients filter on eventType; a wrong class is an undelivered event")
	require.Equal(t, uint64(xid), got.eventData, "the configured Xid code must reach the caller")
	require.True(t, got.deviceSet, "the event must name the device the Xid came from")
	require.Equal(t, nvmlNoMIGInstanceID, got.gpuInstanceID,
		"a non-MIG Xid must carry NVML's 0xFFFFFFFF gpuInstanceId sentinel, not GI 0")
	require.Equal(t, nvmlNoMIGInstanceID, got.computeInstanceID,
		"a non-MIG Xid must carry NVML's 0xFFFFFFFF computeInstanceId sentinel, not CI 0")
}

// The unversioned wait keeps the pre-MIG payload, 8 bytes shorter than the
// current one; a caller built against that header allocates only 24 bytes.
func TestEventSetWait_UnversionedWritesTheLegacyPayload(t *testing.T) {
	const xid = 48

	require.Equal(t, uintptr(24), legacyEventDataSizeForTest())

	got, tailIntact := eventSetWaitUnversionedWithPendingXidForTest(xid)

	require.Equal(t, uint32(nvml.SUCCESS), got.status)
	require.Equal(t, uint64(nvml.EventTypeXidCriticalError), got.eventType)
	require.Equal(t, uint64(xid), got.eventData)
	require.True(t, got.deviceSet)
	require.True(t, tailIntact, "the unversioned wait wrote past the legacy nvmlEventData_t")
}

// An Xid pending while the caller is parked must arrive within one poll
// interval — what the polling loop buys.
func TestEventSetWait_DeliversXidInjectedMidWait(t *testing.T) {
	const xid = 64

	for _, tc := range []struct {
		version string
		setup   func(t *testing.T)
		wait    func(xid uint64, timeoutms uint32, availableAfter time.Duration) xidDelivery
	}{
		{"v2", func(*testing.T) {}, eventSetWaitWithPendingXidForTest},
		{"v3", func(t *testing.T) { newBridgeEngine(t, profile(driverWithStructuredEvents, 1, "")) }, eventSetWaitV3WithPendingXid},
	} {
		t.Run(tc.version, func(t *testing.T) {
			tc.setup(t)
			start := time.Now()
			got := tc.wait(xid, 30_000, 250*time.Millisecond)
			elapsed := time.Since(start)

			require.Equal(t, uint32(nvml.SUCCESS), got.status, "an Xid injected mid-wait must be delivered")
			require.Equal(t, uint64(xid), got.eventData)
			require.Greater(t, got.claimCount, 1, "delivery must come from the poll loop, not the fast path")
			require.Less(t, elapsed, 250*time.Millisecond+waitPollInterval+schedulerSlack,
				"delivery took %s; must land within one poll interval of the injection", elapsed)
		})
	}
}

// Exercises the exported entry points, pinning the millisecond conversion and
// NVML status codes that the waitForDelivery tests above do not see.
func TestEventSetWait_BlocksForRequestedMilliseconds(t *testing.T) {
	const timeout = 150 * time.Millisecond

	for _, tc := range eventSetWaits {
		t.Run(tc.version, func(t *testing.T) {
			tc.setup(t)
			start := time.Now()
			ret := tc.wait(eventSetWaitTestArgs{}, uint32(timeout.Milliseconds()))
			elapsed := time.Since(start)

			require.Equal(t, uint32(nvml.ERROR_TIMEOUT), ret,
				"no Xid is pending, so the wait must report TIMEOUT")
			require.GreaterOrEqual(t, elapsed, timeout,
				"timeoutms must be interpreted as milliseconds and honored")
			require.Less(t, elapsed, timeout+schedulerSlack,
				"the wait must return at the timeout, not block past it")
		})
	}
}

// A lost GPU must fail the wait immediately with GPU_IS_LOST, not after the
// caller's timeout. Real NVML returns that error promptly; clients back off.
func TestEventSetWait_ReturnsGPUIsLostWhenDeviceLost(t *testing.T) {
	const timeoutms = 10_000

	for _, tc := range eventSetWaits {
		t.Run(tc.version, func(t *testing.T) {
			tc.setup(t)
			start := time.Now()
			ret := eventSetWaitWhenLostForTest(tc.wait, timeoutms, 0)
			elapsed := time.Since(start)

			require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), ret,
				"a lost device must fail the wait with GPU_IS_LOST")
			require.Less(t, elapsed, schedulerSlack,
				"GPU_IS_LOST must return immediately, not after the %d ms timeout", timeoutms)
		})
	}
}

// Real NVML delivers Xid 79 (SUCCESS) and only then starts returning
// GPU_IS_LOST. A pending Xid must win the first wait even when the device
// is already lost.
func TestEventSetWait_DeliversPendingXidBeforeGPUIsLost(t *testing.T) {
	const xid = 79

	start := time.Now()
	first, second := eventSetWaitWithPendingXidAndLostForTest(xid, 10_000)
	elapsed := time.Since(start)

	require.Equal(t, uint32(nvml.SUCCESS), first.status,
		"a pending Xid must be delivered before GPU_IS_LOST")
	require.Equal(t, uint64(nvml.EventTypeXidCriticalError), first.eventType)
	require.Equal(t, uint64(xid), first.eventData)
	require.True(t, first.deviceSet)
	require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), second,
		"the wait after the Xid is consumed must report GPU_IS_LOST")
	require.Less(t, elapsed, schedulerSlack,
		"both waits must return immediately when the device is already lost")
}

// A device that trips while the caller is parked must abort the wait within
// one poll interval rather than running out the timeout.
func TestEventSetWait_GPUIsLostMidWait(t *testing.T) {
	const (
		timeoutms = 30_000
		lostAfter = 250 * time.Millisecond
	)

	for _, tc := range eventSetWaits {
		t.Run(tc.version, func(t *testing.T) {
			tc.setup(t)
			start := time.Now()
			ret := eventSetWaitWhenLostForTest(tc.wait, timeoutms, lostAfter)
			elapsed := time.Since(start)

			require.Equal(t, uint32(nvml.ERROR_GPU_IS_LOST), ret,
				"a device lost mid-wait must fail with GPU_IS_LOST")
			require.GreaterOrEqual(t, elapsed, lostAfter,
				"the wait must not return before the device is lost")
			require.Less(t, elapsed, lostAfter+waitPollInterval+schedulerSlack,
				"GPU_IS_LOST took %s; must land within one poll interval of the trip", elapsed)
		})
	}
}
