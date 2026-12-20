// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package metadata defines the Kubernetes metadata surface owned by Mokka.
package metadata

import "slices"

//nolint:revive // These keys are the cohesive public projection metadata contract.
const (
	// AssignedLabel marks a Kubernetes Node with an active exact logical rack Node assignment.
	AssignedLabel        = "mokka.nvidia.com/sgpu-assigned"
	CliqueLabel          = "nvidia.com/gpu.clique"
	AssignmentAnnotation = "mokka.nvidia.com/sgpu-assignment"
	// AssignmentRecordedLabel marks a Kubernetes Node that carries
	// AssignmentAnnotation: an assignment, or the tombstone a release leaves.
	// A watch can't select by annotation, so every control plane replica
	// watches this label to keep a bound Node that loses
	// mokka.nvidia.com/sgpu-node=true until its release ends.
	AssignmentRecordedLabel = "mokka.nvidia.com/sgpu-assignment-recorded"
)

// ProjectionLabelKeys returns the labels Mokka writes for rack bindings, which
// therefore cannot safely drive placement.
func ProjectionLabelKeys() []string {
	return []string{AssignedLabel, CliqueLabel, AssignmentRecordedLabel}
}

// LabelsEqualIgnoringProjection reports whether two Node label sets match
// apart from the projection labels. Mokka writes those from rack bindings, so
// a change confined to them cannot alter placement.
func LabelsEqualIgnoringProjection(a, b map[string]string) bool {
	projection := ProjectionLabelKeys()
	for key, value := range a {
		if slices.Contains(projection, key) {
			continue
		}
		if other, exists := b[key]; !exists || other != value {
			return false
		}
	}
	for key := range b {
		if slices.Contains(projection, key) {
			continue
		}
		if _, exists := a[key]; !exists {
			return false
		}
	}
	return true
}
