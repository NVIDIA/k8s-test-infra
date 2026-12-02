// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
)

// Release uses only the durable binding and revision. A deleted Node or a
// retiring inventory can make an otherwise correct rack hardware read fail.
func (a *rackAllocator) releaseSlots(ctx context.Context, rack *api.SGPURack) error {
	pending, err := a.pendingReleases(ctx, rack)
	if err != nil || len(pending) == 0 {
		return err
	}
	record, create, err := a.allocationRecord(ctx, rack)
	if err != nil {
		return err
	}
	pending = slices.DeleteFunc(pending, func(slot api.SGPURackNode) bool {
		ref := slot.NodeRef
		return record.SlotReleased(slot.Index, ref.UID, ref.AssignmentGeneration+1)
	})
	if len(pending) == 0 {
		return nil
	}
	current, err := a.stillOwnsRack(ctx, rack)
	if err != nil || !current {
		return err
	}
	record, err = a.dropAllocations(ctx, record, create, pending)
	if err != nil {
		return err
	}
	return a.acknowledgeReleases(ctx, record, pending)
}

func (a *rackAllocator) acknowledgeReleases(ctx context.Context, record *api.SGPURackAllocation, pending []api.SGPURackNode) error {
	var cleanupErr error
	changed := false
	for _, slot := range pending {
		ref := slot.NodeRef
		revision := ref.AssignmentGeneration + 1
		if err := a.withdrawNode(ctx, ref, revision); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
			continue
		}
		record.MarkSlotReleased(slot.Index, ref.UID, revision)
		changed = true
	}
	if changed {
		_, err := a.records.Update(ctx, record, metav1.UpdateOptions{})
		return errors.Join(cleanupErr, err)
	}
	return cleanupErr
}

func (a *rackAllocator) stillOwnsRack(ctx context.Context, rack *api.SGPURack) (bool, error) {
	live, err := a.rackAPI.Get(ctx, rack.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return live.UID == rack.UID && live.Generation == rack.Generation &&
		live.Labels[inventory.KWOKShardLabel] == rack.Labels[inventory.KWOKShardLabel], nil
}

func (a *rackAllocator) pendingReleases(ctx context.Context, rack *api.SGPURack) ([]api.SGPURackNode, error) {
	var pending []api.SGPURackNode
	for _, slot := range rack.Spec.Nodes {
		ref := slot.NodeRef
		if ref == nil {
			continue
		}
		ready, err := a.canReleaseNode(ctx, ref)
		if err != nil {
			return nil, err
		}
		if !ready {
			continue
		}
		pending = append(pending, slot)
	}
	return pending, nil
}

// Confirm a cached tombstone or missing Node before dropping its allocations.
func (a *rackAllocator) canReleaseNode(ctx context.Context, ref *api.SGPUNodeReference) (bool, error) {
	obj, exists, err := a.nodes.GetByKey(ref.Name)
	if err != nil {
		return false, err
	}
	if exists {
		node := obj.(*nodeObservation)
		if node.UID == ref.UID && (node.assigned || !releasedAssignment(node.assignment, ref)) {
			return false, nil
		}
	}
	node, err := a.core.Nodes().Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return node.UID != ref.UID || (node.Labels[metadata.AssignedLabel] != "true" &&
		releasedAssignment(node.Annotations[metadata.AssignmentAnnotation], ref)), nil
}

func releasedAssignment(raw string, ref *api.SGPUNodeReference) bool {
	a, err := assignment.DecodeAssignment(raw)
	return err == nil && a.Tombstone() && a.NodeUID == ref.UID && a.Generation == ref.AssignmentGeneration+1
}

func (a *rackAllocator) dropAllocations(ctx context.Context, record *api.SGPURackAllocation, create bool, pending []api.SGPURackNode) (*api.SGPURackAllocation, error) {
	if create {
		return a.records.Create(ctx, record, metav1.CreateOptions{})
	}
	names := make(map[string]bool, len(pending))
	for _, slot := range pending {
		names[slot.NodeRef.Name] = true
	}
	before := len(record.Nodes)
	record.Nodes = slices.DeleteFunc(record.Nodes, func(n api.NodeAllocation) bool { return names[n.Name] })
	if before == len(record.Nodes) {
		return record, nil
	}
	return a.records.Update(ctx, record, metav1.UpdateOptions{})
}

func (a *rackAllocator) withdrawNode(ctx context.Context, ref *api.SGPUNodeReference, revision int64) error {
	nodes := a.core.Nodes()
	node, err := nodes.Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if node.UID != ref.UID {
		return nil
	}
	tombstone, err := assignment.DecodeAssignment(node.Annotations[metadata.AssignmentAnnotation])
	if err != nil || !tombstone.Tombstone() || tombstone.NodeUID != ref.UID || tombstone.Generation != revision || node.Labels[metadata.AssignedLabel] == "true" {
		return fmt.Errorf("node %s does not carry release revision %d", ref.Name, revision)
	}
	publisher := nodeResourcePublisher{nodes: nodes, recorder: a.recorder}
	return publisher.publishResources(ctx, node, nil)
}
