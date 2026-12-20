// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package projection

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
	mokkaclient "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/typed/api/v1alpha1"
)

type kwokRelease struct {
	racks mokkaclient.SGPURackInterface
	nodes coreclient.NodeInterface
}

// EnableKWOKRelease holds KWOK slots until their discovery publisher has
// relinquished its fields. CPU bindings and clusters without KWOK use ordinary cleanup.
func (c *Controller) EnableKWOKRelease(racks mokkaclient.SGPURackInterface, nodes coreclient.NodeInterface) {
	c.kwok = &kwokRelease{racks: racks, nodes: nodes}
}

func (k *kwokRelease) node(ctx context.Context, name string) (*corev1.Node, error) {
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
	if err := c.checkPublishedRelease(ctx, rack, needed); err != nil {
		return c.failCleanup(outcome, err, true)
	}
	for _, key := range metadata.DiscoveryLabelKeys() {
		if ManagerOwnsLabel(node, metadata.KWOKFieldManager, key) {
			outcome.State, outcome.Reason, outcome.Message = StatePending, "KWOKDiscoveryCleanupPending", "waiting for the KWOK data plane to withdraw discovery labels"
			c.recordCleanupFailure(outcome, true)
			return outcome, fmt.Errorf("waiting for KWOK Node %q to release label %s", node.Name, key)
		}
	}
	return c.completeCleanup(needed, outcome, ReasonCleaned, true), nil
}

func (c *Controller) finishAbsentNode(ctx context.Context, rack *api.SGPURack, needed release.Cleanup, outcome Outcome) (Outcome, error) {
	if c.kwok != nil && rack != nil && rack.Spec.NodeType == api.NodeTypeKWOK && c.WaitForKWOKCleanup != nil {
		if err := c.checkPublishedRelease(ctx, rack, needed); err != nil {
			return outcome, err
		}
	}
	return c.completeCleanup(needed, outcome, ReasonExactNodeAbsent, rack != nil), nil
}

func (k *kwokRelease) publishRelease(ctx context.Context, rack *api.SGPURack, needed release.Cleanup) error {
	uid, generation := needed.Binding.Node.UID, needed.AssignmentGeneration+1
	if rack.Status.Releasing(&api.SGPUNodeReference{UID: uid, AssignmentGeneration: needed.AssignmentGeneration}) {
		return nil
	}
	// Update from the live resourceVersion. A conflicting status or binding
	// change retries the entire cleanup against the current assignment.
	latest, err := k.racks.Get(ctx, rack.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !needed.MatchesRack(latest) {
		return nil
	}
	markers := &latest.Status.UnpublishedReleases
	if p := latest.Status.Published; p != nil {
		markers = &p.ReleasingNodes
		p.Generation++
	}
	if (*markers)[uid] == generation {
		return nil
	}
	if *markers == nil {
		*markers = make(map[types.UID]int64)
	}
	(*markers)[uid] = generation
	_, err = k.racks.UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	return err
}

func (c *Controller) checkPublishedRelease(ctx context.Context, rack *api.SGPURack, needed release.Cleanup) error {
	if err := c.kwok.publishRelease(ctx, rack, needed); err != nil {
		return err
	}
	if c.WaitForKWOKCleanup != nil {
		return c.WaitForKWOKCleanup(ctx, rack, needed)
	}
	return nil
}
