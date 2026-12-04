// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package inventory

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
)

func TestAssignGenerationsChoosesAGenerationAboveEverythingTheNodeRecords(t *testing.T) {
	t.Parallel()

	published := sgpuassignment.Assignment{
		Version: sgpuassignment.AssignmentVersion, NodeUID: "node-uid", Generation: 4, Assigned: true,
		Rack: sgpuassignment.ObjectReference{Name: "rack", UID: "rack-uid"}, RackGroup: "group",
		MinRackPublishedGeneration: 9,
	}
	elsewhere := published
	elsewhere.Rack = sgpuassignment.ObjectReference{Name: "other", UID: "other-uid"}
	release := func(generation int64) sgpuassignment.Assignment {
		return sgpuassignment.Assignment{Version: sgpuassignment.AssignmentVersion, NodeUID: "node-uid", Generation: generation}
	}
	legacy := published
	legacy.Generation, legacy.Assigned, legacy.MinRackPublishedGeneration = 0, false, 0

	tests := []struct {
		name           string
		generation     int64
		cached         *sgpuassignment.Assignment
		releasing      bool
		wantGeneration int64
	}{
		{name: "a first binding", wantGeneration: 1},
		{name: "a rebind after a release", cached: new(release(4)), wantGeneration: 5},
		{
			// The binding reuses the generation of the tombstone the cache has
			// not seen. TestControllerPublishesAMoveAboveATombstoneTheCacheHasNotSeen
			// shows that the Node is still published at the next one.
			name: "a rebind whose release the cache has not seen", cached: &elsewhere, wantGeneration: 5,
		},
		{name: "a published binding", generation: 4, cached: &published, wantGeneration: 4},
		{name: "a binding the Node has not published yet", generation: 5, cached: new(release(4)), wantGeneration: 5},
		{name: "a binding the cache has no annotation for", generation: 5, wantGeneration: 5},
		{
			name: "a binding whose cleanup the allocation took back", generation: 4, cached: new(release(5)),
			wantGeneration: 6,
		},
		{
			name: "a binding at a generation the Node records for another binding", generation: 4, cached: &elsewhere,
			wantGeneration: 5,
		},
		{name: "a binding recorded before assignment generations", cached: &legacy, wantGeneration: 1},
		{name: "a releasing binding", generation: 4, cached: new(release(5)), releasing: true, wantGeneration: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cache := &generationCache{}
			if tt.cached != nil {
				cache.cached, cache.hasCached = *tt.cached, true
			}
			reconciler := &Reconciler{cache: cache}
			spec := mokkav1alpha1.SGPURackSpec{
				Identity: mokkav1alpha1.SGPURackIdentity{RackGroup: "group"},
				Nodes: []mokkav1alpha1.SGPURackNode{{
					Index:   0,
					NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "node", UID: "node-uid", AssignmentGeneration: tt.generation},
				}},
			}
			var releasing []sgpurelease.Cleanup
			if tt.releasing {
				releasing = []sgpurelease.Cleanup{{
					RackName: "rack", RackUID: "rack-uid", AssignmentGeneration: tt.generation,
					Binding: allocate.Binding{Node: allocate.NodeReference{Name: "node", UID: "node-uid"}},
				}}
			}

			reconciler.assignGenerations("rack", "rack-uid", &spec, releasing)

			require.Equal(t, tt.wantGeneration, spec.Nodes[0].NodeRef.AssignmentGeneration)
		})
	}
}

// generationCache serves one Node's cached assignment annotation.
// assignGenerations reads nothing else from the cache.
type generationCache struct {
	Cache

	cached    sgpuassignment.Assignment
	hasCached bool
}

func (c *generationCache) NodeAssignment(string, types.UID) (sgpuassignment.Assignment, bool) {
	return c.cached, c.hasCached
}
