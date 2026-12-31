// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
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
	rack  state.RackKey
	index int32
	uid   types.UID
}

type nodeResourcePublisher struct {
	nodes    coreclient.NodeInterface
	views    *rackViews
	events   coreclient.EventInterface
	recorder record.EventRecorder
	racks    cache.SharedIndexInformer
	queue    workqueue.TypedRateLimitingInterface[labelTarget]
}

func newNodeResourcePublisher(kube kubernetes.Interface, racks cache.SharedIndexInformer) *nodeResourcePublisher {
	return &nodeResourcePublisher{
		nodes: kube.CoreV1().Nodes(), events: kube.CoreV1().Events(metav1.NamespaceAll), racks: racks,
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[labelTarget]()),
	}
}

func isKWOK(node metav1.ObjectMeta) bool {
	_, annotated := node.Annotations[allocate.KWOKNodeAnnotation]
	return annotated || node.Labels[allocate.NodeTypeLabel] == string(mokkav1.NodeTypeKWOK)
}

func (p *nodeResourcePublisher) run(ctx context.Context) error {
	defer p.queue.ShutDown()
	b := record.NewBroadcaster(record.WithContext(ctx))
	defer b.Shutdown()
	b.StartRecordingToSink(&coreclient.EventSinkImpl{Interface: p.events})
	p.recorder = b.NewRecorder(scheme.Scheme, corev1.EventSource{Component: FieldManager})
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
	node, err := p.getBoundNode(ctx, target, ref.Name)
	if err != nil || node == nil {
		return err
	}
	a, err := assignment.DecodeAssignment(node.Annotations[metadata.AssignmentAnnotation])
	if err != nil {
		return errWaitingForAssignment
	}
	if rack.Status.Published.Releasing(ref) {
		if a.Released(target.uid, ref.AssignmentGeneration) {
			_, err := p.publishResources(ctx, node, nil)
			return err
		}
		if a.Generation > ref.AssignmentGeneration {
			return nil
		}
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
	return p.publishHardware(ctx, target, node, n)
}

func (p *nodeResourcePublisher) publishHardware(ctx context.Context, target labelTarget, node *corev1.Node, n nodeState) error {
	desired := metadata.DiscoveryLabels(len(n.GPUs), n.rack.Node.GPUs, n.rack.Software)
	recheck, err := p.publishResources(ctx, node, desired)
	if err == nil && recheck {
		// The source can remove its fields without changing the rack. Recheck
		// only this binding and validate its identity again on the next pass.
		p.queue.AddAfter(target, time.Minute)
	}
	return err
}

func matchesBinding(n nodeState, a assignment.Assignment) bool {
	return a.Assigned && !n.Releasing && a.NodeUID == n.NodeRef.UID &&
		a.Rack.Name == n.rack.Rack.Name && a.Rack.UID == n.rack.Rack.UID &&
		a.RackGroup == n.rack.Rack.Identity.RackGroup && a.RackIndex == n.rack.Rack.Identity.RackIndex && a.NodeIndex == n.Index && a.Generation == n.NodeRef.AssignmentGeneration
}

func (p *nodeResourcePublisher) publishResources(ctx context.Context, node *corev1.Node, desired map[string]string) (bool, error) {
	owned, external := publications(node)
	var next nodePublication
	var labelsConflict, recheckTotals bool
	if desired != nil {
		next.labels, labelsConflict = p.publicationLabels(node, desired, owned, external)
		recheckTotals = p.setTotals(node, &next, owned, external, desired[metadata.GPUCountLabel])
	}
	recheck := labelsConflict || recheckTotals
	if next.equal(owned) {
		return recheck, nil
	}
	// The marker and GPU fields change together. An empty apply releases
	// only this manager's fields and leaves source-owned values intact.
	_, err := p.nodes.ApplyStatus(ctx, next.applyConfig(node), metav1.ApplyOptions{FieldManager: FieldManager})
	if err == nil {
		logPublication(node, owned, next)
	}
	return recheck, err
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
