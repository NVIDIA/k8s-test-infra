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

func TestEncodeAssignmentPreservesWireFormat(t *testing.T) {
	t.Parallel()

	rack := testRack()
	encoded, err := EncodeAssignment(rack, &rack.Spec.Nodes[0])
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"nodeUID":"node-uid","assigned":true,"rack":{"name":"rack","uid":"rack-uid"},"rackGroup":"group","rackIndex":2,"nodeIndex":3,"inventory":{"name":"inventory","uid":"inventory-uid"},"profile":{"name":"profile","uid":"profile-uid","revision":"revision"}}`, encoded) //nolint:testifylint // The wire encoding is a byte-for-byte contract.

	decoded, err := DecodeAssignment(encoded)
	require.NoError(t, err)
	require.Equal(t, AssignmentVersion, decoded.Version)
	require.True(t, decoded.Assigned)
	require.Equal(t, 1, AssignmentVersion)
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
			_, err := EncodeAssignment(test.rack, test.slot)
			require.EqualError(t, err, "assignment requires exact rack, logical Node, and Kubernetes Node identities")
		})
	}
}

func testRack() *mokkav1alpha1.SGPURack {
	return &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: "rack", UID: types.UID("rack-uid")},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: "inventory", UID: types.UID("inventory-uid")},
			ProfileRef:   mokkav1alpha1.SGPURackProfileReference{Name: "profile", UID: types.UID("profile-uid"), Revision: "revision"},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "group", RackIndex: 2},
			Nodes: []mokkav1alpha1.SGPURackNode{{
				Index:   3,
				NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "node", UID: types.UID("node-uid")},
			}},
		},
	}
}
