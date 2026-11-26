// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package assignment

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// legacyAssignment is an annotation written before assignment generations.
const legacyAssignment = `{"v":1,"inventory":{"name":"inventory","uid":"inventory-uid"},"rack":{"name":"rack","uid":"rack-uid"},"profile":{"name":"profile","uid":"profile-uid","revision":"revision"},"rackGroup":"group","rackIndex":2,"nodeIndex":3,"nodeUID":"node-uid"}`

func TestEncodeAssignmentWritesMEP0001Format(t *testing.T) {
	t.Parallel()

	rack := testRack()
	encoded, err := EncodeAssignment(rack, &rack.Spec.Nodes[0], 12)
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"nodeUID":"node-uid","assignmentGeneration":7,"assigned":true,"rack":{"name":"rack","uid":"rack-uid"},"rackGroup":"group","rackIndex":2,"nodeIndex":3,"minRackPublishedGeneration":12}`, encoded) //nolint:testifylint // The wire encoding is a byte-for-byte contract.

	decoded, err := DecodeAssignment(encoded)
	require.NoError(t, err)
	require.True(t, decoded.Describes(rack, &rack.Spec.Nodes[0]))
	require.False(t, decoded.Tombstone())
}

func TestAssignmentRoundTripsGenerationAndMinRackPublishedGeneration(t *testing.T) {
	t.Parallel()

	assignment := Assignment{
		Version:                    AssignmentVersion,
		NodeUID:                    "node-uid",
		Generation:                 7,
		Assigned:                   true,
		Rack:                       ObjectReference{Name: "rack", UID: "rack-uid"},
		RackGroup:                  "group",
		MinRackPublishedGeneration: 12,
	}
	const wire = `{"v":1,"nodeUID":"node-uid","assignmentGeneration":7,"assigned":true,"rack":{"name":"rack","uid":"rack-uid"},"rackGroup":"group","rackIndex":0,"nodeIndex":0,"minRackPublishedGeneration":12}`

	encoded, err := json.Marshal(assignment)
	require.NoError(t, err)
	require.Equal(t, wire, string(encoded)) //nolint:testifylint // The wire encoding is a byte-for-byte contract.

	decoded, err := DecodeAssignment(wire)
	require.NoError(t, err)
	require.Equal(t, assignment, decoded)
}

func TestTombstoneRoundTrips(t *testing.T) {
	t.Parallel()

	encoded, err := EncodeTombstone("node-uid", 8)
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"nodeUID":"node-uid","assignmentGeneration":8,"assigned":false}`, encoded) //nolint:testifylint // The wire encoding is a byte-for-byte contract.

	decoded, err := DecodeAssignment(encoded)
	require.NoError(t, err)
	require.Equal(t, Assignment{Version: AssignmentVersion, NodeUID: "node-uid", Generation: 8}, decoded)
	require.True(t, decoded.Tombstone())
	rack := testRack()
	require.False(t, decoded.Describes(rack, &rack.Spec.Nodes[0]))
}

func TestLegacyAssignmentReadsAsAnAssignmentWithoutAGeneration(t *testing.T) {
	t.Parallel()

	decoded, err := DecodeAssignment(legacyAssignment)

	require.NoError(t, err)
	require.False(t, decoded.Tombstone(), "a pre-#1254 annotation names a rack")
	require.Zero(t, decoded.Generation)
	rack := testRack()
	require.False(t, decoded.Describes(rack, &rack.Spec.Nodes[0]), "it predates assignment generations")
}

func TestDescribesMatchesOnlyTheBindingAtItsGeneration(t *testing.T) {
	t.Parallel()

	rack := testRack()
	encoded, err := EncodeAssignment(rack, &rack.Spec.Nodes[0], 12)
	require.NoError(t, err)
	published, err := DecodeAssignment(encoded)
	require.NoError(t, err)

	tests := []struct {
		name      string
		change    func(rack *mokkav1alpha1.SGPURack, assignment *Assignment)
		describes bool
	}{
		{name: "the published binding", describes: true},
		{
			name:      "a later rack publication",
			change:    func(_ *mokkav1alpha1.SGPURack, assignment *Assignment) { assignment.MinRackPublishedGeneration = 3 },
			describes: true,
		},
		{
			name:   "a newer binding generation",
			change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Nodes[0].NodeRef.AssignmentGeneration++ },
		},
		{
			name:   "an older binding generation",
			change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Nodes[0].NodeRef.AssignmentGeneration-- },
		},
		{name: "another rack instance", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.UID = "other-uid" }},
		{name: "another rack name", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Name = "other" }},
		{name: "another rack group", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Identity.RackGroup = "other" }},
		{name: "another rack index", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Identity.RackIndex++ }},
		{name: "another logical Node", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Nodes[0].Index++ }},
		{name: "another Node UID", change: func(rack *mokkav1alpha1.SGPURack, _ *Assignment) { rack.Spec.Nodes[0].NodeRef.UID = "other" }},
		{name: "a tombstone", change: func(_ *mokkav1alpha1.SGPURack, assignment *Assignment) { assignment.Assigned = false }},
		{name: "another version", change: func(_ *mokkav1alpha1.SGPURack, assignment *Assignment) { assignment.Version = 2 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rack, assignment := testRack(), published
			if tt.change != nil {
				tt.change(rack, &assignment)
			}

			require.Equal(t, tt.describes, assignment.Describes(rack, &rack.Spec.Nodes[0]))
		})
	}
}

func TestEncodeTombstoneRequiresExactNodeAndGeneration(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		nodeUID    types.UID
		generation int64
	}{
		"Node UID":   {generation: 8},
		"generation": {nodeUID: "node-uid"},
	} {
		_, err := EncodeTombstone(test.nodeUID, test.generation)
		require.EqualError(t, err, "tombstone requires an exact Node UID and an assignment generation of at least 1", name)
	}
}

func TestDecodeAssignmentRejectsUnsupportedVersion(t *testing.T) {
	t.Parallel()

	_, err := DecodeAssignment(`{"v":2}`)
	require.EqualError(t, err, "unsupported Node assignment version 2")
}

func TestEncodeAssignmentRequiresExactIdentities(t *testing.T) {
	t.Parallel()

	rack := testRack()
	tests := []struct {
		name string
		rack *mokkav1alpha1.SGPURack
		slot *mokkav1alpha1.SGPURackNode
	}{
		{name: "nil rack", slot: &rack.Spec.Nodes[0]},
		{name: "rack name", rack: func() *mokkav1alpha1.SGPURack { value := rack.DeepCopy(); value.Name = ""; return value }(), slot: &rack.Spec.Nodes[0]},
		{name: "rack UID", rack: func() *mokkav1alpha1.SGPURack { value := rack.DeepCopy(); value.UID = ""; return value }(), slot: &rack.Spec.Nodes[0]},
		{name: "nil slot", rack: rack},
		{name: "nil Node reference", rack: rack, slot: &mokkav1alpha1.SGPURackNode{}},
		{name: "Node UID", rack: rack, slot: &mokkav1alpha1.SGPURackNode{NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "node"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := EncodeAssignment(test.rack, test.slot, 12)
			require.EqualError(t, err, "assignment requires exact rack, logical Node, and Kubernetes Node identities")
		})
	}
}

func TestEncodeAssignmentRequiresGenerations(t *testing.T) {
	t.Parallel()

	rack := testRack()
	unversioned := rack.DeepCopy()
	unversioned.Spec.Nodes[0].NodeRef.AssignmentGeneration = 0
	for name, test := range map[string]struct {
		rack *mokkav1alpha1.SGPURack
		min  int64
	}{
		"binding without an assignment generation": {rack: unversioned, min: 12},
		"no rack published generation":             {rack: rack},
	} {
		_, err := EncodeAssignment(test.rack, &test.rack.Spec.Nodes[0], test.min)
		require.EqualError(t, err, "assignment requires an assignment generation and a minimum rack published generation of at least 1", name)
	}
}

// testRack binds logical Node 3 of rack 2 at assignment generation 7.
func testRack() *mokkav1alpha1.SGPURack {
	return &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: "rack", UID: types.UID("rack-uid")},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: "inventory", UID: types.UID("inventory-uid")},
			ProfileRef:   mokkav1alpha1.SGPURackProfileReference{Name: "profile", UID: types.UID("profile-uid"), Revision: "revision"},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "group", RackIndex: 2},
			Nodes: []mokkav1alpha1.SGPURackNode{{
				Index:   3,
				NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "node", UID: types.UID("node-uid"), AssignmentGeneration: 7},
			}},
		},
	}
}
