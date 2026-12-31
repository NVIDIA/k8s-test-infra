// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// legacyAssignment publishes testRack's binding in the format written before
// assignment generations.
const legacyAssignment = `{"v":1,"inventory":{"name":"inventory","uid":"inventory-uid"},"rack":{"name":"rack","uid":"rack-uid"},"profile":{"name":"profile","uid":"profile-uid","revision":"revision"},"rackGroup":"group","rackIndex":0,"nodeIndex":0,"nodeUID":"node-uid"}`

func TestProjectAppliesOnlyOwnedMetadataWithExactAssignment(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	node.ResourceVersion = "7"
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)

	outcome, err := controller.Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.Equal(t, StateProjected, outcome.State)
	require.Len(t, patcher.calls, 1)
	call := patcher.calls[0]
	require.Equal(t, types.ApplyPatchType, call.patchType)
	require.Equal(t, FieldManager, call.options.FieldManager)
	require.NotNil(t, call.options.Force)
	require.False(t, *call.options.Force)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(call.data, &payload))
	require.Equal(t, "v1", payload["apiVersion"])
	require.Equal(t, "Node", payload["kind"])
	metadata := payload["metadata"].(map[string]any)
	require.Equal(t, node.Name, metadata["name"])
	require.Equal(t, string(node.UID), metadata["uid"], "apply must not cross a same-name Node replacement")
	require.Equal(t, node.ResourceVersion, metadata["resourceVersion"], "apply must not overwrite a Node it has not seen")
	require.Equal(t, map[string]any{
		sgpumetadata.AssignedLabel:           "true",
		sgpumetadata.CliqueLabel:             rack.Spec.Identity.FabricUUID + ".0",
		sgpumetadata.AssignmentRecordedLabel: "true",
	}, metadata["labels"], "the recorded label lets replicas find the Node by label after it loses mokka.nvidia.com/sgpu-node")
	require.Equal(t, map[string]any{
		sgpumetadata.AssignmentAnnotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":4,"assigned":true,"rack":{"name":"rack","uid":"rack-uid"},"rackGroup":"group","rackIndex":0,"nodeIndex":0,"minRackPublishedGeneration":9}`,
	}, metadata["annotations"], "the annotation publishes the binding's generation and the published generation that covers it")
	require.Empty(t, controller.Outcomes(), "successful projections are derived from Node metadata for status")
}

func TestProjectRejectsDisallowedReplacementAndClearsPriorConflict(t *testing.T) {
	rack := testRack()
	cache := &fakeCache{
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
		projectionTarget: func(*mokkav1alpha1.SGPURack, *mokkav1alpha1.SGPURackNode) (*corev1.Node, bool, error) {
			return nil, false, nil
		},
		nodeLookup: func(context.Context, string) (*corev1.Node, error) {
			t.Fatal("a disallowed projection must not fall back to a live Node GET")
			return nil, nil
		},
	}
	patcher := &recordingPatcher{}
	controller := NewController(cache, patcher)
	conflict := outcomeFor(rack, &rack.Spec.Nodes[0])
	conflict.State, conflict.Reason = StateConflict, ReasonNodeMetadataConflict
	controller.record(conflict)
	rack.Spec.Nodes[0].NodeRef = &mokkav1alpha1.SGPUNodeReference{Name: "replacement", UID: "replacement-uid"}

	outcome, err := controller.Project(t.Context(), rack.Name, 0)

	require.NoError(t, err)
	require.Equal(t, StateAbsent, outcome.State)
	require.Equal(t, ReasonBindingNotAllocated, outcome.Reason)
	require.Empty(t, patcher.calls)
	require.Empty(t, controller.Outcomes(), "a terminal disallowed result clears the prior conflict at the coordinate")
}

func TestProjectAddsTheRecordedLabelToAProjectionWithoutIt(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	delete(node.Labels, sgpumetadata.AssignmentRecordedLabel)
	setManagedFields(node, FieldManager, []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel},
		[]string{sgpumetadata.AssignmentAnnotation})
	require.False(t, MatchesBinding(node, rack, &rack.Spec.Nodes[0]),
		"without the recorded label, no replica keeps the Node once it loses mokka.nvidia.com/sgpu-node")
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}

	outcome, err := NewController(cache, patcher).Project(t.Context(), rack.Name, 0)

	require.NoError(t, err)
	require.Equal(t, StateProjected, outcome.State)
	require.Len(t, patcher.calls, 1)
	projected := applyNodePayload(node, node.Name, patcher.calls[0].data)
	require.Equal(t, node.Annotations, projected.Annotations, "the assignment stays as published")
	require.True(t, MatchesBinding(projected, rack, &rack.Spec.Nodes[0]))
}

func TestProjectSkipsApplyForExactOwnedProjection(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)

	for range 100 {
		outcome, err := controller.Project(t.Context(), rack.Name, 0)
		require.NoError(t, err)
		require.Equal(t, StateProjected, outcome.State)
		require.Equal(t, ReasonProjected, outcome.Reason)
	}

	require.Empty(t, patcher.calls)
	require.Empty(t, controller.Outcomes(), "the fast path must not retain successful outcomes")
}

func TestProjectAppliesWhenExactValuesAreNotOwned(t *testing.T) {
	tests := []struct {
		name        string
		manager     string
		labels      []string
		annotations []string
	}{
		{name: "no managed fields"},
		{name: "partial ownership", manager: FieldManager, labels: []string{sgpumetadata.AssignedLabel}, annotations: []string{sgpumetadata.AssignmentAnnotation}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			setExactProjection(t, node, rack)
			if test.manager != "" {
				setManagedFields(node, test.manager, test.labels, test.annotations)
			}
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node}
			controller := NewController(cache, patcher)

			outcome, err := controller.Project(t.Context(), rack.Name, 0)
			require.NoError(t, err)
			require.Equal(t, StateProjected, outcome.State)
			require.Len(t, patcher.calls, 1, "SSA must establish ownership for later cleanup")
		})
	}
}

func TestProjectRejectsExactValuesWithForeignOwnership(t *testing.T) {
	tests := []struct {
		name        string
		mokkaLabels []string
		foreign     []string
		wantFields  []string
	}{
		{
			name:       "foreign owner has every exact value",
			foreign:    []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel, sgpumetadata.AssignmentAnnotation},
			wantFields: []string{sgpumetadata.AssignedLabel, sgpumetadata.AssignmentAnnotation, sgpumetadata.CliqueLabel},
		},
		{
			name:        "foreign owner intersects partial Mokka ownership",
			mokkaLabels: []string{sgpumetadata.AssignedLabel},
			foreign:     []string{sgpumetadata.CliqueLabel},
			wantFields:  []string{sgpumetadata.CliqueLabel},
		},
		{
			name:        "foreign owner shares one Mokka field",
			mokkaLabels: []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel},
			foreign:     []string{sgpumetadata.AssignedLabel},
			wantFields:  []string{sgpumetadata.AssignedLabel},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			setExactProjection(t, node, rack)
			if len(test.mokkaLabels) > 0 {
				setManagedFields(node, FieldManager, test.mokkaLabels, []string{sgpumetadata.AssignmentAnnotation})
			}
			foreignLabels := make([]string, 0, len(test.foreign))
			foreignAnnotations := make([]string, 0, 1)
			for _, field := range test.foreign {
				if field == sgpumetadata.AssignmentAnnotation {
					foreignAnnotations = append(foreignAnnotations, field)
				} else {
					foreignLabels = append(foreignLabels, field)
				}
			}
			setManagedFields(node, "other-controller", foreignLabels, foreignAnnotations)
			cache := &fakeCache{
				nodes: map[string]*corev1.Node{node.Name: node},
				racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
			}
			patcher := &recordingPatcher{node: node}

			outcome, err := NewController(cache, patcher).Project(t.Context(), rack.Name, 0)

			var conflict *MetadataConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, test.wantFields, conflict.Fields)
			require.Equal(t, StateConflict, outcome.State)
			require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
			require.Empty(t, patcher.calls, "foreign ownership must be rejected before SSA")
		})
	}
}

func TestProjectRejectsForeignCoOwnerInApplyResponse(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	response := node.DeepCopy()
	setExactProjection(t, response, rack)
	setManagedFields(response, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	setManagedFields(response, "racing-controller", []string{sgpumetadata.AssignedLabel}, nil)
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: node},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	patcher := &recordingPatcher{response: response}

	outcome, err := NewController(cache, patcher).Project(t.Context(), rack.Name, 0)

	var conflict *MetadataConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, []string{sgpumetadata.AssignedLabel}, conflict.Fields)
	require.Equal(t, StateConflict, outcome.State)
	require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
	require.Len(t, patcher.calls, 1, "the race is detected from the one apply response")
	require.False(t, *patcher.calls[0].options.Force)
}

func TestProjectRequiresCliqueOwnership(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	setManagedFields(node, FieldManager, []string{sgpumetadata.AssignedLabel}, []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}

	outcome, err := NewController(cache, patcher).Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.Equal(t, StateProjected, outcome.State)
	require.Len(t, patcher.calls, 1)
}

func TestProjectRetainsPartialAndConflictingMetadataBehavior(t *testing.T) {
	tests := []struct {
		name          string
		mutate        func(*corev1.Node)
		wantConflict  bool
		conflictField string
	}{
		{
			name:   "partial metadata is completed",
			mutate: func(node *corev1.Node) { delete(node.Labels, sgpumetadata.CliqueLabel) },
		},
		{
			name:          "wrong assigned label conflicts",
			mutate:        func(node *corev1.Node) { node.Labels[sgpumetadata.AssignedLabel] = "foreign" },
			wantConflict:  true,
			conflictField: sgpumetadata.AssignedLabel,
		},
		{
			name:          "wrong clique label conflicts",
			mutate:        func(node *corev1.Node) { node.Labels[sgpumetadata.CliqueLabel] = "foreign" },
			wantConflict:  true,
			conflictField: sgpumetadata.CliqueLabel,
		},
		{
			name:          "wrong annotation conflicts",
			mutate:        func(node *corev1.Node) { node.Annotations[sgpumetadata.AssignmentAnnotation] = "foreign" },
			wantConflict:  true,
			conflictField: sgpumetadata.AssignmentAnnotation,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			setExactProjection(t, node, rack)
			setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
			test.mutate(node)
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node}

			outcome, err := NewController(cache, patcher).Project(t.Context(), rack.Name, 0)
			if !test.wantConflict {
				require.NoError(t, err)
				require.Equal(t, StateProjected, outcome.State)
				require.Len(t, patcher.calls, 1)
				return
			}
			var conflict *MetadataConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, []string{test.conflictField}, conflict.Fields)
			require.Equal(t, StateConflict, outcome.State)
			require.Empty(t, patcher.calls)
		})
	}
}

func TestProjectPreservesIncompatibleValuesAndSurfacesPatchConflicts(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	node.Labels = map[string]string{sgpumetadata.AssignedLabel: "foreign"}
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)

	outcome, err := controller.Project(t.Context(), rack.Name, 0)
	require.Error(t, err)
	require.ErrorAs(t, err, new(*MetadataConflictError))
	require.Equal(t, StateConflict, outcome.State)
	require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
	require.Empty(t, patcher.calls)
	require.Equal(t, []Outcome{outcome}, controller.Outcomes())
	require.Equal(t, "foreign", node.Labels[sgpumetadata.AssignedLabel])

	node.Labels = nil
	patcher.err = fieldManagerConflict(sgpumetadata.AssignedLabel)
	outcome, err = controller.Project(t.Context(), rack.Name, 0)
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err))
	require.Equal(t, StateConflict, outcome.State)
	require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
	require.Len(t, patcher.calls, 1)
}

func TestNodeWritesFromAStaleCopyWaitForTheCache(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, *corev1.Node, *mokkav1alpha1.SGPURack)
		write   func(context.Context, *Controller, *mokkav1alpha1.SGPURack) (Outcome, error)
	}{
		{
			name:    "a projection",
			prepare: func(*testing.T, *corev1.Node, *mokkav1alpha1.SGPURack) {},
			write: func(ctx context.Context, controller *Controller, rack *mokkav1alpha1.SGPURack) (Outcome, error) {
				return controller.Project(ctx, rack.Name, 0)
			},
		},
		{
			name: "a release",
			prepare: func(t *testing.T, node *corev1.Node, rack *mokkav1alpha1.SGPURack) {
				t.Helper()
				setExactProjection(t, node, rack)
				setManagedFields(node, FieldManager,
					[]string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel}, []string{sgpumetadata.AssignmentAnnotation})
			},
			write: func(ctx context.Context, controller *Controller, rack *mokkav1alpha1.SGPURack) (Outcome, error) {
				return controller.Cleanup(ctx, cleanupFor(rack))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			tt.prepare(t, node, rack)
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node, err: fieldManagerConflict(sgpumetadata.AssignedLabel)}
			controller := NewController(cache, patcher)
			outcome, err := tt.write(t.Context(), controller, rack)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrNodeCacheStale)
			require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason, "a label another manager owns is a metadata conflict")
			require.Len(t, controller.Outcomes(), 1)

			patcher.err = staleNodeConflict(node.Name)
			outcome, err = tt.write(t.Context(), controller, rack)

			require.ErrorIs(t, err, ErrNodeCacheStale)
			require.True(t, apierrors.IsConflict(err))
			require.Equal(t, StatePending, outcome.State)
			require.Equal(t, ReasonNodeCacheStale, outcome.Reason)
			require.Empty(t, controller.Outcomes(), "a write from a stale copy reports no metadata conflict")
		})
	}
}

func TestProjectRejectsDuplicateBindingsAndExactUIDReplacement(t *testing.T) {
	rack := testRack()
	duplicate := rack.DeepCopy()
	duplicate.Name = "other-rack"
	duplicate.UID = "other-rack-uid"
	duplicate.Spec.Identity.RackIndex = 1
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{"node": testNode("node", "node-uid")},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack, duplicate.Name: duplicate},
	}
	patcher := &recordingPatcher{}
	controller := NewController(cache, patcher)

	outcome, err := controller.Project(t.Context(), rack.Name, 0)
	require.Error(t, err)
	require.Equal(t, StateConflict, outcome.State)
	require.Equal(t, ReasonDuplicateBinding, outcome.Reason)
	require.Empty(t, patcher.calls)
	require.Empty(t, controller.Outcomes(), "duplicate binding outcomes are not used by projection status")

	delete(cache.racks, duplicate.Name)
	cache.nodes["node"] = testNode("node", "replacement-uid")
	outcome, err = controller.Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.Equal(t, StateAbsent, outcome.State)
	require.Empty(t, patcher.calls)
}

func TestCleanupPassesCancellationToNodeLookup(t *testing.T) {
	rack := testRack()
	lookupStarted := make(chan context.Context, 1)
	cache := &fakeCache{
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
		nodeLookup: func(ctx context.Context, _ string) (*corev1.Node, error) {
			lookupStarted <- ctx
			<-ctx.Done()
			return nil, context.Cause(ctx)
		},
	}
	controller := NewController(cache, &recordingPatcher{})
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := controller.Cleanup(ctx, cleanupFor(rack))
		result <- err
	}()

	lookupCtx := <-lookupStarted
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	require.ErrorIs(t, context.Cause(lookupCtx), context.Canceled)
}

func TestCleanupRequiresExactAnnotationAndSupportsPartialProgress(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], rack.Status.Published.Generation)
	require.NoError(t, err)
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
	node.Labels = map[string]string{
		sgpumetadata.AssignedLabel: "true", sgpumetadata.CliqueLabel: "foreign-clique", sgpumetadata.AssignmentRecordedLabel: "true",
	}
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	outcome, err := controller.Cleanup(t.Context(), cleanup)
	require.Error(t, err)
	require.Equal(t, StateConflict, outcome.State)
	require.False(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)
	var partial map[string]any
	require.NoError(t, json.Unmarshal(patcher.calls[0].data, &partial))
	metadata := partial["metadata"].(map[string]any)
	require.Equal(t, map[string]any{sgpumetadata.AssignmentRecordedLabel: "true"}, metadata["labels"],
		"SSA deletes the labels the manager owned and omits; the recorded label stays with the annotation")
	require.Equal(t, map[string]any{sgpumetadata.AssignmentAnnotation: assignment}, metadata["annotations"], "the binding identity remains until cleanup can finish")

	partialResponse := applyNodePayload(node, node.Name, patcher.calls[0].data)
	cache.nodes[node.Name] = partialResponse
	patcher.node = partialResponse
	patcher.calls = nil
	outcome, err = controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.Equal(t, StateCleaned, outcome.State)
	require.True(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)
	var complete map[string]any
	require.NoError(t, json.Unmarshal(patcher.calls[0].data, &complete))
	metadata = complete["metadata"].(map[string]any)
	require.Equal(t, map[string]any{sgpumetadata.AssignmentRecordedLabel: "true"}, metadata["labels"],
		"the recorded label stays with the tombstone")
	require.Equal(t, map[string]any{
		sgpumetadata.AssignmentAnnotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":5,"assigned":false}`,
	}, metadata["annotations"], "the release leaves a tombstone one generation above the binding")
}

func TestCleanupLeavesOutARecordedLabelThatAnotherManagerHolds(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	assignment := node.Annotations[sgpumetadata.AssignmentAnnotation]
	node.Labels[sgpumetadata.AssignmentRecordedLabel] = "false"
	setManagedFields(node, FieldManager, []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel},
		[]string{sgpumetadata.AssignmentAnnotation})
	setManagedFields(node, "kubectl-label", []string{sgpumetadata.AssignmentRecordedLabel}, nil)
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	outcome, err := controller.Cleanup(t.Context(), cleanup)

	require.Error(t, err)
	require.Equal(t, StateConflict, outcome.State)
	require.False(t, controller.Ready(cleanup), "the release waits while another manager holds the recorded label")
	require.Len(t, patcher.calls, 1)
	var partial map[string]any
	require.NoError(t, json.Unmarshal(patcher.calls[0].data, &partial))
	metadata := partial["metadata"].(map[string]any)
	require.NotContains(t, metadata, "labels",
		"the API server refuses the whole apply if it asks for a value another manager owns, so the assigned and clique labels go only without the recorded label")
	require.Equal(t, map[string]any{sgpumetadata.AssignmentAnnotation: assignment}, metadata["annotations"])

	// The other manager lets go the way its next apply without the label does.
	released := applyNodePayload(node, node.Name, patcher.calls[0].data)
	delete(released.Labels, sgpumetadata.AssignmentRecordedLabel)
	released.ManagedFields = nil
	setManagedFields(released, FieldManager, nil, []string{sgpumetadata.AssignmentAnnotation})
	cache.nodes[node.Name] = released
	patcher.node = released
	patcher.calls = nil

	outcome, err = controller.Cleanup(t.Context(), cleanup)

	require.NoError(t, err)
	require.Equal(t, StateCleaned, outcome.State)
	require.True(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)
	var complete map[string]any
	require.NoError(t, json.Unmarshal(patcher.calls[0].data, &complete))
	metadata = complete["metadata"].(map[string]any)
	require.Equal(t, map[string]any{sgpumetadata.AssignmentRecordedLabel: "true"}, metadata["labels"],
		"the recorded label comes back with the tombstone")
}

func TestCleanupRetryClearsMetadataConflictOnGenericError(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: node},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	patcher := &recordingPatcher{err: fieldManagerConflict(sgpumetadata.AssignedLabel)}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	outcome, err := controller.Cleanup(t.Context(), cleanup)
	require.Error(t, err)
	require.Equal(t, StateConflict, outcome.State)
	require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
	require.Equal(t, []Outcome{outcome}, controller.Outcomes())

	patcher.err = errors.New("temporary apply failure")
	outcome, err = controller.Cleanup(t.Context(), cleanup)
	require.EqualError(t, err, "temporary apply failure")
	require.Equal(t, StateError, outcome.State)
	require.Equal(t, ReasonProjectionError, outcome.Reason)
	require.Empty(t, controller.Outcomes(), "a conclusive non-conflict cleanup retry clears the prior marker")
}

func TestCleanupRejectsResponseThatRetainsProjectionFields(t *testing.T) {
	tests := []struct {
		name                 string
		retainedLabels       []string
		retainedAnnotation   bool
		removeBeforeRetry    string
		wantFieldsAfterRetry []string
	}{
		{
			name:                 "assignment annotation",
			retainedAnnotation:   true,
			wantFieldsAfterRetry: []string{sgpumetadata.AssignmentAnnotation},
		},
		{
			name:                 "assigned label",
			retainedLabels:       []string{sgpumetadata.AssignedLabel},
			wantFieldsAfterRetry: []string{sgpumetadata.AssignedLabel},
		},
		{
			name:                 "clique label",
			retainedLabels:       []string{sgpumetadata.CliqueLabel},
			wantFieldsAfterRetry: []string{sgpumetadata.CliqueLabel},
		},
		{
			name:                 "one of two retained labels is removed",
			retainedLabels:       []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel},
			removeBeforeRetry:    sgpumetadata.AssignedLabel,
			wantFieldsAfterRetry: []string{sgpumetadata.CliqueLabel},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			setExactProjection(t, node, rack)
			setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
			response := testNode(node.Name, node.UID)
			for _, key := range test.retainedLabels {
				if response.Labels == nil {
					response.Labels = make(map[string]string)
				}
				response.Labels[key] = node.Labels[key]
			}
			var foreignAnnotations []string
			if test.retainedAnnotation {
				response.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: node.Annotations[sgpumetadata.AssignmentAnnotation]}
				foreignAnnotations = []string{sgpumetadata.AssignmentAnnotation}
			}
			setManagedFields(response, "racing-controller", test.retainedLabels, foreignAnnotations)
			cache := &fakeCache{
				nodes: map[string]*corev1.Node{node.Name: node},
				racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
			}
			patcher := &recordingPatcher{response: response}
			controller := NewController(cache, patcher)
			cleanup := cleanupFor(rack)

			outcome, err := controller.Cleanup(t.Context(), cleanup)

			var conflict *MetadataConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, StateConflict, outcome.State)
			require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
			require.False(t, controller.Ready(cleanup), "retained metadata must keep the exact binding gated")
			require.Len(t, patcher.calls, 1)

			cache.nodes[node.Name] = response
			if test.removeBeforeRetry != "" {
				response = response.DeepCopy()
				delete(response.Labels, test.removeBeforeRetry)
				cache.nodes[node.Name] = response
			}
			outcome, err = controller.Cleanup(t.Context(), cleanup)
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, test.wantFieldsAfterRetry, conflict.Fields)
			require.Equal(t, StateConflict, outcome.State)
			require.False(t, controller.Ready(cleanup))
			require.Len(t, patcher.calls, 1, "observed foreign-only ownership must not trigger another destructive apply")
			assertStateIndexesExact(t, controller)
			controller.mu.RLock()
			require.Len(t, controller.cleanupBlocks, 1, "one live exact binding must retain one bounded cleanup block")
			controller.mu.RUnlock()

			clean := testNode(node.Name, node.UID)
			cache.nodes[node.Name] = clean
			patcher.response, patcher.node = nil, clean
			outcome, err = controller.Cleanup(t.Context(), cleanup)
			require.NoError(t, err)
			require.Equal(t, StateCleaned, outcome.State)
			require.True(t, controller.Ready(cleanup))
			require.Len(t, patcher.calls, 2, "after external removal the release still fences the binding's generation")
			assertStateIndexesExact(t, controller)
		})
	}
}

func TestCleanupAcknowledgesSoleOwnerOnlyAfterCleanResponse(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	response := testNode(node.Name, node.UID)
	response.Annotations = map[string]string{
		sgpumetadata.AssignmentAnnotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":5,"assigned":false}`,
	}
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: node},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	patcher := &recordingPatcher{response: response}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	outcome, err := controller.Cleanup(t.Context(), cleanup)

	require.NoError(t, err)
	require.Equal(t, StateCleaned, outcome.State)
	require.True(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)
}

func TestCleanupTreatsAbsentExactUIDAsCleanAndPreservesStaleAnnotation(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: `{"v":1,"nodeUID":"somebody-else"}`}
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	outcome, err := controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.Equal(t, StateCleaned, outcome.State)
	require.True(t, controller.Ready(cleanup))
	require.Empty(t, patcher.calls)
	require.Contains(t, node.Annotations, sgpumetadata.AssignmentAnnotation)

	_, err = controller.Project(t.Context(), rack.Name, 0) // a stale apply preserves the cleanup acknowledgement
	require.NoError(t, err)
	cache.nodes["node"] = testNode("node", "replacement-uid")
	outcome, err = controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.Equal(t, StateCleaned, outcome.State)
	require.True(t, controller.Ready(cleanup))
	require.Empty(t, patcher.calls)
}

func TestStaleProjectionApplyDoesNotRecreateMetadataAfterCleanup(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], rack.Status.Published.Generation)
	require.NoError(t, err)
	node.Labels = map[string]string{sgpumetadata.AssignedLabel: "true", sgpumetadata.CliqueLabel: rack.Spec.Identity.FabricUUID + ".0"}
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: node},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)

	_, err = controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.True(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)

	_, err = controller.Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.True(t, controller.Ready(cleanup), "a stale apply must preserve the cleanup acknowledgement")
	require.Len(t, patcher.calls, 1, "a stale apply must not recreate metadata after cleanup")
}

func TestReturningEligibleNodeFreshProjectionSupersedesCleanupAcknowledgement(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	node.Labels[allocate.EligibleNodeLabel] = "true"
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	ineligible := node.DeepCopy()
	delete(ineligible.Labels, allocate.EligibleNodeLabel)
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: ineligible},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	patcher := &recordingPatcher{node: ineligible}
	controller := NewController(cache, patcher)
	cleanup := cleanupFor(rack)
	cleanup.Reason = sgpurelease.NodeIneligible

	_, err := controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.True(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1)
	cleaned := applyNodePayload(ineligible, node.Name, patcher.calls[0].data)
	require.NotContains(t, cleaned.Labels, sgpumetadata.AssignedLabel)
	require.NotContains(t, cleaned.Labels, sgpumetadata.CliqueLabel)
	require.JSONEq(t, `{"v":1,"nodeUID":"node-uid","assignmentGeneration":5,"assigned":false}`,
		cleaned.Annotations[sgpumetadata.AssignmentAnnotation])

	returning := cleaned.DeepCopy()
	returning.Labels = map[string]string{allocate.EligibleNodeLabel: "true"}
	cache.nodes[node.Name] = returning
	patcher.node = returning
	outcome, err := controller.ProjectFresh(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.Equal(t, StatePending, outcome.State)
	require.Equal(t, ReasonAssignmentSuperseded, outcome.Reason)
	require.False(t, controller.Ready(cleanup))
	require.Len(t, patcher.calls, 1, "republishing generation 4 would hide the release at generation 5")

	// The rack reconcile gives the binding a generation above the tombstone,
	// and the rack publishes it.
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 6
	rack.Generation++
	rack.Status.Published = &mokkav1alpha1.SGPURackPublication{Generation: 10, RackSpecGeneration: rack.Generation}
	outcome, err = controller.Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	require.Equal(t, StateProjected, outcome.State)
	require.Len(t, patcher.calls, 2, "a newly observed binding must restore its projection")
	restored := applyNodePayload(returning, node.Name, patcher.calls[1].data)
	require.True(t, MatchesBinding(restored, rack, &rack.Spec.Nodes[0]))
}

func TestProjectWaitsUntilThePublishedStateCoversTheBinding(t *testing.T) {
	tests := []struct {
		name   string
		change func(rack *mokkav1alpha1.SGPURack)
	}{
		{name: "nothing published", change: func(rack *mokkav1alpha1.SGPURack) { rack.Status.Published = nil }},
		{
			name:   "an older rack spec published",
			change: func(rack *mokkav1alpha1.SGPURack) { rack.Status.Published.RackSpecGeneration = rack.Generation - 1 },
		},
		{
			name:   "no assignment generation chosen",
			change: func(rack *mokkav1alpha1.SGPURack) { rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 0 },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := testRack()
			tt.change(rack)
			node := testNode("node", "node-uid")
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node}
			controller := NewController(cache, patcher)

			outcome, err := controller.Project(t.Context(), rack.Name, 0)

			require.NoError(t, err)
			require.Equal(t, StatePending, outcome.State)
			require.Equal(t, ReasonPublicationPending, outcome.Reason)
			require.Empty(t, patcher.calls, "the Node must not name a binding readers cannot pair with rack state")
		})
	}
}

func TestProjectLeavesAPublishedAssignmentAsLaterRackStateIsPublished(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	setExactProjection(t, node, rack)
	setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
	cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	patcher := &recordingPatcher{node: node}
	controller := NewController(cache, patcher)

	// A profile edit re-renders the rack, and the rack publishes it.
	rack.Spec.ProfileRef.Generation++
	rack.Spec.ProfileRef.Revision = "revision-2"
	rack.Generation++
	rack.Status.Published = &mokkav1alpha1.SGPURackPublication{Generation: 12, RackSpecGeneration: rack.Generation}

	outcome, err := controller.Project(t.Context(), rack.Name, 0)

	require.NoError(t, err)
	require.Equal(t, StateProjected, outcome.State)
	require.Empty(t, patcher.calls, "a profile or policy change writes no Node")
	require.True(t, MatchesBinding(node, rack, &rack.Spec.Nodes[0]))
}

func TestProjectReplacesOlderStatesButNeverLowersTheNodesGeneration(t *testing.T) {
	tests := []struct {
		name       string
		annotation string
		writes     bool
		reason     string
	}{
		{name: "no annotation", writes: true},
		{name: "an older release", annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":3,"assigned":false}`, writes: true},
		{
			name:       "an older binding",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":2,"assigned":true,"rack":{"name":"other","uid":"other-uid"},"rackGroup":"group","rackIndex":1,"nodeIndex":0,"minRackPublishedGeneration":3}`,
			writes:     true,
		},
		{name: "an annotation from before assignment generations", annotation: legacyAssignment, writes: true},
		{
			name:       "a release at the binding's generation",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":4,"assigned":false}`,
			reason:     ReasonAssignmentSuperseded,
		},
		{
			name:       "a newer release",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":5,"assigned":false}`,
			reason:     ReasonAssignmentSuperseded,
		},
		{
			name:       "a newer binding",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":7,"assigned":true,"rack":{"name":"other","uid":"other-uid"},"rackGroup":"group","rackIndex":1,"nodeIndex":0,"minRackPublishedGeneration":3}`,
			reason:     ReasonAssignmentSuperseded,
		},
		{name: "another Node's assignment", annotation: `{"v":1,"nodeUID":"other-uid","assignmentGeneration":1,"assigned":false}`, reason: ReasonNodeMetadataConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			if tt.annotation != "" {
				node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: tt.annotation}
				setManagedFields(node, FieldManager, nil, []string{sgpumetadata.AssignmentAnnotation})
			}
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node}
			controller := NewController(cache, patcher)

			outcome, _ := controller.Project(t.Context(), rack.Name, 0)

			if !tt.writes {
				require.Equal(t, tt.reason, outcome.Reason)
				require.Empty(t, patcher.calls)
				return
			}
			require.Equal(t, StateProjected, outcome.State)
			require.Len(t, patcher.calls, 1)
			require.True(t, MatchesBinding(applyNodePayload(node, node.Name, patcher.calls[0].data), rack, &rack.Spec.Nodes[0]))
		})
	}
}

func TestProjectReplacesAnOlderAssignmentsCliqueOnlyWhenMokkaAloneOwnsIt(t *testing.T) {
	// The Node holds the clique of the rack it was bound to at generation 2,
	// as a cached copy from before the release does.
	olderBinding := `{"v":1,"nodeUID":"node-uid","assignmentGeneration":2,"assigned":true,` +
		`"rack":{"name":"other","uid":"other-uid"},"rackGroup":"group","rackIndex":1,"nodeIndex":0,"minRackPublishedGeneration":3}`
	tests := []struct {
		name      string
		mokkaOwns bool
		coOwner   string
		replaces  bool
	}{
		{name: "only Mokka owns it", mokkaOwns: true, replaces: true},
		{name: "another manager also owns it", mokkaOwns: true, coOwner: "kubectl-label"},
		{name: "no manager owns it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			node.Labels = map[string]string{sgpumetadata.AssignedLabel: "true", sgpumetadata.CliqueLabel: "fab.1"}
			node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: olderBinding}
			owned := []string{sgpumetadata.AssignedLabel}
			if tt.mokkaOwns {
				owned = append(owned, sgpumetadata.CliqueLabel)
			}
			setManagedFields(node, FieldManager, owned, []string{sgpumetadata.AssignmentAnnotation})
			if tt.coOwner != "" {
				setManagedFields(node, tt.coOwner, []string{sgpumetadata.CliqueLabel}, nil)
			}
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node, err: staleNodeConflict(node.Name)}
			controller := NewController(cache, patcher)

			outcome, err := controller.Project(t.Context(), rack.Name, 0)

			if !tt.replaces {
				var conflict *MetadataConflictError
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, []string{sgpumetadata.CliqueLabel}, conflict.Fields)
				require.Equal(t, ReasonNodeMetadataConflict, outcome.Reason)
				require.Empty(t, patcher.calls)
				return
			}
			require.ErrorIs(t, err, ErrNodeCacheStale, "the write's precondition, not the label check, rejects a stale copy")
			require.Equal(t, ReasonNodeCacheStale, outcome.Reason)
			require.Empty(t, controller.Outcomes())

			patcher.err = nil
			outcome, err = controller.Project(t.Context(), rack.Name, 0)

			require.NoError(t, err)
			require.Equal(t, StateProjected, outcome.State)
			require.Len(t, patcher.calls, 2)
			projected := applyNodePayload(node, node.Name, patcher.calls[1].data)
			require.True(t, MatchesBinding(projected, rack, &rack.Spec.Nodes[0]))
			clique, _ := cliqueValue(rack)
			require.Equal(t, clique, projected.Labels[sgpumetadata.CliqueLabel])
		})
	}
}

func TestCleanupReleasesWithATombstoneAboveTheBinding(t *testing.T) {
	const tombstone = `{"v":1,"nodeUID":"node-uid","assignmentGeneration":5,"assigned":false}`
	tests := []struct {
		name       string
		annotation string
		releases   bool
	}{
		{name: "the published binding", releases: true},
		{name: "no annotation", releases: true},
		{name: "an older release", annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":2,"assigned":false}`, releases: true},
		{
			name:       "an older binding",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":3,"assigned":true,"rack":{"name":"other","uid":"other-uid"},"rackGroup":"group","rackIndex":1,"nodeIndex":0,"minRackPublishedGeneration":3}`,
			releases:   true,
		},
		{name: "an annotation from before assignment generations", annotation: legacyAssignment, releases: true},
		{name: "this release", annotation: tombstone},
		{
			name:       "a newer binding of this slot",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":7,"assigned":true,"rack":{"name":"rack","uid":"rack-uid"},"rackGroup":"group","rackIndex":0,"nodeIndex":0,"minRackPublishedGeneration":11}`,
		},
		{
			name:       "another binding at this generation",
			annotation: `{"v":1,"nodeUID":"node-uid","assignmentGeneration":4,"assigned":true,"rack":{"name":"other","uid":"other-uid"},"rackGroup":"group","rackIndex":1,"nodeIndex":0,"minRackPublishedGeneration":3}`,
		},
		{name: "another Node's value", annotation: `{"v":1,"nodeUID":"other-uid","assignmentGeneration":1,"assigned":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := testRack()
			node := testNode("node", "node-uid")
			switch tt.name {
			case "the published binding":
				setExactProjection(t, node, rack)
			case "no annotation":
			default:
				node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: tt.annotation}
			}
			setManagedFields(node, FieldManager, projectedLabelKeys(), []string{sgpumetadata.AssignmentAnnotation})
			cache := &fakeCache{nodes: map[string]*corev1.Node{node.Name: node}, racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
			patcher := &recordingPatcher{node: node}
			controller := NewController(cache, patcher)
			cleanup := cleanupFor(rack)

			outcome, err := controller.Cleanup(t.Context(), cleanup)

			require.NoError(t, err)
			require.Equal(t, StateCleaned, outcome.State)
			require.True(t, controller.Ready(cleanup))
			if !tt.releases {
				require.Empty(t, patcher.calls, "the Node records a state this release must not replace")
				return
			}
			require.Len(t, patcher.calls, 1)
			released := applyNodePayload(node, node.Name, patcher.calls[0].data)
			require.JSONEq(t, tombstone, released.Annotations[sgpumetadata.AssignmentAnnotation])
			require.NotContains(t, released.Labels, sgpumetadata.AssignedLabel, "the release drops the labels in the same write")
			require.NotContains(t, released.Labels, sgpumetadata.CliqueLabel)
			require.Equal(t, "true", released.Labels[sgpumetadata.AssignmentRecordedLabel],
				"the Node keeps the recorded label with its tombstone, so replicas find it without mokka.nvidia.com/sgpu-node")
		})
	}
}

func TestProjectionStateDoesNotRetainSuccessfulBindings(t *testing.T) {
	const churn = 4_000

	rack := testRack()
	cache := &fakeCache{nodes: make(map[string]*corev1.Node), racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}
	controller := NewController(cache, &recordingPatcher{})

	for i := range churn {
		nodeName := fmt.Sprintf("node-%d", i)
		nodeUID := types.UID(fmt.Sprintf("node-uid-%d", i))
		rack.UID = types.UID(fmt.Sprintf("rack-uid-%d", i))
		rack.Spec.Nodes[0].NodeRef = &mokkav1alpha1.SGPUNodeReference{Name: nodeName, UID: nodeUID}
		cache.nodes = map[string]*corev1.Node{nodeName: testNode(nodeName, nodeUID)}

		_, err := controller.Project(t.Context(), rack.Name, 0)
		require.NoError(t, err)
	}

	outcomes, cleanups := stateSize(controller)
	require.Zero(t, outcomes, "successful projections must not consume retained status state")
	require.Zero(t, cleanups)
	require.Empty(t, controller.Outcomes())
}

func TestScopedOutcomeSnapshotsVisitOnlyTheRequestedIdentity(t *testing.T) {
	const (
		inventoryCount    = 100
		racksPerInventory = 10
		nodesPerRack      = 100
	)

	controller := NewController(&fakeCache{}, &recordingPatcher{})
	for inventoryIndex := range inventoryCount {
		for rackIndex := range racksPerInventory {
			globalRackIndex := inventoryIndex*racksPerInventory + rackIndex
			for nodeIndex := range nodesPerRack {
				controller.record(Outcome{
					InventoryName: fmt.Sprintf("inventory-%d", inventoryIndex),
					InventoryUID:  types.UID(fmt.Sprintf("inventory-uid-%d", inventoryIndex)),
					RackGroup:     "group",
					RackName:      fmt.Sprintf("rack-%d", globalRackIndex),
					RackUID:       types.UID(fmt.Sprintf("rack-uid-%d", globalRackIndex)),
					RackIndex:     int32(rackIndex),
					NodeIndex:     int32(nodeIndex),
					NodeName:      fmt.Sprintf("node-%d", globalRackIndex*nodesPerRack+nodeIndex),
					NodeUID:       types.UID(fmt.Sprintf("node-uid-%d", globalRackIndex*nodesPerRack+nodeIndex)),
					State:         StateConflict,
					Reason:        ReasonNodeMetadataConflict,
				})
			}
		}
	}

	rackSnapshot := controller.snapshotForRack("rack-0", "rack-uid-0")
	require.Equal(t, nodesPerRack, rackSnapshot.visited)
	require.Len(t, rackSnapshot.outcomes, nodesPerRack)
	for nodeIndex, outcome := range rackSnapshot.outcomes {
		require.Equal(t, int32(nodeIndex), outcome.NodeIndex, "scoped snapshots must remain deterministic")
	}

	inventorySnapshot := controller.snapshotForInventory("inventory-0", "inventory-uid-0")
	require.Equal(t, racksPerInventory*nodesPerRack, inventorySnapshot.visited)
	require.Len(t, inventorySnapshot.outcomes, racksPerInventory*nodesPerRack)
	require.Equal(t, rackSnapshot.outcomes, controller.OutcomesForRack("rack-0", "rack-uid-0"))
	require.Equal(t, inventorySnapshot.outcomes, controller.OutcomesForInventory("inventory-0", "inventory-uid-0"))

	recreated := rackSnapshot.outcomes[0]
	recreated.InventoryName = "inventory-recreated"
	recreated.InventoryUID = "inventory-recreated-uid"
	recreated.RackUID = "rack-recreated-uid"
	recreated.NodeName = "node-recreated"
	recreated.NodeUID = "node-recreated-uid"
	controller.record(recreated)

	require.Len(t, controller.OutcomesForRack("rack-0", "rack-uid-0"), nodesPerRack-1,
		"replacing one coordinate must remove its stale exact identity")
	require.Equal(t, []Outcome{recreated}, controller.OutcomesForRack("rack-0", "rack-recreated-uid"))
	require.Equal(t, []Outcome{recreated}, controller.OutcomesForInventory("inventory-recreated", "inventory-recreated-uid"))
	outcomes, _ := stateSize(controller)
	require.Equal(t, inventoryCount*racksPerInventory*nodesPerRack, outcomes,
		"secondary indexes must not allow coordinate churn to grow primary state")
	assertStateIndexesExact(t, controller)
}

func TestCleanupAcknowledgementsAreExactAndBoundedByCachedBindings(t *testing.T) {
	const pendingCount = 2_000

	cache := &fakeCache{nodes: make(map[string]*corev1.Node), racks: make(map[string]*mokkav1alpha1.SGPURack)}
	controller := NewController(cache, &recordingPatcher{})
	pending := make([]sgpurelease.Cleanup, 0, pendingCount)
	for i := range pendingCount {
		rack := testRack()
		rack.Name = fmt.Sprintf("rack-%d", i)
		rack.UID = types.UID(fmt.Sprintf("rack-uid-%d", i))
		rack.Spec.InventoryRef.UID = types.UID(fmt.Sprintf("inventory-uid-%d", i))
		rack.Spec.Identity.RackIndex = int32(i)
		rack.Spec.Nodes[0].NodeRef.Name = fmt.Sprintf("node-%d", i)
		rack.Spec.Nodes[0].NodeRef.UID = types.UID(fmt.Sprintf("node-uid-%d", i))
		cache.racks[rack.Name] = rack
		cache.nodes[rack.Spec.Nodes[0].NodeRef.Name] = testNode(rack.Spec.Nodes[0].NodeRef.Name, rack.Spec.Nodes[0].NodeRef.UID)
		needed := cleanupFor(rack)

		_, err := controller.Cleanup(t.Context(), needed)
		require.NoError(t, err)
		pending = append(pending, needed)
	}

	outcomes, cleanups := stateSize(controller)
	require.Zero(t, outcomes, "successful cleanup must remove projection status state")
	require.Equal(t, pendingCount, cleanups)
	for _, needed := range pending {
		require.True(t, controller.Ready(needed))
		delete(cache.racks, needed.RackName)
		_, err := controller.Cleanup(t.Context(), needed)
		require.NoError(t, err)
		require.False(t, controller.Ready(needed), "an absent exact binding makes the acknowledgement obsolete")
	}
	outcomes, cleanups = stateSize(controller)
	require.Zero(t, outcomes)
	require.Zero(t, cleanups)
}

func TestCleanupDoesNotAliasRackRecreationOrRetainAbsentRackAcknowledgement(t *testing.T) {
	oldRack := testRack()
	oldNode := testNode("node", "node-uid")
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{oldNode.Name: oldNode},
		racks: map[string]*mokkav1alpha1.SGPURack{oldRack.Name: oldRack},
	}
	controller := NewController(cache, &recordingPatcher{})
	oldCleanup := cleanupFor(oldRack)
	_, err := controller.Cleanup(t.Context(), oldCleanup)
	require.NoError(t, err)
	require.True(t, controller.Ready(oldCleanup))

	recreated := oldRack.DeepCopy()
	recreated.UID = "recreated-rack-uid"
	cache.racks[recreated.Name] = recreated
	recreatedCleanup := cleanupFor(recreated)
	require.False(t, controller.Ready(recreatedCleanup), "a recreated rack must not consume the old rack's acknowledgement")

	_, err = controller.Project(t.Context(), recreated.Name, 0)
	require.NoError(t, err)
	_, cleanups := stateSize(controller)
	require.Zero(t, cleanups, "a new exact binding makes acknowledgements for the prior slot identity obsolete")

	delete(cache.racks, recreated.Name)
	_, err = controller.Cleanup(t.Context(), recreatedCleanup)
	require.NoError(t, err)
	require.False(t, controller.Ready(recreatedCleanup))
	outcomes, cleanups := stateSize(controller)
	require.Zero(t, outcomes)
	require.Zero(t, cleanups, "an absent rack has no reconciliation left to consume an acknowledgement")
}

func TestRevokeCleanupRemovesOnlyExactAcknowledgement(t *testing.T) {
	rack := testRack()
	node := testNode("node", "node-uid")
	cache := &fakeCache{
		nodes: map[string]*corev1.Node{node.Name: node},
		racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack},
	}
	controller := NewController(cache, &recordingPatcher{})
	cleanup := cleanupFor(rack)
	_, err := controller.Cleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.True(t, controller.Ready(cleanup))
	acknowledged, ready := controller.CleanupForBinding(rack.Name, cleanup.Binding)
	require.True(t, ready)
	require.Equal(t, cleanup, acknowledged)

	other := cleanup
	other.Binding.Node.UID = "other-node-uid"
	_, ready = controller.CleanupForBinding(rack.Name, other.Binding)
	require.False(t, ready)
	controller.RevokeCleanup(other)
	require.True(t, controller.Ready(cleanup), "a different exact binding must not consume the acknowledgement")

	controller.RevokeCleanup(cleanup)
	require.False(t, controller.Ready(cleanup))
}

func TestProjectionStateConcurrentAccess(t *testing.T) {
	rack := testRack()
	controller := NewController(&fakeCache{}, &recordingPatcher{})
	needed := cleanupFor(rack)
	outcome := outcomeFor(rack, &rack.Spec.Nodes[0])
	outcome.State, outcome.Reason = StateConflict, ReasonNodeMetadataConflict

	var workers sync.WaitGroup
	for range 100 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			controller.record(outcome)
			_ = controller.Outcomes()
			controller.completeCleanup(needed, outcome, ReasonCleaned, true)
			_ = controller.Ready(needed)
			controller.beginProjection(rack, &rack.Spec.Nodes[0])
		}()
	}
	workers.Wait()

	controller.beginProjection(rack, &rack.Spec.Nodes[0])
	controller.record(outcome)
	outcomes, cleanups := stateSize(controller)
	require.Equal(t, 1, outcomes)
	require.Zero(t, cleanups)
}

type fakeCache struct {
	nodes            map[string]*corev1.Node
	racks            map[string]*mokkav1alpha1.SGPURack
	nodeLookup       func(context.Context, string) (*corev1.Node, error)
	projectionTarget func(
		*mokkav1alpha1.SGPURack,
		*mokkav1alpha1.SGPURackNode,
	) (*corev1.Node, bool, error)
}

func (f *fakeCache) ProjectionTarget(
	rack *mokkav1alpha1.SGPURack,
	slot *mokkav1alpha1.SGPURackNode,
) (*corev1.Node, bool, error) {
	if f.projectionTarget != nil {
		return f.projectionTarget(rack, slot)
	}
	node := f.nodes[slot.NodeRef.Name]
	if node == nil || node.UID != slot.NodeRef.UID {
		return nil, false, nil
	}
	return node, true, nil
}

func (f *fakeCache) Node(ctx context.Context, name string) (*corev1.Node, error) {
	if f.nodeLookup != nil {
		return f.nodeLookup(ctx, name)
	}
	node := f.nodes[name]
	if node == nil {
		return nil, apierrors.NewNotFound(corev1.Resource("nodes"), name)
	}
	return node, nil
}

func (f *fakeCache) Rack(name string) (*mokkav1alpha1.SGPURack, error) {
	rack := f.racks[name]
	if rack == nil {
		return nil, apierrors.NewNotFound(mokkav1alpha1.Resource("sgpuracks"), name)
	}
	return rack, nil
}

func (f *fakeCache) RacksByNodeUID(uid types.UID) ([]*mokkav1alpha1.SGPURack, error) {
	var racks []*mokkav1alpha1.SGPURack
	for _, rack := range f.racks {
		for _, slot := range rack.Spec.Nodes {
			if slot.NodeRef != nil && slot.NodeRef.UID == uid {
				racks = append(racks, rack)
				break
			}
		}
	}
	return racks, nil
}

type patchCall struct {
	name      string
	patchType types.PatchType
	data      []byte
	options   metav1.PatchOptions
}

type recordingPatcher struct {
	node     *corev1.Node
	response *corev1.Node
	err      error
	calls    []patchCall
}

func (p *recordingPatcher) Patch(
	_ context.Context,
	name string,
	patchType types.PatchType,
	data []byte,
	options metav1.PatchOptions,
	_ ...string,
) (*corev1.Node, error) {
	p.calls = append(p.calls, patchCall{name: name, patchType: patchType, data: append([]byte(nil), data...), options: options})
	if p.err != nil {
		return nil, p.err
	}
	if p.response != nil {
		return p.response.DeepCopy(), nil
	}
	return applyNodePayload(p.node, name, data), nil
}

func applyNodePayload(current *corev1.Node, name string, data []byte) *corev1.Node {
	var payload struct {
		Metadata struct {
			UID         types.UID          `json:"uid"`
			Labels      map[string]*string `json:"labels"`
			Annotations map[string]*string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		panic(err)
	}
	var updated *corev1.Node
	if current == nil {
		updated = testNode(name, payload.Metadata.UID)
	} else {
		updated = current.DeepCopy()
	}
	updated.Name = name
	updated.UID = payload.Metadata.UID
	updated.Labels = applyProjectionMap(updated.Labels, payload.Metadata.Labels,
		projectedLabelKeys(), managedFieldKeys(updated, FieldManager, "labels"))
	updated.Annotations = applyProjectionMap(updated.Annotations, payload.Metadata.Annotations,
		[]string{sgpumetadata.AssignmentAnnotation}, managedFieldKeys(updated, FieldManager, "annotations"))
	foreign := make([]metav1.ManagedFieldsEntry, 0, len(updated.ManagedFields))
	for _, entry := range updated.ManagedFields {
		if entry.Manager != FieldManager {
			foreign = append(foreign, entry)
		}
	}
	updated.ManagedFields = foreign
	labels := nonNilKeys(payload.Metadata.Labels)
	annotations := nonNilKeys(payload.Metadata.Annotations)
	if len(labels)+len(annotations) > 0 {
		setManagedFields(updated, FieldManager, labels, annotations)
	}
	return updated
}

func applyProjectionMap(
	current map[string]string,
	desired map[string]*string,
	relevant []string,
	owned map[string]struct{},
) map[string]string {
	if current == nil {
		current = make(map[string]string)
	}
	for _, key := range relevant {
		if _, wasOwned := owned[key]; wasOwned {
			if _, retained := desired[key]; !retained {
				delete(current, key)
			}
		}
	}
	for key, value := range desired {
		if value == nil {
			delete(current, key)
			continue
		}
		current[key] = *value
	}
	if len(current) == 0 {
		return nil
	}
	return current
}

func managedFieldKeys(node *corev1.Node, manager, section string) map[string]struct{} {
	keys := make(map[string]struct{})
	for _, key := range []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel, sgpumetadata.AssignmentAnnotation} {
		for _, entry := range node.ManagedFields {
			if entry.Manager == manager && entry.FieldsV1 != nil &&
				fieldsV1Owns(entry.FieldsV1.GetRawBytes(), []string{"f:metadata", "f:" + section, "f:" + key}) {
				keys[key] = struct{}{}
			}
		}
	}
	return keys
}

func nonNilKeys(values map[string]*string) []string {
	keys := make([]string, 0, len(values))
	for key, value := range values {
		if value != nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// testRack binds logical Node 0 at assignment generation 4. Its published
// state, generation 9, covers its spec.
func testRack() *mokkav1alpha1.SGPURack {
	rack := &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: "rack", UID: "rack-uid", Generation: 2},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: "inventory", UID: "inventory-uid"},
			ProfileRef:   mokkav1alpha1.SGPURackProfileReference{Name: "profile", UID: "profile-uid", Generation: 3, Revision: "revision"},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "group", RackIndex: 0, FabricUUID: "fab", CliqueID: 0},
			Nodes: []mokkav1alpha1.SGPURackNode{{
				Index: 0, NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "node", UID: "node-uid", AssignmentGeneration: 4},
			}},
		},
		Status: mokkav1alpha1.SGPURackStatus{
			Published: &mokkav1alpha1.SGPURackPublication{Generation: 9, RackSpecGeneration: 2},
		},
	}
	return rack
}

func testNode(name string, uid types.UID) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}}
}

func setExactProjection(t *testing.T, node *corev1.Node, rack *mokkav1alpha1.SGPURack) {
	t.Helper()
	assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], rack.Status.Published.Generation)
	require.NoError(t, err)
	node.Labels = map[string]string{sgpumetadata.AssignedLabel: "true", sgpumetadata.AssignmentRecordedLabel: "true"}
	if clique, ok := cliqueValue(rack); ok {
		node.Labels[sgpumetadata.CliqueLabel] = clique
	}
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
}

// projectedLabelKeys are the labels a projection writes for a rack with a
// clique.
func projectedLabelKeys() []string {
	return []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel, sgpumetadata.AssignmentRecordedLabel}
}

func setManagedFields(node *corev1.Node, manager string, labels, annotations []string) {
	metadataFields := map[string]any{}
	if len(labels) > 0 {
		labelFields := map[string]any{}
		for _, label := range labels {
			labelFields["f:"+label] = map[string]any{}
		}
		metadataFields["f:labels"] = labelFields
	}
	if len(annotations) > 0 {
		annotationFields := map[string]any{}
		for _, annotation := range annotations {
			annotationFields["f:"+annotation] = map[string]any{}
		}
		metadataFields["f:annotations"] = annotationFields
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

func cleanupFor(rack *mokkav1alpha1.SGPURack) sgpurelease.Cleanup {
	slot := rack.Spec.Nodes[0]
	return sgpurelease.Cleanup{
		RackName:             rack.Name,
		RackUID:              rack.UID,
		AssignmentGeneration: slot.NodeRef.AssignmentGeneration,
		Binding: allocate.Binding{
			Coordinate: allocate.Coordinate{
				Group:     allocate.RackGroupKey{InventoryName: rack.Spec.InventoryRef.Name, InventoryUID: rack.Spec.InventoryRef.UID, RackGroup: rack.Spec.Identity.RackGroup},
				RackIndex: rack.Spec.Identity.RackIndex,
				NodeIndex: slot.Index,
			},
			Node: allocate.NodeReference{Name: slot.NodeRef.Name, UID: slot.NodeRef.UID},
		},
	}
}

// fieldManagerConflict is the conflict the API server returns when an apply
// would take a label that another manager owns.
func fieldManagerConflict(label string) error {
	field := ".metadata.labels." + label
	return apierrors.NewApplyConflict([]metav1.StatusCause{{
		Type:    metav1.CauseTypeFieldManagerConflict,
		Message: `conflict with "kubectl-label" using v1`,
		Field:   field,
	}}, `Apply failed with 1 conflict: conflict with "kubectl-label" using v1: `+field)
}

// staleNodeConflict is the conflict the API server returns when a write names
// a resourceVersion other than the stored one.
func staleNodeConflict(name string) error {
	return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, name, errors.New(
		"the object has been modified; please apply your changes to the latest version and try again",
	))
}

func stateSize(controller *Controller) (outcomes, cleanups int) {
	controller.mu.RLock()
	defer controller.mu.RUnlock()
	return len(controller.outcomes), len(controller.cleaned)
}

func assertStateIndexesExact(t *testing.T, controller *Controller) {
	t.Helper()
	controller.mu.RLock()
	defer controller.mu.RUnlock()

	require.Len(t, controller.outcomeByCoordinate, len(controller.outcomes))
	indexedByInventory := 0
	for _, keys := range controller.outcomesByInventory {
		indexedByInventory += len(keys)
		for key := range keys {
			_, exists := controller.outcomes[key]
			require.True(t, exists)
		}
	}
	require.Equal(t, len(controller.outcomes), indexedByInventory)
	indexedByRack := 0
	for _, keys := range controller.outcomesByRack {
		indexedByRack += len(keys)
		for key := range keys {
			_, exists := controller.outcomes[key]
			require.True(t, exists)
		}
	}
	require.Equal(t, len(controller.outcomes), indexedByRack)
	require.Len(t, controller.cleanedByCoordinate, len(controller.cleaned))
	require.Len(t, controller.blocksByCoordinate, len(controller.cleanupBlocks))
	for coordinate, key := range controller.blocksByCoordinate {
		_, exists := controller.cleanupBlocks[key]
		require.True(t, exists)
		require.Equal(t, coordinate, coordinateKeyForBinding(key))
	}
}

func TestAbsentNodeWaitsForKWOKAllocationCleanup(t *testing.T) {
	t.Parallel()
	rack := testRack()
	rack.Spec.NodeType = mokkav1alpha1.NodeTypeKWOK
	needed := cleanupFor(rack)
	needed.Reason = sgpurelease.NodeGone
	c := NewController(&fakeCache{racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}, nil)
	c.EnableKWOKLabelCleanup(kubefake.NewSimpleClientset().CoreV1().Nodes())
	ackErr := sgpurelease.ErrCleanupPending
	c.WaitForKWOKCleanup = func(_ context.Context, _ *mokkav1alpha1.SGPURack, got sgpurelease.Cleanup) error {
		require.Equal(t, needed, got)
		return ackErr
	}

	outcome, err := c.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	require.Equal(t, ReasonKWOKAllocationCleanupPending, outcome.Reason)
	require.Equal(t, needed.Reason, outcome.ReleaseReason)
	require.False(t, c.Ready(needed))
	ackErr = nil
	outcome, err = c.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	require.Equal(t, ReasonExactNodeAbsent, outcome.Reason)
	require.True(t, c.Ready(needed))
}

func TestReleaseCanResumeDuringLiveRead(t *testing.T) {
	t.Parallel()
	rack := testRack()
	rack.Spec.NodeType = mokkav1alpha1.NodeTypeKWOK
	needed := cleanupFor(rack)
	needed.Reason = sgpurelease.NodeGone
	c := NewController(&fakeCache{racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}, nil)
	kube := kubefake.NewSimpleClientset()
	c.EnableKWOKLabelCleanup(kube.CoreV1().Nodes())
	kube.PrependReactor("get", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		work, ok := c.PendingCleanup(cleanupFor(rack))
		require.True(t, ok, "a delete event during the read must wake the worker")
		require.Equal(t, needed, work)
		return false, nil, nil
	})
	_, err := c.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	_, ok := c.PendingCleanup(needed)
	require.False(t, ok)
}

func TestKWOKReleaseSurvivesRestartUntilMarkerIsGone(t *testing.T) {
	t.Parallel()
	rack := testRack()
	rack.Spec.NodeType = mokkav1alpha1.NodeTypeKWOK
	needed := cleanupFor(rack)
	needed.Reason = sgpurelease.InventoryDeleting
	node := testNode("node", "node-uid")
	raw, err := sgpuassignment.EncodeTombstone(node.UID, 5)
	require.NoError(t, err)
	node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: raw}
	node.Labels = map[string]string{sgpumetadata.GPUCountLabel: "8"}
	node.Labels[sgpumetadata.PublishedLabel] = "true"
	nodes := kubefake.NewSimpleClientset(node).CoreV1().Nodes()
	projector := func() *Controller {
		c := NewController(&fakeCache{racks: map[string]*mokkav1alpha1.SGPURack{rack.Name: rack}}, nil)
		c.EnableKWOKLabelCleanup(nodes)
		return c
	}
	c := projector()
	outcome, err := c.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	require.Equal(t, StatePending, outcome.State)
	require.False(t, c.Ready(needed))
	_, err = c.Project(t.Context(), rack.Name, 0)
	require.NoError(t, err)
	pending, ok := c.PendingCleanup(cleanupFor(rack))
	require.True(t, ok)
	require.Equal(t, needed, pending)
	stale := needed
	stale.AssignmentGeneration++
	_, ok = c.PendingCleanup(stale)
	require.False(t, ok)
	restarted := projector()
	outcome, err = restarted.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	require.Equal(t, StatePending, outcome.State)
	require.Len(t, restarted.OutcomesForRack(rack.Name, rack.UID), 1)
	delete(node.Labels, sgpumetadata.PublishedLabel)
	_, err = nodes.Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = restarted.Cleanup(t.Context(), needed)
	require.NoError(t, err)
	require.True(t, restarted.Ready(needed))
	_, ok = restarted.PendingCleanup(needed)
	require.False(t, ok)
	require.Empty(t, restarted.OutcomesForRack(rack.Name, rack.UID))
}
