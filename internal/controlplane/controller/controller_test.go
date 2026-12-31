// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/nodecatalog"
	sgpuprojection "github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
	sgpustatus "github.com/NVIDIA/k8s-test-infra/internal/sgpu/status"
	mokkalisters "github.com/NVIDIA/k8s-test-infra/pkg/generated/listers/api/v1alpha1"
	"github.com/stretchr/testify/require"
)

func TestEventRoutingUsesBoundedDependencyKeys(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)

	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	inventoryStatuses := []statusKey{
		{kind: statusInventory, name: "inventory", uid: "inventory-uid"},
		{kind: statusRuntimePolicies, name: "inventory"},
	}
	router.inventoryAdd(inventory)
	require.Equal(t, []string{"inventory"}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups), "inventory work owns configuration materialization")
	require.ElementsMatch(t, inventoryStatuses, drainQueue(queues.status))

	router.profileAdd(&mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile"}})
	require.Equal(t, []string{"inventory"}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups), "inventory work owns profile-driven materialization")
	require.ElementsMatch(t, inventoryStatuses, drainQueue(queues.status))

	node := testNode()
	router.nodeAdd(node)
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	require.Empty(t, drainQueue(queues.projections))

	rack := testRack(node)
	require.NoError(t, racks.Add(rack))
	router.rackAdd(rack)
	require.Empty(t, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups), "controller-owned rack adds must not feed back into materialization")
	require.Equal(t, []projectionKey{{mode: projectionApply, rackName: "rack", nodeIndex: 0, fresh: true}}, drainQueue(queues.projections))
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: "inventory", uid: "inventory-uid"},
		{kind: statusRack, name: "rack", uid: "rack-uid"},
	}, drainQueue(queues.status))
}

func TestRackCapacityEventsQueueAdmissionRecompute(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	allocationInvalidations := 0
	capacityInvalidations := 0
	router := newEventRouter(
		inventories,
		racks,
		nodecatalog.New(),
		newPlacementRegistry(),
		queues,
		func() { allocationInvalidations++ },
		func() { capacityInvalidations++ },
	)
	router.capacityWakeup = func() string { return "waiting" }

	rack := testRack(testNode())
	router.rackAdd(rack)
	require.Equal(t, []string{"waiting"}, drainQueue(queues.inventories))
	require.Equal(t, 1, allocationInvalidations)
	require.Equal(t, 1, capacityInvalidations)
	drainQueue(queues.groups)
	drainQueue(queues.projections)
	drainQueue(queues.status)

	bindingOnly := rack.DeepCopy()
	bindingOnly.Spec.Nodes[0].NodeRef = nil
	router.rackUpdate(rack, bindingOnly)
	require.Empty(t, drainQueue(queues.inventories),
		"binding-only updates do not change durable topology capacity")
	require.Equal(t, 2, allocationInvalidations)
	require.Equal(t, 1, capacityInvalidations)
	drainQueue(queues.groups)
	drainQueue(queues.projections)
	drainQueue(queues.status)

	expanded := bindingOnly.DeepCopy()
	expanded.Spec.Nodes = append(expanded.Spec.Nodes, mokkav1alpha1.SGPURackNode{Index: 1})
	router.rackUpdate(bindingOnly, expanded)
	require.ElementsMatch(t, []string{"waiting", "inventory"}, drainQueue(queues.inventories))
	require.Equal(t, 3, allocationInvalidations)
	require.Equal(t, 2, capacityInvalidations)
	drainQueue(queues.groups)
	drainQueue(queues.projections)
	drainQueue(queues.status)

	router.rackDelete(expanded)
	require.Equal(t, []string{"waiting"}, drainQueue(queues.inventories))
	require.Equal(t, 4, allocationInvalidations)
	require.Equal(t, 3, capacityInvalidations)
}

func TestReturningBoundNodeAddRoutesOnlyExactSlotFresh(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)

	node := testNode()
	rack := testRack(node)
	rack.Spec.Nodes = append(rack.Spec.Nodes,
		mokkav1alpha1.SGPURackNode{
			Index: 1,
			NodeRef: &mokkav1alpha1.SGPUNodeReference{
				Name: "other-node", UID: node.UID,
			},
		},
		mokkav1alpha1.SGPURackNode{
			Index: 2,
			NodeRef: &mokkav1alpha1.SGPUNodeReference{
				Name: node.Name, UID: "other-node-uid",
			},
		},
	)
	require.NoError(t, racks.Add(rack))

	router.nodeAdd(node)

	require.Equal(t, []projectionKey{
		{mode: projectionApply, rackName: rack.Name, nodeIndex: 0, fresh: true},
		{mode: projectionApply, rackName: rack.Name, nodeIndex: 1},
		{mode: projectionApply, rackName: rack.Name, nodeIndex: 2},
	}, drainQueue(queues.projections))
}

func TestControllerOwnedFreeRackAddContinuesPendingAllocation(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	registry.replace(inventory)
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	replacement := testNode()
	replacement.UID = "replacement-uid"
	router.nodeAdd(replacement)
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups),
		"the first reconcile can still observe the deleted rack's stale binding")

	recreated := testRack(replacement)
	recreated.Spec.Nodes[0].NodeRef = nil
	router.rackAdd(recreated)
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups),
		"observing the recreated free slot must reconsider a replacement left pending against stale cache state")
}

func TestForeignRackBindingDoesNotRouteProjection(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	rack := testRack(testNode())
	rack.OwnerReferences = nil

	router.rackAdd(rack)

	require.Empty(t, drainQueue(queues.projections))
}

func TestRackOwnerRoutingUsesControllerReferenceWhenInventoryRefDrifts(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	rack := testRack(testNode())
	rack.Spec.InventoryRef = mokkav1alpha1.SGPURackInventoryReference{Name: "foreign", UID: "foreign-uid"}

	router.rackAdd(rack)

	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	require.Empty(t, drainQueue(queues.inventories))
	require.Contains(t, drainQueue(queues.status), statusKey{
		kind: statusInventory, name: "inventory", uid: "inventory-uid",
	})
}

func TestNoOpUpdatesAreSuppressed(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	labeledPolicy := testRuntimePolicy("hot", "inventory")
	labeledPolicy.Labels = map[string]string{"team": "chaos"}

	objects := []struct {
		old any
		new any
		fn  func(any, any)
	}{
		{testInventory(), testInventory().DeepCopy(), router.inventoryUpdate},
		{&mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile"}}, &mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile", ResourceVersion: "2"}}, router.profileUpdate},
		{testRack(testNode()), testRack(testNode()).DeepCopy(), router.rackUpdate},
		{testNode(), testNode().DeepCopy(), router.nodeUpdate},
		{testRuntimePolicy("hot", "inventory"), labeledPolicy, router.runtimePolicyUpdate},
	}
	for _, object := range objects {
		object.fn(object.old, object.new)
	}
	require.Zero(t, queues.inventories.Len())
	require.Zero(t, queues.groups.Len())
	require.Zero(t, queues.projections.Len())
	require.Zero(t, queues.status.Len())
}

func TestAllocationRevisionIgnoresOwnedMetadataAndTracksTopologyInputs(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	var invalidations atomic.Int64
	router := newEventRouter(
		inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues,
		func() { invalidations.Add(1) },
	)

	inventory := testInventory()
	finalized := inventory.DeepCopy()
	finalized.Finalizers = []string{sgpuinventory.InventoryFinalizer}
	router.inventoryUpdate(inventory, finalized)
	require.Zero(t, invalidations.Load())

	resized := finalized.DeepCopy()
	resized.Spec.RackGroups[0].Count++
	router.inventoryUpdate(finalized, resized)
	require.EqualValues(t, 1, invalidations.Load())

	profile := &mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile", UID: "profile-uid"}}
	profileRV := profile.DeepCopy()
	profileRV.ResourceVersion = "2"
	router.profileUpdate(profile, profileRV)
	require.EqualValues(t, 1, invalidations.Load())
	profileSpec := profileRV.DeepCopy()
	profileSpec.Spec.Rack.NodesPerRack = 2
	router.profileUpdate(profileRV, profileSpec)
	require.EqualValues(t, 2, invalidations.Load())

	rack := testRack(testNode())
	finalizedRack := rack.DeepCopy()
	finalizedRack.Finalizers = []string{sgpuinventory.RackFinalizer}
	router.rackUpdate(rack, finalizedRack)
	require.EqualValues(t, 2, invalidations.Load())
	rebound := finalizedRack.DeepCopy()
	rebound.Spec.Nodes[0].NodeRef.UID = "replacement-uid"
	router.rackUpdate(finalizedRack, rebound)
	require.EqualValues(t, 3, invalidations.Load())
}

func TestCapacityTopologyEventsInvalidateAdmissionAndRequeueSurvivors(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	var allocationInvalidations atomic.Int64
	var admissionInvalidations atomic.Int64
	router := newEventRouter(
		inventories,
		racks,
		nodecatalog.New(),
		registry,
		queues,
		func() { allocationInvalidations.Add(1) },
		func() { admissionInvalidations.Add(1) },
	)

	first := testInventory()
	second := testInventory()
	second.Name, second.UID = "second", "second-uid"
	require.NoError(t, inventories.Add(first))
	require.NoError(t, inventories.Add(second))
	registry.replace(first)
	router.inventoryAdd(second)
	require.Equal(t, []string{"second"}, drainQueue(queues.inventories),
		"initial add delivery must remain linear instead of routing all cached keys")
	drainQueue(queues.status)
	require.EqualValues(t, 1, allocationInvalidations.Load())
	require.EqualValues(t, 1, admissionInvalidations.Load())

	resized := second.DeepCopy()
	resized.Spec.RackGroups[0].Count++
	require.NoError(t, inventories.Update(resized))
	router.inventoryUpdate(second, resized)
	require.ElementsMatch(t, []string{"inventory", "second"}, drainQueue(queues.inventories))
	drainQueue(queues.status)
	require.EqualValues(t, 2, allocationInvalidations.Load())
	require.EqualValues(t, 2, admissionInvalidations.Load())

	profile := &mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile", UID: "profile-uid"}}
	router.profileAdd(profile)
	require.ElementsMatch(t, []string{"inventory", "second"}, drainQueue(queues.inventories))
	drainQueue(queues.status)
	require.EqualValues(t, 3, allocationInvalidations.Load())
	require.EqualValues(t, 3, admissionInvalidations.Load())

	updatedProfile := profile.DeepCopy()
	updatedProfile.Spec.Rack.NodesPerRack = 2
	router.profileUpdate(profile, updatedProfile)
	require.ElementsMatch(t, []string{"inventory", "second"}, drainQueue(queues.inventories))
	drainQueue(queues.status)
	require.EqualValues(t, 4, allocationInvalidations.Load())
	require.EqualValues(t, 4, admissionInvalidations.Load())

	router.profileDelete(updatedProfile)
	require.ElementsMatch(t, []string{"inventory", "second"}, drainQueue(queues.inventories))
	require.EqualValues(t, 5, allocationInvalidations.Load())
	require.EqualValues(t, 5, admissionInvalidations.Load())
}

func TestSameTimestampInventoryAddQueuesDisplacedAdmissionParticipant(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	profiles := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)

	profile := acceptanceProfile(1)
	require.NoError(t, profiles.Add(profile))
	incumbent := testInventory()
	incumbent.Name, incumbent.UID = "z-incumbent", "incumbent-uid"
	incumbent.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	incumbent.Spec.RackGroups = make([]mokkav1alpha1.RackGroup, sgpuinventory.MaxRackGroups)
	for index := range incumbent.Spec.RackGroups {
		incumbent.Spec.RackGroups[index] = mokkav1alpha1.RackGroup{
			ID: fmt.Sprintf("group-%02d", index), Count: 1,
			ProfileRef: mokkav1alpha1.ProfileReference{Name: profile.Name},
		}
	}
	require.NoError(t, inventories.Add(incumbent))

	snapshot := newInformerCache(
		mokkalisters.NewSGPUInventoryLister(inventories),
		mokkalisters.NewSGPURackProfileLister(profiles),
		racks,
		nodecatalog.New(),
		nil,
		DefaultOptions(),
	)
	allocation := sgpuinventory.NewAllocationCache(snapshot)
	_, err := allocation.BindingDesired(allocate.Binding{Coordinate: allocate.Coordinate{Group: allocate.RackGroupKey{
		InventoryName: incumbent.Name, InventoryUID: incumbent.UID, RackGroup: incumbent.Spec.RackGroups[0].ID,
	}}})
	require.NoError(t, err)

	registry := newPlacementRegistry()
	registry.replace(incumbent)
	router := newEventRouter(
		inventories,
		racks,
		nodecatalog.New(),
		registry,
		queues,
		allocation.InvalidateAllocation,
		allocation.InvalidateCapacity,
	)
	newcomer := testInventory()
	newcomer.Name, newcomer.UID = "a-newcomer", "newcomer-uid"
	newcomer.CreationTimestamp = incumbent.CreationTimestamp
	newcomer.Spec.RackGroups[0].ProfileRef.Name = profile.Name
	require.NoError(t, inventories.Add(newcomer))

	router.inventoryAdd(newcomer)
	require.Equal(t, []string{newcomer.Name}, drainQueue(queues.inventories))
	drainQueue(queues.status)

	_, err = allocation.BindingDesired(allocate.Binding{Coordinate: allocate.Coordinate{Group: allocate.RackGroupKey{
		InventoryName: newcomer.Name, InventoryUID: newcomer.UID, RackGroup: newcomer.Spec.RackGroups[0].ID,
	}}})
	require.NoError(t, err)
	queues.addInventories(allocation.CapacityTransitions())
	require.ElementsMatch(t, []string{newcomer.Name, incumbent.Name}, drainQueue(queues.inventories),
		"the newcomer worker must route every admission transition, including the displaced incumbent")
}

func TestRackCapacityReleaseQueuesAndPromotesRejectedCandidate(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	profiles := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)

	profile := acceptanceProfile(1)
	candidate := testInventory()
	candidate.Name, candidate.UID = "candidate", "candidate-uid"
	candidate.Spec.RackGroups[0].ProfileRef.Name = profile.Name
	retired := testInventory()
	retired.Name, retired.UID = "retired", "retired-uid"
	retiredRack := &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			Name: "retired-rack", UID: "retired-rack-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				retired,
				mokkav1alpha1.SchemeGroupVersion.WithKind("SGPUInventory"),
			)},
		},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: retired.Name, UID: retired.UID},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "group"},
			Nodes:        make([]mokkav1alpha1.SGPURackNode, sgpuinventory.MaxInventoryNodes),
		},
	}
	require.NoError(t, inventories.Add(candidate))
	require.NoError(t, profiles.Add(profile))
	require.NoError(t, racks.Add(retiredRack))

	snapshot := newInformerCache(
		mokkalisters.NewSGPUInventoryLister(inventories),
		mokkalisters.NewSGPURackProfileLister(profiles),
		racks,
		nodecatalog.New(),
		nil,
		DefaultOptions(),
	)
	allocation := sgpuinventory.NewAllocationCache(snapshot)
	binding := allocate.Binding{Coordinate: allocate.Coordinate{Group: allocate.RackGroupKey{
		InventoryName: candidate.Name, InventoryUID: candidate.UID, RackGroup: candidate.Spec.RackGroups[0].ID,
	}}}
	_, err := allocation.BindingDesired(binding)
	require.NoError(t, err)
	require.Equal(t, candidate.Name, allocation.CapacityWakeup())

	router := newEventRouter(
		inventories,
		racks,
		nodecatalog.New(),
		newPlacementRegistry(),
		queues,
		allocation.InvalidateAllocation,
		allocation.InvalidateCapacity,
	)
	router.capacityWakeup = allocation.CapacityWakeup
	require.NoError(t, racks.Delete(retiredRack))

	router.rackDelete(retiredRack)
	require.Equal(t, []string{candidate.Name}, drainQueue(queues.inventories),
		"the capacity event itself must enqueue the rejected admission seed")

	_, err = allocation.BindingDesired(binding)
	require.NoError(t, err)
	queues.addInventories(allocation.CapacityTransitions())
	require.Equal(t, []string{candidate.Name}, drainQueue(queues.inventories),
		"the seed rebuild must publish and enqueue the rejected-to-ready transition")
}

func TestDeleteTombstonesRouteExactCleanupBeforeGroup(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)
	inventory := testInventory()
	node := testNode()
	rack := testRack(node)
	require.NoError(t, inventories.Add(inventory))
	require.NoError(t, racks.Add(rack))
	registry.replace(inventory)

	router.nodeDelete(cache.DeletedFinalStateUnknown{Key: node.Name, Obj: node})
	cleanup := drainQueue(queues.projections)
	require.Len(t, cleanup, 1)
	require.Equal(t, projectionCleanup, cleanup[0].mode)
	require.Equal(t, node.UID, cleanup[0].cleanup.Binding.Node.UID)
	require.Equal(t, sgpurelease.NodeGone, cleanup[0].cleanup.Reason)
	require.Zero(t, queues.groups.Len(), "the cleanup worker continues the affected group")

	router.rackDelete(cache.DeletedFinalStateUnknown{Key: rack.Name, Obj: rack})
	require.Len(t, drainQueue(queues.projections), 1)
	require.Equal(t, []string{"inventory"}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))

	router.inventoryDelete(cache.DeletedFinalStateUnknown{Key: inventory.Name, Obj: inventory})
	require.Equal(t, []string{"inventory"}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))

	router.profileDelete(cache.DeletedFinalStateUnknown{Key: "profile", Obj: &mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile"}}})
	require.Equal(t, []string{"inventory"}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))
}

func TestInventoryDeleteRequeuesEverySurvivingInventory(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	deleted := testInventory()
	deleted.Name, deleted.UID = "deleted", "deleted-uid"
	first := testInventory()
	first.Name, first.UID = "first", "first-uid"
	second := testInventory()
	second.Name, second.UID = "second", "second-uid"
	second.Spec.RackGroups = nil
	for _, inventory := range []*mokkav1alpha1.SGPUInventory{deleted, first, second} {
		registry.replace(inventory)
	}

	router.inventoryDelete(cache.DeletedFinalStateUnknown{Key: deleted.Name, Obj: deleted})

	require.Equal(t, []string{deleted.Name, first.Name, second.Name}, drainQueue(queues.inventories))
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: deleted.Name, uid: deleted.UID},
		{kind: statusInventory, name: first.Name, uid: first.UID},
		{kind: statusInventory, name: second.Name, uid: second.UID},
		{kind: statusRuntimePolicies, name: deleted.Name},
	}, drainQueue(queues.status), "policy validity does not depend on capacity admission, so survivors keep theirs")
	require.Equal(t, []allocate.RackGroupKey{groupKey(first, "group")}, registry.matching(testNode()))
}

func TestPlacementRegistryBoundsAggregateRackGroups(t *testing.T) {
	registry := newPlacementRegistry()
	first := testInventory()
	first.Name, first.UID = "first", "first-uid"
	first.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	template := first.Spec.RackGroups[0]
	first.Spec.RackGroups = make([]mokkav1alpha1.RackGroup, sgpuinventory.MaxRackGroups)
	for index := range first.Spec.RackGroups {
		group := template
		group.ID = fmt.Sprintf("group-%02d", index)
		first.Spec.RackGroups[index] = group
	}
	blocked := testInventory()
	blocked.Name, blocked.UID = "blocked", "blocked-uid"
	blocked.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))

	registry.replace(blocked)
	registry.replace(first)
	matches := registry.matching(testNode())
	require.Len(t, matches, sgpuinventory.MaxRackGroups)
	for _, match := range matches {
		require.Equal(t, first.Name, match.InventoryName)
	}

	_, removed := registry.remove(first)
	require.True(t, removed)
	require.Equal(t, []allocate.RackGroupKey{groupKey(blocked, "group")}, registry.matching(testNode()),
		"removing an older declaration must promote the next whole inventory")
}

func TestStaleInventoryDeleteDoesNotRequeueUnrelatedInventories(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	stale := testInventory()
	replacement := stale.DeepCopy()
	replacement.UID = "replacement-uid"
	replacement.Spec.RackGroups = nil
	unrelated := testInventory()
	unrelated.Name, unrelated.UID = "unrelated", "unrelated-uid"
	registry.replace(replacement)
	registry.replace(unrelated)

	router.inventoryDelete(cache.DeletedFinalStateUnknown{Key: stale.Name, Obj: stale})

	require.Equal(t, []string{stale.Name}, drainQueue(queues.inventories))
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: stale.Name, uid: stale.UID},
		{kind: statusRuntimePolicies, name: stale.Name},
	}, drainQueue(queues.status))
	survivors, removed := registry.remove(replacement)
	require.True(t, removed, "a stale delete must retain even a zero-group replacement registry entry")
	require.Equal(t, []placementInventoryKey{{name: unrelated.Name, uid: unrelated.UID}}, survivors)
	require.Equal(t, []allocate.RackGroupKey{groupKey(unrelated, "group")}, registry.matching(testNode()),
		"removing the replacement must retain unrelated placement")
}

func TestForeignRackDeleteRoutesRegisteredCollisionWaiter(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	router.inventoryAdd(inventory)
	drainQueue(queues.inventories)
	drainQueue(queues.status)

	blocker := &mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{
		Name: rackrender.RackName(inventory.Name, inventory.UID, "group", 0),
		UID:  "foreign-rack-uid",
	}}
	router.waiters.replaceInventory(inventory, []sgpuinventory.OwnershipConflict{{
		RackName: blocker.Name, RackGroup: "group", OwnerUID: blocker.UID,
	}})
	require.NoError(t, racks.Add(blocker))
	router.rackAdd(blocker)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	deleting := blocker.DeepCopy()
	deleting.ResourceVersion = "2"
	deletionTimestamp := metav1.Now()
	deleting.DeletionTimestamp = &deletionTimestamp
	router.rackUpdate(blocker, deleting)
	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories),
		"observing deletion start must wake the blocked claimant")
	drainQueue(queues.status)
	require.NoError(t, racks.Delete(blocker))

	router.rackDelete(cache.DeletedFinalStateUnknown{Key: blocker.Name, Obj: deleting})

	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories))
	require.Equal(t, []statusKey{{kind: statusInventory, name: inventory.Name, uid: inventory.UID}}, drainQueue(queues.status))
}

func TestRackOwnershipTransitionRoutesRegisteredCollisionWaiter(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	router.inventoryAdd(inventory)
	drainQueue(queues.inventories)
	drainQueue(queues.status)

	blocker := &mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{
		Name: rackrender.RackName(inventory.Name, inventory.UID, "group", 0),
		UID:  "foreign-rack-uid",
	}}
	router.waiters.replaceInventory(inventory, []sgpuinventory.OwnershipConflict{{
		RackName: blocker.Name, RackGroup: "group", OwnerUID: blocker.UID,
	}})
	transitioned := blocker.DeepCopy()
	transitioned.ResourceVersion = "2"
	transitioned.Spec.InventoryRef = mokkav1alpha1.SGPURackInventoryReference{Name: inventory.Name, UID: inventory.UID}
	transitioned.Spec.Identity = mokkav1alpha1.SGPURackIdentity{RackGroup: "group"}
	controller := true
	transitioned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPUInventory",
		Name: inventory.Name, UID: inventory.UID, Controller: &controller,
	}}

	router.rackUpdate(blocker, transitioned)

	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups), "template and ownership drift is owned by full Inventory reconciliation")
	drainQueue(queues.status)

	released := blocker.DeepCopy()
	released.ResourceVersion = "3"
	router.rackUpdate(transitioned, released)
	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))
}

func TestRackUpdateRoutesBindingsLocallyAndTemplateDriftGlobally(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)

	rack := testRack(testNode())
	rebound := rack.DeepCopy()
	rebound.ResourceVersion = "2"
	rebound.Spec.Nodes[0].NodeRef.UID = "replacement-uid"
	router.rackUpdate(rack, rebound)
	require.Empty(t, drainQueue(queues.inventories))
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	drainQueue(queues.projections)
	drainQueue(queues.status)

	revised := rebound.DeepCopy()
	revised.ResourceVersion = "3"
	revised.Spec.ProfileRef.Generation++
	router.rackUpdate(rebound, revised)
	require.Equal(t, []string{rack.Spec.InventoryRef.Name}, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))
}

func TestRackUpdateIgnoresStatusAndFinalizerOnlyChanges(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	var observed *mokkav1alpha1.SGPURack
	router.observeRackStatus = func(rack *mokkav1alpha1.SGPURack) bool {
		observed = rack
		return false
	}

	rack := testRack(testNode())
	updated := rack.DeepCopy()
	updated.ResourceVersion = "2"
	updated.Finalizers = []string{sgpuinventory.RackFinalizer}
	updated.Status.AssignedNodes = 1
	router.rackUpdate(rack, updated)

	require.Same(t, updated, observed)
	require.Empty(t, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))
	require.Empty(t, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))
}

func TestStaleRackDeleteDoesNotRouteClaimantPastSameNameReplacement(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	router.inventoryAdd(inventory)
	drainQueue(queues.inventories)
	drainQueue(queues.status)

	name := rackrender.RackName(inventory.Name, inventory.UID, "group", 0)
	stale := &mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "stale-rack-uid"}}
	replacement := &mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "replacement-rack-uid"}}
	router.waiters.replaceInventory(inventory, []sgpuinventory.OwnershipConflict{{
		RackName: name, RackGroup: "group", OwnerUID: stale.UID,
	}})
	require.NoError(t, racks.Add(replacement))

	router.rackDelete(cache.DeletedFinalStateUnknown{Key: name, Obj: stale})

	require.Empty(t, drainQueue(queues.inventories))
	require.Empty(t, drainQueue(queues.groups))
}

func TestInventoryEventRoutingDoesNotExpandDesiredRackNames(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	inventory := testInventory()
	inventory.Spec.RackGroups = make([]mokkav1alpha1.RackGroup, 64)
	for i := range inventory.Spec.RackGroups {
		inventory.Spec.RackGroups[i] = mokkav1alpha1.RackGroup{
			ID: fmt.Sprintf("group-%d", i), Count: 100_000,
			ProfileRef: mokkav1alpha1.ProfileReference{Name: "profile"},
		}
	}
	require.NoError(t, inventories.Add(inventory))

	router.inventoryAdd(inventory)

	require.Zero(t, router.waiters.size(), "informer callbacks only retain actual reconciliation conflicts")
	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories),
		"aggregate-invalid input must reach normal reconciliation")
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: inventory.Name, uid: inventory.UID},
		{kind: statusRuntimePolicies, name: inventory.Name},
	}, drainQueue(queues.status))
}

func TestRackConflictWaitersTrackInventoryReplacement(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	oldInventory := testInventory()
	require.NoError(t, inventories.Add(oldInventory))
	router.inventoryAdd(oldInventory)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	oldName := rackrender.RackName(oldInventory.Name, oldInventory.UID, "group", 0)
	router.waiters.replaceInventory(oldInventory, []sgpuinventory.OwnershipConflict{{
		RackName: oldName, RackGroup: "group", OwnerUID: "old-blocker",
	}})
	require.Equal(t, 1, router.waiters.size())

	recreated := oldInventory.DeepCopy()
	recreated.UID = "recreated-inventory-uid"
	recreated.ResourceVersion = "2"
	recreated.Spec.RackGroups[0].ProfileRef.Name = "replacement-profile"
	require.NoError(t, inventories.Update(recreated))
	router.inventoryUpdate(oldInventory, recreated)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	require.Zero(t, router.waiters.size(), "UID and spec replacement clears stale conflicts")

	currentName := rackrender.RackName(recreated.Name, recreated.UID, "group", 0)
	router.waiters.replaceInventory(recreated, []sgpuinventory.OwnershipConflict{{
		RackName: currentName, RackGroup: "group", OwnerUID: "current-blocker",
	}})
	router.inventoryDelete(cache.DeletedFinalStateUnknown{Key: oldInventory.Name, Obj: oldInventory})
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	require.Equal(t, 1, router.waiters.size(), "a stale delete must not clear the replacement")

	router.rackDelete(&mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: oldName, UID: "old-blocker"}})
	require.Empty(t, drainQueue(queues.inventories))
	router.rackDelete(&mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: currentName, UID: "current-blocker"}})
	require.Equal(t, []string{recreated.Name}, drainQueue(queues.inventories))
}

func TestRackConflictWaiterIndexRetainsOnlyCurrentReconciledConflicts(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	current := testInventory()
	require.NoError(t, inventories.Add(current))
	router.inventoryAdd(current)
	drainQueue(queues.inventories)
	drainQueue(queues.status)

	for revision := 2; revision <= 2_000; revision++ {
		previous := current
		current = previous.DeepCopy()
		current.UID = types.UID(fmt.Sprintf("inventory-uid-%d", revision))
		current.ResourceVersion = strconv.Itoa(revision)
		current.Spec.RackGroups[0].Count = int32(revision%3 + 1)
		current.Spec.RackGroups[0].ProfileRef.Name = fmt.Sprintf("profile-%d", revision)
		require.NoError(t, inventories.Update(current))
		router.inventoryUpdate(previous, current)
		name := rackrender.RackName(current.Name, current.UID, "group", 0)
		updateRackConflictWaiters(router.waiters, current, current.DeepCopy(), nil, sgpuinventory.Result{
			OwnershipConflicts: []sgpuinventory.OwnershipConflict{{
				RackName: name, RackGroup: "group", OwnerUID: "blocker",
			}},
		})
		router.inventoryDelete(cache.DeletedFinalStateUnknown{Key: previous.Name, Obj: previous})
		drainQueue(queues.inventories)
		drainQueue(queues.status)
		require.Equal(t, []allocate.RackGroupKey{groupKey(current, "group")}, router.waiters.waiters(name))
		require.Equal(t, 1, router.waiters.size())
	}

	router.inventoryDelete(current)
	require.Zero(t, router.waiters.size())
}

func TestRackConflictWaitersRouteEveryActualNameCollision(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	first := testInventory()
	first.Name, first.UID = "first", "first-uid"
	second := testInventory()
	second.Name, second.UID = "second", "second-uid"
	conflict := sgpuinventory.OwnershipConflict{RackName: "shared-rack-name", RackGroup: "group", OwnerUID: "blocker"}
	updateRackConflictWaiters(router.waiters, first, first.DeepCopy(), nil, sgpuinventory.Result{
		OwnershipConflicts: []sgpuinventory.OwnershipConflict{conflict},
	})
	updateRackConflictWaiters(router.waiters, second, second.DeepCopy(), nil, sgpuinventory.Result{
		OwnershipConflicts: []sgpuinventory.OwnershipConflict{conflict},
	})

	router.rackDelete(&mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{
		Name: conflict.RackName, UID: conflict.OwnerUID,
	}})

	require.Equal(t, []string{first.Name, second.Name}, drainQueue(queues.inventories))
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: first.Name, uid: first.UID},
		{kind: statusInventory, name: second.Name, uid: second.UID},
	}, drainQueue(queues.status))
}

func TestRackConflictWaitersClearAfterResolutionSpecChangeAndDeletion(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	current := testInventory()
	require.NoError(t, inventories.Add(current))
	router.inventoryAdd(current)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	name := rackrender.RackName(current.Name, current.UID, "group", 0)
	conflict := sgpuinventory.OwnershipConflict{RackName: name, RackGroup: "group", OwnerUID: "blocker"}
	router.waiters.replaceInventory(current, []sgpuinventory.OwnershipConflict{conflict})
	require.Equal(t, 1, router.waiters.size())

	profile := &mokkav1alpha1.SGPURackProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile", Generation: 1}}
	revisedProfile := profile.DeepCopy()
	revisedProfile.Generation = 2
	router.profileUpdate(profile, revisedProfile)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	require.Equal(t, 1, router.waiters.size(), "profile events retain the waiter until reconciliation resolves it")

	key := testGroupKey()
	updateRackConflictWaiters(router.waiters, current, current.DeepCopy(), &key, sgpuinventory.Result{})
	require.Zero(t, router.waiters.size(), "a conflict-free group result clears its waiter")
	router.rackDelete(&mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "blocker"}})
	require.Empty(t, drainQueue(queues.inventories))

	router.waiters.replaceInventory(current, []sgpuinventory.OwnershipConflict{conflict})
	renamed := current.DeepCopy()
	renamed.ResourceVersion = "2"
	renamed.Spec.RackGroups[0].ID = "renamed"
	require.NoError(t, inventories.Update(renamed))
	router.inventoryUpdate(current, renamed)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	require.Zero(t, router.waiters.size(), "spec changes clear pre-change conflicts")
	updateRackConflictWaiters(router.waiters, renamed, current, nil, sgpuinventory.Result{
		OwnershipConflicts: []sgpuinventory.OwnershipConflict{conflict},
	})
	require.Zero(t, router.waiters.size(), "a pre-change reconciliation result must not restore a stale waiter")

	newName := rackrender.RackName(renamed.Name, renamed.UID, "renamed", 0)
	router.waiters.replaceInventory(renamed, []sgpuinventory.OwnershipConflict{{
		RackName: newName, RackGroup: "renamed", OwnerUID: "new-blocker",
	}})
	router.inventoryDelete(renamed)
	drainQueue(queues.inventories)
	drainQueue(queues.status)
	require.Zero(t, router.waiters.size(), "inventory deletion clears every group waiter")
}

func TestRackConflictWaitersRebuildFromInitialInventoryReconciliation(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(inventories, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	inventory := testInventory()
	require.NoError(t, inventories.Add(inventory))
	blocker := &mokkav1alpha1.SGPURack{ObjectMeta: metav1.ObjectMeta{
		Name: rackrender.RackName(inventory.Name, inventory.UID, "group", 0), UID: "blocker",
	}}

	router.inventoryAdd(inventory)
	require.Zero(t, router.waiters.size(), "derived state starts empty after restart")
	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories),
		"the initial informer add schedules conflict discovery")
	drainQueue(queues.status)

	updateRackConflictWaiters(router.waiters, inventory, inventory.DeepCopy(), nil, sgpuinventory.Result{
		OwnershipConflicts: []sgpuinventory.OwnershipConflict{{
			RackName: blocker.Name, RackGroup: "group", OwnerUID: blocker.UID,
		}},
	})
	router.rackDelete(blocker)
	require.Equal(t, []string{inventory.Name}, drainQueue(queues.inventories),
		"the reconciliation result restores blocker-driven routing")
}

func TestProcessNextRateLimitsErrorsAndForgetsSuccess(t *testing.T) {
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemFastSlowRateLimiter[string](0, 0, 1),
	)
	t.Cleanup(queue.ShutDown)
	queue.Add("key")

	require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, string) error {
		return errors.New("retry")
	}))
	require.Equal(t, 1, queue.NumRequeues("key"))
	require.Eventually(t, func() bool { return queue.Len() == 1 }, time.Second, time.Millisecond)
	require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, string) error { return nil }))
	require.Zero(t, queue.NumRequeues("key"))
}

func TestProjectionCleanupRevisionRetryPolicy(t *testing.T) {
	t.Parallel()

	t.Run("cancellation stops a pre-cleanup stale retry", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		cause := errors.New("shutdown")
		attempts := 0

		err := retryProjectionCleanupRevision(ctx, func() (bool, error) {
			attempts++
			cancel(cause)
			return false, nil
		})

		require.ErrorIs(t, err, cause)
		require.Equal(t, 1, attempts)
	})

	t.Run("exhaustion is bounded and rate limited", func(t *testing.T) {
		queue := workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemFastSlowRateLimiter[projectionKey](0, 0, 1),
		)
		t.Cleanup(queue.ShutDown)
		key := projectionKey{mode: projectionCleanup}
		queue.Add(key)
		attempts := 0

		reconcile := func(ctx context.Context, _ projectionKey) error {
			err := retryProjectionCleanupRevision(ctx, func() (bool, error) {
				attempts++
				return false, nil
			})
			require.ErrorIs(t, err, errProjectionCleanupRevisionChanged)
			return err
		}
		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), reconcile))
		require.Equal(t, projectionCleanupRevisionAttempts, attempts)
		require.Equal(t, 1, queue.NumRequeues(key))
		require.Eventually(t, func() bool { return queue.Len() == 1 }, time.Second, time.Millisecond)
	})
}

func TestProjectionConflictWorkerRetryPolicy(t *testing.T) {
	conflict := &sgpuprojection.MetadataConflictError{NodeName: "node"}

	t.Run("cleanup retries and succeeds without another event", func(t *testing.T) {
		queue := workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemFastSlowRateLimiter[projectionKey](0, 0, 1),
		)
		t.Cleanup(queue.ShutDown)
		key := projectionKey{mode: projectionCleanup}
		queue.Add(key)
		attempts := 0

		reconcile := func(context.Context, projectionKey) error {
			attempts++
			if attempts == 1 {
				return projectionRetryError(key.mode, conflict)
			}
			return nil
		}
		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), reconcile))
		require.Equal(t, 1, queue.NumRequeues(key))
		require.Eventually(t, func() bool { return queue.Len() == 1 }, time.Second, time.Millisecond)

		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), reconcile))
		require.Equal(t, 2, attempts, "the workqueue retry is the only second trigger")
		require.Zero(t, queue.NumRequeues(key))
	})

	t.Run("apply remains terminal", func(t *testing.T) {
		queue := workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemFastSlowRateLimiter[projectionKey](0, 0, 1),
		)
		t.Cleanup(queue.ShutDown)
		key := projectionKey{mode: projectionApply}
		queue.Add(key)

		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, projectionKey) error {
			return projectionRetryError(key.mode, conflict)
		}))
		require.Zero(t, queue.NumRequeues(key))
		require.Zero(t, queue.Len())
	})
}

func TestProcessNextLogsReconciliationFailureToGlobalLogger(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.ErrorLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[projectionKey]())
	t.Cleanup(queue.ShutDown)
	key := projectionKey{mode: projectionApply, rackName: "rack", nodeIndex: 2}
	queue.Add(key)
	err := errors.New("projection failed")

	require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, projectionKey) error {
		return err
	}))

	entries := logs.All()
	require.Len(t, entries, 1)
	require.Equal(t, zap.ErrorLevel, entries[0].Level)
	require.Equal(t, "Controller reconciliation failed", entries[0].Message)
	fields := entries[0].ContextMap()
	require.Equal(t, err.Error(), fields["error"])
	// Projection keys have unexported fields that JSON reflection would omit.
	require.Contains(t, fields["key"], "mode:apply")
	require.Contains(t, fields["key"], "rackName:rack")
	require.Contains(t, fields["key"], "nodeIndex:2")
}

func TestProcessNextLogsRoutineCacheRetriesAtDebug(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	for _, routine := range []error{
		sgpuinventory.ErrRackCacheStale, sgpuinventory.ErrRackSpecChanged, sgpuinventory.ErrAllocationInputChanged,
		sgpustatus.ErrManifestBehind, sgpuprojection.ErrNodeCacheStale,
	} {
		core, logs := observer.New(zap.DebugLevel)
		restore := zap.ReplaceGlobals(zap.New(core))
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		queue.Add("inventory")

		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, string) error {
			return fmt.Errorf("%w for inventory %q", routine, "inventory")
		}))

		require.Equal(t, 1, queue.NumRequeues("inventory"), "a routine retry is still rate limited")
		require.Empty(t, logs.FilterLevelExact(zap.ErrorLevel).All(), "a routine retry is not a failure")
		requeued := logs.FilterMessage("Controller reconciliation requeued").All()
		require.Len(t, requeued, 1)
		require.Equal(t, zap.DebugLevel, requeued[0].Level)
		queue.ShutDown()
		restore()
	}
}

func TestProcessNextWarnsAboutARoutineRetryThatLasts(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	t.Cleanup(queue.ShutDown)
	start := time.Unix(100, 0)
	now := start
	retries := newRetryLog(func() time.Time { return now })
	var result error
	reconcile := func(context.Context, string) error { return result }

	for _, step := range lastingRetrySteps() {
		now, result = start.Add(step.at), step.err
		// Hand the key back at once, as an event does.
		queue.Add("rack")
		require.True(t, processNext(t.Context(), queue, retries, reconcile))
	}

	requireWarnOnceTheRetryLasts(t, logs)
}

func TestProcessNextStatusWarnsAboutARoutineRetryThatLasts(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	start := time.Unix(100, 0)
	now := start
	queues.retries = newRetryLog(func() time.Time { return now })
	var result error
	controller := &Controller{
		queues:          queues,
		reconcileStatus: func(context.Context, statusKey) error { return result },
	}
	key := statusKey{kind: statusRack, name: "rack", uid: "rack-uid"}

	for _, step := range lastingRetrySteps() {
		now, result = start.Add(step.at), step.err
		// Hand the key back at once, as an event does.
		queues.status.Add(key)
		require.True(t, controller.processNextStatus(t.Context()))
	}

	requireWarnOnceTheRetryLasts(t, logs)
}

type retryStep struct {
	at  time.Duration
	err error
}

// lastingRetrySteps fail a key at once and again stuckRetryInterval later.
// Another interval later it succeeds and fails again, which would warn once
// more if the success did not end the retry.
func lastingRetrySteps() []retryStep {
	behind := fmt.Errorf("update rack %q status: %w", "rack", sgpustatus.ErrManifestBehind)
	return []retryStep{
		{at: 0, err: behind},
		{at: stuckRetryInterval, err: behind},
		{at: 2 * stuckRetryInterval},
		{at: 2 * stuckRetryInterval, err: behind},
	}
}

func requireWarnOnceTheRetryLasts(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()

	requeued := logs.FilterMessage("Controller reconciliation requeued").All()
	require.Len(t, requeued, 3)
	require.Equal(t, zap.DebugLevel, requeued[0].Level)
	require.Equal(t, zap.WarnLevel, requeued[1].Level, "the retry has lasted the interval")
	require.Equal(t, int64(2), requeued[1].ContextMap()["requeues"])
	require.Equal(t, stuckRetryInterval, requeued[1].ContextMap()["retryingFor"])
	require.Equal(t, zap.DebugLevel, requeued[2].Level, "a success ends the retry")
	require.Empty(t, logs.FilterLevelExact(zap.ErrorLevel).All(), "a routine retry is not a failure")
}

func TestProcessNextStatusLogsReconciliationFailureToGlobalLogger(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.ErrorLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	err := errors.New("status update failed")
	controller := &Controller{
		queues:          queues,
		reconcileStatus: func(context.Context, statusKey) error { return err },
	}
	key := testInventoryStatusKey()
	queues.addStatus(key)

	require.True(t, controller.processNextStatus(t.Context()))

	entries := logs.All()
	require.Len(t, entries, 1)
	require.Equal(t, zap.ErrorLevel, entries[0].Level)
	require.Equal(t, "Controller reconciliation failed", entries[0].Message)
	fields := entries[0].ContextMap()
	require.Equal(t, err.Error(), fields["error"])
	require.Contains(t, fields["key"], "kind:inventory")
	require.Contains(t, fields["key"], "name:"+key.name)
	require.Contains(t, fields["key"], "uid:"+string(key.uid))
}

func TestProcessNextDistinguishesRequestTimeoutFromCallerShutdown(t *testing.T) {
	t.Run("request timeout retries while caller remains active", func(t *testing.T) {
		queue := workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemFastSlowRateLimiter[string](0, 0, 1),
		)
		t.Cleanup(queue.ShutDown)
		queue.Add("key")

		require.True(t, processNext(t.Context(), queue, newRetryLog(time.Now), func(context.Context, string) error {
			return context.DeadlineExceeded
		}))
		require.Equal(t, 1, queue.NumRequeues("key"))
	})

	t.Run("caller cancellation never requeues a deadline", func(t *testing.T) {
		queue := workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemFastSlowRateLimiter[string](0, 0, 1),
		)
		t.Cleanup(queue.ShutDown)
		queue.Add("key")
		ctx, cancel := context.WithCancel(t.Context())

		require.True(t, processNext(ctx, queue, newRetryLog(time.Now), func(context.Context, string) error {
			cancel()
			return context.DeadlineExceeded
		}))
		require.Zero(t, queue.NumRequeues("key"))
		require.Zero(t, queue.Len())
	})
}

func TestProcessNextStopsBeforeReconcilingCanceledBacklog(t *testing.T) {
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemFastSlowRateLimiter[string](0, 0, 1),
	)
	t.Cleanup(queue.ShutDown)
	queue.AddRateLimited("key")
	require.Eventually(t, func() bool { return queue.Len() == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reconciled := false
	require.False(t, processNext(ctx, queue, newRetryLog(time.Now), func(context.Context, string) error {
		reconciled = true
		return nil
	}))
	require.False(t, reconciled)
	require.Zero(t, queue.NumRequeues("key"))

	queue.Add("key")
	require.Equal(t, 1, queue.Len(), "the canceled item must be marked done")
}

func TestStatusIntervalOptionsPreserveLegacyConstructionAndRejectInvalidBounds(t *testing.T) {
	legacy := Options{Workers: 1, StatusDebounce: 100 * time.Millisecond}
	require.NoError(t, legacy.validate())
	require.Equal(t, time.Second, legacy.statusProgressInterval())

	invalid := legacy
	invalid.StatusProgressInterval = 50 * time.Millisecond
	require.ErrorContains(t, invalid.validate(), "shorter than status debounce")
}

func TestProcessNextStatusKeepsExistingRateLimitedRetry(t *testing.T) {
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemFastSlowRateLimiter[statusKey](0, 0, 1),
	)
	statuses := newStatusCoalescer(queue, 0, time.Second, realStatusScheduler{})
	t.Cleanup(func() {
		statuses.shutdown()
		queue.ShutDown()
	})
	controller := &Controller{
		queues:          &queues{status: queue, statuses: statuses, retries: newRetryLog(time.Now)},
		reconcileStatus: func(context.Context, statusKey) error { return errors.New("retry") },
	}
	key := testInventoryStatusKey()
	statuses.dirty(key)

	require.True(t, controller.processNextStatus(t.Context()))
	require.Equal(t, 1, queue.NumRequeues(key))
	require.Equal(t, 1, queue.Len())

	controller.reconcileStatus = func(context.Context, statusKey) error { return nil }
	require.True(t, controller.processNextStatus(t.Context()))
	require.Zero(t, queue.NumRequeues(key))
}

func TestProcessNextStatusStopsBeforeReconcilingCanceledBacklog(t *testing.T) {
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemFastSlowRateLimiter[statusKey](0, 0, 1),
	)
	statuses := newStatusCoalescer(queue, testStatusDebounce, testStatusProgress, realStatusScheduler{})
	t.Cleanup(func() {
		statuses.shutdown()
		queue.ShutDown()
	})
	controller := &Controller{
		queues: &queues{status: queue, statuses: statuses, retries: newRetryLog(time.Now)},
	}
	key := testInventoryStatusKey()
	queue.AddRateLimited(key)
	require.Eventually(t, func() bool { return queue.Len() == 1 }, time.Second, time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reconciled := false
	controller.reconcileStatus = func(context.Context, statusKey) error {
		reconciled = true
		return nil
	}
	require.False(t, controller.processNextStatus(ctx))
	require.False(t, reconciled)
	require.Zero(t, queue.NumRequeues(key))

	queue.Add(key)
	require.Equal(t, 1, queue.Len(), "the canceled status item must be marked done")
}

func TestHandlerRegistrationTracksInitialEventDelivery(t *testing.T) {
	watcher := watch.NewRaceFreeFake()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid"}}
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return &corev1.NodeList{
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []corev1.Node{node},
			}, nil
		},
		WatchFuncWithContext: func(_ context.Context, options metav1.ListOptions) (watch.Interface, error) {
			if options.SendInitialEvents != nil && *options.SendInitialEvents {
				go func() {
					watcher.Add(node.DeepCopy())
					watcher.Action(watch.Bookmark, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
						ResourceVersion: "1", Annotations: map[string]string{metav1.InitialEventsAnnotationKey: "true"},
					}})
				}()
			}
			return watcher, nil
		},
	}, &corev1.Node{}, 0, cache.Indexers{})

	handling := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	registration, err := addHandler(informer, cache.ResourceEventHandlerFuncs{AddFunc: func(any) {
		close(handling)
		<-release
	}})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		informer.RunWithContext(ctx)
	}()
	t.Cleanup(func() {
		releaseHandler()
		cancel()
		watcher.Stop()
		<-done
	})

	require.Eventually(t, informer.HasSynced, time.Second, time.Millisecond)
	select {
	case <-handling:
	case <-time.After(time.Second):
		t.Fatal("initial event was not delivered")
	}
	require.False(t, registration.HasSynced(), "handler sync must wait until its initial callback returns")
	releaseHandler()
	require.Eventually(t, registration.HasSynced, time.Second, time.Millisecond)
}

func TestRunCachesPublishesReadinessUntilCancellation(t *testing.T) {
	controller := newTestController()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- controller.RunCaches(ctx) }()

	select {
	case <-controller.CachesSynced():
	case <-time.After(time.Second):
		t.Fatal("cache synchronization was not published")
	}
	require.True(t, controller.CacheReady())
	cancel()
	require.NoError(t, <-done)
	require.False(t, controller.CacheReady())
}

func TestRunCachesFailsClosedWhenCacheSyncFails(t *testing.T) {
	controller := newTestController()
	controller.waitForCacheSync = func(context.Context) bool { return false }
	err := controller.RunCaches(t.Context())
	require.ErrorContains(t, err, "cache sync")
	require.False(t, controller.CacheReady())
}

func TestRunLeaderRequiresSynchronizedCaches(t *testing.T) {
	controller := newTestController()
	err := controller.RunLeader(t.Context())
	require.ErrorIs(t, err, ErrCacheNotReady)
	require.False(t, controller.LeaderReady())
}

type removeTrackingInformer struct {
	cache.SharedIndexInformer
	removeStarted chan struct{}
	removeOnce    sync.Once
}

func (i *removeTrackingInformer) RemoveEventHandler(handle cache.ResourceEventHandlerRegistration) error {
	i.removeOnce.Do(func() { close(i.removeStarted) })
	return i.SharedIndexInformer.RemoveEventHandler(handle)
}

type getTrackingStringQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	started chan struct{}
	once    sync.Once
}

func (q *getTrackingStringQueue) Get() (string, bool) {
	q.once.Do(func() { close(q.started) })
	return q.TypedRateLimitingInterface.Get()
}

//nolint:cyclop // The regression test observes each asynchronous cancellation and drain boundary.
func TestRunLeaderCancellationDuringHandlerReplayStopsWithoutWorkers(t *testing.T) {
	watcher := watch.NewRaceFreeFake()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid"}}
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return &corev1.NodeList{
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []corev1.Node{node},
			}, nil
		},
		WatchFuncWithContext: func(_ context.Context, options metav1.ListOptions) (watch.Interface, error) {
			if options.SendInitialEvents != nil && *options.SendInitialEvents {
				go func() {
					watcher.Add(node.DeepCopy())
					watcher.Action(watch.Bookmark, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
						ResourceVersion: "1", Annotations: map[string]string{metav1.InitialEventsAnnotationKey: "true"},
					}})
				}()
			}
			return watcher, nil
		},
	}, &corev1.Node{}, 0, cache.Indexers{})

	informerCtx, cancelInformer := context.WithCancel(t.Context())
	informerDone := make(chan struct{})
	go func() {
		defer close(informerDone)
		informer.RunWithContext(informerCtx)
	}()
	t.Cleanup(func() {
		cancelInformer()
		watcher.Stop()
		<-informerDone
	})
	require.Eventually(t, informer.HasSynced, time.Second, time.Millisecond)

	handling := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	var handlerCalls atomic.Int32
	trackedInformer := &removeTrackingInformer{
		SharedIndexInformer: informer,
		removeStarted:       make(chan struct{}),
	}
	controller := newTestController()
	controller.cacheReady.Store(true)
	controller.leaderHandlers = []handlerSpec{{
		informer: trackedInformer,
		handler: cache.ResourceEventHandlerFuncs{AddFunc: func(any) {
			if handlerCalls.Add(1) == 1 {
				close(handling)
				<-release
			}
		}},
	}}
	workerStarted := make(chan struct{})
	controller.queues.inventories = &getTrackingStringQueue{
		TypedRateLimitingInterface: controller.queues.inventories,
		started:                    workerStarted,
	}

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderStopped := make(chan struct{})
	var leaderErr error
	go func() {
		defer close(leaderStopped)
		leaderErr = controller.RunLeader(leaderCtx)
	}()
	t.Cleanup(func() {
		cancelLeader()
		releaseHandler()
		select {
		case <-leaderStopped:
		case <-time.After(time.Second):
			t.Error("RunLeader did not stop")
		}
	})

	select {
	case <-handling:
	case <-time.After(time.Second):
		t.Fatal("leader handler replay did not start")
	}
	require.False(t, controller.LeaderReady())
	cancelLeader()
	select {
	case <-trackedInformer.removeStarted:
	case <-time.After(time.Second):
		t.Fatal("canceled handler replay was not shut down")
	}
	select {
	case <-workerStarted:
		t.Fatal("workers started while handler replay was incomplete")
	default:
	}

	releaseHandler()
	select {
	case <-leaderStopped:
	case <-time.After(time.Second):
		t.Fatal("RunLeader did not return after handler drain")
	}
	require.ErrorIs(t, leaderErr, context.Canceled)
	require.False(t, controller.LeaderReady())
	require.True(t, controller.queues.inventories.ShuttingDown())
	require.True(t, controller.queues.groups.ShuttingDown())
	require.True(t, controller.queues.projections.ShuttingDown())
	require.True(t, controller.queues.status.ShuttingDown())
	select {
	case <-workerStarted:
		t.Fatal("workers started after canceled handler replay")
	default:
	}

	watcher.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "later", UID: "later-uid"}})
	require.Never(t, func() bool { return handlerCalls.Load() > 1 }, 100*time.Millisecond, time.Millisecond,
		"handler remained attached after RunLeader returned")
}

func TestRunLeaderCancelsAndWaitsForWorkers(t *testing.T) {
	controller := newTestController()
	controller.cacheReady.Store(true)
	started := make(chan struct{})
	finished := make(chan struct{})
	controller.reconcileInventory = func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		close(finished)
		return context.Cause(ctx)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- controller.RunLeader(ctx) }()
	require.Eventually(t, controller.LeaderReady, time.Second, time.Millisecond)
	controller.queues.inventories.Add("inventory")
	require.Eventually(t, func() bool {
		select {
		case <-started:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	select {
	case <-finished:
	default:
		t.Fatal("RunLeader returned before its worker stopped")
	}
	require.False(t, controller.LeaderReady())
	require.Zero(t, controller.queues.inventories.NumRequeues("inventory"))
}

func TestFilteredNodeListWatchUsesServerSideSelector(t *testing.T) {
	for _, selector := range []string{eligibleNodeSelector(), recordedNodeSelector()} {
		nodes := &recordingNodeAPI{watcher: watch.NewFake()}
		listWatch := newFilteredNodeListWatch(nodes, selector)
		_, err := listWatch.ListWithContext(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		watcher, err := listWatch.WatchWithContext(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		watcher.Stop()
		require.Equal(t, []string{selector, selector}, nodes.selectors())
	}
	require.Equal(t, allocate.EligibleNodeLabel+"=true", eligibleNodeSelector())
	require.Equal(t,
		sgpumetadata.AssignmentRecordedLabel+"=true,"+allocate.EligibleNodeLabel+"!=true", recordedNodeSelector())
}

func TestNodeWatchesKeepANodeWithAnAssignmentThatLosesTheEligibleLabel(t *testing.T) {
	eligible, err := labels.Parse(eligibleNodeSelector())
	require.NoError(t, err)
	recorded, err := labels.Parse(recordedNodeSelector())
	require.NoError(t, err)

	tests := []struct {
		name          string
		labels        map[string]string
		eligibleWatch bool
		recordedWatch bool
	}{
		{name: "an eligible Node", labels: map[string]string{allocate.EligibleNodeLabel: "true"}, eligibleWatch: true},
		{
			name: "an eligible Node with an assignment",
			labels: map[string]string{
				allocate.EligibleNodeLabel: "true", sgpumetadata.AssignmentRecordedLabel: "true",
			},
			eligibleWatch: true,
		},
		{
			name:          "a Node with an assignment that lost the eligible label",
			labels:        map[string]string{sgpumetadata.AssignmentRecordedLabel: "true"},
			recordedWatch: true,
		},
		{
			name: "a Node with an assignment and another eligible value",
			labels: map[string]string{
				allocate.EligibleNodeLabel: "false", sgpumetadata.AssignmentRecordedLabel: "true",
			},
			recordedWatch: true,
		},
		{name: "a Node that Mokka never assigned", labels: map[string]string{"pool": "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.eligibleWatch, eligible.Matches(labels.Set(tt.labels)))
			require.Equal(t, tt.recordedWatch, recorded.Matches(labels.Set(tt.labels)))
		})
	}
}

func TestCompactNodeObjectRetainsOnlyControllerReadSurface(t *testing.T) {
	deleting := metav1.NewTime(time.Unix(100, 0))
	node := testNode()
	node.CreationTimestamp = metav1.NewTime(time.Unix(50, 0))
	node.DeletionTimestamp = &deleting
	node.Annotations = map[string]string{
		sgpumetadata.AssignmentAnnotation: "assignment",
		"foreign":                         "large-unrelated-value",
	}
	setNodeManagedFields(node, sgpuprojection.FieldManager,
		[]string{sgpumetadata.CliqueLabel}, []string{sgpumetadata.AssignmentAnnotation})
	setNodeManagedFields(node, "foreign-controller", []string{sgpumetadata.AssignedLabel}, nil)
	node.ManagedFields[1].FieldsV1 = metav1.NewFieldsV1(
		`{"f:metadata":{"f:labels":{"f:` + sgpumetadata.AssignedLabel + `":{}}},"f:spec":{"f:podCIDR":{}}}`,
	)
	node.ManagedFields = append(node.ManagedFields, metav1.ManagedFieldsEntry{
		Manager: "unrelated-controller", Operation: metav1.ManagedFieldsOperationUpdate,
		APIVersion: "v1", FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:podCIDRs":{}}}`),
	})
	node.Spec.PodCIDR = "10.0.0.0/24"
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}

	object, err := compactNodeObject(node)
	require.NoError(t, err)
	compact, ok := object.(*corev1.Node)
	require.True(t, ok)
	require.Equal(t, node.Name, compact.Name)
	require.Equal(t, node.UID, compact.UID)
	require.Equal(t, node.ResourceVersion, compact.ResourceVersion)
	require.Equal(t, node.CreationTimestamp, compact.CreationTimestamp)
	require.Equal(t, node.DeletionTimestamp, compact.DeletionTimestamp)
	require.Equal(t, node.Labels, compact.Labels)
	require.Equal(t, "assignment", compact.Annotations[sgpumetadata.AssignmentAnnotation])
	require.Len(t, compact.Annotations, 1)
	require.Len(t, compact.ManagedFields, 2)
	require.Equal(t, sgpuprojection.FieldManager, compact.ManagedFields[0].Manager)
	require.Equal(t, "foreign-controller", compact.ManagedFields[1].Manager)
	require.NotContains(t, compact.ManagedFields[1].FieldsV1.GetRawString(), "podCIDR")
	require.Empty(t, compact.Spec)
	require.Empty(t, compact.Status)
}

func TestDiscoveryLabelReleaseWakesExactCleanupOnBothNodeWatches(t *testing.T) {
	t.Parallel()
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	router := newEventRouter(nil, racks, nodecatalog.New(), newPlacementRegistry(), queues)
	node := testNode()
	rack := testRack(node)
	rack.Spec.NodeType = mokkav1alpha1.NodeTypeKWOK
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 4
	require.NoError(t, racks.Add(rack))
	pending := sgpurelease.Cleanup{
		RackName: "rack", RackUID: "rack-uid", AssignmentGeneration: 4, Reason: sgpurelease.InventoryDeleting,
		Binding: allocate.Binding{
			Coordinate: allocate.Coordinate{Group: testGroupKey()},
			Node:       allocate.NodeReference{Name: "node", UID: "node-uid"},
		},
	}
	router.pendingCleanup = func(key sgpurelease.Cleanup) (sgpurelease.Cleanup, bool) {
		key.Reason = pending.Reason
		return pending, key == pending
	}
	tombstone, err := sgpuassignment.EncodeTombstone(node.UID, 5)
	require.NoError(t, err)
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: tombstone}
	node.Labels[sgpumetadata.AssignmentRecordedLabel] = "true"
	node.Labels[sgpumetadata.GPUProductLabel] = "A100"
	// A co-owner keeps the value unchanged after the publisher releases it.
	setNodeManagedFields(node, "another-writer", []string{sgpumetadata.GPUProductLabel}, nil)
	compact, err := compactNodeObject(node)
	require.NoError(t, err)
	clean := compact.(*corev1.Node)
	setNodeManagedFields(node, sgpumetadata.KWOKFieldManager, []string{sgpumetadata.GPUProductLabel, "unrelated"}, nil)
	compact, err = compactNodeObject(node)
	require.NoError(t, err)
	owned := compact.(*corev1.Node)
	require.True(t, sgpuprojection.ManagerOwnsLabel(owned, sgpumetadata.KWOKFieldManager, sgpumetadata.GPUProductLabel))
	require.False(t, sgpuprojection.ManagerOwnsLabel(owned, sgpumetadata.KWOKFieldManager, "unrelated"))

	want := projectionKey{mode: projectionCleanup, cleanup: pending}
	router.nodeUpdate(owned, clean)
	require.Contains(t, drainQueue(queues.projections), want)
	drainQueue(queues.status)

	delete(owned.Labels, allocate.EligibleNodeLabel)
	delete(clean.Labels, allocate.EligibleNodeLabel)
	recorded := router.recordedNodeHandler()
	recorded.OnAdd(owned, false)
	require.Empty(t, drainQueue(queues.projections))
	require.Equal(t, []statusKey{{kind: statusRack, name: "rack", uid: "rack-uid"}}, drainQueue(queues.status))
	recorded.OnUpdate(owned, clean)
	require.Equal(t, []projectionKey{want}, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))
	require.Empty(t, drainQueue(queues.groups))
	withoutAssignment := clean.DeepCopy()
	delete(withoutAssignment.Annotations, sgpumetadata.AssignmentAnnotation)
	recorded.OnUpdate(owned, withoutAssignment)
	require.Equal(t, []projectionKey{want}, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))
	recorded.OnDelete(cache.DeletedFinalStateUnknown{Key: node.Name, Obj: owned})
	require.Equal(t, []projectionKey{want}, drainQueue(queues.projections))

	// A late update cannot release a newer binding with the same name and UID.
	rebound := rack.DeepCopy()
	rebound.Spec.Nodes[0].NodeRef.AssignmentGeneration++
	require.NoError(t, racks.Update(rebound))
	recorded.OnAdd(clean, false)
	require.Empty(t, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))
}

func TestNodeSpecUpdateDoesNotRouteAllocationWork(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	registry.replace(testInventory())
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	oldNode := testNode()
	current := oldNode.DeepCopy()
	current.ResourceVersion = "2"
	current.Spec.Unschedulable = true
	current.Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
	router.nodeUpdate(oldNode, current)

	require.Empty(t, drainQueue(queues.groups))
	require.Empty(t, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))
}

func TestTerminatingNodeUpdateRoutesAllocationWork(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	registry.replace(testInventory())
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	oldNode := testNode()
	terminating := oldNode.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	router.nodeUpdate(oldNode, terminating)

	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
}

func TestSingleNodeEventDoesNotListFromAPI(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	registry.replace(testInventory())
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)
	nodes := &recordingNodeAPI{}

	router.nodeAdd(testNode())
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	require.Zero(t, nodes.listCalls(), "event routing must use cached selectors and indexes")
}

func TestProjectedLabelEventsDoNotRouteInvalidPlacement(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	inventory := testInventory()
	inventory.Spec.RackGroups[0].Placement.NodeSelector = &mokkav1alpha1.RackNodeSelector{MatchLabels: map[string]string{
		sgpumetadata.AssignedLabel: "true",
	}}
	registry.replace(inventory)
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	oldNode := testNode()
	projected := oldNode.DeepCopy()
	projected.ResourceVersion = "2"
	projected.Labels[sgpumetadata.AssignedLabel] = "true"
	projected.Labels[sgpumetadata.CliqueLabel] = "fabric.0"
	projected.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: `{}`}
	router.nodeUpdate(oldNode, projected)

	require.Empty(t, drainQueue(queues.groups), "invalid placement must not react to projection-owned label membership")
	require.Empty(t, drainQueue(queues.projections))
	require.Empty(t, drainQueue(queues.status))

	unchangedProjection := projected.DeepCopy()
	unchangedProjection.ResourceVersion = "3"
	router.nodeUpdate(projected, unchangedProjection)
	require.Zero(t, queues.groups.Len())
	require.Zero(t, queues.projections.Len())
	require.Zero(t, queues.status.Len())
}

func TestProjectedMetadataEventDoesNotReapplyExactBinding(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	inventory := testInventory()
	registry.replace(inventory)
	node := testNode()
	rack := testRack(node)
	rack.Spec.Identity.FabricUUID = "fabric"
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 1
	require.NoError(t, racks.Add(rack))
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	projected := node.DeepCopy()
	projected.ResourceVersion = "2"
	projected.Labels[sgpumetadata.AssignedLabel] = "true"
	projected.Labels[sgpumetadata.CliqueLabel] = "fabric.0"
	projected.Labels[sgpumetadata.AssignmentRecordedLabel] = "true"
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], 1)
	require.NoError(t, err)
	projected.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
	setNodeManagedFields(projected, sgpuprojection.FieldManager, sgpumetadata.ProjectionLabelKeys(),
		[]string{sgpumetadata.AssignmentAnnotation})
	router.nodeUpdate(node, projected)
	require.Empty(t, drainQueue(queues.groups))
	require.Empty(t, drainQueue(queues.projections), "the successful projection event must not enqueue itself")
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: "inventory", uid: "inventory-uid"},
		{kind: statusRack, name: "rack", uid: "rack-uid"},
	}, drainQueue(queues.status), "cached projection metadata must publish its durable status input")

	damaged := projected.DeepCopy()
	damaged.ResourceVersion = "3"
	delete(damaged.Labels, sgpumetadata.AssignedLabel)
	router.nodeUpdate(projected, damaged)
	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	require.Equal(t, []projectionKey{{mode: projectionApply, rackName: rack.Name, nodeIndex: 0}}, drainQueue(queues.projections),
		"external removal of "+sgpumetadata.AssignedLabel+" must enqueue repair")
}

func TestForeignProjectionCoOwnerEventRoutesExactBinding(t *testing.T) {
	inventories := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
	queues := newQueues(0)
	t.Cleanup(queues.shutdown)
	registry := newPlacementRegistry()
	registry.replace(testInventory())
	node := testNode()
	rack := testRack(node)
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 1
	require.NoError(t, racks.Add(rack))
	router := newEventRouter(inventories, racks, nodecatalog.New(), registry, queues)

	projected := node.DeepCopy()
	projected.ResourceVersion = "2"
	projected.Labels[sgpumetadata.AssignedLabel] = "true"
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], 1)
	require.NoError(t, err)
	projected.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
	setNodeManagedFields(projected, sgpuprojection.FieldManager,
		[]string{sgpumetadata.AssignedLabel}, []string{sgpumetadata.AssignmentAnnotation})
	coOwned := projected.DeepCopy()
	coOwned.ResourceVersion = "3"
	setNodeManagedFields(coOwned, "foreign-controller", nil, []string{sgpumetadata.AssignmentAnnotation})

	router.nodeUpdate(projected, coOwned)

	require.Equal(t, []allocate.RackGroupKey{testGroupKey()}, drainQueue(queues.groups))
	require.Equal(t, []projectionKey{{mode: projectionApply, rackName: rack.Name, nodeIndex: 0}}, drainQueue(queues.projections))
	require.ElementsMatch(t, []statusKey{
		{kind: statusInventory, name: "inventory", uid: "inventory-uid"},
		{kind: statusRack, name: "rack", uid: "rack-uid"},
	}, drainQueue(queues.status))
}

func newTestController() *Controller {
	return &Controller{
		options:             Options{Workers: 1},
		queues:              newQueues(0),
		cachesSynced:        make(chan struct{}),
		waitForCacheSync:    func(context.Context) bool { return true },
		reconcileInventory:  func(context.Context, string) error { return nil },
		reconcileGroup:      func(context.Context, allocate.RackGroupKey) error { return nil },
		reconcileProjection: func(context.Context, projectionKey) error { return nil },
		reconcileStatus:     func(context.Context, statusKey) error { return nil },
	}
}

func runControllerForTest(ctx context.Context, controller *Controller) error {
	cacheCtx, cancelCaches := context.WithCancel(ctx)
	cacheDone := make(chan error, 1)
	go func() { cacheDone <- controller.RunCaches(cacheCtx) }()
	select {
	case <-controller.CachesSynced():
	case err := <-cacheDone:
		cancelCaches()
		return err
	case <-ctx.Done():
		cancelCaches()
		return <-cacheDone
	}
	leaderErr := controller.RunLeader(ctx)
	cancelCaches()
	return errors.Join(leaderErr, <-cacheDone)
}

func testInventory() *mokkav1alpha1.SGPUInventory {
	return &mokkav1alpha1.SGPUInventory{
		ObjectMeta: metav1.ObjectMeta{Name: "inventory", UID: "inventory-uid", ResourceVersion: "1"},
		Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
			ID: "group", Count: 1,
			ProfileRef: mokkav1alpha1.ProfileReference{Name: "profile"},
			Placement:  &mokkav1alpha1.RackPlacement{NodeSelector: &mokkav1alpha1.RackNodeSelector{MatchLabels: map[string]string{"pool": "a"}}},
		}}},
	}
}

func testNode() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node", UID: "node-uid", ResourceVersion: "1",
		Labels: map[string]string{allocate.EligibleNodeLabel: "true", "pool": "a"},
	}}
}

func testRack(node *corev1.Node) *mokkav1alpha1.SGPURack {
	controller := true
	return &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rack", UID: "rack-uid", ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPUInventory",
				Name: "inventory", UID: "inventory-uid", Controller: &controller,
			}},
		},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: "inventory", UID: "inventory-uid"},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "group"},
			Nodes: []mokkav1alpha1.SGPURackNode{{
				Index: 0, NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: node.Name, UID: node.UID},
			}},
		},
	}
}

func testGroupKey() allocate.RackGroupKey {
	return allocate.RackGroupKey{InventoryName: "inventory", InventoryUID: "inventory-uid", RackGroup: "group"}
}

func setNodeManagedFields(node *corev1.Node, manager string, labelKeys, annotationKeys []string) {
	metadataFields := make(map[string]any)
	if len(labelKeys) > 0 {
		fields := make(map[string]any, len(labelKeys))
		for _, key := range labelKeys {
			fields["f:"+key] = map[string]any{}
		}
		metadataFields["f:labels"] = fields
	}
	if len(annotationKeys) > 0 {
		fields := make(map[string]any, len(annotationKeys))
		for _, key := range annotationKeys {
			fields["f:"+key] = map[string]any{}
		}
		metadataFields["f:annotations"] = fields
	}
	raw, err := json.Marshal(map[string]any{"f:metadata": metadataFields})
	if err != nil {
		panic(err)
	}
	node.ManagedFields = append(node.ManagedFields, metav1.ManagedFieldsEntry{
		Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1",
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(string(raw)),
	})
}

func drainQueue[T comparable](queue workqueue.TypedRateLimitingInterface[T]) []T {
	values := make([]T, 0, queue.Len())
	for queue.Len() > 0 {
		value, shutdown := queue.Get()
		if shutdown {
			break
		}
		queue.Done(value)
		queue.Forget(value)
		values = append(values, value)
	}
	return values
}

type recordingNodeAPI struct {
	corev1client.NodeInterface
	mu      sync.Mutex
	opts    []metav1.ListOptions
	watcher watch.Interface
}

func (r *recordingNodeAPI) List(_ context.Context, opts metav1.ListOptions) (*corev1.NodeList, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opts = append(r.opts, opts)
	return &corev1.NodeList{}, nil
}

func (r *recordingNodeAPI) Watch(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opts = append(r.opts, opts)
	return r.watcher, nil
}

func (r *recordingNodeAPI) selectors() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]string, 0, len(r.opts))
	for _, opts := range r.opts {
		result = append(result, opts.LabelSelector)
	}
	return result
}

func (r *recordingNodeAPI) listCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.opts)
}
