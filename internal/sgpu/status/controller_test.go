// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	sgpuprojection "github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
	sgpupublication "github.com/NVIDIA/k8s-test-infra/internal/sgpu/publication"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
)

func TestComputeInventoryStatusExactAggregateMathAndConditions(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := aggregateInput(t)
	input.Inventory.Status.Conditions = []metav1.Condition{{
		Type: mokkav1alpha1.InventoryConditionAccepted, Status: metav1.ConditionTrue,
		Reason: ReasonAccepted, LastTransitionTime: metav1.NewTime(time.Unix(100, 0)),
	}}

	got := ComputeInventory(input, now)
	require.Equal(t, "a,b,missing", got.RackGroupsSummary)
	require.Equal(t, mokkav1alpha1.InventoryCapacity{Racks: 3, Nodes: 7, GPUs: 22}, got.Capacity)
	require.Equal(t, mokkav1alpha1.InventoryUsage{
		RequestedNodes: 5, AllocatedNodes: 5, AvailableNodes: 2,
		PendingNodes: 1,
	}, got.Usage)
	require.Equal(t, []mokkav1alpha1.RackGroupStatus{
		{ID: "a", ProfileName: "pa", Capacity: mokkav1alpha1.InventoryCapacity{Racks: 2, Nodes: 4, GPUs: 16}, Usage: mokkav1alpha1.InventoryUsage{
			RequestedNodes: 4, AllocatedNodes: 3, AvailableNodes: 1, PendingNodes: 1,
		}},
		{ID: "b", ProfileName: "pb", Capacity: mokkav1alpha1.InventoryCapacity{Racks: 1, Nodes: 3, GPUs: 6}, Usage: mokkav1alpha1.InventoryUsage{
			RequestedNodes: 2, AllocatedNodes: 2, AvailableNodes: 1,
		}},
		{ID: "missing", ProfileName: "missing"},
	}, got.RackGroups)

	accepted := condition(got.Conditions, mokkav1alpha1.InventoryConditionAccepted)
	require.Equal(t, metav1.ConditionTrue, accepted.Status)
	require.Equal(t, ReasonAccepted, accepted.Reason)
	require.Equal(t, metav1.NewTime(time.Unix(100, 0)), accepted.LastTransitionTime, "unchanged status/reason preserves transition time")
	require.Equal(t, input.Inventory.Generation, accepted.ObservedGeneration)
	require.Equal(t, metav1.ConditionFalse, condition(got.Conditions, mokkav1alpha1.InventoryConditionResolvedRefs).Status)
	require.Equal(t, ReasonProfileNotFound, condition(got.Conditions, mokkav1alpha1.InventoryConditionResolvedRefs).Reason)
	require.Equal(t, metav1.ConditionFalse, condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed).Status)
	require.Equal(t, metav1.ConditionFalse, condition(got.Conditions, mokkav1alpha1.InventoryConditionRequestsSatisfied).Status)
	require.Equal(t, ReasonPlacementConflicts, condition(got.Conditions, mokkav1alpha1.InventoryConditionRequestsSatisfied).Reason)
	require.Len(t, got.Conditions, 4)
}

func TestComputeInventoryRequestedNodesAreDistinctWhileGroupsOverlap(t *testing.T) {
	input := aggregateInput(t)
	input.RackResult.ProfileIssues = nil
	input.RackResult.ResolvedRefs = true
	delete(input.Profiles, "missing")
	input.Inventory.Spec.RackGroups = input.Inventory.Spec.RackGroups[:2]
	input.Racks = nil
	input.Nodes = []*corev1.Node{node("overlap", "overlap-uid", true, "both")}
	input.RackResult.Allocation = allocate.Plan{Conflicts: []allocate.Conflict{{
		Kind:       allocate.ConflictSelectorOverlap,
		Node:       allocationNode(input.Nodes[0]),
		Candidates: []allocate.RackGroupKey{groupKey(input.Inventory, "a"), groupKey(input.Inventory, "b")},
	}}}

	got := ComputeInventory(input, metav1.Now())
	require.Equal(t, int32(1), got.Usage.RequestedNodes)
	require.Equal(t, int32(1), got.RackGroups[0].Usage.RequestedNodes)
	require.Equal(t, int32(1), got.RackGroups[1].Usage.RequestedNodes)
	require.Equal(t, ReasonPlacementConflicts, condition(got.Conditions, mokkav1alpha1.InventoryConditionRequestsSatisfied).Reason)
}

func TestComputeInventoryDoesNotCountTerminatingNodesAsRequested(t *testing.T) {
	t.Parallel()

	input := aggregateInput(t)
	input.RackResult.ProfileIssues = nil
	input.RackResult.ResolvedRefs = true
	delete(input.Profiles, "missing")
	input.Inventory.Spec.RackGroups = input.Inventory.Spec.RackGroups[:1]
	input.Racks = nil
	input.RackResult.Allocation = allocate.Plan{}
	terminating := node("terminating", "terminating-uid", true, "a")
	deleting := metav1.Now()
	terminating.DeletionTimestamp = &deleting
	input.Nodes = []*corev1.Node{node("waiting", "waiting-uid", true, "a"), terminating}

	got := ComputeInventory(input, metav1.Now())

	require.Equal(t, int32(1), got.Usage.RequestedNodes, "the allocator never places a terminating Node")
	require.Equal(t, int32(1), got.RackGroups[0].Usage.RequestedNodes)
}

func TestComputeInventoryCapacityBoundaryAndRejectedOverflow(t *testing.T) {
	t.Run("maximum GPUs at supported node boundary", func(t *testing.T) {
		inventory := &mokkav1alpha1.SGPUInventory{
			ObjectMeta: metav1.ObjectMeta{Name: "inventory", UID: "inventory-uid", Generation: 1},
			Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
				ID: "group", Count: 100_000, ProfileRef: mokkav1alpha1.ProfileReference{Name: "p"},
			}}},
		}
		got := ComputeInventory(InventoryInput{
			Inventory: inventory,
			Profiles:  map[string]*mokkav1alpha1.SGPURackProfile{"p": profile("p", 1, 64)},
			RackResult: sgpuinventory.Result{
				Accepted: true, ResolvedRefs: true,
			},
		}, metav1.Now())

		require.Equal(t, mokkav1alpha1.InventoryCapacity{Racks: 100_000, Nodes: 100_000, GPUs: 6_400_000}, got.Capacity)
		require.Equal(t, got.Capacity, got.RackGroups[0].Capacity)
	})

	t.Run("overflowing declaration is rejected without publishing wrapped capacity", func(t *testing.T) {
		inventory := &mokkav1alpha1.SGPUInventory{
			ObjectMeta: metav1.ObjectMeta{Name: "inventory", UID: "inventory-uid", Generation: 1},
			Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
				ID: "group", Count: math.MaxInt32, ProfileRef: mokkav1alpha1.ProfileReference{Name: "p"},
			}}},
		}
		overflowProfile := profile("p", 1, 1)
		overflowProfile.Spec.Rack.NodesPerRack = math.MaxInt32
		overflowProfile.Spec.Node.GPUs.Count = math.MaxInt32
		got := ComputeInventory(InventoryInput{
			Inventory: inventory,
			Profiles:  map[string]*mokkav1alpha1.SGPURackProfile{"p": overflowProfile},
			RackResult: sgpuinventory.Result{
				Accepted: false, ResolvedRefs: true,
				ValidationReason: sgpuinventory.ReasonCapacityExceeded,
				ValidationError:  "declared capacity cannot be represented",
			},
		}, metav1.Now())

		require.Zero(t, got.Capacity)
		require.Zero(t, got.RackGroups[0].Capacity)
		accepted := condition(got.Conditions, mokkav1alpha1.InventoryConditionAccepted)
		require.Equal(t, metav1.ConditionFalse, accepted.Status)
		require.Equal(t, ReasonCapacityExceeded, accepted.Reason)
		require.Equal(t, ReasonCapacityExceeded,
			condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed).Reason)
	})
}

func TestComputeInventoryProgrammedWaitsForRacksOfTheCurrentProfile(t *testing.T) {
	t.Parallel()
	input := singleProjectedInventoryInput(t)
	now := metav1.NewTime(time.Unix(200, 0))

	got := ComputeInventory(input, now)
	require.Equal(t, mokkav1alpha1.InventoryCapacity{Racks: 1, Nodes: 1, GPUs: 1}, got.Capacity)
	programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionTrue, programmed.Status)
	require.Equal(t, ReasonProgrammed, programmed.Reason)

	currentProfile := input.Profiles["pa"]
	currentProfile.Generation++
	currentProfile.Spec.Rack.NodesPerRack = 2
	got = ComputeInventory(input, now)
	capacity := mokkav1alpha1.InventoryCapacity{Racks: 1, Nodes: 2, GPUs: 2}
	require.Equal(t, capacity, got.Capacity, "declared capacity advances before racks and projections")
	require.Equal(t, capacity, got.RackGroups[0].Capacity)
	require.Equal(t, int32(1), got.Usage.AllocatedNodes)
	require.True(t, sgpuprojection.MatchesBinding(input.Nodes[0], input.Racks[0], &input.Racks[0].Spec.Nodes[0]))
	programmed = condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, programmed.Status)
	require.Equal(t, ReasonRacksPending, programmed.Reason)

	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: input.Inventory.Name, InventoryUID: input.Inventory.UID,
		Group: input.Inventory.Spec.RackGroups[0], Profile: currentProfile,
	})
	require.NoError(t, err)
	rendered.Spec.Nodes[0].NodeRef = input.Racks[0].Spec.Nodes[0].NodeRef
	input.Racks[0].Spec = rendered.Spec
	got = ComputeInventory(input, now)
	require.Equal(t, capacity, got.Capacity)
	require.Equal(t, int32(1), got.Usage.AllocatedNodes)
	programmed = condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionTrue, programmed.Status,
		"the assignment annotation does not name the profile, so the re-rendered rack needs no Node write")
	require.Equal(t, ReasonProgrammed, programmed.Reason)
}

func TestComputeInventoryProgrammedRequiresExactProfileReference(t *testing.T) {
	t.Parallel()
	otherRevision := statusProfileReference(t, profile("pa", 2, 1)).Revision
	tests := []struct {
		name   string
		mutate func(*mokkav1alpha1.SGPURackProfileReference)
	}{
		{name: "name", mutate: func(ref *mokkav1alpha1.SGPURackProfileReference) { ref.Name = "old-profile" }},
		{name: "UID", mutate: func(ref *mokkav1alpha1.SGPURackProfileReference) { ref.UID = "old-profile-uid" }},
		{name: "generation", mutate: func(ref *mokkav1alpha1.SGPURackProfileReference) { ref.Generation++ }},
		{name: "revision", mutate: func(ref *mokkav1alpha1.SGPURackProfileReference) { ref.Revision = otherRevision }},
	}
	for _, test := range tests {
		for _, assigned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/assigned=%t", test.name, assigned), func(t *testing.T) {
				t.Parallel()
				input := singleProjectedInventoryInput(t)
				rack := input.Racks[0]
				if !assigned {
					rack.Spec.Nodes[0].NodeRef = nil
					input.Nodes = nil
					input.Projection = nil
				}
				got := ComputeInventory(input, metav1.Now())
				require.Equal(t, metav1.ConditionTrue, condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed).Status)

				test.mutate(&rack.Spec.ProfileRef)
				if assigned {
					setStatusProjection(input.Nodes[0], rack, &rack.Spec.Nodes[0])
					require.True(t, sgpuprojection.MatchesBinding(input.Nodes[0], rack, &rack.Spec.Nodes[0]))
				}
				got = ComputeInventory(input, metav1.Now())
				programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
				require.Equal(t, metav1.ConditionFalse, programmed.Status)
				require.Equal(t, ReasonRacksPending, programmed.Reason)
			})
		}
	}
}

func TestComputeInventoryProgrammedRequiresProfileGenerationWithoutReprojection(t *testing.T) {
	t.Parallel()
	input := singleProjectedInventoryInput(t)
	currentProfile := input.Profiles["pa"]
	currentProfile.Generation++
	currentRef := statusProfileReference(t, currentProfile)
	require.Equal(t, input.Racks[0].Spec.ProfileRef.Revision, currentRef.Revision)

	got := ComputeInventory(input, metav1.Now())
	programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, programmed.Status)
	require.Equal(t, ReasonRacksPending, programmed.Reason)

	input.Racks[0].Spec.ProfileRef = currentRef
	require.True(t, sgpuprojection.MatchesBinding(input.Nodes[0], input.Racks[0], &input.Racks[0].Spec.Nodes[0]))
	got = ComputeInventory(input, metav1.Now())
	programmed = condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionTrue, programmed.Status, "unchanged canonical content needs no new Node annotation")
	require.Equal(t, ReasonProgrammed, programmed.Reason)
}

func TestComputeInventoryProgrammedRejectsUnhashableProfile(t *testing.T) {
	t.Parallel()
	input := singleProjectedInventoryInput(t)
	input.Profiles["pa"].Spec.Node.Topology = nil

	got := ComputeInventory(input, metav1.Now())
	programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, programmed.Status)
	require.Equal(t, ReasonRacksPending, programmed.Reason)
}

func TestComputeRackStatusCountsExactProjectionAndDuplicateBindings(t *testing.T) {
	input := aggregateInput(t)
	rack := input.Racks[0]
	oldTime := metav1.NewTime(time.Unix(50, 0))
	rack.Status.Conditions = []metav1.Condition{{
		Type: mokkav1alpha1.RackConditionReady, Status: metav1.ConditionFalse,
		Reason: ReasonDuplicateBindings, LastTransitionTime: oldTime,
	}}

	got := ComputeRack(RackInput{Rack: rack, Racks: input.Racks, Nodes: input.Nodes, Projection: input.Projection}, metav1.NewTime(time.Unix(100, 0)))
	require.Equal(t, int32(3), got.AssignedNodes)
	require.Equal(t, metav1.ConditionFalse, condition(got.Conditions, mokkav1alpha1.RackConditionReady).Status)
	require.Equal(t, ReasonDuplicateBindings, condition(got.Conditions, mokkav1alpha1.RackConditionReady).Reason)
	require.Equal(t, oldTime, condition(got.Conditions, mokkav1alpha1.RackConditionReady).LastTransitionTime)
	require.Len(t, got.Conditions, 1)

	clean := rack.DeepCopy()
	clean.Spec.Nodes = clean.Spec.Nodes[:1]
	clean.Status = mokkav1alpha1.SGPURackStatus{}
	got = ComputeRack(RackInput{Rack: clean, Racks: []*mokkav1alpha1.SGPURack{clean}, Nodes: input.Nodes, Projection: input.Projection}, metav1.Now())
	require.Equal(t, metav1.ConditionTrue, condition(got.Conditions, mokkav1alpha1.RackConditionReady).Status)
}

func TestComputeRackDerivesProjectionFromExactCachedNodeMetadata(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*RackInput)
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "exact projection without process outcome",
			mutate: func(input *RackInput) {
				input.Projection = nil
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonReady,
		},
		{
			name: "exact projection supersedes stale process error",
			mutate: func(input *RackInput) {
				input.Projection[0].State = sgpuprojection.StateConflict
				input.Projection[0].Reason = sgpuprojection.ReasonNodeMetadataConflict
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonReady,
		},
		{
			name: "successful process outcome cannot hide missing label",
			mutate: func(input *RackInput) {
				delete(input.Nodes[0].Labels, sgpumetadata.AssignedLabel)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "missing assignment",
			mutate: func(input *RackInput) {
				delete(input.Nodes[0].Annotations, sgpumetadata.AssignmentAnnotation)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "wrong assignment Node UID",
			mutate: func(input *RackInput) {
				assignment := decodeStatusAssignment(input.Nodes[0])
				assignment.NodeUID = "replacement-uid"
				input.Nodes[0].Annotations[sgpumetadata.AssignmentAnnotation] = encodeStatusAssignment(assignment)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "wrong assignment rack UID",
			mutate: func(input *RackInput) {
				assignment := decodeStatusAssignment(input.Nodes[0])
				assignment.Rack.UID = "replacement-rack-uid"
				input.Nodes[0].Annotations[sgpumetadata.AssignmentAnnotation] = encodeStatusAssignment(assignment)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "wrong assignment generation",
			mutate: func(input *RackInput) {
				assignment := decodeStatusAssignment(input.Nodes[0])
				assignment.Generation++
				input.Nodes[0].Annotations[sgpumetadata.AssignmentAnnotation] = encodeStatusAssignment(assignment)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "released assignment",
			mutate: func(input *RackInput) {
				input.Nodes[0].Annotations[sgpumetadata.AssignmentAnnotation] =
					fmt.Sprintf(`{"v":1,"nodeUID":%q,"assignmentGeneration":2,"assigned":false}`, input.Nodes[0].UID)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "same-name Node recreation",
			mutate: func(input *RackInput) {
				input.Nodes[0].UID = "replacement-node-uid"
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonInvalidBindings,
		},
		{
			name: "missing Mokka ownership",
			mutate: func(input *RackInput) {
				input.Nodes[0].ManagedFields = nil
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "foreign co-owner",
			mutate: func(input *RackInput) {
				setStatusManagedFields(input.Nodes[0], "foreign-controller",
					[]string{sgpumetadata.AssignedLabel},
					[]string{sgpumetadata.AssignmentAnnotation})
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "clique exact",
			mutate: func(input *RackInput) {
				input.Rack.Spec.Identity.FabricUUID = "fabric"
				input.Rack.Spec.Identity.CliqueID = 7
				setStatusProjection(input.Nodes[0], input.Rack, &input.Rack.Spec.Nodes[0])
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonReady,
		},
		{
			name: "clique missing",
			mutate: func(input *RackInput) {
				input.Rack.Spec.Identity.FabricUUID = "fabric"
				input.Rack.Spec.Identity.CliqueID = 7
				setStatusProjection(input.Nodes[0], input.Rack, &input.Rack.Spec.Nodes[0])
				delete(input.Nodes[0].Labels, sgpumetadata.CliqueLabel)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "wrong clique retained",
			mutate: func(input *RackInput) {
				input.Nodes[0].Labels[sgpumetadata.CliqueLabel] = "foreign-clique"
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
		{
			name: "empty clique retained",
			mutate: func(input *RackInput) {
				input.Nodes[0].Labels[sgpumetadata.CliqueLabel] = ""
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonProjectionIncomplete,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := singleProjectedRackInput(t)
			test.mutate(&input)

			got := ComputeRack(input, metav1.Now())
			ready := condition(got.Conditions, mokkav1alpha1.RackConditionReady)
			require.Equal(t, test.wantStatus, ready.Status)
			require.Equal(t, test.wantReason, ready.Reason)
		})
	}
}

func TestRestartStatusBeforeProjectionDoesNotFlapAndLaterRepairConverges(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedInventoryInput(t)
	rackInput := RackInput{
		Rack: input.Racks[0], Racks: input.Racks, Nodes: input.Nodes, Projection: input.Projection,
	}

	input.Inventory.Status = ComputeInventory(input, now)
	rackInput.Rack.Status = ComputeRack(rackInput, now)
	input.Projection = nil
	rackInput.Projection = nil
	inventoryWriter := &fakeInventoryWriter{object: input.Inventory.DeepCopy()}
	rackWriter := &fakeRackWriter{object: rackInput.Rack.DeepCopy()}
	reconciler := NewReconciler(inventoryWriter, rackWriter, func() metav1.Time { return now })

	changed, err := reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed, "restart status must derive already-correct projection without a local outcome")
	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.False(t, changed, "status running before projection must preserve Ready")
	require.Zero(t, inventoryWriter.updates)
	require.Zero(t, rackWriter.updates)

	input.Projection = projectedOutcomeFor(input.Racks[0], &input.Racks[0].Spec.Nodes[0])
	rackInput.Projection = input.Projection
	changed, err = reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed, "the later projection fast path must not rewrite unchanged status")
	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.False(t, changed)
	require.Zero(t, inventoryWriter.updates)
	require.Zero(t, rackWriter.updates)

	delete(input.Nodes[0].Labels, sgpumetadata.AssignedLabel)
	changed, err = reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, ReasonProjectionIncomplete,
		condition(inventoryWriter.object.Status.Conditions, mokkav1alpha1.InventoryConditionProgrammed).Reason)
	require.Equal(t, ReasonProjectionIncomplete,
		condition(rackWriter.object.Status.Conditions, mokkav1alpha1.RackConditionReady).Reason)

	setStatusProjection(input.Nodes[0], input.Racks[0], &input.Racks[0].Spec.Nodes[0])
	input.Projection[0].State = sgpuprojection.StateConflict
	input.Projection[0].Reason = sgpuprojection.ReasonNodeMetadataConflict
	changed, err = reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, metav1.ConditionTrue,
		condition(inventoryWriter.object.Status.Conditions, mokkav1alpha1.InventoryConditionProgrammed).Status)
	require.Equal(t, metav1.ConditionTrue,
		condition(rackWriter.object.Status.Conditions, mokkav1alpha1.RackConditionReady).Status)
	require.Equal(t, 2, inventoryWriter.updates, "only genuine damage and repair may write inventory status")
	require.Equal(t, 2, rackWriter.updates, "only genuine damage and repair may write rack status")
}

func TestConvergedRackStatusEventsAvoidLiveRequestsAtScale(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	input.Rack.Status = ComputeRack(input, now)
	writer := &fakeRackWriter{getErr: errors.New("converged cached status must not issue a live GET")}
	reconciler := NewReconciler(nil, writer, func() metav1.Time { return now })

	for range 100_000 {
		changed, err := reconciler.ReconcileRack(t.Context(), input)
		require.NoError(t, err)
		require.False(t, changed)
	}
	require.Zero(t, writer.gets)
	require.Zero(t, writer.updates)
}

func TestRackStatusUpdateKeepsPublishedRecord(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	published := &mokkav1alpha1.SGPURackPublication{
		Generation:         12,
		RackSpecGeneration: 2,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: input.Rack.Spec.InventoryRef.UID, Generation: 3},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: input.Rack.Spec.ProfileRef.UID, Generation: 3, Revision: input.Rack.Spec.ProfileRef.Revision,
		},
		AcceptedPolicies: []mokkav1alpha1.SGPURackDependency{{UID: "policy-uid", Generation: 4}},
	}
	input.Rack.Status.Published = published.DeepCopy()
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}

	changed, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, writer.updates)
	require.Equal(t, published, writer.object.Status.Published,
		"a status update that dropped the record would let the published generation restart")
}

func TestRackStatusBatchesReleases(t *testing.T) {
	t.Parallel()
	input := singleProjectedRackInput(t)
	rack := input.Rack
	rack.Spec.NodeType = mokkav1alpha1.NodeTypeKWOK
	rack.Spec.Nodes = nil
	input.Projection = nil
	want := make(map[types.UID]int64)
	for i := range int32(18) {
		name := fmt.Sprintf("node-%d", i)
		uid := types.UID(name)
		slot := mokkav1alpha1.SGPURackNode{
			Index: i, NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: name, UID: uid, AssignmentGeneration: 4},
		}
		rack.Spec.Nodes = append(rack.Spec.Nodes, slot)
		outcome := projectedOutcomeFor(rack, &slot)[0]
		outcome.AssignmentGeneration = 4
		outcome.State, outcome.ReleaseReason = sgpuprojection.StatePending, sgpurelease.InventoryDeleting
		input.Projection = append(input.Projection, outcome)
		want[uid] = 5
	}
	manifest := testManifest(rack)
	rack.Status.Published = manifest.Publication(12)
	writer := &fakeRackWriter{object: rack.DeepCopy()}
	reconciler := NewReconciler(nil, writer, nil)
	// A missing manifest during retirement must not block the release.
	changed, err := reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, writer.gets)
	require.Equal(t, 1, writer.updates)
	require.EqualValues(t, 13, writer.object.Status.Published.Generation)
	require.Equal(t, want, writer.object.Status.Published.ReleasingNodes)
	require.Empty(t, rack.Status.Published.ReleasingNodes)

	input.Rack = writer.object.DeepCopy()
	input.Manifest = &manifest
	changed, err = reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, writer.updates)

	// An old cleanup for the same Node cannot release its new assignment.
	input.Rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 6
	input.Rack.Generation++
	manifest.RackSpecGeneration++
	next := ComputeRack(input, metav1.Now())
	require.NotContains(t, next.Published.ReleasingNodes, types.UID("node-0"))
	require.Len(t, next.Published.ReleasingNodes, 17)
	require.EqualValues(t, 14, next.Published.Generation)
}

func TestAbsentNodeReleasesBeforeFirstPublication(t *testing.T) {
	t.Parallel()
	input := singleProjectedRackInput(t)
	input.Nodes = nil
	ref := input.Rack.Spec.Nodes[0].NodeRef
	outcome := &input.Projection[0]
	outcome.AssignmentGeneration = ref.AssignmentGeneration
	outcome.State, outcome.ReleaseReason = sgpuprojection.StatePending, sgpurelease.NodeGone

	status := ComputeRack(input, metav1.Now())
	require.Nil(t, status.Published)
	require.Equal(t, map[types.UID]int64{ref.UID: ref.AssignmentGeneration + 1}, status.UnpublishedReleases)
	require.True(t, status.Releasing(ref))
}

func TestFirstPublicationCarriesOnlyCurrentKWOKReleases(t *testing.T) {
	t.Parallel()
	input := singleProjectedRackInput(t)
	ref := input.Rack.Spec.Nodes[0].NodeRef
	input.Rack.Status = mokkav1alpha1.SGPURackStatus{
		UnpublishedReleases: map[types.UID]int64{ref.UID: ref.AssignmentGeneration + 1, "old-node": 5},
	}

	now := metav1.Now()
	input.Rack.Status = ComputeRack(input, now)
	require.Nil(t, input.Rack.Status.Published)
	require.True(t, input.Rack.Status.Releasing(ref))

	manifest := testManifest(input.Rack)
	input.Manifest = &manifest
	status := ComputeRack(input, now)
	require.Empty(t, status.UnpublishedReleases)
	require.Equal(t, map[types.UID]int64{ref.UID: ref.AssignmentGeneration + 1}, status.Published.ReleasingNodes)
}

func TestRackStatusPublishesAChangedManifestUnderTheNextGeneration(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	input.Rack.Generation = 2
	manifest := testManifest(input.Rack)
	beforeBinding := manifest
	beforeBinding.RackSpecGeneration = 1
	input.Rack.Status.Published = beforeBinding.Publication(12)
	input.Manifest = &manifest
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}

	changed, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, manifest.Publication(13), writer.object.Status.Published)
}

func TestRackStatusConflictContinuesFromTheStoredPublishedGeneration(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	input.Rack.Generation = 2
	manifest := testManifest(input.Rack)
	manifest.InventoryRef.Generation = 2
	beforeBinding := manifest
	beforeBinding.RackSpecGeneration = 1
	input.Rack.Status.Published = beforeBinding.Publication(12)
	input.Manifest = &manifest
	olderInventory, newerInventory := manifest, manifest
	olderInventory.InventoryRef.Generation--
	newerInventory.InventoryRef.Generation++

	tests := []struct {
		name string
		// stored is what another leader publishes between this leader's
		// read and its update.
		stored  *mokkav1alpha1.SGPURackPublication
		want    *mokkav1alpha1.SGPURackPublication
		updates int
		err     error
	}{
		{
			name:    "the other leader published the same manifest",
			stored:  manifest.Publication(13),
			want:    manifest.Publication(13),
			updates: 1,
		},
		{
			name:    "the other leader published older inputs",
			stored:  olderInventory.Publication(13),
			want:    manifest.Publication(14),
			updates: 2,
		},
		{
			name:    "the other leader published newer inputs",
			stored:  newerInventory.Publication(13),
			want:    newerInventory.Publication(13),
			updates: 1,
			err:     ErrManifestBehind,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := ComputeRack(input, now)
			stored.Published = tt.stored
			writer := &fakeRackWriter{object: input.Rack.DeepCopy(), conflictOnce: true, conflictStores: &stored}

			_, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
				ReconcileRack(t.Context(), input)
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, 2, writer.gets, "a conflict rereads the rack")
			require.Equal(t, tt.updates, writer.updates)
			require.Equal(t, tt.want, writer.object.Status.Published)
		})
	}
}

func TestRackStatusKeepsACachedRecordOfNewerInputsAndRetries(t *testing.T) {
	t.Parallel()
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	manifest := testManifest(input.Rack)
	manifest.AcceptedPolicies = []mokkav1alpha1.SGPURackDependency{{UID: "policy-uid", Generation: 1}}
	newerPolicy := manifest
	newerPolicy.AcceptedPolicies = []mokkav1alpha1.SGPURackDependency{{UID: "policy-uid", Generation: 2}}
	input.Rack.Status = ComputeRack(input, now)
	input.Rack.Status.Published = newerPolicy.Publication(5)
	input.Manifest = &manifest
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}

	changed, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.ErrorIs(t, err, ErrManifestBehind)
	require.False(t, changed)
	require.Zero(t, writer.gets, "a cached record of newer inputs needs no API read")
	require.Zero(t, writer.updates)
}

func TestStaleRackStatusPreservesNewerUnpublishedReleases(t *testing.T) {
	t.Parallel()
	input := singleProjectedRackInput(t)
	live := input.Rack.DeepCopy()
	live.Generation++
	ref := live.Spec.Nodes[0].NodeRef
	ref.AssignmentGeneration++
	live.Status.UnpublishedReleases = map[types.UID]int64{ref.UID: ref.AssignmentGeneration + 1}
	writer := &fakeRackWriter{object: live}

	changed, err := NewReconciler(nil, writer, metav1.Now).ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, writer.gets)
	require.Zero(t, writer.updates)
	require.True(t, writer.object.Status.Releasing(ref))
}

func TestRackStatusDoesNotPublishARackSpecTheAPIHasMovedPast(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	input.Rack.Generation = 2
	manifest := testManifest(input.Rack)
	beforeBinding := manifest
	beforeBinding.RackSpecGeneration = 1
	input.Rack.Status.Published = beforeBinding.Publication(12)
	input.Manifest = &manifest
	live := input.Rack.DeepCopy()
	live.Generation = 3
	writer := &fakeRackWriter{object: live}

	_, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, beforeBinding.Publication(12), writer.object.Status.Published,
		"the manifest of an outdated rack spec must wait for the newer spec's own event")
}

func TestRackStatusReplacesARecordCopiedFromAnEarlierRack(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	input.Rack.Generation = 1
	manifest := testManifest(input.Rack)
	copied := manifest
	copied.RackSpecGeneration = 7
	input.Rack.Status.Published = copied.Publication(40)
	input.Manifest = &manifest
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}

	_, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)

	require.NoError(t, err)
	require.Equal(t, manifest.Publication(41), writer.object.Status.Published,
		"a record copied from an earlier rack of the same name is replaced at the next generation")
}

func TestRackStatusRechecksLiveObjectWhenInformerCacheIsStale(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	live := input.Rack.DeepCopy()
	live.Status = ComputeRack(input, now)
	writer := &fakeRackWriter{object: live}

	changed, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, writer.gets)
	require.Zero(t, writer.updates, "stale informer status must not cause a redundant write")
}

func TestRackStatusConflictRechecksLiveStatusBeforeRetryingWrite(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	writer := &fakeRackWriter{object: input.Rack.DeepCopy(), conflictOnce: true, conflictConverges: true}

	changed, err := NewReconciler(nil, writer, func() metav1.Time { return now }).
		ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 2, writer.gets)
	require.Equal(t, 1, writer.updates, "a conflict resolved by another writer must not be written again")
}

func TestRackStatusTrustsCacheAfterInformerObservesPendingWrite(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}
	reconciler := NewReconciler(nil, writer, func() metav1.Time { return now })

	changed, err := reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	cached := input.Rack.DeepCopy()
	cached.Status = writer.object.Status
	input.Rack = cached
	input.Racks[0] = cached
	reconciler.ObserveRackStatus(cached)
	gets := writer.gets
	writer.getErr = errors.New("observed cached status must not issue a live GET")

	changed, err = reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, gets, writer.gets)
}

func TestObserveRackStatusTellsTheReconcilersOwnWrite(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Unix(200, 0))
	input := singleProjectedRackInput(t)
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}
	reconciler := NewReconciler(nil, writer, func() metav1.Time { return now })
	changed, err := reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)

	written := input.Rack.DeepCopy()
	written.Status = writer.object.Status
	foreign := written.DeepCopy()
	foreign.Status.AssignedNodes++

	require.False(t, reconciler.ObserveRackStatus(foreign), "another writer's status")
	require.True(t, reconciler.ObserveRackStatus(written), "the status the reconciler wrote")
}

func TestRackStatusRecognizesItsOwnWriteAsTheAPIServerStoresIt(t *testing.T) {
	t.Parallel()

	input := singleProjectedRackInput(t)
	writer := &fakeRackWriter{object: input.Rack.DeepCopy()}
	reconciler := NewReconciler(nil, writer, nil)
	changed, err := reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)

	written := input.Rack.DeepCopy()
	written.Status = writer.object.Status
	cached := storedByAPIServer(t, written)
	require.True(t, reconciler.ObserveRackStatus(cached), "the informer's copy of the reconciler's own write")

	input.Rack = cached
	input.Racks[0] = cached
	gets := writer.gets
	writer.getErr = errors.New("an observed write must not issue a live GET")
	changed, err = reconciler.ReconcileRack(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, gets, writer.gets)
}

// storedByAPIServer returns a rack as the API server serves it back: through
// JSON, which keeps times in whole seconds.
func storedByAPIServer(t *testing.T, rack *mokkav1alpha1.SGPURack) *mokkav1alpha1.SGPURack {
	t.Helper()

	data, err := json.Marshal(rack)
	require.NoError(t, err)
	var stored mokkav1alpha1.SGPURack
	require.NoError(t, json.Unmarshal(data, &stored))

	return &stored
}

func TestStatusWritersSuppressIdenticalUpdatesAndRetryConflicts(t *testing.T) {
	now := metav1.NewTime(time.Unix(200, 0))
	input := aggregateInput(t)
	inventoryWriter := &fakeInventoryWriter{object: input.Inventory.DeepCopy(), conflictOnce: true}
	rackInput := RackInput{Rack: input.Racks[1], Racks: input.Racks, Nodes: input.Nodes, Projection: input.Projection}
	rackWriter := &fakeRackWriter{object: rackInput.Rack.DeepCopy(), conflictOnce: true}
	reconciler := NewReconciler(inventoryWriter, rackWriter, func() metav1.Time { return now })

	changed, err := reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 2, inventoryWriter.updates)
	changed, err = reconciler.ReconcileInventory(t.Context(), input)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 2, inventoryWriter.updates)

	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 2, rackWriter.updates)
	changed, err = reconciler.ReconcileRack(t.Context(), rackInput)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 2, rackWriter.updates)
}

func TestRackStatusTreatsStaleExactObjectAsConverged(t *testing.T) {
	input := aggregateInput(t)
	rackInput := RackInput{Rack: input.Racks[0], Racks: input.Racks, Nodes: input.Nodes, Projection: input.Projection}

	t.Run("deleted", func(t *testing.T) {
		writer := &fakeRackWriter{getErr: apierrors.NewNotFound(mokkav1alpha1.Resource("sgpuracks"), rackInput.Rack.Name)}
		changed, err := NewReconciler(nil, writer, nil).ReconcileRack(t.Context(), rackInput)
		require.NoError(t, err)
		require.False(t, changed)
	})

	t.Run("deleted during update", func(t *testing.T) {
		writer := &fakeRackWriter{
			object:    rackInput.Rack.DeepCopy(),
			updateErr: apierrors.NewNotFound(mokkav1alpha1.Resource("sgpuracks"), rackInput.Rack.Name),
		}
		changed, err := NewReconciler(nil, writer, nil).ReconcileRack(t.Context(), rackInput)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, 1, writer.updates)
	})

	t.Run("recreated", func(t *testing.T) {
		recreated := rackInput.Rack.DeepCopy()
		recreated.UID = "replacement-rack-uid"
		writer := &fakeRackWriter{object: recreated}
		changed, err := NewReconciler(nil, writer, nil).ReconcileRack(t.Context(), rackInput)
		require.NoError(t, err)
		require.False(t, changed)
		require.Zero(t, writer.updates)
	})
}

func TestProjectionErrorsRemainRetryableStatusInputs(t *testing.T) {
	input := aggregateInput(t)
	input.RackResult.ProfileIssues = nil
	input.RackResult.ResolvedRefs = true
	input.Inventory.Spec.RackGroups = input.Inventory.Spec.RackGroups[:2]
	input.Inventory.Spec.RackGroups[0].Count = 1
	input.Projection[0].State = sgpuprojection.StateConflict
	input.Projection[0].Reason = sgpuprojection.ReasonNodeMetadataConflict
	input.Projection[0].Message = "owned elsewhere"
	delete(input.Nodes[1].Labels, sgpumetadata.AssignedLabel)
	got := ComputeInventory(input, metav1.Now())
	programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, programmed.Status)
	require.Equal(t, ReasonNodeMetadataConflict, programmed.Reason)
}

func TestInvalidInventoryStatusSurfacesStableValidationError(t *testing.T) {
	input := aggregateInput(t)
	input.RackResult.Accepted = false
	input.RackResult.ValidationError = `rack group "a" selector: rack-group placement selector cannot use reserved label "mokka.nvidia.com/sgpu-assigned"`

	got := ComputeInventory(input, metav1.Now())
	accepted := condition(got.Conditions, mokkav1alpha1.InventoryConditionAccepted)
	require.Equal(t, metav1.ConditionFalse, accepted.Status)
	require.Equal(t, ReasonInvalidInventory, accepted.Reason)
	require.Equal(t, input.RackResult.ValidationError, accepted.Message)
	materialized := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, materialized.Status)
	require.Equal(t, ReasonInvalidInventory, materialized.Reason)
}

func TestRackAPIInvalidProfileIssueSurfacesInvalidProfileStatus(t *testing.T) {
	input := aggregateInput(t)
	input.RackResult.ResolvedRefs = false
	input.RackResult.ProfileIssues = []sgpuinventory.ProfileIssue{{
		RackGroup: "a", ProfileName: "pa",
		Reason: `rack "inventory-a-0" was rejected by API validation`,
	}}

	got := ComputeInventory(input, metav1.Now())
	resolved := condition(got.Conditions, mokkav1alpha1.InventoryConditionResolvedRefs)
	require.Equal(t, metav1.ConditionFalse, resolved.Status)
	require.Equal(t, ReasonInvalidProfile, resolved.Reason)
	programmed := condition(got.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
	require.Equal(t, metav1.ConditionFalse, programmed.Status)
	require.Equal(t, ReasonReferencesUnresolved, programmed.Reason)
}

func aggregateInput(t testing.TB) InventoryInput {
	t.Helper()
	inventory := &mokkav1alpha1.SGPUInventory{
		ObjectMeta: metav1.ObjectMeta{Name: "inventory", UID: "inventory-uid", Generation: 7},
		Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{
			{ID: "a", Count: 2, ProfileRef: mokkav1alpha1.ProfileReference{Name: "pa"}, Placement: placement("a", "both")},
			{ID: "b", Count: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: "pb"}, Placement: placement("b", "both")},
			{ID: "missing", Count: 4, ProfileRef: mokkav1alpha1.ProfileReference{Name: "missing"}, Placement: placement("missing")},
		}},
	}
	profiles := map[string]*mokkav1alpha1.SGPURackProfile{
		"pa": profile("pa", 2, 4),
		"pb": profile("pb", 3, 2),
	}
	nodes := []*corev1.Node{
		node("overlap", "overlap-uid", true, "both"),
		node("a-projected", "a-projected-uid", true, "a"),
		node("a-duplicate", "a-duplicate-uid", true, "a"),
		node("a-pending", "a-pending-uid", true, "a"),
		node("b-projected", "b-projected-uid", true, "b"),
		node("bound-ineligible", "bound-ineligible-uid", false, "a"),
	}
	rackA := statusRack(inventory, "rack-a", "rack-a-uid", "a", 0, []nodeBinding{
		{name: "a-projected", uid: "a-projected-uid"},
		{name: "a-duplicate", uid: "a-duplicate-uid"},
		{name: "bound-ineligible", uid: "bound-ineligible-uid"},
	})
	rackB := statusRack(inventory, "rack-b", "rack-b-uid", "b", 0, []nodeBinding{
		{name: "b-projected", uid: "b-projected-uid"},
		{name: "a-duplicate", uid: "a-duplicate-uid"},
	})
	allocation := allocate.Plan{
		Pending: []allocate.KubernetesNode{allocationNode(nodes[3])},
		Conflicts: []allocate.Conflict{
			{Kind: allocate.ConflictSelectorOverlap, Node: allocationNode(nodes[0]), Candidates: []allocate.RackGroupKey{groupKey(inventory, "a"), groupKey(inventory, "b")}},
			{Kind: allocate.ConflictDuplicateBinding, Node: allocationNode(nodes[2]), Bindings: []allocate.Binding{
				binding(inventory, "a", 0, 1, nodes[2]), binding(inventory, "b", 0, 1, nodes[2]),
			}},
		},
	}
	projection := []sgpuprojection.Outcome{
		{RackName: rackA.Name, RackUID: rackA.UID, NodeIndex: 0, NodeName: nodes[1].Name, NodeUID: nodes[1].UID, State: sgpuprojection.StateProjected},
		{RackName: rackB.Name, RackUID: rackB.UID, NodeIndex: 0, NodeName: nodes[4].Name, NodeUID: nodes[4].UID, State: sgpuprojection.StateProjected},
		{RackName: rackA.Name, RackUID: rackA.UID, NodeIndex: 1, NodeName: nodes[2].Name, NodeUID: nodes[2].UID, State: sgpuprojection.StateConflict, Reason: sgpuprojection.ReasonDuplicateBinding},
	}
	rackA.Spec.ProfileRef = statusProfileReference(t, profiles["pa"])
	rackB.Spec.ProfileRef = statusProfileReference(t, profiles["pb"])
	setStatusProjection(nodes[1], rackA, &rackA.Spec.Nodes[0])
	setStatusProjection(nodes[4], rackB, &rackB.Spec.Nodes[0])
	return InventoryInput{
		Inventory: inventory, Profiles: profiles, Racks: []*mokkav1alpha1.SGPURack{rackA, rackB}, Nodes: nodes,
		RackResult: sgpuinventory.Result{
			Accepted: true, ResolvedRefs: false,
			ProfileIssues: []sgpuinventory.ProfileIssue{{RackGroup: "missing", ProfileName: "missing", Reason: "NotFound"}},
			Allocation:    allocation,
		},
		Projection: projection,
	}
}

func singleProjectedInventoryInput(t testing.TB) InventoryInput {
	t.Helper()
	input := aggregateInput(t)
	input.Inventory.Spec.RackGroups = input.Inventory.Spec.RackGroups[:1]
	input.Inventory.Spec.RackGroups[0].Count = 1
	input.Profiles = map[string]*mokkav1alpha1.SGPURackProfile{"pa": profile("pa", 1, 1)}
	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: input.Inventory.Name, InventoryUID: input.Inventory.UID,
		Group: input.Inventory.Spec.RackGroups[0], Profile: input.Profiles["pa"],
	})
	require.NoError(t, err)
	rendered.Spec.Nodes[0].NodeRef = input.Racks[0].Spec.Nodes[0].NodeRef
	input.Racks[0].Spec = rendered.Spec
	input.Racks = input.Racks[:1]
	input.Nodes = input.Nodes[1:2]
	setStatusProjection(input.Nodes[0], input.Racks[0], &input.Racks[0].Spec.Nodes[0])
	input.RackResult = sgpuinventory.Result{Accepted: true, ResolvedRefs: true}
	input.Projection = projectedOutcomeFor(input.Racks[0], &input.Racks[0].Spec.Nodes[0])
	return input
}

func singleProjectedRackInput(t testing.TB) RackInput {
	t.Helper()
	input := singleProjectedInventoryInput(t)
	rack := input.Racks[0].DeepCopy()
	node := input.Nodes[0].DeepCopy()
	setStatusProjection(node, rack, &rack.Spec.Nodes[0])
	return RackInput{
		Rack: rack, Racks: []*mokkav1alpha1.SGPURack{rack}, Nodes: []*corev1.Node{node},
		Projection: projectedOutcomeFor(rack, &rack.Spec.Nodes[0]),
	}
}

func projectedOutcomeFor(
	rack *mokkav1alpha1.SGPURack,
	slot *mokkav1alpha1.SGPURackNode,
) []sgpuprojection.Outcome {
	return []sgpuprojection.Outcome{{
		InventoryName: rack.Spec.InventoryRef.Name,
		InventoryUID:  rack.Spec.InventoryRef.UID,
		RackGroup:     rack.Spec.Identity.RackGroup,
		RackName:      rack.Name,
		RackUID:       rack.UID,
		RackIndex:     rack.Spec.Identity.RackIndex,
		NodeIndex:     slot.Index,
		NodeName:      slot.NodeRef.Name,
		NodeUID:       slot.NodeRef.UID,
		State:         sgpuprojection.StateProjected,
	}}
}

func setStatusProjection(
	node *corev1.Node,
	rack *mokkav1alpha1.SGPURack,
	slot *mokkav1alpha1.SGPURackNode,
) {
	assignment, err := sgpuassignment.EncodeAssignment(rack, slot, 1)
	if err != nil {
		panic(err)
	}
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	node.Labels[sgpumetadata.AssignedLabel] = "true"
	node.Labels[sgpumetadata.AssignmentRecordedLabel] = "true"
	node.Labels[sgpumetadata.CliqueLabel] =
		fmt.Sprintf("%s.%d", rack.Spec.Identity.FabricUUID, rack.Spec.Identity.CliqueID)
	labels := []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel, sgpumetadata.AssignmentRecordedLabel}
	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
	node.Annotations[sgpumetadata.AssignmentAnnotation] = assignment
	node.ManagedFields = nil
	setStatusManagedFields(node, sgpuprojection.FieldManager, labels,
		[]string{sgpumetadata.AssignmentAnnotation})
}

func setStatusManagedFields(node *corev1.Node, manager string, labelKeys, annotationKeys []string) {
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

func decodeStatusAssignment(node *corev1.Node) sgpuassignment.Assignment {
	assignment, err := sgpuassignment.DecodeAssignment(
		node.Annotations[sgpumetadata.AssignmentAnnotation],
	)
	if err != nil {
		panic(err)
	}
	return assignment
}

func encodeStatusAssignment(assignment sgpuassignment.Assignment) string {
	raw, err := json.Marshal(assignment)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func placement(values ...string) *mokkav1alpha1.RackPlacement {
	return &mokkav1alpha1.RackPlacement{NodeSelector: &mokkav1alpha1.RackNodeSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "pool", Operator: metav1.LabelSelectorOpIn, Values: values,
	}}}}
}

func profile(name string, nodesPerRack, gpus int32) *mokkav1alpha1.SGPURackProfile {
	slots := make([]mokkav1alpha1.GPUSlot, gpus)
	for i := range slots {
		slots[i] = mokkav1alpha1.GPUSlot{
			Index: int32(i), PCIAddress: fmt.Sprintf("0000:%02x:00.0", i+1), RootComplex: "pci0000:00",
		}
	}
	return &mokkav1alpha1.SGPURackProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Generation: 1},
		Spec: mokkav1alpha1.SGPURackProfileSpec{
			Rack: mokkav1alpha1.SGPURackShape{NodesPerRack: nodesPerRack},
			Node: mokkav1alpha1.SGPUNode{
				GPUs: mokkav1alpha1.SGPUGPUs{Count: gpus}, Topology: &mokkav1alpha1.SGPUTopology{GPUSlots: slots},
			},
		},
	}
}

func statusProfileReference(t testing.TB, profile *mokkav1alpha1.SGPURackProfile) mokkav1alpha1.SGPURackProfileReference {
	t.Helper()
	revision, err := rackrender.ProfileRevision(profile.Spec)
	require.NoError(t, err)
	return mokkav1alpha1.SGPURackProfileReference{
		Name: profile.Name, UID: profile.UID, Generation: profile.Generation, Revision: revision,
	}
}

func node(name string, uid types.UID, eligible bool, pool string) *corev1.Node {
	labels := map[string]string{"pool": pool}
	if eligible {
		labels[allocate.EligibleNodeLabel] = "true"
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid, Labels: labels}}
}

type nodeBinding struct {
	name string
	uid  types.UID
}

func statusRack(inventory *mokkav1alpha1.SGPUInventory, name string, uid types.UID, group string, index int32, bindings []nodeBinding) *mokkav1alpha1.SGPURack {
	slots := make([]mokkav1alpha1.SGPURackNode, len(bindings))
	for i, binding := range bindings {
		slots[i] = mokkav1alpha1.SGPURackNode{
			Index:   int32(i),
			NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: binding.name, UID: binding.uid, AssignmentGeneration: 1},
		}
	}
	return &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: uid, Generation: 4,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(inventory, mokkav1alpha1.SchemeGroupVersion.WithKind("SGPUInventory"))},
		},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: inventory.Name, UID: inventory.UID},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: group, RackIndex: index},
			Nodes:        slots,
		},
	}
}

func groupKey(inventory *mokkav1alpha1.SGPUInventory, group string) allocate.RackGroupKey {
	return allocate.RackGroupKey{InventoryName: inventory.Name, InventoryUID: inventory.UID, RackGroup: group}
}

func binding(inventory *mokkav1alpha1.SGPUInventory, group string, rackIndex, nodeIndex int32, node *corev1.Node) allocate.Binding {
	return allocate.Binding{
		Coordinate: allocate.Coordinate{Group: groupKey(inventory, group), RackIndex: rackIndex, NodeIndex: nodeIndex},
		Node:       allocate.NodeReference{Name: node.Name, UID: node.UID},
	}
}

func allocationNode(node *corev1.Node) allocate.KubernetesNode {
	return allocate.KubernetesNode{Name: node.Name, UID: node.UID, Labels: node.Labels}
}

func condition(conditions []metav1.Condition, conditionType string) metav1.Condition {
	for _, condition := range conditions {
		if condition.Type == conditionType {
			return condition
		}
	}
	return metav1.Condition{}
}

type fakeInventoryWriter struct {
	object       *mokkav1alpha1.SGPUInventory
	conflictOnce bool
	updates      int
}

func (f *fakeInventoryWriter) Get(context.Context, string, metav1.GetOptions) (*mokkav1alpha1.SGPUInventory, error) {
	return f.object.DeepCopy(), nil
}

func (f *fakeInventoryWriter) UpdateStatus(_ context.Context, candidate *mokkav1alpha1.SGPUInventory, _ metav1.UpdateOptions) (*mokkav1alpha1.SGPUInventory, error) {
	f.updates++
	if f.conflictOnce {
		f.conflictOnce = false
		return nil, apierrors.NewConflict(schema.GroupResource{Resource: "sgpuinventories"}, candidate.Name, errors.New("test conflict"))
	}
	f.object = candidate.DeepCopy()
	return f.object.DeepCopy(), nil
}

type fakeRackWriter struct {
	object            *mokkav1alpha1.SGPURack
	getErr            error
	updateErr         error
	conflictOnce      bool
	conflictConverges bool
	// conflictStores is the status another writer stores before the conflict.
	conflictStores *mokkav1alpha1.SGPURackStatus
	gets           int
	updates        int
}

func (f *fakeRackWriter) Get(context.Context, string, metav1.GetOptions) (*mokkav1alpha1.SGPURack, error) {
	f.gets++
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.object.DeepCopy(), nil
}

func (f *fakeRackWriter) UpdateStatus(_ context.Context, candidate *mokkav1alpha1.SGPURack, _ metav1.UpdateOptions) (*mokkav1alpha1.SGPURack, error) {
	f.updates++
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	if f.conflictOnce {
		f.conflictOnce = false
		if f.conflictConverges {
			f.object.Status = candidate.Status
		}
		if f.conflictStores != nil {
			f.object.Status = *f.conflictStores.DeepCopy()
		}
		return nil, apierrors.NewConflict(schema.GroupResource{Resource: "sgpuracks"}, candidate.Name, errors.New("test conflict"))
	}
	f.object = candidate.DeepCopy()
	return f.object.DeepCopy(), nil
}

// testManifest lists the inputs of a rack as if its cached inventory and
// profile were the ones it was rendered from.
func testManifest(rack *mokkav1alpha1.SGPURack) sgpupublication.Manifest {
	return sgpupublication.Manifest{
		RackSpecGeneration: rack.Generation,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: rack.Spec.InventoryRef.UID, Generation: 1},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID:        rack.Spec.ProfileRef.UID,
			Generation: rack.Spec.ProfileRef.Generation,
			Revision:   rack.Spec.ProfileRef.Revision,
		},
	}
}
