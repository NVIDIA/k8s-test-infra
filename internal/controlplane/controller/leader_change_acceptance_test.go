// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
)

// A leader can stop between the writes of a Node's assignment transition. These
// tests stop it at each point. The next leader builds its view from the API
// alone and must finish the transition with one annotation that matches the
// rack, at an assignment generation it never reuses or lowers.

func TestNextLeaderFinishesABindingStoppedBeforeTheRackPublishedIt(t *testing.T) {
	plane := startLeaderChange(t)
	waitForPublishedRack(t, plane.mokka, plane.compute, acceptanceInventory().Generation, "")
	// The binding reaches the rack's spec, but not its published state.
	plane.rackStatusUpdatesFail.Store(true)
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	require.Eventually(t, func() bool {
		slot := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute).Spec.NodeByIndex(0)
		return slot != nil && slot.BoundTo("node", "node-uid") && slot.NodeRef.AssignmentGeneration == 1
	}, 10*time.Second, 20*time.Millisecond, "the previous leader must bind the Node")
	plane.stopLeader()
	plane.rackStatusUpdatesFail.Store(false)
	rack := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute)
	require.NotEqual(t, rack.Generation, rack.Status.Published.RackSpecGeneration,
		"the previous leader must stop before the rack publishes the binding")
	require.Zero(t, plane.nodes.patchCalls(), "no Node write may come before the rack publishes the binding")

	plane.startLeader(t)

	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
	require.Never(t, func() bool { return plane.nodes.patchCalls() != 1 },
		300*time.Millisecond, 10*time.Millisecond, "the next leader must publish the binding in one Node write")
	requireAssignmentHistory(t, plane, "node", []int64{1})
}

func TestNextLeaderFinishesABindingStoppedBeforeTheNodeWrite(t *testing.T) {
	tests := []struct {
		name       string
		before     func(*testing.T, *leaderChange)
		transition func(*acceptanceNodeClient)
		rackGroup  string
		generation int64
		history    []int64
	}{
		{
			name:       "a first assignment",
			before:     func(*testing.T, *leaderChange) {},
			transition: func(nodes *acceptanceNodeClient) { nodes.create(acceptanceNode("node", "node-uid", 1)) },
			rackGroup:  "compute",
			generation: 1,
			history:    []int64{1},
		},
		{
			name: "a move",
			before: func(t *testing.T, plane *leaderChange) {
				t.Helper()
				plane.nodes.create(acceptanceNode("node", "node-uid", 1))
				waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
			},
			transition: func(nodes *acceptanceNodeClient) {
				nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "spare" })
			},
			rackGroup:  "spare",
			generation: 3,
			history:    []int64{1, 2, 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plane := startLeaderChange(t)
			rack := plane.rack(tt.rackGroup)
			tt.before(t, plane)
			// The rack publishes the binding, but the Node write that
			// publishes it never arrives.
			late := failAssignmentPublications(t, plane.nodes)
			tt.transition(plane.nodes)
			waitForPublishedBinding(t, plane.mokka, rack, "node-uid", tt.generation)
			require.Eventually(t, func() bool { return late.Load() != nil }, 10*time.Second, 20*time.Millisecond,
				"the previous leader must try to publish the binding on the Node")
			plane.stopLeader()
			plane.nodes.failPatches(nil)
			patches := plane.nodes.patchCalls()

			plane.startLeader(t)

			waitForAssignment(t, plane.nodes, plane.mokka, "node", rack, tt.generation)
			require.Never(t, func() bool { return plane.nodes.patchCalls() != patches+1 },
				300*time.Millisecond, 10*time.Millisecond, "the next leader must publish the binding in one Node write")
			requireAssignmentHistory(t, plane, "node", tt.history)

			// A write the previous leader still had in flight must not replace
			// the next leader's.
			_, err := plane.nodes.Patch(t.Context(), "node", types.ApplyPatchType, *late.Load(), metav1.PatchOptions{})
			require.True(t, apierrors.IsConflict(err), "the previous leader's late write must be rejected: %v", err)
			requireAssignmentHistory(t, plane, "node", tt.history)
		})
	}
}

func TestNextLeaderFinishesAReleaseStoppedBeforeTheBindingCleared(t *testing.T) {
	tests := []struct {
		name            string
		whileLeaderless func(*acceptanceNodeClient)
		returns         bool
		writes          int
		history         []int64
	}{
		{
			name:            "the Node stays released",
			whileLeaderless: func(*acceptanceNodeClient) {},
			history:         []int64{1, 2},
		},
		{
			// The binding records generation 1 and the Node's tombstone 2, so
			// the next leader advances from the Node's greater value.
			name: "the Node returns",
			whileLeaderless: func(nodes *acceptanceNodeClient) {
				nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "acceptance" })
			},
			returns: true,
			writes:  1,
			history: []int64{1, 2, 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plane := startLeaderChange(t)
			plane.nodes.create(acceptanceNode("node", "node-uid", 1))
			waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
			// The release writes its tombstone on the Node, but the rack
			// update that clears the binding never arrives.
			plane.rackSpecUpdatesFail.Store(true)
			plane.nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "none" })
			waitForRelease(t, plane.nodes, "node", 2)
			plane.stopLeader()
			plane.rackSpecUpdatesFail.Store(false)
			slot := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute).Spec.NodeByIndex(0)
			require.True(t, slot != nil && slot.BoundTo("node", "node-uid") && slot.NodeRef.AssignmentGeneration == 1,
				"the previous leader must stop before it clears the binding")
			tt.whileLeaderless(plane.nodes)
			patches := plane.nodes.patchCalls()

			plane.startLeader(t)

			if tt.returns {
				waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 3)
			} else {
				waitForPublishedRack(t, plane.mokka, plane.compute, acceptanceInventory().Generation, "")
			}
			require.Never(t, func() bool { return plane.nodes.patchCalls() != patches+tt.writes },
				300*time.Millisecond, 10*time.Millisecond, "the next leader must write the Node %d times", tt.writes)
			requireAssignmentHistory(t, plane, "node", tt.history)
		})
	}
}

func TestNextLeaderKeepsAReleaseWhileAnotherManagerHoldsALabel(t *testing.T) {
	tests := []struct {
		name  string
		label string
	}{
		{name: "the assigned label", label: sgpumetadata.AssignedLabel},
		{name: "the clique label", label: sgpumetadata.CliqueLabel},
		{name: "the recorded label", label: sgpumetadata.AssignmentRecordedLabel},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plane := startLeaderChange(t)
			plane.nodes.create(acceptanceNode("node", "node-uid", 1))
			waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
			assignment := plane.nodes.snapshot("node").Annotations[sgpumetadata.AssignmentAnnotation]
			// Another manager applies the label with the same value, so no Mokka
			// write can remove it.
			plane.nodes.coOwn("node", []string{tt.label}, nil)
			patches := plane.nodes.patchCalls()
			plane.nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "none" })
			require.Eventually(t, func() bool { return plane.nodes.patchCalls() > patches },
				10*time.Second, 20*time.Millisecond, "the previous leader must start the release")
			plane.stopLeader()
			patches = plane.nodes.patchCalls()

			plane.startLeader(t)

			require.Never(t, func() bool {
				slot := getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute).Spec.NodeByIndex(0)
				return slot == nil || !slot.BoundTo("node", "node-uid") || plane.nodes.patchCalls() != patches
			}, 500*time.Millisecond, 10*time.Millisecond,
				"the next leader must neither clear the binding nor write the Node while another manager holds a label")
			node := plane.nodes.snapshot("node")
			require.NotEmpty(t, node.Labels[tt.label])
			require.Equal(t, assignment, node.Annotations[sgpumetadata.AssignmentAnnotation],
				"the Node must keep its assignment while the release waits")

			plane.nodes.disown("node")

			waitForRelease(t, plane.nodes, "node", 2)
			waitForPublishedRack(t, plane.mokka, plane.compute, acceptanceInventory().Generation, "")
			requireAssignmentHistory(t, plane, "node", []int64{1, 2})
		})
	}
}

func TestNextLeaderLeavesAFinishedTransitionAsItIs(t *testing.T) {
	tests := []struct {
		name     string
		finish   func(*testing.T, *leaderChange)
		bindings []types.UID
	}{
		{
			name:     "a binding",
			finish:   func(*testing.T, *leaderChange) {},
			bindings: []types.UID{"node-uid"},
		},
		{
			name: "a release",
			finish: func(t *testing.T, plane *leaderChange) {
				t.Helper()
				plane.nodes.update("node", func(node *corev1.Node) { node.Labels["pool"] = "none" })
				waitForRelease(t, plane.nodes, "node", 2)
			},
			bindings: []types.UID{""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plane := startLeaderChange(t)
			plane.nodes.create(acceptanceNode("node", "node-uid", 1))
			waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
			tt.finish(t, plane)
			rack := waitForPublishedRack(t, plane.mokka, plane.compute, acceptanceInventory().Generation, tt.bindings...)
			// The assertion below covers both racks. The spare rack may
			// still need its first publication when the compute rack is ready.
			waitForPublishedRack(t, plane.mokka, plane.spare, acceptanceInventory().Generation, "")
			// The transition ends with the rack status write that follows the
			// Node write; a leader stopped before it leaves that write to the next.
			require.Eventually(t, func() bool {
				rack = getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute)
				ready := findCondition(rack.Status.Conditions, mokkav1alpha1.RackConditionReady)
				return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == rack.Generation
			}, 10*time.Second, 20*time.Millisecond, "the rack must report the finished transition")
			node := plane.nodes.snapshot("node")
			plane.stopLeader()
			patches := plane.nodes.patchCalls()
			plane.mokka.ClearActions()

			plane.startLeader(t)

			require.Never(t, func() bool {
				return plane.nodes.patchCalls() != patches || slices.ContainsFunc(plane.mokka.Actions(), isRackUpdate)
			}, 500*time.Millisecond, 10*time.Millisecond, "the next leader must write neither the Node nor a rack")
			require.Equal(t, node.ResourceVersion, plane.nodes.snapshot("node").ResourceVersion)
			require.Equal(t, rack.Status.Published, getAcceptanceRack(t.Context(), t, plane.mokka, plane.compute).Status.Published)
		})
	}
}

func TestNextLeaderRereadsANodeThatChangesDuringItsWrite(t *testing.T) {
	plane := startLeaderChange(t)
	failAssignmentPublications(t, plane.nodes)
	plane.nodes.create(acceptanceNode("node", "node-uid", 1))
	waitForPublishedBinding(t, plane.mokka, plane.compute, "node-uid", 1)
	plane.stopLeader()
	plane.nodes.failPatches(nil)
	// Replacing the process-wide logger precludes parallel execution.
	core, logs := observer.New(zap.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	started, release := plane.nodes.blockNextPatch()

	plane.startLeader(t)
	t.Cleanup(release)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the next leader must write the Node")
	}
	plane.nodes.update("node", func(node *corev1.Node) { node.Labels["example.com/touched"] = "true" })
	release()

	waitForAssignment(t, plane.nodes, plane.mokka, "node", plane.compute, 1)
	require.Positive(t, plane.nodes.rejectedPatchCalls(), "the write decided before the Node changed must be rejected")
	requireAssignmentHistory(t, plane, "node", []int64{1})
	require.Equal(t, "true", plane.nodes.snapshot("node").Labels["example.com/touched"])
	require.Empty(t, logs.All(), "a write rejected for a changed Node is reread and retried without a warning or an error")
}

// leaderChange runs the acceptance control plane with a compute and a spare
// rack of one Node each, and lets a test stop the leader and start the next.
type leaderChange struct {
	nodes                 *acceptanceNodeClient
	mokka                 *mokkafake.Clientset
	states                *rackStateLog
	compute               string
	spare                 string
	stopLeader            func()
	rackSpecUpdatesFail   *atomic.Bool
	rackStatusUpdatesFail *atomic.Bool
}

func startLeaderChange(t *testing.T) *leaderChange {
	t.Helper()
	plane := &leaderChange{nodes: newAcceptanceNodeClient(), mokka: mokkafake.NewSimpleClientset()}
	installAcceptanceAPIReactors(t, plane.mokka)
	// The fake client adds a reactor without the lock that its calls take, so
	// the reactors must be in place before a leader calls it.
	plane.rackSpecUpdatesFail = failRackUpdates(plane.mokka, "")
	plane.rackStatusUpdatesFail = failRackUpdates(plane.mokka, "status")
	plane.states = watchRackStates(t, plane.mokka)
	plane.startLeader(t)
	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups = append(inventory.Spec.RackGroups, spareRackGroup(profile.Name))
	createAcceptanceInventory(t, plane.mokka, inventory, profile)
	plane.compute = rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	plane.spare = rackrender.RackName(inventory.Name, inventory.UID, "spare", 0)

	return plane
}

// startLeader starts the next leader, which builds its view from the API alone.
func (p *leaderChange) startLeader(t *testing.T) {
	t.Helper()
	p.stopLeader = runAcceptanceController(t, p.nodes, p.mokka)
}

func (p *leaderChange) rack(group string) string {
	if group == "spare" {
		return p.spare
	}
	return p.compute
}

// failRackUpdates fails the rack updates of the subresource, "" for the spec,
// while the returned flag is set, as the writes of a leader that is stopping
// fail.
func failRackUpdates(client *mokkafake.Clientset, subresource string) *atomic.Bool {
	var stopping atomic.Bool
	client.PrependReactor("update", "sgpuracks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != subresource || !stopping.Load() {
			return false, nil, nil
		}
		return true, nil, apierrors.NewServiceUnavailable("the leader is stopping")
	})

	return &stopping
}

// failAssignmentPublications fails each Node write that publishes an
// assignment, as the writes of a leader that is stopping fail. It returns the
// last write it failed.
func failAssignmentPublications(t *testing.T, nodes *acceptanceNodeClient) *atomic.Pointer[[]byte] {
	t.Helper()
	var late atomic.Pointer[[]byte]
	nodes.failPatches(func(_ string, payload []byte) error {
		assignment, written, err := patchedAssignment(payload)
		if err != nil {
			t.Errorf("decode a Node write: %v", err)
			return nil
		}
		if !written || !assignment.Assigned {
			return nil
		}
		late.Store(new(slices.Clone(payload)))
		return apierrors.NewServiceUnavailable("the leader is stopping")
	})

	return &late
}

// patchedAssignment decodes the assignment annotation a Node write sets. It
// reports false when the write sets none.
func patchedAssignment(payload []byte) (sgpuassignment.Assignment, bool, error) {
	var patch struct {
		Metadata struct {
			Annotations map[string]*string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(payload, &patch); err != nil {
		return sgpuassignment.Assignment{}, false, err
	}
	encoded := patch.Metadata.Annotations[sgpumetadata.AssignmentAnnotation]
	if encoded == nil {
		return sgpuassignment.Assignment{}, false, nil
	}
	assignment, err := sgpuassignment.DecodeAssignment(*encoded)
	if err != nil {
		return sgpuassignment.Assignment{}, false, err
	}

	return assignment, true, nil
}

// waitForPublishedBinding waits until the rack binds the Node UID at the
// assignment generation and its published state covers that spec.
func waitForPublishedBinding(
	t *testing.T,
	client *mokkafake.Clientset,
	rackName string,
	uid types.UID,
	generation int64,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(t.Context(), t, client, rackName)
		published := rack.Status.Published
		return published != nil && published.RackSpecGeneration == rack.Generation &&
			slices.ContainsFunc(rack.Spec.Nodes, func(slot mokkav1alpha1.SGPURackNode) bool {
				return slot.NodeRef != nil && slot.NodeRef.UID == uid && slot.NodeRef.AssignmentGeneration == generation
			})
	}, 10*time.Second, 20*time.Millisecond, "rack %s must publish Node UID %s at assignment generation %d",
		rackName, uid, generation)
}

// requireAssignmentHistory checks the assignment generations the Node's
// annotation went through, and that the Node published each assignment only
// after its rack published the binding.
func requireAssignmentHistory(t *testing.T, plane *leaderChange, name string, want []int64) {
	t.Helper()
	history := decodedAssignmentHistory(t, plane.nodes, name)
	generations := make([]int64, 0, len(history))
	for _, assignment := range history {
		generations = append(generations, assignment.Generation)
		if assignment.Assigned {
			plane.states.requireCoveredBeforePublication(t, assignment)
		}
	}
	require.Equal(t, want, generations)
}

func isRackUpdate(action k8stesting.Action) bool {
	return action.Matches("update", "sgpuracks")
}
