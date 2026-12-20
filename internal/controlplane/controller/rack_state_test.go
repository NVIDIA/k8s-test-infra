// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
	mokkalisters "github.com/NVIDIA/k8s-test-infra/pkg/generated/listers/api/v1alpha1"
)

func TestRackStateResolvesARackToItsStateNotReadyOrNotFound(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *rackStateFixture, *RackStateRequest)
		// want is nil for a served rack; cause is the compiler's reason for
		// a rack that is not ready.
		want, cause error
		releasing   bool
	}{
		{
			name:   "the exact rack at the requested published generation",
			mutate: func(*testing.T, *rackStateFixture, *RackStateRequest) {},
		},
		{
			name:   "a lower requested minimum",
			mutate: func(_ *testing.T, _ *rackStateFixture, request *RackStateRequest) { request.MinPublishedGeneration = 1 },
		},
		{
			name:   "an unknown rack",
			mutate: func(_ *testing.T, _ *rackStateFixture, request *RackStateRequest) { request.Name = "unknown" },
			want:   ErrRackNotFound,
		},
		{
			name:   "a rack recreated under another UID",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.rack.UID = "recreated-uid" },
			want:   ErrRackNotFound,
		},
		{
			name:   "a published generation below the requested minimum",
			mutate: func(_ *testing.T, _ *rackStateFixture, request *RackStateRequest) { request.MinPublishedGeneration = 6 },
			want:   ErrRackNotReady,
		},
		{
			name:   "a rack the leader has not published",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.rack.Status.Published = nil },
			want:   ErrRackNotReady,
		},
		{
			name:   "a spec the published state does not cover",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.rack.Generation++ },
			want:   ErrRackNotReady, cause: rackstate.ErrNotPublished,
		},
		{
			name:   "an inventory edited after the publication",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.inventory.Generation++ },
			want:   ErrRackNotReady, cause: rackstate.ErrNotPublished,
		},
		{
			name:   "a profile the cache lacks",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.profile = nil },
			want:   ErrRackNotReady, cause: rackstate.ErrNotPublished,
		},
		{
			name: "a published policy the cache lacks",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) {
				f.rack.Status.Published.AcceptedPolicies = []mokkav1alpha1.SGPURackDependency{{UID: "deleted-uid", Generation: 1}}
			},
			want: ErrRackNotReady, cause: rackstate.ErrNotPublished,
		},
		// The rack holds the binding, so the Node's own state can't refuse
		// the rack.
		{
			name:   "a bound Node the cache lacks",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.node = nil },
		},
		{
			name:   "a bound Node that does not publish its binding yet",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.node.Annotations = nil },
		},
		{
			name:   "another Node instance under the binding's name",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) { f.node.UID = "replacement-uid" },
		},
		{
			name:   "a Node whose minimum the cached rack has not reached",
			mutate: func(t *testing.T, f *rackStateFixture, _ *RackStateRequest) { publishBinding(t, f.node, f.rack, 6) },
		},
		{
			name: "a bound Node that lost the eligible label",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) {
				delete(f.node.Labels, allocate.EligibleNodeLabel)
			},
		},
		{
			name: "a releasing Node that lost the eligible label",
			mutate: func(t *testing.T, f *rackStateFixture, _ *RackStateRequest) {
				delete(f.node.Labels, allocate.EligibleNodeLabel)
				releaseOnNode(t, f.node, 3)
			},
			releasing: true,
		},
		{
			name: "a bound Node that lost the eligible and the recorded labels",
			mutate: func(_ *testing.T, f *rackStateFixture, _ *RackStateRequest) {
				delete(f.node.Labels, allocate.EligibleNodeLabel)
				delete(f.node.Labels, sgpumetadata.AssignmentRecordedLabel)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRackStateFixture(t)
			request := RackStateRequest{Name: f.rack.Name, UID: f.rack.UID, MinPublishedGeneration: 5}
			tt.mutate(t, &f, &request)
			controller := &Controller{rackStates: f.view(t)}
			controller.cacheReady.Store(true)

			state, err := controller.RackState(request)

			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				if tt.cause != nil {
					require.ErrorIs(t, err, tt.cause)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.rack.UID, state.Rack.UID)
			require.Equal(t, int64(5), state.Rack.PublishedGeneration)
			slot := state.Nodes[0]
			require.Equal(t, tt.releasing, slot.Releasing)
			if tt.releasing {
				require.Equal(t, int64(3), slot.NodeRef.AssignmentGeneration, "the slot names its Node at the tombstone's generation")
				require.Empty(t, slot.GPUs)
				return
			}
			require.Equal(t, f.rack.Spec.Nodes[0].NodeRef, slot.NodeRef)
			require.Len(t, slot.GPUs, 1)
		})
	}
}

func TestRackStateTakesTheNewerCopyOfANodeThatMovesBetweenWatches(t *testing.T) {
	f := newRackStateFixture(t)
	bound := f.node.DeepCopy()
	released := f.node.DeepCopy()
	delete(released.Labels, allocate.EligibleNodeLabel)
	releaseOnNode(t, released, 3)
	replaced := f.node.DeepCopy()
	replaced.UID = "replacement-uid"
	releaseOnNode(t, replaced, 7)

	tests := []struct {
		name               string
		eligible, recorded []*corev1.Node
		releasing          bool
	}{
		{name: "the eligible watch still holds the bound copy", eligible: []*corev1.Node{bound}, recorded: []*corev1.Node{released}, releasing: true},
		{name: "the recorded watch still holds the bound copy", eligible: []*corev1.Node{released}, recorded: []*corev1.Node{bound}, releasing: true},
		{name: "a copy of another Node instance", eligible: []*corev1.Node{bound}, recorded: []*corev1.Node{replaced}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller := &Controller{rackStates: f.viewWithNodes(t, tt.eligible, tt.recorded)}
			controller.cacheReady.Store(true)

			state, err := controller.RackState(RackStateRequest{Name: f.rack.Name, UID: f.rack.UID})

			require.NoError(t, err)
			require.Equal(t, tt.releasing, state.Nodes[0].Releasing,
				"annotations of one Node UID only grow in generation, so the higher one is the newer copy")
		})
	}
}

func TestRackStateRequiresSynchronizedCachesAndAnExactRack(t *testing.T) {
	_, err := (&Controller{}).RackState(RackStateRequest{Name: "rack", UID: "rack-uid"})
	require.ErrorIs(t, err, ErrRackNotReady)
	require.ErrorIs(t, err, ErrCacheNotReady)

	controller := &Controller{rackStates: newRackStateFixture(t).view(t)}
	controller.cacheReady.Store(true)
	for _, request := range []RackStateRequest{{UID: "rack-uid"}, {Name: "rack"}} {
		_, err := controller.RackState(request)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrRackNotReady)
		require.NotErrorIs(t, err, ErrRackNotFound)
	}
}

func TestRackStatesAnswersEachRackInRequestOrder(t *testing.T) {
	f := newRackStateFixture(t)
	view := f.view(t)
	require.NoError(t, view.racks.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "not-a-rack"}}))
	controller := &Controller{rackStates: view}
	controller.cacheReady.Store(true)
	served := RackStateRequest{Name: f.rack.Name, UID: f.rack.UID, MinPublishedGeneration: 5}

	results, err := controller.RackStates(t.Context(), []RackStateRequest{
		served,
		{Name: "unknown", UID: "unknown-uid"},
		{Name: f.rack.Name, UID: f.rack.UID, MinPublishedGeneration: 6},
		{Name: "not-a-rack", UID: "not-a-rack-uid"},
		served,
	})

	require.NoError(t, err)
	require.Len(t, results, 5)
	require.NoError(t, results[0].Err)
	require.ErrorIs(t, results[1].Err, ErrRackNotFound)
	require.ErrorIs(t, results[2].Err, ErrRackNotReady)
	require.Error(t, results[3].Err, "a cache that holds another type is a failure of the replica")
	require.NotErrorIs(t, results[3].Err, ErrRackNotReady)
	require.NotErrorIs(t, results[3].Err, ErrRackNotFound)
	require.NoError(t, results[4].Err, "a failing rack doesn't stop the batch's other racks")
	for _, state := range []rackstate.RackState{results[0].State, results[4].State} {
		require.Equal(t, f.rack.Name, state.Rack.Name)
		require.Equal(t, f.rack.UID, state.Rack.UID)
		require.Equal(t, int64(5), state.Rack.PublishedGeneration)
		require.Len(t, state.Nodes, len(f.rack.Spec.Nodes))
		require.Equal(t, f.rack.Spec.Nodes[0].NodeRef, state.Nodes[0].NodeRef)
	}
}

func TestRackStatesLooksUpWhatRacksShareOncePerBatch(t *testing.T) {
	f := newRackStateFixture(t)
	view := f.view(t)
	sibling := f.rack.DeepCopy()
	sibling.Name, sibling.UID = f.rack.Name+"-sibling", "sibling-uid"
	require.NoError(t, view.racks.Add(sibling))
	inventories := &countingInventoryLister{SGPUInventoryLister: view.runtime.inventories}
	profiles := &countingProfileLister{SGPURackProfileLister: view.runtime.profiles}
	policies := &countingPolicyIndexer{Indexer: view.runtime.policies}
	view.runtime.inventories, view.runtime.profiles, view.runtime.policies = inventories, profiles, policies
	controller := &Controller{rackStates: view}
	controller.cacheReady.Store(true)
	requests := []RackStateRequest{{Name: f.rack.Name, UID: f.rack.UID}, {Name: sibling.Name, UID: sibling.UID}}

	for batch := 1; batch <= 2; batch++ {
		results, err := controller.RackStates(t.Context(), requests)

		require.NoError(t, err)
		for _, result := range results {
			require.NoError(t, result.Err)
		}
		require.Equal(t, []int{batch, batch, batch}, []int{inventories.gets, profiles.gets, policies.lookups},
			"both racks share an inventory, a profile and runtime policies, which each batch looks up once")
	}
}

func TestRackStatesStopsWhenItsContextEnds(t *testing.T) {
	f := newRackStateFixture(t)
	controller := &Controller{rackStates: f.view(t)}
	controller.cacheReady.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	results, err := controller.RackStates(ctx, []RackStateRequest{{Name: f.rack.Name, UID: f.rack.UID}})

	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, results)
}

func TestRackStatesRefusesTheWholeBatchBeforeTheCachesSyncOrWithoutExactRacks(t *testing.T) {
	_, err := (&Controller{}).RackStates(t.Context(), []RackStateRequest{{Name: "rack", UID: "rack-uid"}})
	require.ErrorIs(t, err, ErrRackNotReady)
	require.ErrorIs(t, err, ErrCacheNotReady)

	f := newRackStateFixture(t)
	controller := &Controller{rackStates: f.view(t)}
	controller.cacheReady.Store(true)
	results, err := controller.RackStates(t.Context(),
		[]RackStateRequest{{Name: f.rack.Name, UID: f.rack.UID}, {Name: f.rack.Name}})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRackNotReady)
	require.Nil(t, results)
}

func TestStandbyServesARackStateAsItsNodeMovesBetweenWatches(t *testing.T) {
	f := newRackStateFixture(t)
	mokka := mokkafake.NewSimpleClientset(f.profile, f.inventory, f.rack)
	nodes := newAcceptanceNodeClient()
	nodes.create(f.node)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 1})
	require.NoError(t, err)
	startCachesForTest(t, controller)
	mokka.Fake.ClearActions()
	request := RackStateRequest{Name: f.rack.Name, UID: f.rack.UID, MinPublishedGeneration: 5}

	waitForRackState(t, controller, request, func(state rackstate.RackState) bool {
		return !state.Nodes[0].Releasing && len(state.Nodes[0].GPUs) == 1
	}, "the standby serves the published binding")

	// An admin takes the Node out of Mokka's pool: the eligible watch deletes
	// it, and the recorded watch adds it.
	nodes.update("node", func(node *corev1.Node) { delete(node.Labels, allocate.EligibleNodeLabel) })
	require.Eventually(t, func() bool {
		_, eligible, eligibleErr := controller.rackStates.nodes[0].GetByKey("node")
		_, recorded, recordedErr := controller.rackStates.nodes[1].GetByKey("node")
		return eligibleErr == nil && recordedErr == nil && !eligible && recorded
	}, 5*time.Second, 10*time.Millisecond, "the Node must move from the eligible watch to the recorded one")
	waitForRackState(t, controller, request, func(state rackstate.RackState) bool {
		return !state.Nodes[0].Releasing && len(state.Nodes[0].GPUs) == 1
	}, "the Node stays bound until its release ends, so the standby still serves it")

	// The release's write leaves the tombstone and keeps the recorded label.
	nodes.update("node", func(node *corev1.Node) { releaseOnNode(t, node, 3) })
	waitForRackState(t, controller, request, func(state rackstate.RackState) bool {
		return state.Nodes[0].Releasing && state.Nodes[0].NodeRef.AssignmentGeneration == 3
	}, "the standby serves the slot as releasing")

	// Without the recorded label, which only uninstall removes, no watch holds
	// the Node, and the standby no longer sees the release.
	nodes.update("node", func(node *corev1.Node) { delete(node.Labels, sgpumetadata.AssignmentRecordedLabel) })
	waitForRackState(t, controller, request, func(state rackstate.RackState) bool {
		return !state.Nodes[0].Releasing && len(state.Nodes[0].GPUs) == 1
	}, "the standby serves the binding the rack still holds")

	require.False(t, controller.LeaderReady())
	require.False(t, hasMutatingAction(mokka.Actions()), "serving rack state writes nothing")
}

func TestStandbyServesOnlyTheRackInstanceItCaches(t *testing.T) {
	f := newRackStateFixture(t)
	mokka := mokkafake.NewSimpleClientset(f.profile, f.inventory, f.rack)
	nodes := newAcceptanceNodeClient()
	nodes.create(f.node)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 1})
	require.NoError(t, err)
	startCachesForTest(t, controller)
	original := RackStateRequest{Name: f.rack.Name, UID: f.rack.UID}
	waitForRackState(t, controller, original, func(rackstate.RackState) bool { return true },
		"the standby serves the original rack")

	// The rack is deleted and created again under its name.
	require.NoError(t, mokka.MokkaV1alpha1().SGPURacks().Delete(t.Context(), f.rack.Name, metav1.DeleteOptions{}))
	recreated := f.rack.DeepCopy()
	recreated.UID, recreated.ResourceVersion = "recreated-uid", ""
	_, err = mokka.MokkaV1alpha1().SGPURacks().Create(t.Context(), recreated, metav1.CreateOptions{})
	require.NoError(t, err)

	waitForRackStateError(t, controller, original, ErrRackNotFound, "the original instance is gone")
	again := RackStateRequest{Name: f.rack.Name, UID: recreated.UID}
	waitForRackState(t, controller, again, func(state rackstate.RackState) bool { return state.Rack.UID == recreated.UID },
		"the standby serves the new instance, though the Node's annotation still names the original one")
}

// rackStateFixture is a rack of one Node, published at generation 5 from its
// inventory and profile, and the Node, which publishes its binding.
type rackStateFixture struct {
	inventory *mokkav1alpha1.SGPUInventory
	profile   *mokkav1alpha1.SGPURackProfile
	rack      *mokkav1alpha1.SGPURack
	node      *corev1.Node
}

func newRackStateFixture(t *testing.T) rackStateFixture {
	t.Helper()
	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: inventory.Name,
		InventoryUID:  inventory.UID,
		Group:         inventory.Spec.RackGroups[0],
		Profile:       profile,
	})
	require.NoError(t, err)
	rack := &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: rendered.Name, UID: "rack-uid", Generation: 3, ResourceVersion: "1"},
		Spec:       rendered.Spec,
	}
	rack.Spec.Nodes[0].NodeRef = &mokkav1alpha1.SGPUNodeReference{Name: "node", UID: "node-uid", AssignmentGeneration: 2}
	rack.Status.Published = &mokkav1alpha1.SGPURackPublication{
		Generation:         5,
		RackSpecGeneration: rack.Generation,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: inventory.UID, Generation: inventory.Generation},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: profile.UID, Generation: profile.Generation, Revision: rack.Spec.ProfileRef.Revision,
		},
	}
	node := acceptanceNode("node", "node-uid", 1)
	publishBinding(t, node, rack, 4)

	return rackStateFixture{inventory: inventory, profile: profile, rack: rack, node: node}
}

// view caches the fixture as a replica's informers would: the Node in the
// Node store whose selector matches it.
func (f rackStateFixture) view(t *testing.T) *rackStateView {
	t.Helper()
	var eligible, recorded []*corev1.Node
	if f.node != nil {
		if requireSelector(t, eligibleNodeSelector()).Matches(labels.Set(f.node.Labels)) {
			eligible = append(eligible, f.node)
		}
		if requireSelector(t, recordedNodeSelector()).Matches(labels.Set(f.node.Labels)) {
			recorded = append(recorded, f.node)
		}
	}
	return f.viewWithNodes(t, eligible, recorded)
}

func (f rackStateFixture) viewWithNodes(t *testing.T, eligible, recorded []*corev1.Node) *rackStateView {
	t.Helper()
	racks := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, racks.Add(f.rack))
	objects := []runtime.Object{f.inventory}
	if f.profile != nil {
		objects = append(objects, f.profile)
	}
	stores := make([]cache.Store, 0, 2)
	for _, watched := range [][]*corev1.Node{eligible, recorded} {
		store := cache.NewStore(cache.MetaNamespaceKeyFunc)
		for _, node := range watched {
			require.NoError(t, store.Add(node))
		}
		stores = append(stores, store)
	}
	return &rackStateView{racks: racks, runtime: testRuntimePolicyView(t, objects...), nodes: stores}
}

type countingInventoryLister struct {
	mokkalisters.SGPUInventoryLister
	gets int
}

func (l *countingInventoryLister) Get(name string) (*mokkav1alpha1.SGPUInventory, error) {
	l.gets++
	return l.SGPUInventoryLister.Get(name)
}

type countingProfileLister struct {
	mokkalisters.SGPURackProfileLister
	gets int
}

func (l *countingProfileLister) Get(name string) (*mokkav1alpha1.SGPURackProfile, error) {
	l.gets++
	return l.SGPURackProfileLister.Get(name)
}

type countingPolicyIndexer struct {
	cache.Indexer
	lookups int
}

func (i *countingPolicyIndexer) ByIndex(name, value string) ([]any, error) {
	i.lookups++
	return i.Indexer.ByIndex(name, value)
}

func requireSelector(t *testing.T, selector string) labels.Selector {
	t.Helper()
	parsed, err := labels.Parse(selector)
	require.NoError(t, err)
	return parsed
}

// publishBinding gives the Node what the projection writes for the binding in
// the rack's first slot, with the given minimum rack published generation.
func publishBinding(t *testing.T, node *corev1.Node, rack *mokkav1alpha1.SGPURack, minimum int64) {
	t.Helper()
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], minimum)
	require.NoError(t, err)
	node.Labels[sgpumetadata.AssignedLabel] = "true"
	node.Labels[sgpumetadata.AssignmentRecordedLabel] = "true"
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
}

// releaseOnNode gives the Node what a release writes: the tombstone at the
// generation, and the recorded label alone of Mokka's labels.
func releaseOnNode(t *testing.T, node *corev1.Node, generation int64) {
	t.Helper()
	tombstone, err := sgpuassignment.EncodeTombstone(node.UID, generation)
	require.NoError(t, err)
	delete(node.Labels, sgpumetadata.AssignedLabel)
	delete(node.Labels, sgpumetadata.CliqueLabel)
	node.Labels[sgpumetadata.AssignmentRecordedLabel] = "true"
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: tombstone}
}

// waitForRackState waits until the replica serves the rack and its state
// passes the check.
func waitForRackState(
	t *testing.T,
	replica *Controller,
	request RackStateRequest,
	check func(rackstate.RackState) bool,
	message string,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		state, err := replica.RackState(request)
		return err == nil && check(state)
	}, 10*time.Second, 10*time.Millisecond, message)
}

// waitForRackStateError waits until the replica refuses the rack with the
// error.
func waitForRackStateError(t *testing.T, replica *Controller, request RackStateRequest, target error, message string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := replica.RackState(request)
		return errors.Is(err, target)
	}, 10*time.Second, 10*time.Millisecond, message)
}
