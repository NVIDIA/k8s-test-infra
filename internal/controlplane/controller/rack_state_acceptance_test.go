// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestReplicasServeAReleasingNodeThatLostTheEligibleLabel(t *testing.T) {
	plane := startLeaderChange(t)
	replica := startStandbyReplica(t, plane)
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
	request := rackStateRequest(t, plane, plane.compute)
	waitForRackState(t, replica, request, servesNode("node-uid", 1), "the replica serves the bound Node")

	// The rack update that clears the binding fails, so the release stops
	// after its first write.
	plane.rackSpecUpdatesFail.Store(true)
	plane.nodes.update("node", func(node *corev1.Node) { delete(node.Labels, allocate.EligibleNodeLabel) })
	waitForRelease(t, plane.nodes, "node", 2)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute)
		p := rack.Status.Published
		return p != nil && p.ReleasingNodes["node-uid"] == 2
	}, 10*time.Second, 20*time.Millisecond, "CPU releases are published without a KWOK data plane")
	waitForRackState(t, replica, request, func(state rackstate.RackState) bool {
		slot := state.Nodes[0]
		return slot.Releasing && slot.NodeRef.UID == "node-uid" && slot.NodeRef.AssignmentGeneration == 2
	}, "the replica serves the slot as releasing, though the eligible Node watch dropped the Node")

	plane.rackSpecUpdatesFail.Store(false)
	free := waitForPublishedRack(t, plane.mokka, plane.compute, acceptanceInventory().Generation, "")
	require.Empty(t, free.Status.Published.ReleasingNodes)
	waitForRackState(t, replica, request, func(state rackstate.RackState) bool { return state.Nodes[0].NodeRef == nil },
		"the release ends, and the replica serves the free slot")
}

func TestReplicasServeAMoveTheNodeHasNotPublished(t *testing.T) {
	plane := startLeaderChange(t)
	replica := startStandbyReplica(t, plane)
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
	compute := rackStateRequest(t, plane, plane.compute)
	spare := rackStateRequest(t, plane, plane.spare)

	// The Node write that publishes the move fails, so the move stops after
	// the rack publishes the binding, and the Node keeps its release's
	// tombstone. The rack holds the binding, so a replica serves it.
	failAssignmentPublications(t, plane.nodes)
	plane.nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "spare" })
	waitForPublishedBinding(t, plane.mokka, plane.spare, "node-uid", 3)
	waitForRackState(t, replica, compute, func(state rackstate.RackState) bool { return state.Nodes[0].NodeRef == nil },
		"the replica serves the rack the Node left")
	waitForRackState(t, replica, spare, servesNode("node-uid", 3), "the replica serves the move the Node has not published")

	plane.nodes.failPatches(nil)
	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.spare, 3)
	waitForRackState(t, replica, spare, servesNode("node-uid", 3), "the Node's write changes nothing the replica serves")
}

func TestReplicasWaitForTheRackAndItsInputsNotForTheNodes(t *testing.T) {
	plane := startLeaderChange(t)
	replica := startStandbyReplica(t, plane)

	// The watch events of the leader's Node writes are held back from every
	// cache.
	deliver := plane.nodes.lagPatches()
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForPublishedBinding(t, plane.mokka, plane.compute, "node-uid", 1)
	require.Eventually(t, func() bool {
		node := plane.nodes.snapshot("node")
		assignment, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
		return err == nil && assignment.Assigned && assignment.Generation == 1
	}, 10*time.Second, 20*time.Millisecond, "the leader must publish the binding on the Node")
	request := rackStateRequest(t, plane, plane.compute)
	waitForRackState(t, replica, request, servesNode("node-uid", 1), "the replica serves the binding the rack holds")
	cached, exists, err := replica.rackStates.nodes[0].GetByKey("node")
	require.NoError(t, err)
	require.True(t, exists)
	node, ok := cached.(*corev1.Node)
	require.True(t, ok)
	require.Empty(t, node.Annotations[sgpumetadata.AssignmentAnnotation], "the replica's Node cache must lag the Node write")
	deliver()

	// A reader that applied a newer publication from another replica asks
	// for at least that one.
	published := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute).Status.Published.Generation
	request.MinPublishedGeneration = published + 1
	waitForRackStateError(t, replica, request, ErrRackNotReady, "the replica has no publication that new")
	createAcceptancePolicy(t, plane.mokka, "hot", 1, mokkav1alpha1.PolicyTargetRef{}, 80)
	waitForRackState(t, replica, request, runsAtCelsius(80), "the replica serves the newer publication once it caches it")
}

func TestReplicasRefuseARackWhosePublishedPolicyTheyLack(t *testing.T) {
	plane := startLeaderChange(t)
	replica := startStandbyReplica(t, plane)
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
	policy := createAcceptancePolicy(t, plane.mokka, "hot", 1, mokkav1alpha1.PolicyTargetRef{}, 80)
	waitForPublishedPolicies(t, plane.mokka, plane.compute, acceptanceInventory().Generation, []types.UID{"node-uid"}, policy.UID)
	request := rackStateRequest(t, plane, plane.compute)
	waitForRackState(t, replica, request, runsAtCelsius(80), "the replica applies the published policy")

	// The leader can't publish the rack without the deleted policy yet.
	plane.rackStatusUpdatesFail.Store(true)
	require.NoError(t, plane.mokka.MokkaV1alpha1().SGPURuntimePolicies().Delete(t.Context(), policy.Name, metav1.DeleteOptions{}))
	waitForRackStateError(t, replica, request, rackstate.ErrNotPublished,
		"the replica no longer caches a policy the published state lists")

	plane.rackStatusUpdatesFail.Store(false)
	waitForPublishedPolicies(t, plane.mokka, plane.compute, acceptanceInventory().Generation, []types.UID{"node-uid"})
	waitForRackState(t, replica, request, func(state rackstate.RackState) bool { return !runsAtCelsius(80)(state) },
		"the replica serves the rack once the leader publishes it without the policy")
}

func TestReplicasServeTheReleaseOfARemovedRackGroupOnceItStarts(t *testing.T) {
	tests := []struct {
		name string
		// spareProfile is the profile of the only rack group the edited
		// inventory keeps.
		spareProfile string
	}{
		{name: "another rack group keeps the rack's profile", spareProfile: acceptanceProfile(1).Name},
		{name: "no rack group keeps the rack's profile", spareProfile: "spare-profile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plane := startLeaderChange(t)
			replica := startStandbyReplica(t, plane)
			spare := acceptanceProfile(1)
			spare.Name, spare.UID = "spare-profile", "spare-profile-uid"
			_, err := plane.mokka.MokkaV1alpha1().SGPURackProfiles().Create(t.Context(), spare, metav1.CreateOptions{})
			require.NoError(t, err)
			plane.nodes.create(acceptanceNode("node", "node-uid", 1))
			waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
			policy := createAcceptancePolicy(t, plane.mokka, "hot", 1, mokkav1alpha1.PolicyTargetRef{}, 80)
			waitForPublishedPolicies(t, plane.mokka, plane.compute, acceptanceInventory().Generation,
				[]types.UID{"node-uid"}, policy.UID)
			request := rackStateRequest(t, plane, plane.compute)
			waitForRackState(t, replica, request, runsAtCelsius(80), "the replica serves the Node with the policy")

			// The release's first write fails, so the Node keeps the
			// assignment of its binding.
			failReleases(t, plane.nodes)
			edited := updateAcceptanceInventory(t, plane.mokka, func(inventory *mokkav1alpha1.SGPUInventory) {
				inventory.Spec.RackGroups = []mokkav1alpha1.RackGroup{spareRackGroup(tt.spareProfile)}
			})
			waitForPublishedPolicies(t, plane.mokka, plane.compute, edited.Generation, []types.UID{"node-uid"})
			waitForCachedPublication(t, replica, plane.compute, edited.Generation)
			_, err = replica.RackState(request)
			require.ErrorIs(t, err, rackstate.ErrNotPublished)
			require.Never(t, func() bool {
				state, err := replica.RackState(request)
				return err == nil && len(state.Nodes[0].GPUs) > 0
			}, 300*time.Millisecond, 10*time.Millisecond,
				"the replica must not serve the Node without the policy it runs with before its release starts")

			// The rack update that clears the binding fails, so the release
			// stops after its first write.
			plane.rackSpecUpdatesFail.Store(true)
			plane.nodes.failPatches(nil)
			waitForRelease(t, plane.nodes, "node", 2)
			waitForRackState(t, replica, request, func(state rackstate.RackState) bool {
				slot := state.Nodes[0]
				return slot.Releasing && slot.NodeRef.UID == "node-uid" && slot.NodeRef.AssignmentGeneration == 2
			}, "the replica serves the slot as releasing")

			plane.rackSpecUpdatesFail.Store(false)
			waitForRackStateError(t, replica, request, ErrRackNotFound, "the release ends, and the leader deletes the rack")
		})
	}
}

// startStandbyReplica starts a replica that runs only its caches, as every
// replica but the leader does.
func startStandbyReplica(t *testing.T, plane *leaderChange) *Controller {
	t.Helper()
	replica, err := newForNodes(plane.nodes, plane.mokka, Options{Workers: 1})
	require.NoError(t, err)
	startCachesForTest(t, replica)

	return replica
}

// rackStateRequest waits until the rack exists and names its instance.
func rackStateRequest(t *testing.T, plane *leaderChange, name string) RackStateRequest {
	t.Helper()
	var rack *mokkav1alpha1.SGPURack
	require.Eventually(t, func() bool {
		rack = getAcceptanceRack(t.Context(), t, plane.mokka, name)
		return rack.UID != ""
	}, 10*time.Second, 20*time.Millisecond, "rack %s must exist", name)

	return RackStateRequest{Name: rack.Name, UID: rack.UID}
}

// waitForCachedPublication waits until the replica caches the inventory at the
// generation, and the rack's published state of it.
func waitForCachedPublication(t *testing.T, replica *Controller, name string, inventoryGeneration int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		object, exists, err := replica.rackStates.racks.GetByKey(name)
		if err != nil || !exists {
			return false
		}
		rack, ok := object.(*mokkav1alpha1.SGPURack)
		if !ok || rack.Status.Published == nil || rack.Status.Published.InventoryRef.Generation != inventoryGeneration {
			return false
		}
		inventory, err := replica.rackStates.runtime.inventories.Get(rack.Spec.InventoryRef.Name)
		return err == nil && inventory.Generation == inventoryGeneration
	}, 10*time.Second, 10*time.Millisecond, "the replica must cache rack %s published at inventory generation %d",
		name, inventoryGeneration)
}

// failReleases fails each Node write that leaves a release's tombstone.
func failReleases(t *testing.T, nodes *acceptanceNodeClient) {
	t.Helper()
	nodes.failPatches(func(_ string, payload []byte) error {
		assignment, written, err := patchedAssignment(payload)
		if err != nil {
			t.Errorf("decode a Node write: %v", err)
			return nil
		}
		if !written || !assignment.Tombstone() {
			return nil
		}
		return apierrors.NewServiceUnavailable("the API server is unavailable")
	})
}

// servesNode reports whether the state lists the Node in the first slot at
// the assignment generation, with its GPU.
func servesNode(uid types.UID, generation int64) func(rackstate.RackState) bool {
	return func(state rackstate.RackState) bool {
		slot := state.Nodes[0]
		return !slot.Releasing && slot.NodeRef != nil && slot.NodeRef.UID == uid &&
			slot.NodeRef.AssignmentGeneration == generation && len(slot.GPUs) == 1
	}
}

// runsAtCelsius reports whether the first slot's GPU runs at the temperature.
func runsAtCelsius(celsius int32) func(rackstate.RackState) bool {
	return func(state rackstate.RackState) bool {
		gpus := state.Nodes[0].GPUs
		if len(gpus) == 0 {
			return false
		}
		telemetry := gpus[0].Runtime.Telemetry
		return telemetry != nil && telemetry.Temperature != nil && telemetry.Temperature.GPUCelsius != nil &&
			*telemetry.Temperature.GPUCelsius == celsius
	}
}
