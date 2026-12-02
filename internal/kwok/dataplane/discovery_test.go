// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestConflictOnOneLabelPreservesOtherLabels(t *testing.T) {
	t.Parallel()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "virtual", Labels: map[string]string{
		metadata.GPUProductLabel: "from-source", metadata.GPUCountLabel: "8",
	}, ManagedFields: []metav1.ManagedFieldsEntry{{
		Manager: FieldManager, Subresource: "status", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:nvidia.com/gpu.count":{}}}}`),
	}}}}
	kube := kubefake.NewSimpleClientset(node)
	var applied struct{ Metadata metav1.ObjectMeta }
	kube.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, node, json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &applied)
	})
	recorder := record.NewFakeRecorder(1)
	p := nodeResourcePublisher{nodes: kube.CoreV1().Nodes(), recorder: recorder}
	desired := map[string]string{metadata.GPUProductLabel: "NVIDIA-A100", metadata.GPUCountLabel: "8", metadata.GPUMemoryLabel: "40960"}
	conflict, err := p.publishResources(t.Context(), node, desired)
	require.NoError(t, err)
	require.True(t, conflict)
	require.Equal(t, map[string]string{metadata.PublishedLabel: "true", metadata.GPUCountLabel: "8", metadata.GPUMemoryLabel: "40960"}, applied.Metadata.Labels)
	select {
	case event := <-recorder.Events:
		require.Contains(t, event, "DiscoveryLabelConflict")
	default:
		t.Fatal("expected a conflict Event")
	}
}

func publicationFixture(t *testing.T) (*nodeResourcePublisher, *kubefake.Clientset, *mokkav1.SGPURack, *corev1.Node, labelTarget) {
	t.Helper()
	rack := &mokkav1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: "rack", UID: "rack-uid"}}
	rack.Spec.NodeType = mokkav1.NodeTypeKWOK
	rack.Generation = 1
	rack.Status.Published = &mokkav1.SGPURackPublication{Generation: 4, RackSpecGeneration: 1}
	rack.Spec.Identity.RackGroup = "compute"
	rack.Spec.Nodes = []mokkav1.SGPURackNode{{NodeRef: &mokkav1.SGPUNodeReference{Name: "node", UID: "node-uid", AssignmentGeneration: 2}}}
	raw, err := assignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], 4)
	require.NoError(t, err)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid", Labels: map[string]string{metadata.AssignedLabel: "true"}, Annotations: map[string]string{metadata.AssignmentAnnotation: raw}}}
	node.Annotations["kwok.x-k8s.io/node"] = "fake"
	kube := kubefake.NewSimpleClientset(node)
	racks := cache.NewSharedIndexInformer(nil, &mokkav1.SGPURack{}, 0, cache.Indexers{})
	require.NoError(t, racks.GetStore().Add(rack))
	p := newNodeResourcePublisher(kube, racks)
	t.Cleanup(p.queue.ShutDown)
	views := newRackViews(newShardPods(), p.queue.Add)
	t.Cleanup(views.pods.backfills.ShutDown)
	t.Cleanup(views.pods.allocations.ShutDown)
	p.views = views
	target := labelTarget{rack: state.RackKey{Name: rack.Name, UID: rack.UID}, uid: node.UID}
	nodeState := nodeState{rack: &state.RackState{Rack: state.Rack{Name: rack.Name, UID: rack.UID, PublishedGeneration: 4, Identity: rack.Spec.Identity}, Node: mokkav1.SGPUNode{GPUs: mokkav1.SGPUGPUs{Model: mokkav1.GPUModel{ProductName: "NVIDIA A100"}, Memory: mokkav1.GPUMemory{Capacity: resource.MustParse("40Gi")}}}}, Slot: state.Slot{NodeRef: rack.Spec.Nodes[0].NodeRef, GPUs: make([]state.GPU, 8)}}
	views.nodes[node.UID] = nodeState
	return p, kube, rack, node, target
}

type conflictQueue struct {
	workqueue.TypedRateLimitingInterface[labelTarget]
	target labelTarget
	delay  time.Duration
}

func (q *conflictQueue) AddAfter(target labelTarget, delay time.Duration) {
	q.target, q.delay = target, delay
}

func TestGPUConflictRechecksTheSlotAndStillAppliesLabels(t *testing.T) {
	t.Parallel()
	p, kube, _, node, target := publicationFixture(t)
	recorder := record.NewFakeRecorder(2)
	p.recorder = recorder
	queue := &conflictQueue{TypedRateLimitingInterface: p.queue}
	p.queue = queue
	var applied corev1.Node
	kube.PrependReactor("patch", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		applied = corev1.Node{}
		return true, node, json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &applied)
	})
	node.Status.Capacity = corev1.ResourceList{gpuResource: resource.MustParse("4")}
	_, err := kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, p.reconcile(t.Context(), target))
	require.Equal(t, target, queue.target)
	require.Equal(t, time.Minute, queue.delay)
	require.Empty(t, applied.Status.Capacity)
	require.Empty(t, applied.Status.Allocatable)
	require.Equal(t, "8", applied.Labels[metadata.GPUCountLabel])
	require.Equal(t, "true", applied.Labels[metadata.PublishedLabel])
	select {
	case event := <-recorder.Events:
		require.Contains(t, event, "GPUCapacityConflict")
	default:
		t.Fatal("expected a capacity conflict event")
	}

	// Matching totals still belong to the source. Recheck without warning or claiming them.
	node.Status.Capacity = corev1.ResourceList{gpuResource: resource.MustParse("8")}
	node.Status.Allocatable = node.Status.Capacity.DeepCopy()
	_, err = kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	queue.delay = 0
	require.NoError(t, p.reconcile(t.Context(), queue.target))
	require.Equal(t, time.Minute, queue.delay)
	require.Empty(t, recorder.Events)
	require.Empty(t, applied.Status.Capacity)
	require.Empty(t, applied.Status.Allocatable)

	// The source removes both totals. No rack event or replica restart occurs.
	node.Status.Capacity = nil
	node.Status.Allocatable = nil
	_, err = kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	queue.delay = 0
	require.NoError(t, p.reconcile(t.Context(), queue.target))
	require.Zero(t, queue.delay)
	require.Equal(t, "8", gpuTotal(applied.Status.Capacity))
	require.Equal(t, "8", gpuTotal(applied.Status.Allocatable))
}

func TestPublishRequiresExactKWOKBinding(t *testing.T) {
	t.Parallel()
	p, kube, rack, node, target := publicationFixture(t)
	views, racks := p.views, p.racks
	nodeState := views.nodes[node.UID]
	raw := node.Annotations[metadata.AssignmentAnnotation]
	var applied map[string]string
	kube.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		var patch struct{ Metadata metav1.ObjectMeta }
		err := json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &patch)
		applied = patch.Metadata.Labels
		return true, node, err
	})
	require.NoError(t, p.reconcile(t.Context(), target))
	require.Equal(t, "8", applied[metadata.GPUCountLabel])
	applied = nil
	nodeState.rack.Rack.PublishedGeneration = 3
	require.ErrorIs(t, p.reconcile(t.Context(), target), errWaitingForAssignment)
	require.Nil(t, applied)
	nodeState.rack.Rack.PublishedGeneration = 4
	delete(node.Annotations, metadata.AssignmentAnnotation)
	_, err := kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, p.reconcile(t.Context(), target), errWaitingForAssignment)
	node.Annotations[metadata.AssignmentAnnotation] = raw
	_, err = kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, p.reconcile(t.Context(), target))
	require.Equal(t, "40960", applied[metadata.GPUMemoryLabel])

	// Release does not require a compiled rack response, even on a fresh replica.
	delete(views.nodes, node.UID)
	rack.Status.Published.ReleasingNodes = map[types.UID]int64{node.UID: 3}
	require.NoError(t, racks.GetStore().Update(rack))
	applied = nil
	require.ErrorIs(t, p.reconcile(t.Context(), target), errWaitingForAssignment)
	restored := node.DeepCopy()
	restored.Annotations[metadata.AssignmentAnnotation], err = assignment.EncodeTombstone(node.UID, 3)
	require.NoError(t, err)
	restored.Labels[metadata.GPUCountLabel] = "8"
	restored.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: FieldManager, Subresource: "status", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:nvidia.com/gpu.count":{}}}}`)}}
	_, err = kube.CoreV1().Nodes().Update(t.Context(), restored, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube.ClearActions()
	require.NoError(t, p.reconcile(t.Context(), target))
	require.Len(t, kube.Actions(), 2)
	require.Equal(t, "patch", kube.Actions()[1].GetVerb())
	require.Empty(t, applied)
	restored.UID = "replacement"
	_, err = kube.CoreV1().Nodes().Update(t.Context(), restored, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube.ClearActions()
	require.NoError(t, p.reconcile(t.Context(), target))
	require.Len(t, kube.Actions(), 1)
	require.Equal(t, "get", kube.Actions()[0].GetVerb())
}
