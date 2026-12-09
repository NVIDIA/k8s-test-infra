// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/binary"
	"sync"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// NVML publishes only the typed accessor for a legacy-Xid context record
// (nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1), not the payload a
// driver stores behind it. The raw form is therefore the mock's own: the Xid
// code as one native-endian unsigned int. A consumer that wants the code has
// to go through the accessor, as it does on real hardware.
const (
	legacyXidSourceContextType uint32 = 1
	legacyXidFormatVersion     uint16 = 1
)

// eventContext is one context record of an event nvmlEventSetWait_v3 returned.
type eventContext struct {
	contextType   nvml.GpuOperationalEventContextType
	sourceType    uint32
	formatVersion uint16
	data          []byte
}

func legacyXidContext(xid uint32) eventContext {
	return eventContext{
		contextType:   nvml.GPU_OPERATIONAL_EVENT_CONTEXT_TYPE_LEGACY_XID,
		sourceType:    legacyXidSourceContextType,
		formatVersion: legacyXidFormatVersion,
		data:          binary.NativeEndian.AppendUint32(nil, xid),
	}
}

// legacyXid decodes the Xid code. ok is false for any other kind of record.
func (c eventContext) legacyXid() (xid uint32, ok bool) {
	if c.contextType != nvml.GPU_OPERATIONAL_EVENT_CONTEXT_TYPE_LEGACY_XID {
		return 0, false
	}
	return binary.NativeEndian.Uint32(c.data), true
}

// eventSetState is what the structured GPU Operational Events API keeps for
// one event set.
type eventSetState struct {
	// structured holds the UUIDs of the GPUs subscribed through
	// nvmlEventSetRegisterGpuOperationalEvents_v1.
	structured map[string]struct{}
	// contexts belong to the most recent event nvmlEventSetWait_v3 returned.
	contexts []eventContext
	// delivered tells "no event yet" (NOT_FOUND) apart from an event that
	// carries no context records.
	delivered bool
}

// eventSetRegistry tracks the live event sets by the pointer
// nvmlEventSetCreate handed out. That pointer is the set's whole identity on
// the C side, so it is the key here too.
type eventSetRegistry struct {
	mu   sync.Mutex
	sets map[unsafe.Pointer]*eventSetState
}

func newEventSetRegistry() *eventSetRegistry {
	return &eventSetRegistry{sets: map[unsafe.Pointer]*eventSetState{}}
}

func (r *eventSetRegistry) add(set unsafe.Pointer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sets[set] = &eventSetState{structured: map[string]struct{}{}}
}

func (r *eventSetRegistry) remove(set unsafe.Pointer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sets, set)
}

func (r *eventSetRegistry) contains(set unsafe.Pointer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.sets[set]
	return ok
}

// subscribe opts the set into structured events for one GPU. Repeating a
// subscription is a success, as NVML documents. It reports false for a set
// that is not live.
func (r *eventSetRegistry) subscribe(set unsafe.Pointer, uuid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.sets[set]
	if !ok {
		return false
	}
	state.structured[uuid] = struct{}{}
	return true
}

func (r *eventSetRegistry) subscribed(set unsafe.Pointer, uuid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.sets[set]
	if !ok {
		return false
	}
	_, subscribed := state.structured[uuid]
	return subscribed
}

// recordEvent replaces the set's context records with those of the event a
// wait is about to return. A set freed while its wait was parked has nowhere
// to keep them, and no caller left to read them.
func (r *eventSetRegistry) recordEvent(set unsafe.Pointer, contexts []eventContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state, ok := r.sets[set]; ok {
		state.contexts = contexts
		state.delivered = true
	}
}

// lastContexts returns the context records of the most recent event:
// INVALID_ARGUMENT for a set that is not live, NOT_FOUND before the first
// event.
func (r *eventSetRegistry) lastContexts(set unsafe.Pointer) ([]eventContext, nvml.Return) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.sets[set]
	if !ok {
		return nil, nvml.ERROR_INVALID_ARGUMENT
	}
	if !state.delivered {
		return nil, nvml.ERROR_NOT_FOUND
	}
	return state.contexts, nvml.SUCCESS
}

// contextAt is lastContexts narrowed to one record; an index past the end is
// INVALID_ARGUMENT.
func (r *eventSetRegistry) contextAt(set unsafe.Pointer, index uint32) (eventContext, nvml.Return) {
	contexts, ret := r.lastContexts(set)
	if ret != nvml.SUCCESS {
		return eventContext{}, ret
	}
	if uint64(index) >= uint64(len(contexts)) {
		return eventContext{}, nvml.ERROR_INVALID_ARGUMENT
	}
	return contexts[index], nvml.SUCCESS
}
