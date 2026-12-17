// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"encoding/json/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
)

func TestControllerPublishesEveryAssignmentTransitionAtAHigherGeneration(t *testing.T) {
	nodes, mokka, _ := startPublicationAcceptance(t)
	states := watchRackStates(t, mokka)
	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups = append(inventory.Spec.RackGroups, spareRackGroup(profile.Name))
	createAcceptanceInventory(t, mokka, inventory, profile)
	compute := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	spare := rackrender.RackName(inventory.Name, inventory.UID, "spare", 0)

	nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, nodes, mokka, "node", compute, 1)

	nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "spare" })
	waitForAssignment(t, nodes, mokka, "node", spare, 3)

	nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "none" })
	waitForRelease(t, nodes, "node", 4)

	nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "acceptance" })
	waitForAssignment(t, nodes, mokka, "node", compute, 5)

	history := decodedAssignmentHistory(t, nodes, "node")
	generations := make([]int64, 0, len(history))
	assigned := make([]bool, 0, len(history))
	for _, assignment := range history {
		generations = append(generations, assignment.Generation)
		assigned = append(assigned, assignment.Assigned)
		if assignment.Assigned {
			states.requireCoveredBeforePublication(t, assignment)
		}
	}
	require.Equal(t, []int64{1, 2, 3, 4, 5}, generations,
		"the bind, the move's release and bind, the release and the rebind each advance the Node's generation")
	require.Equal(t, []bool{true, false, true, false, true}, assigned)
	require.Zero(t, nodes.getCalls(), "choosing assignment generations reads no Node from the API")
}

func TestControllerPublishesAMoveAboveATombstoneTheCacheHasNotSeen(t *testing.T) {
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	nodes, mokka, _ := startPublicationAcceptance(t)
	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups = append(inventory.Spec.RackGroups, spareRackGroup(profile.Name))
	createAcceptanceInventory(t, mokka, inventory, profile)
	compute := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	spare := rackrender.RackName(inventory.Name, inventory.UID, "spare", 0)
	nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, nodes, mokka, "node", compute, 1)

	deliver := nodes.lagPatches()
	nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "spare" })

	waitForRelease(t, nodes, "node", 2)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(t.Context(), t, mokka, spare)
		index := slices.IndexFunc(rack.Spec.Nodes, func(slot mokkav1alpha1.SGPURackNode) bool {
			return slot.BoundTo("node", "node-uid")
		})
		return index >= 0 && rack.Spec.Nodes[index].NodeRef.AssignmentGeneration == 2
	}, 10*time.Second, 20*time.Millisecond,
		"with the generation 1 assignment still cached, the spare rack must bind the Node at 2, the tombstone's generation")
	require.Eventually(t, func() bool { return nodes.rejectedPatchCalls() > 0 }, 10*time.Second, 20*time.Millisecond,
		"a Node write decided from the lagging cache must be rejected")
	deliver()

	waitForAssignment(t, nodes, mokka, "node", spare, 3)
	history := decodedAssignmentHistory(t, nodes, "node")
	generations := make([]int64, 0, len(history))
	for _, assignment := range history {
		generations = append(generations, assignment.Generation)
	}
	require.Equal(t, []int64{1, 2, 3}, generations,
		"the Node must keep its tombstone at generation 2 and publish the move at 3, never at 2")
	require.Empty(t, logs.All(), "a lagging cache neither reports a metadata conflict nor logs an error")
}

func TestControllerRepublishesAProfileEditWithoutWritingNodes(t *testing.T) {
	nodes, mokka, _ := startPublicationAcceptance(t)
	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups[0].Count = 2
	createAcceptanceInventory(t, mokka, inventory, profile)
	racks := map[string]string{
		"node-a": rackrender.RackName(inventory.Name, inventory.UID, "compute", 0),
		"node-b": rackrender.RackName(inventory.Name, inventory.UID, "compute", 1),
	}
	nodes.create(acceptanceNode("node-a", "node-a-uid", 1))
	nodes.create(acceptanceNode("node-b", "node-b-uid", 2))
	resourceVersions := make(map[string]string, len(racks))
	for node, rack := range racks {
		waitForAssignment(t, nodes, mokka, node, rack, 1)
		resourceVersions[node] = nodes.snapshot(node).ResourceVersion
	}
	patches := nodes.patchCalls()

	updateAcceptanceProfile(t, mokka, profile.Name, func(profile *mokkav1alpha1.SGPURackProfile) {
		profile.Spec.Software.DriverVersion = "580.2"
	})

	for _, rack := range racks {
		require.Eventually(t, func() bool {
			current := getAcceptanceRack(t.Context(), t, mokka, rack)
			return current.Spec.ProfileRef.Generation == 2 && publishesCurrentSpec(current, inventory.Generation)
		}, 10*time.Second, 20*time.Millisecond, "rack %s must re-render and publish the new profile revision", rack)
	}
	require.Never(t, func() bool { return nodes.patchCalls() != patches }, 300*time.Millisecond, 10*time.Millisecond,
		"a profile edit writes no Node")
	for node, resourceVersion := range resourceVersions {
		require.Equal(t, resourceVersion, nodes.snapshot(node).ResourceVersion, "Node %s must be unchanged", node)
	}
}

func TestControllerRepublishesARuntimePolicyWithoutWritingNodes(t *testing.T) {
	nodes, mokka, _ := startPublicationAcceptance(t)
	inventory := acceptanceInventory()
	createAcceptanceInventory(t, mokka, inventory, acceptanceProfile(1))
	rack := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, nodes, mokka, "node", rack, 1)
	resourceVersion := nodes.snapshot("node").ResourceVersion
	patches := nodes.patchCalls()

	warm := createAcceptancePolicy(t, mokka, "compute-warm", 1,
		mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"compute"}}, 50)

	waitForPublishedPolicies(t, mokka, rack, inventory.Generation, []types.UID{"node-uid"}, warm.UID)
	require.Never(t, func() bool { return nodes.patchCalls() != patches }, 300*time.Millisecond, 10*time.Millisecond,
		"a runtime policy writes no Node")
	require.Equal(t, resourceVersion, nodes.snapshot("node").ResourceVersion, "the bound Node must be unchanged")
}

func TestControllerUpgradesAnOldAssignmentWithOneNodeWrite(t *testing.T) {
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	inventory := acceptanceInventory()
	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	stopLeader := runAcceptanceController(t, nodes, mokka)
	createAcceptanceInventory(t, mokka, inventory, acceptanceProfile(1))
	nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForAssignment(t, nodes, mokka, "node", rackName, 1)
	stopLeader()

	// Without a leader, the state becomes what v0.8.0 leaves: a binding without
	// an assignment generation, a rack without published state, and an
	// annotation that names the inventory and profile but no generation.
	rack := getAcceptanceRack(t.Context(), t, mokka, rackName)
	rack.Spec.Nodes[0].NodeRef.AssignmentGeneration = 0
	rack, err := mokka.MokkaV1alpha1().SGPURacks().Update(t.Context(), rack,
		metav1.UpdateOptions{FieldManager: sgpuinventory.RackFieldManager})
	require.NoError(t, err)
	rack.Status.Published = nil
	rack, err = mokka.MokkaV1alpha1().SGPURacks().UpdateStatus(t.Context(), rack, metav1.UpdateOptions{})
	require.NoError(t, err)
	legacy, err := json.Marshal(map[string]any{
		"v":         1,
		"inventory": map[string]any{"name": rack.Spec.InventoryRef.Name, "uid": rack.Spec.InventoryRef.UID},
		"rack":      map[string]any{"name": rack.Name, "uid": rack.UID},
		"profile": map[string]any{
			"name": rack.Spec.ProfileRef.Name, "uid": rack.Spec.ProfileRef.UID, "revision": rack.Spec.ProfileRef.Revision,
		},
		"rackGroup": "compute", "rackIndex": 0, "nodeIndex": 0, "nodeUID": "node-uid",
	})
	require.NoError(t, err)
	nodes.update("node", func(node *corev1.Node) {
		node.Annotations[sgpumetadata.AssignmentAnnotation] = string(legacy)
	})
	patches := nodes.patchCalls()

	runAcceptanceController(t, nodes, mokka)

	waitForAssignment(t, nodes, mokka, "node", rackName, 1)
	require.Never(t, func() bool { return nodes.patchCalls() != patches+1 }, 300*time.Millisecond, 10*time.Millisecond,
		"the upgrade writes the Node exactly once, so the Node keeps its assigned label throughout")
}

// waitForAssignment waits until the Node publishes its binding in the rack at
// the assignment generation, and the rack records the same generation.
func waitForAssignment(
	t *testing.T,
	nodes *acceptanceNodeClient,
	client *mokkafake.Clientset,
	nodeName, rackName string,
	generation int64,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		node := nodes.snapshot(nodeName)
		if node == nil || node.Labels[sgpumetadata.AssignedLabel] != "true" {
			return false
		}
		assignment, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
		if err != nil || !assignment.Assigned || assignment.Generation != generation || assignment.Rack.Name != rackName {
			return false
		}
		rack := getAcceptanceRack(t.Context(), t, client, rackName)
		slot := rack.Spec.NodeByIndex(assignment.NodeIndex)
		return slot != nil && slot.BoundTo(node.Name, node.UID) && assignment.Describes(rack, slot)
	}, 10*time.Second, 20*time.Millisecond, "Node %s must publish its binding in rack %s at generation %d",
		nodeName, rackName, generation)
}

// waitForRelease waits until the released Node keeps only its tombstone at the
// assignment generation.
func waitForRelease(t *testing.T, nodes *acceptanceNodeClient, nodeName string, generation int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		node := nodes.snapshot(nodeName)
		if node == nil || node.Labels[sgpumetadata.AssignedLabel] != "" || node.Labels[sgpumetadata.CliqueLabel] != "" {
			return false
		}
		assignment, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
		return err == nil && assignment.Tombstone() && assignment.Generation == generation
	}, 10*time.Second, 20*time.Millisecond, "Node %s must keep its tombstone at generation %d", nodeName, generation)
}

// decodedAssignmentHistory decodes each distinct assignment annotation value
// the controller's patches left on the Node, in order.
func decodedAssignmentHistory(t *testing.T, nodes *acceptanceNodeClient, name string) []sgpuassignment.Assignment {
	t.Helper()
	history := nodes.assignmentHistory(name)
	assignments := make([]sgpuassignment.Assignment, 0, len(history))
	for _, encoded := range history {
		assignment, err := sgpuassignment.DecodeAssignment(encoded)
		require.NoError(t, err)
		assignments = append(assignments, assignment)
	}
	return assignments
}

// rackStateLog keeps every state of every rack the API stores, so a test can
// tell what a rack's published state covered when a Node was written.
type rackStateLog struct {
	mu     sync.Mutex
	states map[types.UID][]*mokkav1alpha1.SGPURack
}

func watchRackStates(t *testing.T, client *mokkafake.Clientset) *rackStateLog {
	t.Helper()
	watcher, err := client.MokkaV1alpha1().SGPURacks().Watch(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	t.Cleanup(watcher.Stop)

	log := &rackStateLog{states: make(map[types.UID][]*mokkav1alpha1.SGPURack)}
	go func() {
		for event := range watcher.ResultChan() {
			if rack, ok := event.Object.(*mokkav1alpha1.SGPURack); ok {
				log.mu.Lock()
				log.states[rack.UID] = append(log.states[rack.UID], rack.DeepCopy())
				log.mu.Unlock()
			}
		}
	}()

	return log
}

// requireCoveredBeforePublication checks that the assignment's minimum rack
// published generation is a publication of a rack spec that already held the
// binding at the assignment's generation: the second phase came after the
// first.
func (l *rackStateLog) requireCoveredBeforePublication(t *testing.T, assignment sgpuassignment.Assignment) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	covered := slices.ContainsFunc(l.states[assignment.Rack.UID], func(rack *mokkav1alpha1.SGPURack) bool {
		published := rack.Status.Published
		slot := rack.Spec.NodeByIndex(assignment.NodeIndex)
		return published != nil && published.Generation == assignment.MinRackPublishedGeneration &&
			published.RackSpecGeneration == rack.Generation && slot != nil && assignment.Describes(rack, slot)
	})
	require.True(t, covered, "rack %s published generation %d does not cover the binding at assignment generation %d",
		assignment.Rack.Name, assignment.MinRackPublishedGeneration, assignment.Generation)
}
