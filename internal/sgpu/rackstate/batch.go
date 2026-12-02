// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate

import (
	"encoding/json"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
)

// BatchGetRequest asks one control plane replica for the states of several
// racks.
type BatchGetRequest struct {
	Racks []RackRequest `json:"racks"`
}

// RackRequest names an exact rack and the lowest published generation the
// reader accepts for it, usually the generation it last saw on the rack.
type RackRequest struct {
	Name                   string    `json:"name"`
	UID                    types.UID `json:"uid"`
	MinPublishedGeneration int64     `json:"minPublishedGeneration,omitzero"`
}

// BatchGetResponse holds one entry per requested rack, in request order.
type BatchGetResponse struct {
	APIVersion string       `json:"apiVersion"`
	Racks      []BatchEntry `json:"racks"`
}

// Status says why a batch entry holds no state.
type Status string

const (
	// StatusNotReady means the replica's caches lag what the rack's state
	// needs. The reader retries, at this replica or at another one.
	StatusNotReady Status = "NotReady"
	// StatusNotFound means the replica caches no rack under the requested
	// name and UID. A replica may not have seen a new rack yet, so the reader
	// retries until its own watch shows the rack gone.
	StatusNotFound Status = "NotFound"
)

// RackKey names an exact rack.
type RackKey struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// BatchEntry is one rack's answer: its state, or a status for the rack it
// names. A state encodes as the state's own document, and a status as
// {"rack": {"name", "uid"}, "status"}.
type BatchEntry struct {
	// State is the rack's state. It is nil when Status is set.
	State *RackState
	// Rack names the requested rack when Status is set.
	Rack RackKey
	// Status says why the replica serves no state for the rack.
	Status Status
}

// unservedEntry is a BatchEntry's JSON form when it holds a status.
type unservedEntry struct {
	Rack   RackKey `json:"rack"`
	Status Status  `json:"status"`
}

// MarshalJSON encodes the entry's state, or the rack it names and its status.
func (e BatchEntry) MarshalJSON() ([]byte, error) {
	if e.Status != "" {
		encoded, err := json.Marshal(unservedEntry{Rack: e.Rack, Status: e.Status})
		if err != nil {
			return nil, fmt.Errorf("encode the %s entry of rack %q: %w", e.Status, e.Rack.Name, err)
		}
		return encoded, nil
	}
	if e.State == nil {
		return nil, errors.New("a batch entry has neither a state nor a status")
	}

	encoded, err := json.Marshal(e.State)
	if err != nil {
		return nil, fmt.Errorf("encode the state of rack %q: %w", e.State.Rack.Name, err)
	}
	return encoded, nil
}

// UnmarshalJSON decodes an entry with a status, or else the rack's state.
func (e *BatchEntry) UnmarshalJSON(data []byte) error {
	var unserved unservedEntry
	if err := json.Unmarshal(data, &unserved); err != nil {
		return fmt.Errorf("decode a batch entry: %w", err)
	}
	if unserved.Status != "" {
		*e = BatchEntry{Rack: unserved.Rack, Status: unserved.Status}
		return nil
	}

	var state RackState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode the state of rack %q: %w", unserved.Rack.Name, err)
	}
	*e = BatchEntry{State: &state}
	return nil
}
