// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func TestSGPURackCarriesInventoryControllerOwnership(t *testing.T) {
	t.Parallel()

	inventory := &SGPUInventory{
		TypeMeta: metav1.TypeMeta{
			APIVersion: GroupVersion.String(),
			Kind:       "SGPUInventory",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "training",
			UID:  types.UID("inventory-uid"),
		},
	}
	ownerReference := metav1.NewControllerRef(inventory, GroupVersion.WithKind("SGPUInventory"))
	ownerReference.BlockOwnerDeletion = ptr.To(false)
	rack := &SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{*ownerReference},
		},
		Spec: SGPURackSpec{
			InventoryRef: SGPURackInventoryReference{
				Name: inventory.Name,
				UID:  inventory.UID,
			},
		},
	}

	owner := metav1.GetControllerOf(rack)
	require.NotNil(t, owner)
	require.Equal(t, GroupVersion.String(), owner.APIVersion)
	require.Equal(t, "SGPUInventory", owner.Kind)
	require.Equal(t, rack.Spec.InventoryRef.Name, owner.Name)
	require.Equal(t, rack.Spec.InventoryRef.UID, owner.UID)
	require.False(t, *owner.BlockOwnerDeletion)
}

func TestSGPURackDeepCopyDoesNotAliasBindings(t *testing.T) {
	t.Parallel()

	rack := &SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{{UID: types.UID("inventory-uid")}},
		},
		Spec: SGPURackSpec{
			Nodes: []SGPURackNode{{
				Index: 0,
				NodeRef: &SGPUNodeReference{
					Name: "worker-0",
					UID:  types.UID("node-uid"),
				},
				GPUs: []SGPURackGPU{{Index: 0, Serial: "serial-0"}},
			}},
		},
		Status: SGPURackStatus{
			Published: &SGPURackPublication{
				Generation:       12,
				AcceptedPolicies: []SGPURackDependency{{UID: "policy-uid", Generation: 4}},
			},
			Conditions: []metav1.Condition{{Type: RackConditionReady}},
		},
	}

	clone := rack.DeepCopy()
	clone.OwnerReferences[0].UID = types.UID("different-inventory")
	clone.Spec.Nodes[0].NodeRef.UID = types.UID("different-node")
	clone.Spec.Nodes[0].GPUs[0].Serial = "different-serial"
	clone.Status.Published.Generation = 13
	clone.Status.Published.AcceptedPolicies[0].UID = "different-policy"
	clone.Status.Conditions[0].Type = "Changed"

	require.Equal(t, types.UID("inventory-uid"), rack.OwnerReferences[0].UID)
	require.Equal(t, types.UID("node-uid"), rack.Spec.Nodes[0].NodeRef.UID)
	require.Equal(t, "serial-0", rack.Spec.Nodes[0].GPUs[0].Serial)
	require.Equal(t, int64(12), rack.Status.Published.Generation)
	require.Equal(t, types.UID("policy-uid"), rack.Status.Published.AcceptedPolicies[0].UID)
	require.Equal(t, RackConditionReady, rack.Status.Conditions[0].Type)
}

func TestSGPURackWrittenBeforeVersioningRoundTripsUnchanged(t *testing.T) {
	t.Parallel()

	const stored = `{
		"apiVersion": "mokka.nvidia.com/v1alpha1",
		"kind": "SGPURack",
		"metadata": {
			"name": "dev-training-0-cf4957078095",
			"uid": "7f6db22d-f91b-4f98-a0d2-a408bc3b78a2",
			"generation": 2,
			"creationTimestamp": "2026-08-05T10:39:00Z",
			"finalizers": ["mokka.nvidia.com/rack-cleanup"]
		},
		"spec": {
			"inventoryRef": {"name": "dev", "uid": "2d50c972-39d4-4f63-ae42-ea2d639a17a1"},
			"profileRef": {
				"name": "one-gpu-ci",
				"uid": "26fc3c9b-a857-4320-863d-334af5a5d768",
				"generation": 3,
				"revision": "5a683f0d9ad8d10e5a683f0d9ad8d10e5a683f0d9ad8d10e5a683f0d9ad8d10e"
			},
			"identity": {
				"rackGroup": "training",
				"rackIndex": 0,
				"fabricUUID": "612ee4ea-82ff-5045-bb7e-04c5f9617370",
				"cliqueID": 0
			},
			"nodes": [{
				"index": 0,
				"nodeRef": {"name": "worker-06", "uid": "33427206-1021-4bd9-a6fb-c23737696e98"},
				"gpus": [{
					"index": 0,
					"uuid": "GPU-18c43468-a120-56a8-acce-00213dc46934",
					"serial": "13714374014097840417",
					"minorNumber": 0,
					"pciAddress": "0000:0a:00.0",
					"rootComplex": "pci0000:00",
					"numaNode": 0,
					"hostProcessorIndex": 0
				}]
			}]
		},
		"status": {
			"observedGeneration": 2,
			"assignedNodes": 1,
			"conditions": [{
				"type": "Ready",
				"status": "True",
				"reason": "Ready",
				"message": "Rack bindings are valid.",
				"observedGeneration": 2,
				"lastTransitionTime": "2026-08-05T10:40:00Z"
			}]
		}
	}`

	var rack SGPURack
	require.NoError(t, json.Unmarshal([]byte(stored), &rack))
	require.Zero(t, rack.Spec.Nodes[0].NodeRef.AssignmentGeneration)
	require.Nil(t, rack.Status.Published)

	encoded, err := json.Marshal(&rack)
	require.NoError(t, err)
	require.JSONEq(t, stored, string(encoded))
}

func TestSGPURackVersioningFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	requireJSONRoundTrip(t,
		SGPUNodeReference{Name: "worker-06", UID: "node-uid", AssignmentGeneration: 7},
		`{"name":"worker-06","uid":"node-uid","assignmentGeneration":7}`,
	)
	requireJSONRoundTrip(t,
		SGPURackPublication{
			Generation:         12,
			RackSpecGeneration: 2,
			InventoryRef:       SGPURackDependency{UID: "inventory-uid", Generation: 3},
			ProfileRef:         SGPURackProfileDependency{UID: "profile-uid", Generation: 3, Revision: "profile-revision"},
			AcceptedPolicies:   []SGPURackDependency{{UID: "policy-uid", Generation: 4}},
		},
		`{
			"generation": 12,
			"rackSpecGeneration": 2,
			"inventoryRef": {"uid": "inventory-uid", "generation": 3},
			"profileRef": {"uid": "profile-uid", "generation": 3, "revision": "profile-revision"},
			"acceptedPolicies": [{"uid": "policy-uid", "generation": 4}]
		}`,
	)
	requireJSONRoundTrip(t,
		SGPURackPublication{
			Generation:         1,
			RackSpecGeneration: 1,
			InventoryRef:       SGPURackDependency{UID: "inventory-uid", Generation: 1},
			ProfileRef:         SGPURackProfileDependency{UID: "profile-uid", Generation: 1, Revision: "profile-revision"},
		},
		`{
			"generation": 1,
			"rackSpecGeneration": 1,
			"inventoryRef": {"uid": "inventory-uid", "generation": 1},
			"profileRef": {"uid": "profile-uid", "generation": 1, "revision": "profile-revision"}
		}`,
	)
}

func requireJSONRoundTrip[T any](t *testing.T, value T, wire string) {
	t.Helper()

	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	require.JSONEq(t, wire, string(encoded))

	var decoded T
	require.NoError(t, json.Unmarshal([]byte(wire), &decoded))
	require.Equal(t, value, decoded)
}

func TestSGPURackInventoryOwner(t *testing.T) {
	t.Parallel()

	rack := inventoryOwnedRack()

	require.Equal(t, &rack.OwnerReferences[0], rack.InventoryOwner())
}

func TestSGPURackInventoryOwnerIgnoresOtherControllers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*metav1.OwnerReference)
	}{
		{name: "another kind", mutate: func(owner *metav1.OwnerReference) { owner.Kind = "SGPURackProfile" }},
		{name: "another API version", mutate: func(owner *metav1.OwnerReference) { owner.APIVersion = GroupName + "/v1" }},
		{name: "owner that is not the controller", mutate: func(owner *metav1.OwnerReference) { owner.Controller = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rack := inventoryOwnedRack()
			tt.mutate(&rack.OwnerReferences[0])

			require.Nil(t, rack.InventoryOwner())
		})
	}
}

func TestSGPURackOwnerMatchesInventoryRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*SGPURack)
		want   bool
	}{
		{name: "owner is the pinned inventory", want: true},
		{name: "owner has another UID", mutate: func(rack *SGPURack) { rack.OwnerReferences[0].UID = "replacement-uid" }},
		{name: "owner has another name", mutate: func(rack *SGPURack) { rack.OwnerReferences[0].Name = "other" }},
		{name: "controller is not an inventory", mutate: func(rack *SGPURack) { rack.OwnerReferences[0].Kind = "SGPURackProfile" }},
		{
			name: "empty identity",
			mutate: func(rack *SGPURack) {
				rack.OwnerReferences[0].UID = ""
				rack.Spec.InventoryRef.UID = ""
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rack := inventoryOwnedRack()
			if tt.mutate != nil {
				tt.mutate(rack)
			}

			require.Equal(t, tt.want, rack.OwnerMatchesInventoryRef())
		})
	}
}

func TestSGPURackSpecNodeByIndexUsesListMapKey(t *testing.T) {
	t.Parallel()

	spec := SGPURackSpec{Nodes: []SGPURackNode{{Index: 3}, {Index: 1}}}

	require.Same(t, &spec.Nodes[1], spec.NodeByIndex(1))
	require.Nil(t, spec.NodeByIndex(0))
}

func TestSGPURackSpecGPUCountSumsEveryNode(t *testing.T) {
	t.Parallel()

	spec := SGPURackSpec{Nodes: []SGPURackNode{
		{Index: 0, GPUs: make([]SGPURackGPU, 4)},
		{Index: 1, GPUs: make([]SGPURackGPU, 2)},
	}}

	require.Equal(t, 6, spec.GPUCount())
}

func TestSGPURackSpecWithoutBindingsStripsOnlyBindings(t *testing.T) {
	t.Parallel()

	spec := SGPURackSpec{
		Identity: SGPURackIdentity{RackGroup: "training", RackIndex: 1},
		Nodes: []SGPURackNode{
			{
				Index:   0,
				NodeRef: &SGPUNodeReference{Name: "worker-0", UID: "node-uid"},
				GPUs:    []SGPURackGPU{{Index: 0, Serial: "serial-0"}},
			},
			{Index: 1, GPUs: []SGPURackGPU{{Index: 0, Serial: "serial-1"}}},
		},
	}

	unbound := spec.WithoutBindings()

	require.Nil(t, unbound.Nodes[0].NodeRef)
	require.NotNil(t, spec.Nodes[0].NodeRef, "callers pass informer-owned racks, which must not change")
	unbound.Nodes[0].NodeRef = spec.Nodes[0].NodeRef
	require.Equal(t, spec, *unbound)
}

func TestSGPURackNodeBoundToRequiresExactNodeInstance(t *testing.T) {
	t.Parallel()

	bound := SGPURackNode{NodeRef: &SGPUNodeReference{Name: "worker-0", UID: "node-uid"}}
	unbound := SGPURackNode{}

	require.True(t, bound.BoundTo("worker-0", "node-uid"))
	require.False(t, bound.BoundTo("worker-0", "replacement-uid"), "a replacement Node can reuse the name")
	require.False(t, bound.BoundTo("worker-1", "node-uid"))
	require.False(t, unbound.BoundTo("worker-0", "node-uid"))
}

func inventoryOwnedRack() *SGPURack {
	inventory := &SGPUInventory{ObjectMeta: metav1.ObjectMeta{Name: "training", UID: "inventory-uid"}}
	return &SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(inventory, GroupVersion.WithKind("SGPUInventory")),
			},
		},
		Spec: SGPURackSpec{
			InventoryRef: SGPURackInventoryReference{Name: inventory.Name, UID: inventory.UID},
		},
	}
}
