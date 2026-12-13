// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package projection

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
)

type kwokCleanup struct {
	nodes    coreclient.NodeInterface
	checking map[bindingKey]release.Reason
}

// EnableKWOKLabelCleanup holds KWOK slots until their discovery publisher has
// removed the publication marker. CPU bindings and clusters without KWOK use ordinary cleanup.
func (c *Controller) EnableKWOKLabelCleanup(nodes coreclient.NodeInterface) {
	c.kwok = &kwokCleanup{nodes: nodes, checking: make(map[bindingKey]release.Reason)}
}

// Register before the live read. If the informer sees the last label disappear
// between that read and recording a pending outcome, it can already queue the
// exact cleanup. The work queue serializes that follow-up with this attempt.
func (c *Controller) trackCleanup(needed release.Cleanup) func() {
	key := bindingKeyForCleanup(needed)
	c.mu.Lock()
	c.kwok.checking[key] = needed.Reason
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.kwok.checking, key)
		c.mu.Unlock()
	}
}

func (k *kwokCleanup) node(ctx context.Context, name string) (*corev1.Node, error) {
	return k.nodes.Get(ctx, name, metav1.GetOptions{})
}

func (c *Controller) finishNodeCleanup(ctx context.Context, rack *api.SGPURack, node *corev1.Node, needed release.Cleanup, outcome Outcome) (Outcome, error) {
	if c.kwok == nil || rack == nil || rack.Spec.NodeType != api.NodeTypeKWOK {
		return c.completeCleanup(needed, outcome, ReasonCleaned, rack != nil), nil
	}
	a, err := assignment.DecodeAssignment(node.Annotations[metadata.AssignmentAnnotation])
	if err != nil || !a.Released(needed.Binding.Node.UID, needed.AssignmentGeneration) {
		return c.completeCleanup(needed, outcome, ReasonCleaned, true), nil
	}
	if node.Labels[metadata.PublishedLabel] == "true" {
		outcome.ReleaseReason = needed.Reason
		outcome.Message = "waiting for the KWOK data plane to withdraw its Node resources"
		return c.pending(outcome, "KWOKDiscoveryCleanupPending"), nil
	}
	return c.finishKWOKCleanup(ctx, rack, needed, outcome, ReasonCleaned)
}

func (c *Controller) finishAbsentNode(ctx context.Context, rack *api.SGPURack, needed release.Cleanup, outcome Outcome) (Outcome, error) {
	if c.kwok == nil || rack == nil || rack.Spec.NodeType != api.NodeTypeKWOK {
		return c.completeCleanup(needed, outcome, ReasonExactNodeAbsent, rack != nil), nil
	}
	return c.finishKWOKCleanup(ctx, rack, needed, outcome, ReasonExactNodeAbsent)
}

// ReasonKWOKAllocationCleanupPending indicates that the rack allocation has not acknowledged this release yet.
const ReasonKWOKAllocationCleanupPending = "KWOKAllocationCleanupPending"

func (c *Controller) finishKWOKCleanup(ctx context.Context, rack *api.SGPURack, needed release.Cleanup, outcome Outcome, reason string) (Outcome, error) {
	if c.WaitForKWOKCleanup != nil {
		err := c.WaitForKWOKCleanup(ctx, rack, needed)
		if errors.Is(err, release.ErrCleanupPending) {
			outcome.ReleaseReason = needed.Reason
			outcome.Message = err.Error()
			return c.pending(outcome, ReasonKWOKAllocationCleanupPending), nil
		}
		if err != nil {
			return c.failCleanup(outcome, err, true)
		}
	}
	return c.completeCleanup(needed, outcome, reason, true), nil
}
