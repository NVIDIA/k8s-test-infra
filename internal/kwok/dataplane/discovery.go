// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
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
	if rack.Status.Releasing(ref) {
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
	return p.publishHardware(ctx, target, node, n)
}

func (p *nodeResourcePublisher) publishHardware(ctx context.Context, target labelTarget, node *corev1.Node, n nodeState) error {
	if p.dra && p.slices != nil {
		updated, err := p.markSlice(ctx, node, gpuSliceKey, sliceName(node.UID))
		if err != nil {
			return err
		}
		node = updated
	}
	desired := metadata.DiscoveryLabels(len(n.GPUs), n.rack.Node.GPUs, n.rack.Software)
	updated, recheck, err := p.publishResources(ctx, node, desired)
	if err != nil {
		return err
	}
	if recheck {
		p.queue.AddAfter(target, time.Minute)
	}
	return p.publishPools(ctx, updated, n)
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

func (p *nodeResourcePublisher) publishResources(ctx context.Context, node *corev1.Node, desired map[string]string) (*corev1.Node, bool, error) {
	if !p.dra && node.Annotations[gpuSliceKey] != "" {
		return nil, false, fmt.Errorf("node %s still has a DRA pool: release its rack slot in DRA mode before enabling device-plugin capacity", node.Name)
	}
	if desired == nil {
		updated, err := p.withdrawPools(ctx, node)
		if err != nil {
			return nil, false, err
		}
		node = updated
	}
	return p.applyPublication(ctx, node, desired)
}

func (p *nodeResourcePublisher) applyPublication(ctx context.Context, node *corev1.Node, desired map[string]string) (*corev1.Node, bool, error) {
	owned, external := publications(node)
	var next nodePublication
	var labelsConflict, recheckTotals bool
	if desired != nil {
		next.labels, labelsConflict = p.publicationLabels(node, desired, owned, external)
		if p.dra {
			p.warnDRACapacity(node)
		} else {
			recheckTotals = p.setTotals(node, &next, owned, external, desired[metadata.GPUCountLabel])
		}
	}
	recheck := labelsConflict || recheckTotals
	if next.equal(owned) {
		return node, recheck, nil
	}
	// The marker and GPU fields change together. An empty apply releases
	// only this manager's fields and leaves source-owned values intact.
	updated, err := p.nodes.ApplyStatus(ctx, next.applyConfig(node), metav1.ApplyOptions{FieldManager: FieldManager})
	if err == nil {
		logPublication(node, owned, next)
	}
	return updated, recheck, err
}

// Report only the fields in our apply. The Node may also advertise GPUs
// supplied by another writer.
func logPublication(node *corev1.Node, previous, next nodePublication) {
	message := "Published KWOK Node resources"
	fields := next
	if next.labels == nil {
		message = "Released KWOK Node resources"
		fields = previous
	}
	zap.L().Info(message,
		zap.String("node", node.Name), zap.String("nodeUID", string(node.UID)),
		zap.Int("labelCount", len(fields.labels)),
		zap.String("gpuCapacity", fields.capacity), zap.String("gpuAllocatable", fields.allocatable))
}

func (p *nodeResourcePublisher) publicationLabels(node *corev1.Node, desired map[string]string, owned, external nodePublication) (map[string]string, bool) {
	conflict := false
	applied := map[string]string{metadata.PublishedLabel: "true"}
	for key, value := range desired {
		if len(validation.IsValidLabelValue(value)) != 0 {
			p.recorder.Eventf(node, corev1.EventTypeWarning, "InvalidDiscoveryLabel", "Cannot publish %s=%q as a Node label", key, value)
			continue
		}
		actual, exists := node.Labels[key]
		_, ours := owned.labels[key]
		_, foreign := external.labels[key]
		if !exists || ours && (!foreign || actual == value) {
			applied[key] = value
		} else if actual != value {
			conflict = true
			p.recorder.Eventf(node, corev1.EventTypeWarning, "DiscoveryLabelConflict", "Keeping existing %s=%q. The rack specifies %q", key, actual, value)
		}
	}
	return applied, conflict
}

func matchesBinding(n nodeState, a assignment.Assignment) bool {
	return a.Assigned && !n.Releasing && a.NodeUID == n.NodeRef.UID &&
		a.Rack.Name == n.rack.Rack.Name && a.Rack.UID == n.rack.Rack.UID &&
		a.RackGroup == n.rack.Rack.Identity.RackGroup && a.RackIndex == n.rack.Rack.Identity.RackIndex && a.NodeIndex == n.Index && a.Generation == n.NodeRef.AssignmentGeneration
}
