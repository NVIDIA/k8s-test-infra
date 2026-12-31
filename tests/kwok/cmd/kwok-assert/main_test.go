// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
)

func TestCheckAcceptsExactProjectionAndRejectsUIDDrift(t *testing.T) {
	o, inventory, racks, nodes := validFixture(t)

	got := check(o, inventory, racks, nodes)
	require.True(t, got.Success, got.Errors)
	require.NotEmpty(t, got.AssignmentDigest)
	require.Equal(t, 1, got.ProjectedNodes)

	node := requireNodeByName(t, nodes, "mokka-node-000000")
	var projected assignment
	require.NoError(t, json.Unmarshal([]byte(node.Annotations[assignmentAnnotation]), &projected))
	projected.NodeUID = "replacement-uid"
	drifted, err := json.Marshal(projected)
	require.NoError(t, err)
	node.Annotations[assignmentAnnotation] = string(drifted)

	got = check(o, inventory, racks, nodes)
	require.False(t, got.Success)
	require.Contains(t, got.Errors, `Node "mokka-node-000000" projection does not match its exact rack binding`)
}

func TestCheckRejectsAProjectionAtAnotherAssignmentGeneration(t *testing.T) {
	o, inventory, racks, nodes := validFixture(t)
	racks.Items[0].Spec.Nodes[0].NodeRef.AssignmentGeneration++

	got := check(o, inventory, racks, nodes)

	require.False(t, got.Success)
	require.Contains(t, got.Errors, `Node "mokka-node-000000" projection does not match its exact rack binding`)
}

func TestCheckRejectsARackWhosePublishedStateMissesItsSpec(t *testing.T) {
	for name, mutate := range map[string]func(*mokkav1alpha1.SGPURackStatus){
		"missing": func(status *mokkav1alpha1.SGPURackStatus) { status.Published = nil },
		"behind":  func(status *mokkav1alpha1.SGPURackStatus) { status.Published.RackSpecGeneration = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			o, inventory, racks, nodes := validFixture(t)
			mutate(&racks.Items[0].Status)

			got := check(o, inventory, racks, nodes)

			require.False(t, got.Success)
			require.Contains(t, got.Errors,
				fmt.Sprintf("rack %q published state does not cover its spec generation 1", racks.Items[0].Name))
		})
	}
}

func TestCheckRejectsAMinimumAboveTheRacksPublishedGeneration(t *testing.T) {
	o, inventory, racks, nodes := validFixture(t)
	// A rack that loses its published state publishes again from 1, below the
	// minimum its Nodes still carry.
	racks.Items[0].Status.Published.Generation = 1

	got := check(o, inventory, racks, nodes)

	require.Equal(t, []string{
		`Node "mokka-node-000000" minimum rack published generation 2 is above its rack's published generation 1`,
	}, got.Errors)
}

func TestCheckAcceptsTheTombstoneOfAReleasedNode(t *testing.T) {
	o, inventory, racks, nodes := releasedFixture(t)
	node := requireNodeByName(t, nodes, "mokka-node-000000")
	delete(node.Labels, assignedLabel)
	node.Annotations[assignmentAnnotation] = `{"v":1,"nodeUID":"node-uid","assignmentGeneration":4,"assigned":false}`

	got := check(o, inventory, racks, nodes)
	require.True(t, got.Success, got.Errors)
	require.Zero(t, got.ProjectedNodes)

	node.Labels[assignedLabel] = "true"
	got = check(o, inventory, racks, nodes)
	require.False(t, got.Success)
	require.Contains(t, got.Errors, `Node "mokka-node-000000" has only part of the assignment projection`)
}

func TestCheckRejectsATombstoneOnABoundNode(t *testing.T) {
	o, inventory, racks, nodes := validFixture(t)
	node := requireNodeByName(t, nodes, "mokka-node-000000")
	delete(node.Labels, assignedLabel)
	node.Annotations[assignmentAnnotation] = `{"v":1,"nodeUID":"node-uid","assignmentGeneration":4,"assigned":false}`

	got := check(o, inventory, racks, nodes)

	require.False(t, got.Success)
	require.Contains(t, got.Errors, `Node "mokka-node-000000" has an invalid assignment tombstone`)
}

func TestCheckRejectsReleasedProjectionKeysWithEmptyValues(t *testing.T) {
	o, inventory, racks, nodes := releasedFixture(t)
	node := requireNodeByName(t, nodes, "mokka-node-000000")
	node.Labels[assignedLabel] = ""
	node.Annotations[assignmentAnnotation] = ""

	got := check(o, inventory, racks, nodes)
	require.False(t, got.Success)
	require.Contains(t, got.Errors, `Node "mokka-node-000000" retains released assignment metadata`)
}

// releasedFixture is validFixture after its only rack is gone: the Node is
// eligible but no longer bound.
func releasedFixture(t *testing.T) (options, *mokkav1alpha1.SGPUInventory, *mokkav1alpha1.SGPURackList, *corev1.NodeList) {
	t.Helper()
	o, inventory, racks, nodes := validFixture(t)
	o.expectedRacks = 0
	o.expectedAllocated = 0
	o.requestsSatisfied = false
	inventory.Status.Capacity = mokkav1alpha1.InventoryCapacity{}
	inventory.Status.Usage = mokkav1alpha1.InventoryUsage{RequestedNodes: 1, PendingNodes: 1}
	for i := range inventory.Status.Conditions {
		if inventory.Status.Conditions[i].Type == "RequestsSatisfied" {
			inventory.Status.Conditions[i].Status = metav1.ConditionFalse
		}
	}
	racks.Items = nil
	return o, inventory, racks, nodes
}

func requireNodeByName(t *testing.T, nodes *corev1.NodeList, name string) *corev1.Node {
	t.Helper()
	for index := range nodes.Items {
		if nodes.Items[index].Name == name {
			return &nodes.Items[index]
		}
	}
	require.FailNow(t, "node not found", "name: %s", name)
	return nil
}

func validFixture(t *testing.T) (options, *mokkav1alpha1.SGPUInventory, *mokkav1alpha1.SGPURackList, *corev1.NodeList) {
	t.Helper()
	const (
		inventoryUID = types.UID("inventory-uid")
		rackUID      = types.UID("rack-uid")
		nodeUID      = types.UID("node-uid")
	)
	conditions := func(types ...string) []metav1.Condition {
		result := make([]metav1.Condition, 0, len(types))
		for _, conditionType := range types {
			result = append(result, metav1.Condition{Type: conditionType, Status: metav1.ConditionTrue})
		}
		return result
	}
	inventory := &mokkav1alpha1.SGPUInventory{
		ObjectMeta: metav1.ObjectMeta{Name: "mokka-kwok", UID: inventoryUID, Generation: 1},
		Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
			Name: "compute", Racks: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: "mokka-kwok"},
		}}},
		Status: mokkav1alpha1.SGPUInventoryStatus{
			Capacity:   mokkav1alpha1.InventoryCapacity{Racks: 1, Nodes: 1, GPUs: 1},
			Usage:      mokkav1alpha1.InventoryUsage{RequestedNodes: 1, AllocatedNodes: 1},
			Conditions: conditions("Accepted", "ResolvedRefs", "Programmed", "RequestsSatisfied"),
		},
	}
	for index := range inventory.Status.Conditions {
		inventory.Status.Conditions[index].ObservedGeneration = inventory.Generation
	}
	rackName := rackrender.RackName(inventory.Name, inventoryUID, "compute", 0)
	rack := mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: rackName, UID: rackUID, Generation: 1},
		Spec: mokkav1alpha1.SGPURackSpec{
			InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: inventory.Name, UID: inventoryUID},
			Identity:     mokkav1alpha1.SGPURackIdentity{RackGroup: "compute", RackIndex: 0},
			Nodes: []mokkav1alpha1.SGPURackNode{{
				Index:   0,
				NodeRef: &mokkav1alpha1.SGPUNodeReference{Name: "mokka-node-000000", UID: nodeUID, AssignmentGeneration: 3},
			}},
		},
		Status: mokkav1alpha1.SGPURackStatus{
			ObservedGeneration: 1, AssignedNodes: 1,
			Published:  &mokkav1alpha1.SGPURackPublication{Generation: 2, RackSpecGeneration: 1},
			Conditions: conditions("Ready"),
		},
	}
	encoded, err := json.Marshal(assignment{
		Version: 1, NodeUID: nodeUID, Generation: 3, Assigned: true,
		Rack: objectReference{Name: rackName, UID: rackUID}, RackGroup: "compute",
		RackIndex: 0, NodeIndex: 0, MinRackPublishedGeneration: 2,
	})
	require.NoError(t, err)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "mokka-node-000000", UID: nodeUID,
		Labels: map[string]string{
			ownerLabel: "test-cluster", eligibleLabel: "true", assignedLabel: "true",
		},
		Annotations: map[string]string{assignmentAnnotation: string(encoded)},
	}}
	return options{
		state: "test", clusterLabel: "test-cluster", expectedRacks: 1, nodesPerRack: 1,
		expectedNodes: 1, expectedEligible: 1, expectedAllocated: 1, requestsSatisfied: true,
	}, inventory, &mokkav1alpha1.SGPURackList{Items: []mokkav1alpha1.SGPURack{rack}}, &corev1.NodeList{Items: []corev1.Node{node}}
}
