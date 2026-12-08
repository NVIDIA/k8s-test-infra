// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// newSetToken stands in for the pointer nvmlEventSetCreate hands out; the
// registry only ever compares it.
func newSetToken() unsafe.Pointer {
	return unsafe.Pointer(new(byte))
}

func TestEventSetRegistry_SubscriptionsArePerSetAndPerGPU(t *testing.T) {
	t.Parallel()
	r := newEventSetRegistry()
	first, second := newSetToken(), newSetToken()
	r.add(first)
	r.add(second)

	require.True(t, r.subscribe(first, "GPU-a"))
	require.True(t, r.subscribe(first, "GPU-a"), "repeating a subscription is a success")

	require.True(t, r.subscribed(first, "GPU-a"))
	require.False(t, r.subscribed(first, "GPU-b"), "a subscription names one GPU")
	require.False(t, r.subscribed(second, "GPU-a"), "a subscription belongs to one set")
}

func TestEventSetRegistry_ContextsFollowTheMostRecentEvent(t *testing.T) {
	t.Parallel()
	r := newEventSetRegistry()
	set := newSetToken()
	r.add(set)

	_, ret := r.lastContexts(set)
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret, "no event has been returned yet")

	r.recordEvent(set, []eventContext{legacyXidContext(79)})
	record, ret := r.contextAt(set, 0)
	require.Equal(t, nvml.SUCCESS, ret)
	xid, ok := record.legacyXid()
	require.True(t, ok)
	require.Equal(t, uint32(79), xid)

	_, ret = r.contextAt(set, 1)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "an index past the last record is out of range")

	// An event without context records is still an event: the count is zero,
	// not NOT_FOUND, and the previous event's record is gone.
	r.recordEvent(set, nil)
	contexts, ret := r.lastContexts(set)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, contexts)
}

func TestEventSetRegistry_ForgetsAFreedSet(t *testing.T) {
	t.Parallel()
	r := newEventSetRegistry()
	set := newSetToken()
	r.add(set)
	require.True(t, r.subscribe(set, "GPU-a"))
	r.recordEvent(set, []eventContext{legacyXidContext(79)})

	r.remove(set)

	require.False(t, r.contains(set))
	require.False(t, r.subscribe(set, "GPU-a"), "a freed set takes no subscription")
	require.False(t, r.subscribed(set, "GPU-a"))
	_, ret := r.lastContexts(set)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "a freed set is not a set")

	// A wait parked across the free must not resurrect the set.
	r.recordEvent(set, []eventContext{legacyXidContext(79)})
	require.False(t, r.contains(set))
}

func TestEventContext_OnlyALegacyXidRecordDecodes(t *testing.T) {
	t.Parallel()
	unknown := eventContext{
		contextType: nvml.GPU_OPERATIONAL_EVENT_CONTEXT_TYPE_UNKNOWN,
		data:        []byte{79, 0, 0, 0},
	}
	_, ok := unknown.legacyXid()
	require.False(t, ok, "the accessor must not read an Xid out of a record of another type")
}
