// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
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
	var pending []api.SGPURackNode
	for _, slot := range rack.Spec.Nodes {
		if rack.Status.Releasing(slot.NodeRef) {
			pending = append(pending, slot)
		}
	}
	if len(pending) == 0 {
		return nil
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
	if a.slices != nil {
		a.slices.mu.Lock()
		defer a.slices.mu.Unlock()
	}
	nodes := a.core.Nodes()
	node, err := nodes.Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && node.UID != ref.UID) {
		return a.withdrawAbsentPools(ctx, ref, apierrors.IsNotFound(err))
	}
	if err != nil {
		return err
	}
	if !matchesRelease(node, ref, revision) {
		return fmt.Errorf("node %s does not carry release revision %d", ref.Name, revision)
	}
	publisher := nodeResourcePublisher{nodes: nodes, recorder: a.recorder, dra: a.dra, slices: a.slices}
	_, _, err = publisher.publishResources(ctx, node, nil)
	return err
}

func matchesRelease(node *corev1.Node, ref *api.SGPUNodeReference, revision int64) bool {
	tombstone, err := assignment.DecodeAssignment(node.Annotations[metadata.AssignmentAnnotation])
	return err == nil && tombstone.Tombstone() && tombstone.NodeUID == ref.UID && tombstone.Generation == revision && node.Labels[metadata.AssignedLabel] != "true"
}

func (a *rackAllocator) withdrawAbsentPools(ctx context.Context, ref *api.SGPUNodeReference, missing bool) error {
	if a.slices == nil {
		return nil
	}
	if missing {
		if err := a.slices.withdrawReports(ctx, ref.Name); err != nil {
			return err
		}
	}
	return a.slices.remove(ctx, ref.Name, ref.UID)
}
