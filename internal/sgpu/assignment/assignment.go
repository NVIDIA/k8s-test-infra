// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package assignment owns the versioned Node assignment annotation value.
package assignment

import (
	"encoding/json"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// AssignmentVersion is the current assignment annotation schema version.
const AssignmentVersion = 1

// ObjectReference identifies an exact inventory or rack instance.
type ObjectReference struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// ProfileReference identifies the rendered profile revision.
type ProfileReference struct {
	Name     string    `json:"name"`
	UID      types.UID `json:"uid"`
	Revision string    `json:"revision"`
}

// Assignment is the versioned Node annotation derived from one exact logical
// rack Node or, when Assigned is false, the tombstone a released Node keeps,
// which EncodeTombstone writes. The field order is part of the format: the
// projection controller compares annotations byte for byte.
type Assignment struct {
	Version int       `json:"v"`
	NodeUID types.UID `json:"nodeUID"`

	// Generation is the Node UID's assignment generation. It grows each time
	// the Node is bound, moved, or released.
	Generation int64 `json:"assignmentGeneration,omitempty"`

	Assigned  bool            `json:"assigned"`
	Rack      ObjectReference `json:"rack"`
	RackGroup string          `json:"rackGroup"`
	RackIndex int32           `json:"rackIndex"`
	NodeIndex int32           `json:"nodeIndex"`

	// MinRackPublishedGeneration is the lowest rack published generation a
	// replica may serve with this assignment.
	MinRackPublishedGeneration int64 `json:"minRackPublishedGeneration,omitempty"`

	// Inventory and Profile are optional: MEP0001's annotation names neither.
	Inventory ObjectReference  `json:"inventory,omitzero"`
	Profile   ProfileReference `json:"profile,omitzero"`
}

// tombstone names only the Node UID and its latest assignment generation.
type tombstone struct {
	Version    int       `json:"v"`
	NodeUID    types.UID `json:"nodeUID"`
	Generation int64     `json:"assignmentGeneration"`
	Assigned   bool      `json:"assigned"`
}

// EncodeAssignment serializes the compact annotation without whitespace. It
// carries no assignment generation or minimum rack published generation.
func EncodeAssignment(rack *mokkav1alpha1.SGPURack, slot *mokkav1alpha1.SGPURackNode) (string, error) {
	if rack == nil || rack.Name == "" || rack.UID == "" || slot == nil || slot.NodeRef == nil || slot.NodeRef.UID == "" {
		return "", errors.New("assignment requires exact rack, logical Node, and Kubernetes Node identities")
	}
	encoded, err := json.Marshal(Assignment{
		Version:   AssignmentVersion,
		NodeUID:   slot.NodeRef.UID,
		Assigned:  true,
		Rack:      ObjectReference{Name: rack.Name, UID: rack.UID},
		RackGroup: rack.Spec.Identity.RackGroup,
		RackIndex: rack.Spec.Identity.RackIndex,
		NodeIndex: slot.Index,
		Inventory: ObjectReference{Name: rack.Spec.InventoryRef.Name, UID: rack.Spec.InventoryRef.UID},
		Profile:   ProfileReference{Name: rack.Spec.ProfileRef.Name, UID: rack.Spec.ProfileRef.UID, Revision: rack.Spec.ProfileRef.Revision},
	})
	if err != nil {
		return "", fmt.Errorf("encode Node assignment: %w", err)
	}
	return string(encoded), nil
}

// EncodeTombstone serializes the unassigned annotation a released Node keeps
// with its latest assignment generation.
func EncodeTombstone(nodeUID types.UID, generation int64) (string, error) {
	if nodeUID == "" || generation < 1 {
		return "", errors.New("tombstone requires an exact Node UID and an assignment generation of at least 1")
	}
	encoded, err := json.Marshal(tombstone{Version: AssignmentVersion, NodeUID: nodeUID, Generation: generation})
	if err != nil {
		return "", fmt.Errorf("encode Node assignment tombstone: %w", err)
	}
	return string(encoded), nil
}

// DecodeAssignment validates the complete compact Node assignment document.
func DecodeAssignment(value string) (Assignment, error) {
	var assignment Assignment
	if err := json.Unmarshal([]byte(value), &assignment); err != nil {
		return Assignment{}, fmt.Errorf("decode Node assignment: %w", err)
	}
	if assignment.Version != AssignmentVersion {
		return Assignment{}, fmt.Errorf("unsupported Node assignment version %d", assignment.Version)
	}
	return assignment, nil
}
