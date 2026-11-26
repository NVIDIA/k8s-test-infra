// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	applycore "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

// A queued slot remains identifiable across rack moves and Node replacement.
type labelTarget struct {
	name  string
	rack  state.RackKey
	index int32
	uid   types.UID
}

type nodeResourcePublisher struct {
	slices   *nodeSlices
	dra      bool
	nodes    coreclient.NodeInterface
	views    *rackViews
	recorder record.EventRecorder
	racks    cache.SharedIndexInformer
	queue    workqueue.TypedRateLimitingInterface[labelTarget]
}

func newNodeResourcePublisher(kube kubernetes.Interface, racks cache.SharedIndexInformer) *nodeResourcePublisher {
	return &nodeResourcePublisher{
		nodes: kube.CoreV1().Nodes(), racks: racks,
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[labelTarget]()),
	}
}

func isKWOK(node metav1.ObjectMeta) bool {
	_, annotated := node.Annotations[allocate.KWOKNodeAnnotation]
	return annotated || node.Labels[allocate.NodeTypeLabel] == string(mokkav1.NodeTypeKWOK)
}

func (p *nodeResourcePublisher) run(ctx context.Context) error {
	defer p.queue.ShutDown()
	if !cache.WaitForCacheSync(ctx.Done(), p.racks.HasSynced) {
		return nil
	}
	stop := context.AfterFunc(ctx, p.queue.ShutDown)
	defer stop()
	for p.processNext(ctx) {
	}
	return nil
}

func (p *nodeResourcePublisher) processNext(ctx context.Context) bool {
	target, shutdown := p.queue.Get()
	if shutdown {
		return false
	}
	defer p.queue.Done(target)
	if err := p.reconcile(ctx, target); err != nil {
		fields := []zap.Field{zap.String("rack", target.rack.Name), zap.String("nodeUID", string(target.uid)), zap.Error(err)}
		if errors.Is(err, errWaitingForAssignment) {
			zap.L().Debug("Waiting for the KWOK Node assignment", fields...)
		} else {
			zap.L().Warn("Reconcile KWOK discovery labels", fields...)
		}
		p.queue.AddRateLimited(target)
	} else {
		p.queue.Forget(target)
	}
	return true
}

var errWaitingForAssignment = errors.New("the live assignment and rack slot do not yet match")

func (p *nodeResourcePublisher) reconcile(ctx context.Context, target labelTarget) error {
	if p.slices != nil {
		p.slices.mu.Lock()
		defer p.slices.mu.Unlock()
	}
	if target.name != "" {
		resolved, ok := p.views.namedTarget(target.name)
		if !ok {
			return nil
		}
		target = resolved
	}
	obj, exists, err := p.racks.GetStore().GetByKey(target.rack.Name)
	if err != nil || !exists {
		return err
	}
	rack := obj.(*mokkav1.SGPURack)
	slot := rack.Spec.NodeByIndex(target.index)
	if rack.UID != target.rack.UID || slot == nil || slot.NodeRef == nil || slot.NodeRef.UID != target.uid {
		return nil
	}
	return p.reconcileSlot(ctx, target, rack, slot.NodeRef)
}

// An exact read can reveal a deleted or replaced Node before the rack changes.
func (p *nodeResourcePublisher) getBoundNode(ctx context.Context, target labelTarget, name string) (*corev1.Node, error) {
	node, err := p.nodes.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && node.UID != target.uid) {
		p.views.nodeGone(target)
		return nil, nil
	}
	return node, err
}

func (p *nodeResourcePublisher) reconcileSlot(ctx context.Context, target labelTarget, rack *mokkav1.SGPURack, ref *mokkav1.SGPUNodeReference) error {
	// The rack allocator withdraws resources after it drops allocations.
	if rack.Status.Published.Releasing(ref) {
		return nil
	}
	node, err := p.getBoundNode(ctx, target, ref.Name)
	if err != nil || node == nil {
		return err
	}
	if node.DeletionTimestamp != nil {
		return nil
	}
	a, err := assignment.DecodeAssignment(node.Annotations[metadata.AssignmentAnnotation])
	if err != nil {
		return errWaitingForAssignment
	}
	return p.publishBinding(ctx, target, ref, node, a)
}

func (p *nodeResourcePublisher) publishBinding(ctx context.Context, target labelTarget, ref *mokkav1.SGPUNodeReference, node *corev1.Node, a assignment.Assignment) error {
	if !isKWOK(node.ObjectMeta) || node.Labels[metadata.AssignedLabel] != "true" {
		return errWaitingForAssignment
	}
	n, ok := p.views.node(target.uid)
	if !ok || rackKey(n.rack) != target.rack || n.Index != target.index || n.NodeRef.Name != node.Name ||
		n.NodeRef.AssignmentGeneration != ref.AssignmentGeneration || !matchesBinding(n, a) ||
		n.rack.Rack.PublishedGeneration < a.MinRackPublishedGeneration {
		return errWaitingForAssignment
	}
	p.views.confirmBinding(n)
	return p.publishHardware(ctx, node, n)
}

func (p *nodeResourcePublisher) publishHardware(ctx context.Context, node *corev1.Node, n nodeState) error {
	if p.dra && p.slices != nil {
		updated, err := p.markSlice(ctx, node, gpuSliceKey, sliceName(node.UID))
		if err != nil {
			return err
		}
		node = updated
	}
	if err := p.publishResources(ctx, node, metadata.DiscoveryLabels(len(n.GPUs), n.rack.Node.GPUs, n.rack.Software)); err != nil {
		return err
	}
	return p.publishPools(ctx, node, n)
}

func (p *nodeResourcePublisher) publishPools(ctx context.Context, node *corev1.Node, n nodeState) error {
	if p.slices == nil {
		return nil
	}
	if p.dra {
		if err := p.slices.publish(ctx, node, n); err != nil {
			return err
		}
	}
	if p.slices.domains != nil {
		return p.publishDomain(ctx, node, n)
	}
	return nil
}

func (p *nodeResourcePublisher) enqueueName(name string) { p.queue.Add(labelTarget{name: name}) }

func (p *nodeResourcePublisher) warnDRACapacity(node *corev1.Node) {
	if q := node.Status.Capacity[gpuResource]; q.Sign() > 0 {
		p.recorder.Eventf(node, corev1.EventTypeWarning, "GPUCapacityConflict", "Node advertises %s=%s in DRA mode. A GPU can be offered twice", gpuResource, q.String())
	}
}

func (p *nodeResourcePublisher) publishResources(ctx context.Context, node *corev1.Node, desired map[string]string) error {
	if !p.dra && node.Annotations[gpuSliceKey] != "" {
		return fmt.Errorf("node %s still has a DRA pool: release its rack slot in DRA mode before enabling device-plugin capacity", node.Name)
	}
	if desired == nil {
		updated, err := p.withdrawPools(ctx, node)
		if err != nil {
			return err
		}
		node = updated
	}
	capacity := desired[metadata.GPUCountLabel]
	if p.dra {
		capacity = ""
		if desired != nil {
			p.warnDRACapacity(node)
		}
	}
	updated, err := p.publishCapacity(ctx, node, capacity)
	if err != nil {
		return err
	}
	return p.publish(ctx, updated, desired)
}

func (p *nodeResourcePublisher) publish(ctx context.Context, node *corev1.Node, desired map[string]string) error {
	// SSA requires the complete set of fields we intend to retain in each apply.
	applied := make(map[string]string)
	changed := false
	for _, key := range metadata.DiscoveryLabelKeys() {
		owned := projection.ManagerOwnsLabel(node, FieldManager, key)
		actual := node.Labels[key]
		value, wanted := desired[key]
		keep := wanted && p.shouldApply(node, key, value, owned)
		if keep {
			applied[key] = value
		}
		if owned != keep || keep && actual != value {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	cfg := applycore.Node(node.Name).WithUID(node.UID).WithResourceVersion(node.ResourceVersion).WithLabels(applied)
	if _, err := p.nodes.Apply(ctx, cfg, metav1.ApplyOptions{FieldManager: FieldManager}); err != nil {
		return err
	}
	if desired == nil {
		zap.L().Info("Released KWOK discovery labels", zap.String("node", node.Name), zap.String("nodeUID", string(node.UID)))
	} else {
		zap.L().Info("Applied KWOK discovery labels", zap.String("node", node.Name), zap.Int("labelCount", len(applied)))
	}
	return nil
}

func (p *nodeResourcePublisher) shouldApply(node *corev1.Node, key, desired string, owned bool) bool {
	if len(validation.IsValidLabelValue(desired)) != 0 {
		p.recorder.Eventf(node, corev1.EventTypeWarning, "InvalidDiscoveryLabel", "Cannot publish %s=%q as a Node label", key, desired)
		return false
	}
	actual, exists := node.Labels[key]
	if !exists {
		return true
	}
	if actual == desired {
		return owned
	}
	if owned && !projection.LabelHasOtherOwner(node, FieldManager, key) {
		return true
	}
	p.recorder.Eventf(node, corev1.EventTypeWarning, "DiscoveryLabelConflict", "Keeping existing %s=%q. The rack specifies %q", key, actual, desired)
	return false
}

func matchesBinding(n nodeState, a assignment.Assignment) bool {
	return a.Assigned && !n.Releasing && a.NodeUID == n.NodeRef.UID &&
		a.Rack.Name == n.rack.Rack.Name && a.Rack.UID == n.rack.Rack.UID &&
		a.RackGroup == n.rack.Rack.Identity.RackGroup && a.RackIndex == n.rack.Rack.Identity.RackIndex && a.NodeIndex == n.Index && a.Generation == n.NodeRef.AssignmentGeneration
}
