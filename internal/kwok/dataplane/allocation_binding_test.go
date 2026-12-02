// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	state "github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
)

func observedAllocation(t *testing.T) (*allocationFixture, *rackFetcher, func()) {
	t.Helper()
	publisher, kube, rack, node, target := publicationFixture(t)
	rack = rack.DeepCopy()
	rack.Labels = map[string]string{inventory.KWOKShardLabel: "0"}
	rack.Spec.Nodes[0].GPUs = []api.SGPURackGPU{{UUID: "A"}}
	racks := publisher.racks.GetStore()
	require.NoError(t, racks.Update(rack))
	kube.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, node, nil
	})

	// Start with empty views. Only the rack watch and batch response can add a slot.
	publisher.views = newRackViews(publisher.views.pods, publisher.queue.Add)
	fetcher := &rackFetcher{rackViews: publisher.views, queue: workqueue.NewTypedDelayingQueue[*trackedRack]()}
	t.Cleanup(fetcher.queue.ShutDown)
	fetcher.observe(rack)
	generation := rack.Status.Published.Generation
	result := state.BatchEntry{State: &state.RackState{
		Rack:  state.Rack{Name: rack.Name, UID: rack.UID, PublishedGeneration: generation, Identity: rack.Spec.Identity},
		Nodes: []state.Slot{{NodeRef: rack.Spec.Nodes[0].NodeRef, GPUs: []state.GPU{{SGPURackGPU: api.SGPURackGPU{UUID: "A"}}}}},
	}}
	require.True(t, fetcher.accept(fetcher.owned[rack.Name], generation, result))
	require.NoError(t, fetcher.pods.Replace([]any{boundTestPod("train", "node")}, "1"))

	mokka := mokkafake.NewSimpleClientset(rack, api.NewSGPURackAllocation(rack))
	allocator := rackAllocator{
		records: mokka.MokkaV1alpha1().SGPURackAllocations(),
		rackAPI: mokka.MokkaV1alpha1().SGPURacks(),
		core:    kube.CoreV1(), racks: racks, views: publisher.views,
	}
	confirm := func() {
		t.Helper()
		require.NoError(t, publisher.reconcile(t.Context(), target))
	}
	return &allocationFixture{rack: rack, allocator: allocator, kube: kube, mokka: mokka}, fetcher, confirm
}

func (f *allocationFixture) reconcileQueued(t *testing.T) {
	t.Helper()
	q := f.allocator.views.pods.allocations
	require.Equal(t, 1, q.Len())
	name, shutdown := q.Get()
	require.False(t, shutdown)
	defer q.Done(name)
	require.Equal(t, f.rack.Name, name)
	require.NoError(t, f.allocator.reconcile(t.Context(), name))
}

func TestAllocationWaitsForBindingConfirmation(t *testing.T) {
	t.Parallel()
	f, _, confirm := observedAllocation(t)
	f.reconcileQueued(t)
	require.Empty(t, f.record(t))
	confirm()
	f.reconcileQueued(t)
	require.Equal(t, []api.NodeAllocation{{Name: "node", Pods: []api.PodAllocation{{
		Pod: "team/train", UID: "train", Containers: []api.ContainerAllocation{{Name: "main", GPUs: []string{"A"}}},
	}}}}, f.record(t))
}

func TestAllocationSkipsWriteForStaleRack(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*api.SGPURack){
		"new publication": func(r *api.SGPURack) { r.Status.Published.Generation++ },
		"new spec":        func(r *api.SGPURack) { r.Generation++ },
		"other shard":     func(r *api.SGPURack) { r.Labels[inventory.KWOKShardLabel] = "1" },
		"replacement":     func(r *api.SGPURack) { r.UID = "replacement" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, confirm := observedAllocation(t)
			confirm()
			live := f.rack.DeepCopy()
			change(live)
			_, err := f.allocator.rackAPI.Update(t.Context(), live, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.reconcileQueued(t)
			require.Empty(t, f.record(t))
		})
	}
}

func TestConfirmedBindingUsesWatchedGPUsWhileBatchIsPending(t *testing.T) {
	t.Parallel()
	f, fetcher, confirm := observedAllocation(t)
	confirm()
	next := f.rack.DeepCopy()
	next.Generation++
	next.Status.Published.Generation++
	next.Status.Published.RackSpecGeneration = next.Generation
	next.Spec.Nodes[0].GPUs = []api.SGPURackGPU{{Index: 1, UUID: "C"}, {Index: 0, UUID: "B"}}
	next.Spec.Nodes = append(next.Spec.Nodes, api.SGPURackNode{
		Index: 1, NodeRef: &api.SGPUNodeReference{Name: "joining", UID: "joining-uid", AssignmentGeneration: 1},
		GPUs: []api.SGPURackGPU{{UUID: "D"}},
	})
	_, err := f.allocator.rackAPI.Update(t.Context(), next, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.reconcileQueued(t)
	require.Empty(t, f.record(t))

	// The watch catches up before the batch API. No Pod event triggers this retry.
	require.NoError(t, f.allocator.racks.Update(next))
	fetcher.observe(next)
	f.reconcileQueued(t)
	require.Equal(t, []api.NodeAllocation{{Name: "node", Pods: []api.PodAllocation{{
		Pod: "team/train", UID: "train", Containers: []api.ContainerAllocation{{Name: "main", GPUs: []string{"B"}}},
	}}}}, f.record(t))

	require.Equal(t, "C", next.Spec.Nodes[0].GPUs[0].UUID, "the informer object must stay unchanged")
	done := boundTestPod("train", "node")
	done.Status.Phase = corev1.PodSucceeded
	require.NoError(t, fetcher.pods.Update(done))
	f.reconcileQueued(t)
	require.Empty(t, f.record(t))
}

func TestAllocationRechecksBindingOnPublication(t *testing.T) {
	t.Parallel()
	f, fetcher, confirm := observedAllocation(t)
	confirm()
	next := f.rack.DeepCopy()
	next.Status.Published.Generation++
	next.Status.Published.ReleasingNodes = map[types.UID]int64{"node-uid": 3}
	_, err := f.allocator.rackAPI.Update(t.Context(), next, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.reconcileQueued(t)
	require.Empty(t, f.record(t))

	// The old batch still says this Node is bound. The watched release wins.
	require.NoError(t, f.kube.CoreV1().Nodes().Delete(t.Context(), "node", metav1.DeleteOptions{}))
	require.NoError(t, f.allocator.racks.Update(next))
	fetcher.observe(next)
	f.reconcileQueued(t)
	require.Empty(t, f.record(t))
}
