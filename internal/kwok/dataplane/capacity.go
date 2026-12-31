// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"encoding/json"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	applycore "k8s.io/client-go/applyconfigurations/core/v1"
)

const gpuResource = "nvidia.com/gpu"

// A status apply replaces the complete set of fields this publisher owns.
// Keep both totals independent because the source can supply just one.
type nodePublication struct {
	labels                map[string]string
	capacity, allocatable string
}

func (a nodePublication) equal(b nodePublication) bool {
	return a.capacity == b.capacity && a.allocatable == b.allocatable && maps.Equal(a.labels, b.labels)
}

func gpuTotal(resources corev1.ResourceList) string {
	q, ok := resources[gpuResource]
	if !ok {
		return ""
	}
	return q.String()
}

// Read both metadata and status ownership once per manager. A Node source
// may write these fields on creation or through the status subresource.
func publications(node *corev1.Node) (owned, external nodePublication) {
	owned.labels = make(map[string]string)
	external.labels = make(map[string]string)
	for _, entry := range node.ManagedFields {
		if entry.FieldsV1 == nil {
			continue
		}
		dest := &external
		if entry.Manager == FieldManager && entry.Subresource == "status" && entry.Operation == metav1.ManagedFieldsOperationApply {
			dest = &owned
		}
		dest.readFields(node, entry.FieldsV1)
	}
	return owned, external
}

func (a *nodePublication) readFields(node *corev1.Node, raw *metav1.FieldsV1) {
	var fields struct {
		Metadata struct {
			Labels map[string]json.RawMessage `json:"f:labels"`
		} `json:"f:metadata"`
		Status struct {
			Capacity    map[string]json.RawMessage `json:"f:capacity"`
			Allocatable map[string]json.RawMessage `json:"f:allocatable"`
		} `json:"f:status"`
	}
	if err := json.Unmarshal(raw.GetRawBytes(), &fields); err != nil {
		return // The API server supplies structured FieldsV1 entries.
	}
	for path := range fields.Metadata.Labels {
		if key, ok := strings.CutPrefix(path, "f:"); ok {
			a.labels[key] = node.Labels[key]
		}
	}
	if _, ok := fields.Status.Capacity["f:"+gpuResource]; ok {
		a.capacity = gpuTotal(node.Status.Capacity)
	}
	if _, ok := fields.Status.Allocatable["f:"+gpuResource]; ok {
		a.allocatable = gpuTotal(node.Status.Allocatable)
	}
}

// The boolean indicates that we depend on another writer for this total.
func desiredTotal(current, owned, external, desired string) (string, bool) {
	if current == "" || owned != "" && external == "" {
		return desired, false
	}
	return owned, true
}

func (p *nodeResourcePublisher) setTotals(node *corev1.Node, next *nodePublication, owned, external nodePublication, desired string) bool {
	if desired == "" {
		return false
	}
	capacity := gpuTotal(node.Status.Capacity)
	allocatable := gpuTotal(node.Status.Allocatable)
	var sourceCapacity, sourceAllocatable bool
	next.capacity, sourceCapacity = desiredTotal(capacity, owned.capacity, external.capacity, desired)
	next.allocatable, sourceAllocatable = desiredTotal(allocatable, owned.allocatable, external.allocatable, desired)
	if (sourceCapacity && capacity != desired) || (sourceAllocatable && allocatable != desired) {
		// Keep both totals intact. Updating only one can make allocatable exceed capacity.
		next.capacity, next.allocatable = owned.capacity, owned.allocatable
		p.recorder.Eventf(node, corev1.EventTypeWarning, "GPUCapacityConflict",
			"Keeping existing GPU capacity %q and allocatable %q. The rack specifies %s", capacity, allocatable, desired)
	}
	// Matching source values can disappear without a rack event.
	return sourceCapacity || sourceAllocatable
}

func (a nodePublication) applyConfig(node *corev1.Node) *applycore.NodeApplyConfiguration {
	cfg := applycore.Node(node.Name).WithUID(node.UID).WithResourceVersion(node.ResourceVersion).WithLabels(a.labels)
	return cfg.WithStatus(applycore.NodeStatus().
		WithCapacity(gpuResources(a.capacity)).
		WithAllocatable(gpuResources(a.allocatable)))
}

// Keep the map itself in the apply even when dropping our GPU key. Omitting
// the map can prune CPU, memory and Pod limits that have no field manager.
func gpuResources(total string) corev1.ResourceList {
	if total == "" {
		return corev1.ResourceList{}
	}
	return corev1.ResourceList{gpuResource: resource.MustParse(total)}
}
