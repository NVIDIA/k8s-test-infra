// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"unsafe"
)

// NVMLEventType names an NVML event type: the nvml.h nvmlEventType* constant
// without its prefix, in snake case.
type NVMLEventType string

// NVMLEventTypeXidCriticalError is nvmlEventTypeXidCriticalError, the only
// type a configured event can have so far.
const NVMLEventTypeXidCriticalError NVMLEventType = "xid_critical_error"

// NVMLEventConfig is one NVML event a device raises. It is delivered to the
// next nvmlEventSetWait once per process, keyed by ID, so a test fires the same
// event again by listing it under a new ID.
//
// The fields mirror nvmlEventData_t. An instance id left unset is reported as
// NVML's 0xFFFFFFFF, which names the whole GPU; set both to scope the event to
// one MIG device.
type NVMLEventConfig struct {
	// ID identifies the event within the device's list.
	ID string `json:"id"`

	// Type is the event type, nvmlEventData_t.eventType.
	Type NVMLEventType `json:"type"`

	// Data is nvmlEventData_t.eventData: the Xid code for an Xid event.
	Data uint64 `json:"data,omitzero"`

	// GPUInstanceID is nvmlEventData_t.gpuInstanceId.
	GPUInstanceID *uint32 `json:"gpu_instance_id,omitempty"`

	// ComputeInstanceID is nvmlEventData_t.computeInstanceId.
	ComputeInstanceID *uint32 `json:"compute_instance_id,omitempty"`
}

func (e NVMLEventConfig) validate() error {
	if e.ID == "" {
		return errors.New("id is required")
	}
	switch e.Type {
	case "":
		return errors.New("type is required")
	case NVMLEventTypeXidCriticalError:
		if e.Data == 0 {
			return errors.New("xid_critical_error needs data, the Xid code")
		}
		// nvmlEventSetWait_v3 reports the Xid in 32 bits and _v2 in 64, so a
		// wider code would reach the two waits as different Xids.
		if e.Data > math.MaxUint32 {
			return fmt.Errorf("xid_critical_error data %d does not fit in 32 bits", e.Data)
		}
	default:
		return fmt.Errorf("unsupported type %q (supported: %s)", e.Type, NVMLEventTypeXidCriticalError)
	}
	return nil
}

// NVMLEventList is a device's configured events, in delivery order.
type NVMLEventList []NVMLEventConfig

// UnmarshalJSON decodes the list strictly, so a misspelled field fails the
// document instead of turning a MIG-scoped event into a whole-GPU one, and
// rejects a list whose ids could not each be delivered once.
func (l *NVMLEventList) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var events []NVMLEventConfig
	if err := dec.Decode(&events); err != nil {
		return fmt.Errorf("events: %w", err)
	}
	seen := make(map[string]bool, len(events))
	for i, event := range events {
		if err := event.validate(); err != nil {
			return fmt.Errorf("events[%d]: %w", i, err)
		}
		if seen[event.ID] {
			return fmt.Errorf("events[%d]: duplicate id %q", i, event.ID)
		}
		seen[event.ID] = true
	}
	*l = events
	return nil
}

// PendingEvent is an NVML event the engine has claimed for one
// nvmlEventSetWait: an Xid critical error, the only type the engine raises.
// A nil instance id is a whole-GPU event, which the bridge reports as NVML's
// 0xFFFFFFFF.
type PendingEvent struct {
	// Handle is the device's NVML handle.
	Handle unsafe.Pointer
	// Data is nvmlEventData_t.eventData, the Xid code.
	Data uint64
	// GPUInstanceID and ComputeInstanceID scope the event to a MIG device.
	GPUInstanceID     *uint32
	ComputeInstanceID *uint32
}

// eventLedger records the ids of the configured events a device has
// delivered. It lives as long as the device, which outlives nvmlShutdown, so
// an id is delivered once per process however often the list is rewritten.
type eventLedger struct {
	mu        sync.Mutex
	delivered map[string]struct{}
}

// claim reports whether id is undelivered, and records it as delivered.
func (l *eventLedger) claim(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, done := l.delivered[id]; done {
		return false
	}
	if l.delivered == nil {
		l.delivered = map[string]struct{}{}
	}
	l.delivered[id] = struct{}{}
	return true
}

// claimPendingEvent claims the device's next undelivered event: the Xid its
// tripped failure injector raised, then each configured event in list order.
// Unlike the injector's Xid, a configured event needs no guarded call first,
// so a client that only waits on events still receives it. The engine fills
// in the handle.
func (d *ConfigurableDevice) claimPendingEvent() (PendingEvent, bool) {
	if fi := d.failureInjector(); fi != nil {
		if xid, ok := fi.ClaimXid(); ok {
			return PendingEvent{Data: xid}, true
		}
	}
	for _, event := range d.cfg().Events {
		if d.deliveredEvents.claim(event.ID) {
			return PendingEvent{
				Data:              event.Data,
				GPUInstanceID:     event.GPUInstanceID,
				ComputeInstanceID: event.ComputeInstanceID,
			}, true
		}
	}
	return PendingEvent{}, false
}
