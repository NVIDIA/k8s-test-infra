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

// ObjectReference identifies an exact rack instance.
type ObjectReference struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// Assignment is the versioned Node annotation that publishes one exact rack
// binding or, when Assigned is false, the tombstone a released Node keeps,
// which EncodeTombstone writes. The fields and their order are MEP0001's.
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
}

// Describes reports whether the assignment publishes the binding in slot of
// rack at the binding's assignment generation. It ignores the minimum rack
// published generation, which records only when the assignment was published,
// so later rack publications leave a matching annotation as it is.
func (a Assignment) Describes(rack *mokkav1alpha1.SGPURack, slot *mokkav1alpha1.SGPURackNode) bool {
	if a.Version != AssignmentVersion || !a.Assigned || rack == nil || slot == nil || slot.NodeRef == nil {
		return false
	}
	return a.Generation >= 1 && a.Generation == slot.NodeRef.AssignmentGeneration && a.names(rack, slot)
}

// names reports whether the assignment names the binding in slot of rack, at
// any generation.
func (a Assignment) names(rack *mokkav1alpha1.SGPURack, slot *mokkav1alpha1.SGPURackNode) bool {
	return a.NodeUID == slot.NodeRef.UID && a.Rack == (ObjectReference{Name: rack.Name, UID: rack.UID}) &&
		a.RackGroup == rack.Spec.Identity.RackGroup && a.RackIndex == rack.Spec.Identity.RackIndex &&
		a.NodeIndex == slot.Index
}

// Tombstone reports whether the assignment is the unassigned annotation of a
// released Node. An annotation written before the assigned field existed names
// a rack, so it still reads as an assignment.
func (a Assignment) Tombstone() bool {
	return !a.Assigned && a.Rack == (ObjectReference{})
}

// Released reports whether this tombstone fences the specified binding.
func (a Assignment) Released(uid types.UID, bindingGeneration int64) bool {
	return a.Tombstone() && a.NodeUID == uid && a.Generation == bindingGeneration+1
}

// tombstone names only the Node UID and its latest assignment generation.
type tombstone struct {
	Version    int       `json:"v"`
	NodeUID    types.UID `json:"nodeUID"`
	Generation int64     `json:"assignmentGeneration"`
	Assigned   bool      `json:"assigned"`
}

// EncodeAssignment serializes the compact annotation that publishes the binding
// in slot at its assignment generation, without whitespace.
// minRackPublishedGeneration is the rack published generation that covers the
// binding.
func EncodeAssignment(
	rack *mokkav1alpha1.SGPURack,
	slot *mokkav1alpha1.SGPURackNode,
	minRackPublishedGeneration int64,
) (string, error) {
	if rack == nil || rack.Name == "" || rack.UID == "" || slot == nil || slot.NodeRef == nil || slot.NodeRef.UID == "" {
		return "", errors.New("assignment requires exact rack, logical Node, and Kubernetes Node identities")
	}
	if slot.NodeRef.AssignmentGeneration < 1 || minRackPublishedGeneration < 1 {
		return "", errors.New("assignment requires an assignment generation and a minimum rack published generation of at least 1")
	}
	encoded, err := json.Marshal(Assignment{
		Version:                    AssignmentVersion,
		NodeUID:                    slot.NodeRef.UID,
		Generation:                 slot.NodeRef.AssignmentGeneration,
		Assigned:                   true,
		Rack:                       ObjectReference{Name: rack.Name, UID: rack.UID},
		RackGroup:                  rack.Spec.Identity.RackGroup,
		RackIndex:                  rack.Spec.Identity.RackIndex,
		NodeIndex:                  slot.Index,
		MinRackPublishedGeneration: minRackPublishedGeneration,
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
