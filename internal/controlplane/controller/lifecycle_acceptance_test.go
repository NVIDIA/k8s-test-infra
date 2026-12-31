// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/kwok/provisioner"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpuinventory "github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/nodecatalog"
	sgpuprojection "github.com/NVIDIA/k8s-test-infra/internal/sgpu/projection"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	sgpurelease "github.com/NVIDIA/k8s-test-infra/internal/sgpu/release"
	sgpustatus "github.com/NVIDIA/k8s-test-infra/internal/sgpu/status"
	mokkafake "github.com/NVIDIA/k8s-test-infra/pkg/generated/clientset/versioned/fake"
	mokkalisters "github.com/NVIDIA/k8s-test-infra/pkg/generated/listers/api/v1alpha1"
)

//nolint:cyclop // One acceptance flow deliberately exercises the complete lifecycle sequence.
func TestControllerLifecycleAcceptance(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 2, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	inventory.Spec.RackGroups[0].Count = 2
	nodes.create(acceptanceNode("node-a", "node-a-v1", 1))
	nodes.create(acceptanceNode("node-b", "node-b-v1", 2))
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	secondRackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 1)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		secondRack := getAcceptanceRack(ctx, t, mokka, secondRackName)
		return len(rack.Spec.Nodes) == 1 && len(secondRack.Spec.Nodes) == 1 &&
			rack.Spec.Nodes[0].NodeRef != nil && rack.Spec.Nodes[0].NodeRef.UID == "node-a-v1" &&
			secondRack.Spec.Nodes[0].NodeRef != nil && secondRack.Spec.Nodes[0].NodeRef.UID == "node-b-v1" &&
			nodeIsProjected(nodes.snapshot("node-a"), "node-a-v1") &&
			nodeIsProjected(nodes.snapshot("node-b"), "node-b-v1")
	}, 10*time.Second, 20*time.Millisecond)

	require.Eventually(t, func() bool {
		current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		secondRack := getAcceptanceRack(ctx, t, mokka, secondRackName)
		programmed := findCondition(current.Status.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
		ready := findCondition(rack.Status.Conditions, mokkav1alpha1.RackConditionReady)
		secondReady := findCondition(secondRack.Status.Conditions, mokkav1alpha1.RackConditionReady)
		return programmed != nil && programmed.Status == metav1.ConditionTrue &&
			programmed.ObservedGeneration == current.Generation &&
			slices.Contains(current.Finalizers, sgpuinventory.InventoryFinalizer) &&
			current.Status.Capacity.Nodes == 2 &&
			current.Status.Usage.AllocatedNodes == 2 &&
			slices.Contains(rack.Finalizers, sgpuinventory.RackFinalizer) &&
			rack.Status.AssignedNodes == 1 && ready != nil && ready.Status == metav1.ConditionTrue &&
			secondRack.Status.AssignedNodes == 1 && secondReady != nil && secondReady.Status == metav1.ConditionTrue
	}, 10*time.Second, 20*time.Millisecond)

	currentInventory, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	currentInventory.Spec.RackGroups[0].Count = 1
	currentInventory.Generation++
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(ctx, currentInventory, metav1.UpdateOptions{})
	require.NoError(t, err)
	controller.queues.inventories.Add(inventory.Name)
	require.Eventually(t, func() bool {
		return nodeIsProjected(nodes.snapshot("node-a"), "node-a-v1") &&
			!nodeHasProjection(nodes.snapshot("node-b"))
	}, 10*time.Second, 20*time.Millisecond, "capacity shrink must wait for projection cleanup")

	require.Eventually(t, func() bool {
		current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if err != nil || current.Status.Capacity.Nodes != 1 || current.Status.Usage.AllocatedNodes != 1 {
			return false
		}
		racks, err := mokka.MokkaV1alpha1().SGPURacks().List(ctx, metav1.ListOptions{})
		return err == nil && len(racks.Items) == 1
	}, 10*time.Second, 20*time.Millisecond)

	nodes.delete("node-b")
	nodes.replace("node-a", acceptanceNode("node-a", "node-a-v2", 3))
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		node := nodes.snapshot("node-a")
		bindings := 0
		projected := false
		for index := range rack.Spec.Nodes {
			slot := &rack.Spec.Nodes[index]
			if slot.NodeRef != nil && slot.NodeRef.UID == "node-a-v2" {
				bindings++
				projected = projected || sgpuprojection.MatchesBinding(node, rack, slot)
			}
		}
		return bindings == 1 && projected
	}, 10*time.Second, 20*time.Millisecond, "same-name replacement must receive a new exact-UID binding")

	deleting, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(ctx, deleting, metav1.UpdateOptions{})
	require.NoError(t, err)
	controller.queues.inventories.Add(inventory.Name)
	require.Eventually(t, func() bool {
		current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if err != nil || len(current.Finalizers) != 0 || nodeHasProjection(nodes.snapshot("node-a")) {
			return false
		}
		racks, err := mokka.MokkaV1alpha1().SGPURacks().List(ctx, metav1.ListOptions{})
		return err == nil && len(racks.Items) == 0
	}, 10*time.Second, 20*time.Millisecond, "inventory deletion must clean Nodes and generated racks before releasing its finalizer")
}

//nolint:cyclop // One acceptance flow asserts recovery and every ownership-safety guard around it.
func TestControllerRecoversDesiredRackAfterForeignBlockerDelete(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 2, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	blocker := &mokkav1alpha1.SGPURack{
		TypeMeta: metav1.TypeMeta{APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPURack"},
		ObjectMeta: metav1.ObjectMeta{
			Name: rackName, UID: "foreign-blocker-uid", ResourceVersion: "1",
		},
	}
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPURacks().Create(ctx, blocker, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		current, getErr := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if getErr != nil {
			return false
		}
		programmed := findCondition(current.Status.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
		return programmed != nil && programmed.Status == metav1.ConditionFalse &&
			programmed.Reason == sgpustatus.ReasonRackOwnershipConflict
	}, 10*time.Second, 20*time.Millisecond)
	retained, err := mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rackName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, blocker.UID, retained.UID)
	require.Empty(t, retained.OwnerReferences)
	require.Empty(t, retained.Spec)

	mokka.Fake.ClearActions()
	require.Never(t, func() bool {
		for _, action := range mokka.Actions() {
			if action.GetResource().Resource == "sgpuracks" &&
				slices.Contains([]string{"patch", "update", "delete"}, action.GetVerb()) {
				return true
			}
		}
		return false
	}, 300*time.Millisecond, 10*time.Millisecond, "a retained blocker must not cause a hot retry or adoption")

	require.NoError(t, mokka.MokkaV1alpha1().SGPURacks().Delete(ctx, rackName, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		recovered, getErr := mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rackName, metav1.GetOptions{})
		return getErr == nil && recovered.UID != blocker.UID && rackOwnedByReference(recovered) &&
			recovered.Spec.InventoryRef.Name == inventory.Name && recovered.Spec.InventoryRef.UID == inventory.UID
	}, 10*time.Second, 20*time.Millisecond, "the blocker delete event must route the name's current claimant")
}

//nolint:cyclop // The acceptance flow asserts both convergence and every last-good-state guard.
func TestControllerRejectsProjectedLabelPlacementWithoutOscillation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 2, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	node := acceptanceNode("node", "node-uid", 1)
	nodes.create(node)
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		return len(rack.Spec.Nodes) == 1 && rack.Spec.Nodes[0].NodeRef != nil &&
			rack.Spec.Nodes[0].NodeRef.UID == node.UID && nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before
	}, 5*time.Second, 20*time.Millisecond, "projection event handling must settle")

	patchesBeforeInvalidEdit := nodes.patchCalls()
	mokka.Fake.ClearActions()
	invalid, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	invalid.Spec.RackGroups[0].Placement.NodeSelector = &mokkav1alpha1.RackNodeSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: sgpumetadata.AssignedLabel, Operator: metav1.LabelSelectorOpDoesNotExist,
	}}}
	invalid.Generation++
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(ctx, invalid, metav1.UpdateOptions{})
	require.NoError(t, err)
	controller.queues.inventories.Add(inventory.Name)

	wantValidationError := `rack group "compute" selector: rack-group placement selector cannot use reserved label "` +
		sgpumetadata.AssignedLabel + `"`
	require.Eventually(t, func() bool {
		current, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		accepted := findCondition(current.Status.Conditions, mokkav1alpha1.InventoryConditionAccepted)
		materialized := findCondition(current.Status.Conditions, mokkav1alpha1.InventoryConditionProgrammed)
		return accepted != nil && accepted.Status == metav1.ConditionFalse && accepted.Message == wantValidationError &&
			materialized != nil && materialized.Status == metav1.ConditionFalse
	}, 10*time.Second, 20*time.Millisecond)

	require.Never(t, func() bool {
		return nodes.patchCalls() != patchesBeforeInvalidEdit
	}, 500*time.Millisecond, 10*time.Millisecond, "an invalid inventory must not clean or reapply the last-good projection")
	retained := getAcceptanceRack(ctx, t, mokka, rackName)
	require.NotNil(t, retained.Spec.Nodes[0].NodeRef)
	require.Equal(t, node.UID, retained.Spec.Nodes[0].NodeRef.UID)
	require.True(t, nodeIsProjected(nodes.snapshot(node.Name), node.UID))
	// Readers need every revision in the manifest, so the last-good rack's status
	// still publishes the inventory's new revision.
	require.Eventually(t, func() bool {
		published := getAcceptanceRack(ctx, t, mokka, rackName).Status.Published
		return published != nil && published.InventoryRef.Generation == invalid.Generation
	}, 5*time.Second, 20*time.Millisecond)
	for _, action := range mokka.Actions() {
		if action.GetResource().Resource == "sgpuracks" && action.GetSubresource() == "" {
			require.NotContains(t, []string{"patch", "update", "delete"}, action.GetVerb(),
				"an invalid inventory must not mutate last-good racks")
		}
	}
}

//nolint:cyclop // The gated worker flow must observe each asynchronous lifecycle boundary explicitly.
func TestControllerCancelsQueuedCleanupWhenSelectorRestoresBinding(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 1, StatusDebounce: 0})
	require.NoError(t, err)

	originalProjection := controller.reconcileProjection
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	controller.reconcileProjection = func(ctx context.Context, key projectionKey) error {
		if key.mode == projectionCleanup && key.cleanup.Reason == sgpurelease.SelectorMismatch {
			close(cleanupStarted)
			select {
			case <-releaseCleanup:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		return originalProjection(ctx, key)
	}
	originalGroup := controller.reconcileGroup
	restoring := atomic.Bool{}
	restored := make(chan struct{})
	var restoredOnce sync.Once
	controller.reconcileGroup = func(ctx context.Context, key allocate.RackGroupKey) error {
		err := originalGroup(ctx, key)
		if err == nil && restoring.Load() {
			restoredOnce.Do(func() { close(restored) })
		}
		return err
	}

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	node := acceptanceNode("node", "node-uid", 1)
	nodes.create(node)
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		return len(rack.Spec.Nodes) == 1 && rack.Spec.Nodes[0].NodeRef != nil &&
			rack.Spec.Nodes[0].NodeRef.UID == node.UID && nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before
	}, 5*time.Second, 20*time.Millisecond)
	patchesBeforeMismatch := nodes.patchCalls()

	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "other" })
	require.Eventually(t, func() bool {
		select {
		case <-cleanupStarted:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)

	restoring.Store(true)
	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "acceptance" })
	require.Eventually(t, func() bool {
		select {
		case <-restored:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)
	close(releaseCleanup)

	require.Never(t, func() bool {
		return nodes.patchCalls() != patchesBeforeMismatch || !nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 500*time.Millisecond, 10*time.Millisecond,
		"cleanup queued for an obsolete selector decision must not strip the restored binding projection")
}

//nolint:cyclop // The barriers deliberately place the allocation change inside one cleanup attempt.
func TestControllerRestoresBindingWhenAllocationChangesDuringCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 1, StatusDebounce: 0})
	require.NoError(t, err)

	originalGroup := controller.reconcileGroup
	restoring := atomic.Bool{}
	restoreStarted := make(chan struct{})
	var restoreOnce sync.Once
	controller.reconcileGroup = func(ctx context.Context, key allocate.RackGroupKey) error {
		if restoring.Load() {
			restoreOnce.Do(func() { close(restoreStarted) })
		}
		return originalGroup(ctx, key)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	node := acceptanceNode("node", "node-uid", 1)
	nodes.create(node)
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		return len(rack.Spec.Nodes) == 1 && rack.Spec.Nodes[0].NodeRef != nil &&
			rack.Spec.Nodes[0].NodeRef.UID == node.UID && nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before
	}, 5*time.Second, 20*time.Millisecond)
	patchesBeforeMismatch := nodes.patchCalls()

	cleanupPatchStarted, releaseCleanupPatch := nodes.blockNextPatch()
	t.Cleanup(releaseCleanupPatch)
	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "other" })
	require.Eventually(t, func() bool {
		select {
		case <-cleanupPatchStarted:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)

	restoring.Store(true)
	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "acceptance" })
	require.Eventually(t, func() bool {
		select {
		case <-restoreStarted:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond,
		"the restored allocation revision must be visible before cleanup completes")
	releaseCleanupPatch()

	// The cleanup decided its write before the restore changed the Node, so the
	// write's resourceVersion precondition rejects it.
	require.Never(t, func() bool {
		return nodes.patchCalls() != patchesBeforeMismatch || !nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 500*time.Millisecond, 10*time.Millisecond,
		"a cleanup decided before the restore must not strip the restored binding's projection")
}

//nolint:cyclop // The barriers place restoration after acknowledgement but before its follow-up reconcile.
func TestControllerRestoresBindingWhenAllocationChangesAfterCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 1, StatusDebounce: 0})
	require.NoError(t, err)

	originalGroup := controller.reconcileGroup
	mismatchStarted := atomic.Bool{}
	var mismatchGroups atomic.Int32
	followupStarted := make(chan struct{})
	releaseFollowup := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFollowup) }) }
	t.Cleanup(release)
	controller.reconcileGroup = func(ctx context.Context, key allocate.RackGroupKey) error {
		if mismatchStarted.Load() && mismatchGroups.Add(1) == 2 {
			close(followupStarted)
			select {
			case <-releaseFollowup:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		return originalGroup(ctx, key)
	}
	originalProjection := controller.reconcileProjection
	restoring := atomic.Bool{}
	restoreObserved := make(chan struct{})
	var restoreOnce sync.Once
	controller.reconcileProjection = func(ctx context.Context, key projectionKey) error {
		if restoring.Load() && key.mode == projectionApply {
			restoreOnce.Do(func() { close(restoreObserved) })
		}
		return originalProjection(ctx, key)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	node := acceptanceNode("node", "node-uid", 1)
	nodes.create(node)
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		return len(rack.Spec.Nodes) == 1 && rack.Spec.Nodes[0].NodeRef != nil &&
			rack.Spec.Nodes[0].NodeRef.UID == node.UID && nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before
	}, 5*time.Second, 20*time.Millisecond)
	patchesBeforeMismatch := nodes.patchCalls()

	mismatchStarted.Store(true)
	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "other" })
	require.Eventually(t, func() bool {
		select {
		case <-followupStarted:
			return !nodeHasProjection(nodes.snapshot(node.Name))
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond,
		"cleanup must be acknowledged before its follow-up group reconcile starts")
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before && controller.queues.projections.Len() == 0
	}, 5*time.Second, 20*time.Millisecond)

	restoring.Store(true)
	nodes.update(node.Name, func(current *corev1.Node) { current.Labels["pool"] = "acceptance" })
	require.Eventually(t, func() bool {
		select {
		case <-restoreObserved:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond,
		"the restored allocation input must be observed while the follow-up reconcile is blocked")
	require.False(t, nodeHasProjection(nodes.snapshot(node.Name)),
		"an ordinary apply demonstrates that the old acknowledgement still suppresses repair")
	release()

	require.Eventually(t, func() bool {
		return nodes.patchCalls() >= patchesBeforeMismatch+2 &&
			nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond,
		"a retained binding must revoke its obsolete cleanup acknowledgement and project again")
}

func TestControllerBoundsCleanupWhenForeignCoOwnerPreservesField(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 2, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	inventory := acceptanceInventory()
	node := acceptanceNode("node", "node-uid", 1)
	nodes.create(node)
	_, err = mokka.MokkaV1alpha1().SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	rackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack := getAcceptanceRack(ctx, t, mokka, rackName)
		return len(rack.Spec.Nodes) == 1 && rack.Spec.Nodes[0].NodeRef != nil &&
			rack.Spec.Nodes[0].NodeRef.UID == node.UID && nodeIsProjected(nodes.snapshot(node.Name), node.UID)
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		before := nodes.patchCalls()
		time.Sleep(50 * time.Millisecond)
		return nodes.patchCalls() == before
	}, 5*time.Second, 20*time.Millisecond)

	projected := nodes.snapshot(node.Name)
	nodes.coOwn(node.Name, nil, []string{sgpumetadata.AssignmentAnnotation})
	// Cleanup reads the Node from the informer cache. If it still holds the
	// Node from before coOwn, the co-owned version arrives after the cleanup
	// apply, matches neither observation recorded for it, and causes one more
	// apply. Start cleanup only once the cache holds the co-owned Node.
	coOwnedVersion := nodes.snapshot(node.Name).ResourceVersion
	require.Eventually(t, func() bool {
		cached, getErr := controller.snapshot.Node(ctx, node.Name)
		return getErr == nil && cached.ResourceVersion == coOwnedVersion
	}, 5*time.Second, 10*time.Millisecond, "the Node cache must observe the foreign co-owner")
	patchesBeforeCleanup := nodes.patchCalls()
	deleting, err := mokka.MokkaV1alpha1().SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	_, err = mokka.MokkaV1alpha1().SGPUInventories().Update(ctx, deleting, metav1.UpdateOptions{})
	require.NoError(t, err)
	controller.queues.inventories.Add(inventory.Name)

	require.Eventually(t, func() bool {
		current := nodes.snapshot(node.Name)
		return nodes.patchCalls() == patchesBeforeCleanup+1 &&
			current.Labels[sgpumetadata.AssignedLabel] == "" &&
			current.Labels[sgpumetadata.CliqueLabel] == "" &&
			current.Annotations[sgpumetadata.AssignmentAnnotation] ==
				projected.Annotations[sgpumetadata.AssignmentAnnotation]
	}, 10*time.Second, 20*time.Millisecond, "cleanup must relinquish sole-owned fields once")

	require.Never(t, func() bool {
		return nodes.patchCalls() != patchesBeforeCleanup+1
	}, 500*time.Millisecond, 10*time.Millisecond, "foreign-only retained metadata must not cause repeated cleanup applies")
	retained := getAcceptanceRack(ctx, t, mokka, rackName)
	require.NotNil(t, retained.Spec.Nodes[0].NodeRef)
	require.Equal(t, node.UID, retained.Spec.Nodes[0].NodeRef.UID)
	require.Contains(t, retained.Finalizers, sgpuinventory.RackFinalizer)
}

func TestControllerReplacementConvergesWhileRestartQueuesInitialize(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	const nodeCount = 50
	profile := acceptanceProfile(nodeCount)
	inventory := acceptanceInventory()
	inventory.Finalizers = []string{sgpuinventory.InventoryFinalizer}
	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: inventory.Name,
		InventoryUID:  inventory.UID,
		Group:         inventory.Spec.RackGroups[0],
		Profile:       profile,
	})
	require.NoError(t, err)

	controllerRef := true
	rack := &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{
			Name: rendered.Name, UID: "rack-uid", ResourceVersion: "1",
			Finalizers: []string{sgpuinventory.RackFinalizer},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPUInventory",
				Name: inventory.Name, UID: inventory.UID, Controller: &controllerRef,
			}},
		},
		Spec: rendered.Spec,
	}
	nodes := newAcceptanceNodeClient()
	var oldNode *corev1.Node
	for index := range nodeCount {
		node := acceptanceNode(
			fmt.Sprintf("node-%06d", index),
			types.UID(fmt.Sprintf("old-uid-%06d", index)),
			int64(index+1),
		)
		rack.Spec.Nodes[index].NodeRef = &mokkav1alpha1.SGPUNodeReference{Name: node.Name, UID: node.UID, AssignmentGeneration: 1}
		assignment, encodeErr := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[index], 1)
		require.NoError(t, encodeErr)
		node.Labels[sgpumetadata.AssignedLabel] = "true"
		node.Labels[sgpumetadata.CliqueLabel] = rack.Spec.Identity.FabricUUID + ".0"
		node.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}
		nodes.create(node)
		if index == 0 {
			oldNode = node
		}
	}
	setAcceptanceRackManagedFields(rack)
	mokka := mokkafake.NewSimpleClientset(profile, inventory, rack)
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, Options{Workers: 16, StatusDebounce: 0})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	})
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	replacement := acceptanceNode(oldNode.Name, "replacement-uid", 2)
	nodes.replace(oldNode.Name, replacement)
	require.Eventually(t, func() bool {
		stored, getErr := mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rack.Name, metav1.GetOptions{})
		if getErr != nil || stored.Spec.Nodes[0].NodeRef == nil || stored.Spec.Nodes[0].NodeRef.UID != replacement.UID {
			return false
		}
		return nodeIsProjected(nodes.snapshot(replacement.Name), replacement.UID)
	}, 10*time.Second, 20*time.Millisecond, "same-name replacement must converge while restart work is still queued")
}

func TestRestartCleanupGatesReleasedAndRetiredBindings(t *testing.T) {
	tests := []struct {
		name        string
		retireRack  bool
		liveNode    func(*corev1.Node) *corev1.Node
		cachedNodes func(*corev1.Node) []*corev1.Node
		wantPatch   bool
	}{
		{
			name: "live ineligible release",
			liveNode: func(old *corev1.Node) *corev1.Node {
				delete(old.Labels, allocate.EligibleNodeLabel)
				return old
			},
			wantPatch: true,
		},
		{
			name:       "live ineligible retirement",
			retireRack: true,
			liveNode: func(old *corev1.Node) *corev1.Node {
				delete(old.Labels, allocate.EligibleNodeLabel)
				return old
			},
			wantPatch: true,
		},
		{
			name:     "deleted Node",
			liveNode: func(*corev1.Node) *corev1.Node { return nil },
		},
		{
			name: "same-name replacement",
			liveNode: func(*corev1.Node) *corev1.Node {
				return acceptanceNode("node", "replacement-uid", 2)
			},
			cachedNodes: func(live *corev1.Node) []*corev1.Node { return []*corev1.Node{live} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			profile := acceptanceProfile(1)
			inventory := acceptanceInventory()
			inventory.Finalizers = []string{sgpuinventory.InventoryFinalizer}
			rendered, err := rackrender.RenderRack(rackrender.RackInput{
				InventoryName: inventory.Name,
				InventoryUID:  inventory.UID,
				Group:         inventory.Spec.RackGroups[0],
				Profile:       profile,
			})
			require.NoError(t, err)

			oldNode := acceptanceNode("node", "old-uid", 1)
			controller := true
			rack := &mokkav1alpha1.SGPURack{
				ObjectMeta: metav1.ObjectMeta{
					Name: rendered.Name, UID: "rack-uid", ResourceVersion: "1",
					Finalizers: []string{sgpuinventory.RackFinalizer},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPUInventory",
						Name: inventory.Name, UID: inventory.UID, Controller: &controller,
					}},
				},
				Spec: rendered.Spec,
			}
			rack.Spec.Nodes[0].NodeRef = &mokkav1alpha1.SGPUNodeReference{Name: oldNode.Name, UID: oldNode.UID, AssignmentGeneration: 1}
			setAcceptanceRackManagedFields(rack)
			assignment, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[0], 1)
			require.NoError(t, err)
			oldNode.Labels[sgpumetadata.AssignedLabel] = "true"
			oldNode.Labels[sgpumetadata.CliqueLabel] = rack.Spec.Identity.FabricUUID + ".0"
			oldNode.Annotations = map[string]string{sgpumetadata.AssignmentAnnotation: assignment}

			liveNode := tt.liveNode(oldNode.DeepCopy())
			liveNodes := newAcceptanceNodeClient()
			if liveNode != nil {
				liveNodes.create(liveNode)
			}
			var cachedNodes []*corev1.Node
			if tt.cachedNodes != nil {
				cachedNodes = tt.cachedNodes(liveNode)
			}
			if tt.retireRack {
				now := metav1.Now()
				rack.DeletionTimestamp = &now
			}

			mokka := mokkafake.NewSimpleClientset(profile, inventory, rack)
			inventoryIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			profileIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			rackIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, sgpuinventory.Indexers())
			nodeCatalog := nodecatalog.New()
			require.NoError(t, inventoryIndexer.Add(inventory.DeepCopy()))
			require.NoError(t, profileIndexer.Add(profile.DeepCopy()))
			require.NoError(t, rackIndexer.Add(rack.DeepCopy()))
			for _, node := range cachedNodes {
				nodeCatalog.Upsert(node.DeepCopy())
			}
			snapshot := newInformerCache(
				mokkalisters.NewSGPUInventoryLister(inventoryIndexer),
				mokkalisters.NewSGPURackProfileLister(profileIndexer),
				rackIndexer,
				nodeCatalog,
				liveNodes,
				DefaultOptions(),
			)
			projection := sgpuprojection.NewController(snapshot, liveNodes)
			reconciler := sgpuinventory.NewReconciler(
				snapshot,
				mokka.MokkaV1alpha1().SGPUInventories(),
				mokka.MokkaV1alpha1().SGPURacks(),
				projection,
			)

			result, err := reconciler.Reconcile(ctx, inventory.Name)
			require.NoError(t, err)
			require.Len(t, result.CleanupNeeded, 1)
			stored, err := mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rack.Name, metav1.GetOptions{})
			require.NoError(t, err, "rack mutation must wait for exact projection cleanup")
			require.Equal(t, oldNode.UID, stored.Spec.Nodes[0].NodeRef.UID)

			_, err = projection.Cleanup(ctx, result.CleanupNeeded[0])
			require.NoError(t, err)
			require.True(t, projection.Ready(result.CleanupNeeded[0]))
			if tt.wantPatch {
				require.False(t, nodeHasProjection(liveNodes.snapshot(oldNode.Name)))
			}

			_, err = reconciler.Reconcile(ctx, inventory.Name)
			require.NoError(t, err)
			require.True(t, projection.Ready(result.CleanupNeeded[0]), "the acknowledgement must cover stale cache reconciles")
			stored, err = mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rack.Name, metav1.GetOptions{})
			if tt.retireRack {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Nil(t, stored.Spec.Nodes[0].NodeRef)

			if len(cachedNodes) == 0 {
				return
			}
			require.NoError(t, rackIndexer.Update(stored.DeepCopy()))
			_, err = reconciler.Reconcile(ctx, inventory.Name)
			require.NoError(t, err)
			stored, err = mokka.MokkaV1alpha1().SGPURacks().Get(ctx, rack.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, types.UID("replacement-uid"), stored.Spec.Nodes[0].NodeRef.UID)
		})
	}
}

func installAcceptanceAPIReactors(t *testing.T, client *mokkafake.Clientset) {
	t.Helper()
	var nextRackUID atomic.Int64
	installAcceptanceRackCreateReactor(t, client, &nextRackUID)
	installAcceptanceRackUpdateReactors(t, client)
	client.PrependReactor("update", "sgpuinventories", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		candidate := action.(k8stesting.UpdateAction).GetObject().(*mokkav1alpha1.SGPUInventory)
		resource := mokkav1alpha1.SchemeGroupVersion.WithResource("sgpuinventories")
		stored, err := client.Tracker().Get(resource, "", candidate.Name)
		if err != nil {
			return true, nil, err
		}
		updated := stored.(*mokkav1alpha1.SGPUInventory).DeepCopy()
		updated.Status = candidate.Status
		err = client.Tracker().Update(resource, updated, "")
		return true, updated, err
	})
	client.PrependReactor("update", "sgpuruntimepolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		candidate := action.(k8stesting.UpdateAction).GetObject().(*mokkav1alpha1.SGPURuntimePolicy)
		resource := mokkav1alpha1.SchemeGroupVersion.WithResource("sgpuruntimepolicies")
		stored, err := client.Tracker().Get(resource, "", candidate.Name)
		if err != nil {
			return true, nil, err
		}
		updated := stored.(*mokkav1alpha1.SGPURuntimePolicy).DeepCopy()
		updated.Status = candidate.Status
		err = client.Tracker().Update(resource, updated, "")
		return true, updated, err
	})
}

// installAcceptanceRackUpdateReactors makes rack updates behave like the API
// server's: an update of an older resourceVersion conflicts, and a spec change
// advances the generation.
func installAcceptanceRackUpdateReactors(t *testing.T, client *mokkafake.Clientset) {
	t.Helper()
	resource := mokkav1alpha1.SchemeGroupVersion.WithResource("sgpuracks")
	conflict := func(name string) error {
		return apierrors.NewConflict(mokkav1alpha1.Resource("sgpuracks"), name, errors.New("rack resource version changed"))
	}
	client.PrependReactor("update", "sgpuracks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "" {
			return false, nil, nil
		}
		update := action.(k8stesting.UpdateActionImpl)
		require.Equal(t, sgpuinventory.RackFieldManager, update.GetUpdateOptions().FieldManager)
		desired := update.GetObject().(*mokkav1alpha1.SGPURack).DeepCopy()
		stored, err := client.Tracker().Get(resource, "", desired.Name)
		if err != nil {
			return true, nil, err
		}
		current := stored.(*mokkav1alpha1.SGPURack)
		if desired.ResourceVersion != current.ResourceVersion {
			return true, nil, conflict(desired.Name)
		}
		desired.Status = current.Status
		desired.Generation = current.Generation
		if !equality.Semantic.DeepEqual(desired.Spec, current.Spec) {
			desired.Generation++
		}
		desired.ResourceVersion += "a"
		setAcceptanceRackManagedFields(desired)
		err = client.Tracker().Update(resource, desired, "")
		return true, desired, err
	})
	client.PrependReactor("update", "sgpuracks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		candidate := action.(k8stesting.UpdateAction).GetObject().(*mokkav1alpha1.SGPURack)
		stored, err := client.Tracker().Get(resource, "", candidate.Name)
		if err != nil {
			return true, nil, err
		}
		updated := stored.(*mokkav1alpha1.SGPURack).DeepCopy()
		if candidate.ResourceVersion != updated.ResourceVersion {
			return true, nil, conflict(candidate.Name)
		}
		updated.Status = candidate.Status
		updated.ResourceVersion += "a"
		err = client.Tracker().Update(resource, updated, "")
		return true, updated, err
	})
}

func installAcceptanceRackCreateReactor(
	t *testing.T,
	client *mokkafake.Clientset,
	nextRackUID *atomic.Int64,
) {
	t.Helper()
	client.PrependReactor("create", "sgpuracks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		if create.GetCreateOptions().FieldManager != sgpuinventory.RackFieldManager {
			return false, nil, nil
		}
		desired := create.GetObject().(*mokkav1alpha1.SGPURack).DeepCopy()
		resource := mokkav1alpha1.SchemeGroupVersion.WithResource("sgpuracks")
		if _, err := client.Tracker().Get(resource, "", desired.Name); err == nil {
			return true, nil, apierrors.NewAlreadyExists(mokkav1alpha1.Resource("sgpuracks"), desired.Name)
		} else if !apierrors.IsNotFound(err) {
			return true, nil, err
		}
		desired.UID = types.UID(fmt.Sprintf("uid-%s-%d", desired.Name, nextRackUID.Add(1)))
		desired.Generation = 1
		desired.ResourceVersion = "1"
		setAcceptanceRackManagedFields(desired)
		err := client.Tracker().Create(resource, desired, "")
		return true, desired, err
	})
}

func setAcceptanceRackManagedFields(rack *mokkav1alpha1.SGPURack) {
	rack.ManagedFields = []metav1.ManagedFieldsEntry{{
		Manager: sgpuinventory.RackFieldManager, Operation: metav1.ManagedFieldsOperationUpdate,
		APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(`{"f:spec":{}}`),
	}}
}

func TestMixedRackGroupNodeTypes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	opts := DefaultOptions()
	opts.KWOKShardName = "test-shard-0"
	controller, err := newForNodes(nodes, mokka, opts)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	inventory := acceptanceInventory()
	virtual := inventory.Spec.RackGroups[0]
	virtual.ID = "virtual"
	virtual.Node.Type = mokkav1alpha1.NodeTypeKWOK
	inventory.Spec.RackGroups = append(inventory.Spec.RackGroups, virtual)
	api := mokka.MokkaV1alpha1()
	_, err = api.SGPURackProfiles().Create(ctx, acceptanceProfile(1), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = api.SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	annotated := acceptanceNode("virtual-a", "virtual-a", 1)
	annotated.Annotations = map[string]string{allocate.KWOKNodeAnnotation: "fake"}
	nodes.create(annotated)
	rackName := rackrender.RackName(inventory.Name, inventory.UID, virtual.ID, 0)
	require.Eventually(t, func() bool {
		rack, err := api.SGPURacks().Get(ctx, rackName, metav1.GetOptions{})
		return err == nil && rack.Labels[sgpuinventory.KWOKShardLabel] == opts.KWOKShardName &&
			rack.Spec.Nodes[0].BoundTo(annotated.Name, annotated.UID)
	}, 5*time.Second, 10*time.Millisecond)

	labeled := acceptanceNode("virtual-b", "virtual-b", 2)
	labeled.Labels[allocate.NodeTypeLabel] = "KWOK"
	nodes.create(labeled)
	cpu := acceptanceNode("cpu", "cpu", 3)
	nodes.create(cpu)
	cpuRackName := rackrender.RackName(inventory.Name, inventory.UID, "compute", 0)
	require.Eventually(t, func() bool {
		rack, err := api.SGPURacks().Get(ctx, cpuRackName, metav1.GetOptions{})
		if err != nil || !rack.Spec.Nodes[0].BoundTo(cpu.Name, cpu.UID) || rack.Labels[sgpuinventory.KWOKShardLabel] != "" {
			return false
		}
		current, err := api.SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		for _, group := range current.Status.RackGroups {
			if group.ID == virtual.ID {
				return group.Usage == (mokkav1alpha1.InventoryUsage{RequestedNodes: 2, AllocatedNodes: 1, PendingNodes: 1})
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}

// The KWOK provisioner's Nodes go to the rack group that they were created for,
// although no rack group here has a placement to tell them apart.
func TestRackGroupsBindTheNodesProvisionedForThem(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	nodes := newAcceptanceNodeClient()
	mokka := mokkafake.NewSimpleClientset()
	installAcceptanceAPIReactors(t, mokka)
	controller, err := newForNodes(nodes, mokka, DefaultOptions())
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- runControllerForTest(ctx, controller) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.Eventually(t, controller.LeaderReady, 5*time.Second, 10*time.Millisecond)

	profile := acceptanceProfile(1)
	profile.Spec.Node.Host = &mokkav1alpha1.SGPUHost{
		CPU:    &mokkav1alpha1.HostCPU{Architecture: "arm64", Cores: 144},
		Memory: &mokkav1alpha1.HostMemory{Capacity: resource.MustParse("960Gi")},
	}
	inventory := acceptanceInventory()
	external := inventory.Spec.RackGroups[0]
	external.ID, external.Placement = "external", nil
	external.Node = mokkav1alpha1.RackGroupNode{Type: mokkav1alpha1.NodeTypeKWOK, Source: mokkav1alpha1.NodeSourceExternal}
	first, second := external, external
	first.ID, first.Node.Source = "first", mokkav1alpha1.NodeSourceMokka
	second.ID, second.Node.Source = "second", mokkav1alpha1.NodeSourceMokka
	inventory.Spec.RackGroups = []mokkav1alpha1.RackGroup{external, first, second}
	api := mokka.MokkaV1alpha1()
	_, err = api.SGPURackProfiles().Create(ctx, profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = api.SGPUInventories().Create(ctx, inventory, metav1.CreateOptions{})
	require.NoError(t, err)

	bound := map[string]string{external.ID: "kwokctl"}
	kwokctl := acceptanceNode("kwokctl", "kwokctl", 1)
	kwokctl.Labels[allocate.NodeTypeLabel] = string(mokkav1alpha1.NodeTypeKWOK)
	nodes.create(kwokctl)
	for _, group := range []mokkav1alpha1.RackGroup{second, first} {
		node, err := provisioner.NewNode(inventory, &group, profile, "x7k2p")
		require.NoError(t, err)
		node.UID, node.ResourceVersion = types.UID(node.Name), "1"
		nodes.create(node)
		bound[group.ID] = node.Name
	}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for group, name := range bound {
			rack := getAcceptanceRack(ctx, t, mokka, rackrender.RackName(inventory.Name, inventory.UID, group, 0))
			slot := rack.Spec.NodeByIndex(0)
			if assert.NotNil(c, slot, group) {
				assert.True(c, slot.BoundTo(name, types.UID(name)), "rack group %s has %v", group, slot.NodeRef)
			}
			assert.True(c, nodeIsProjected(nodes.snapshot(name), types.UID(name)), "Node %s has no assignment", name)
		}

		current, err := api.SGPUInventories().Get(ctx, inventory.Name, metav1.GetOptions{})
		assert.NoError(c, err)
		assert.Len(c, current.Status.RackGroups, len(bound))
		for _, group := range current.Status.RackGroups {
			assert.Equal(c, mokkav1alpha1.InventoryUsage{RequestedNodes: 1, AllocatedNodes: 1}, group.Usage, group.ID)
		}
	}, 5*time.Second, 10*time.Millisecond)
}

func acceptanceProfile(nodesPerRack int32) *mokkav1alpha1.SGPURackProfile {
	return &mokkav1alpha1.SGPURackProfile{
		TypeMeta: metav1.TypeMeta{APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPURackProfile"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "acceptance-profile", UID: "acceptance-profile-uid", Generation: 1, ResourceVersion: "1",
		},
		Spec: mokkav1alpha1.SGPURackProfileSpec{
			Rack: mokkav1alpha1.SGPURackShape{NodesPerRack: nodesPerRack},
			Node: mokkav1alpha1.SGPUNode{
				GPUs: mokkav1alpha1.SGPUGPUs{Count: 1},
				Topology: &mokkav1alpha1.SGPUTopology{
					GPUSlots: []mokkav1alpha1.GPUSlot{{Index: 0, PCIAddress: "0000:01:00.0", RootComplex: "pci0000:00"}},
					GPUFabric: &mokkav1alpha1.GPUFabric{
						Type: "NVLink", Generation: 5, LinksPerGPU: 18, BandwidthPerLinkMBps: 50000,
						Domain: &mokkav1alpha1.FabricDomain{Scope: "Rack", GPUCount: nodesPerRack},
					},
				},
			},
			Software: &mokkav1alpha1.SGPUSoftware{DriverVersion: "580.1", NVMLVersion: "13", CUDAVersion: "13.1"},
		},
	}
}

func acceptanceInventory() *mokkav1alpha1.SGPUInventory {
	return &mokkav1alpha1.SGPUInventory{
		TypeMeta: metav1.TypeMeta{APIVersion: mokkav1alpha1.SchemeGroupVersion.String(), Kind: "SGPUInventory"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "acceptance", UID: "acceptance-inventory-uid", Generation: 1, ResourceVersion: "1",
		},
		Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{{
			ID: "compute", Count: 1,
			ProfileRef: mokkav1alpha1.ProfileReference{Name: "acceptance-profile"},
			Placement: &mokkav1alpha1.RackPlacement{NodeSelector: &mokkav1alpha1.RackNodeSelector{
				MatchLabels: map[string]string{"pool": "acceptance"},
			}},
		}}},
	}
}

func acceptanceNode(name string, uid types.UID, created int64) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: name, UID: uid, ResourceVersion: "1",
		CreationTimestamp: metav1.NewTime(time.Unix(created, 0)),
		Labels:            map[string]string{allocate.EligibleNodeLabel: "true", "pool": "acceptance"},
	}}
}

func getAcceptanceRack(ctx context.Context, t *testing.T, client *mokkafake.Clientset, name string) *mokkav1alpha1.SGPURack {
	t.Helper()
	rack, err := client.MokkaV1alpha1().SGPURacks().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &mokkav1alpha1.SGPURack{}
	}
	require.NoError(t, err)
	return rack
}

// nodeHasProjection reports whether the Node carries assignment metadata other
// than the tombstone a released Node keeps.
func nodeHasProjection(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	if node.Labels[sgpumetadata.AssignedLabel] != "" || node.Labels[sgpumetadata.CliqueLabel] != "" {
		return true
	}
	encoded := node.Annotations[sgpumetadata.AssignmentAnnotation]
	if encoded == "" {
		return false
	}
	assignment, err := sgpuassignment.DecodeAssignment(encoded)
	return err != nil || !assignment.Tombstone()
}

func nodeIsProjected(node *corev1.Node, uid types.UID) bool {
	if node == nil || node.Labels[sgpumetadata.AssignedLabel] != "true" ||
		node.Annotations[sgpumetadata.AssignmentAnnotation] == "" {
		return false
	}
	assignment, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
	return err == nil && assignment.Assigned && assignment.NodeUID == uid
}

type acceptanceNodeClient struct {
	corev1client.NodeInterface
	mu                 sync.Mutex
	nodes              map[string]*corev1.Node
	ownedLabels        map[string]map[string]struct{}
	ownedAnnotations   map[string]map[string]struct{}
	foreignLabels      map[string]map[string]struct{}
	foreignAnnotations map[string]map[string]struct{}
	// watches are the Node watches the controllers opened.
	watches          []*acceptanceNodeWatch
	nextRV           int64
	patches          int
	gets             int
	rejectedPatches  int
	nextPatchBarrier *acceptancePatchBarrier
	// patchFault fails each patch it returns an error for before the patch
	// reaches the stored Node.
	patchFault func(name string, payload []byte) error
	// lagging holds the watch events of the controller's patches back from the
	// Node cache; lagged keeps them in order.
	lagging bool
	lagged  []acceptanceNodeChange
	// assignments holds each assignment annotation value a patch left on a Node.
	assignments map[string][]string
}

// acceptanceNodeWatch is a Node watch that sees only the Nodes its label
// selector matches.
type acceptanceNodeWatch struct {
	selector labels.Selector
	events   *watch.RaceFreeFakeWatcher
}

// acceptanceNodeChange is one stored Node change: old is nil for a created
// Node, and updated is nil for a deleted one.
type acceptanceNodeChange struct {
	old, updated *corev1.Node
}

type acceptancePatchBarrier struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newAcceptanceNodeClient() *acceptanceNodeClient {
	return &acceptanceNodeClient{
		nodes:              make(map[string]*corev1.Node),
		ownedLabels:        make(map[string]map[string]struct{}),
		ownedAnnotations:   make(map[string]map[string]struct{}),
		foreignLabels:      make(map[string]map[string]struct{}),
		foreignAnnotations: make(map[string]map[string]struct{}),
		nextRV:             1,
		assignments:        make(map[string][]string),
	}
}

func (c *acceptanceNodeClient) List(_ context.Context, options metav1.ListOptions) (*corev1.NodeList, error) {
	selector, err := labels.Parse(options.LabelSelector)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	list := &corev1.NodeList{}
	for _, node := range c.nodes {
		if selector.Matches(labels.Set(node.Labels)) {
			list.Items = append(list.Items, *node.DeepCopy())
		}
	}
	return list, nil
}

// Watch opens a stream of its own for each call, as the API server does, so
// controllers that overlap during a leader change each see every event. Events
// are sent while the client is locked, so each stream receives the writes in
// the order they happened. The initial events are sent before Watch returns,
// into a fake watcher that holds 100 events and panics when one does not fit,
// so a stream starts with at most 99 matching Nodes and the bookmark.
func (c *acceptanceNodeClient) Watch(_ context.Context, options metav1.ListOptions) (watch.Interface, error) {
	selector, err := labels.Parse(options.LabelSelector)
	if err != nil {
		return nil, err
	}
	opened := &acceptanceNodeWatch{selector: selector, events: watch.NewRaceFreeFake()}

	c.mu.Lock()
	defer c.mu.Unlock()
	// An informer that stops, such as one of a controller a new one replaces,
	// stops its watch.
	c.watches = slices.DeleteFunc(c.watches, func(open *acceptanceNodeWatch) bool { return open.events.IsStopped() })
	c.watches = append(c.watches, opened)
	if options.SendInitialEvents != nil && *options.SendInitialEvents {
		for _, node := range c.nodes {
			if selector.Matches(labels.Set(node.Labels)) {
				opened.events.Add(node.DeepCopy())
			}
		}
		opened.events.Action(watch.Bookmark, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			ResourceVersion: "1", Annotations: map[string]string{metav1.InitialEventsAnnotationKey: "true"},
		}})
	}
	return opened.events, nil
}

// notify sends each open watch the event a Node change makes under its
// selector, as the API server does: a Node that starts to match is added, and
// one that stops matching is deleted with its last matching state. The caller
// holds c.mu, so every watch sees the changes in the order they were stored.
func (c *acceptanceNodeClient) notify(change acceptanceNodeChange) {
	for _, open := range c.watches {
		before := change.old != nil && open.selector.Matches(labels.Set(change.old.Labels))
		after := change.updated != nil && open.selector.Matches(labels.Set(change.updated.Labels))
		switch {
		case before && after:
			open.events.Modify(change.updated.DeepCopy())
		case after:
			open.events.Add(change.updated.DeepCopy())
		case before:
			gone := change.old.DeepCopy()
			if change.updated != nil {
				gone.ResourceVersion = change.updated.ResourceVersion
			}
			open.events.Delete(gone)
		}
	}
}

func (c *acceptanceNodeClient) Get(_ context.Context, name string, _ metav1.GetOptions) (*corev1.Node, error) {
	c.mu.Lock()
	c.gets++
	c.mu.Unlock()
	node := c.snapshot(name)
	if node == nil {
		return nil, apierrors.NewNotFound(corev1.Resource("nodes"), name)
	}
	return node, nil
}

func (c *acceptanceNodeClient) Patch(
	_ context.Context,
	name string,
	patchType types.PatchType,
	data []byte,
	_ metav1.PatchOptions,
	_ ...string,
) (*corev1.Node, error) {
	if patchType != types.ApplyPatchType {
		return nil, fmt.Errorf("unexpected patch type %q", patchType)
	}
	var payload struct {
		Metadata struct {
			UID             types.UID          `json:"uid"`
			ResourceVersion string             `json:"resourceVersion"`
			Labels          map[string]*string `json:"labels"`
			Annotations     map[string]*string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	if err := c.admitPatch(name, data); err != nil {
		return nil, err
	}
	c.mu.Lock()
	node := c.nodes[name]
	if node == nil {
		c.rejectedPatches++
		c.mu.Unlock()
		// An apply to a missing object takes the create path, where the API
		// server refuses one that names a UID with 409, not 404
		// (apiserver handlers/patch.go).
		return nil, apierrors.NewConflict(corev1.Resource("nodes"), name, fmt.Errorf(
			"uid mismatch: the provided object specified uid %s, and no existing object was found", payload.Metadata.UID,
		))
	}
	if err := patchPreconditions(node, payload.Metadata.UID, payload.Metadata.ResourceVersion); err != nil {
		c.rejectedPatches++
		c.mu.Unlock()
		return nil, err
	}
	updated := node.DeepCopy()
	updated.Labels, c.ownedLabels[name] = applyStringMap(
		updated.Labels, payload.Metadata.Labels, c.ownedLabels[name], c.foreignLabels[name],
	)
	updated.Annotations, c.ownedAnnotations[name] = applyStringMap(
		updated.Annotations, payload.Metadata.Annotations, c.ownedAnnotations[name], c.foreignAnnotations[name],
	)
	setAcceptanceManagedFields(updated, c.ownedLabels[name], c.ownedAnnotations[name])
	c.nextRV++
	c.patches++
	updated.ResourceVersion = strconv.FormatInt(c.nextRV, 10)
	c.nodes[name] = updated
	if history := c.assignments[name]; len(history) == 0 ||
		history[len(history)-1] != updated.Annotations[sgpumetadata.AssignmentAnnotation] {
		c.assignments[name] = append(history, updated.Annotations[sgpumetadata.AssignmentAnnotation])
	}
	change := acceptanceNodeChange{old: node, updated: updated.DeepCopy()}
	if c.lagging {
		c.lagged = append(c.lagged, change)
	} else {
		c.notify(change)
	}
	c.mu.Unlock()
	return updated.DeepCopy(), nil
}

// patchPreconditions fails an apply the way the API server does: one for
// another Node UID, or one that names a resourceVersion other than the stored
// one.
func patchPreconditions(node *corev1.Node, uid types.UID, resourceVersion string) error {
	if uid != node.UID {
		return apierrors.NewConflict(corev1.Resource("nodes"), node.Name, fmt.Errorf(
			"Node UID changed from %q to %q", uid, node.UID,
		))
	}
	if resourceVersion != "" && resourceVersion != node.ResourceVersion {
		return apierrors.NewConflict(corev1.Resource("nodes"), node.Name, fmt.Errorf(
			"Node resourceVersion changed from %q to %q", resourceVersion, node.ResourceVersion,
		))
	}
	return nil
}

func (c *acceptanceNodeClient) create(node *corev1.Node) {
	c.mu.Lock()
	c.nodes[node.Name] = node.DeepCopy()
	delete(c.ownedLabels, node.Name)
	delete(c.ownedAnnotations, node.Name)
	delete(c.foreignLabels, node.Name)
	delete(c.foreignAnnotations, node.Name)
	if node.Labels[sgpumetadata.AssignedLabel] == "true" {
		c.ownedLabels[node.Name] = map[string]struct{}{sgpumetadata.AssignedLabel: {}}
		if node.Labels[sgpumetadata.CliqueLabel] != "" {
			c.ownedLabels[node.Name][sgpumetadata.CliqueLabel] = struct{}{}
		}
	}
	if node.Annotations[sgpumetadata.AssignmentAnnotation] != "" {
		c.ownedAnnotations[node.Name] = map[string]struct{}{sgpumetadata.AssignmentAnnotation: {}}
	}
	setAcceptanceManagedFields(c.nodes[node.Name], c.ownedLabels[node.Name], c.ownedAnnotations[node.Name])
	c.notify(acceptanceNodeChange{updated: c.nodes[node.Name]})
	c.mu.Unlock()
}

func (c *acceptanceNodeClient) replace(name string, replacement *corev1.Node) {
	c.mu.Lock()
	old := c.nodes[name]
	delete(c.nodes, name)
	if old != nil {
		c.notify(acceptanceNodeChange{old: old})
	}
	c.mu.Unlock()
	c.create(replacement)
}

func (c *acceptanceNodeClient) update(name string, mutate func(*corev1.Node)) {
	c.mu.Lock()
	node := c.nodes[name]
	if node == nil {
		c.mu.Unlock()
		return
	}
	updated := node.DeepCopy()
	mutate(updated)
	c.nextRV++
	updated.ResourceVersion = strconv.FormatInt(c.nextRV, 10)
	c.nodes[name] = updated
	c.notify(acceptanceNodeChange{old: node, updated: updated})
	c.mu.Unlock()
}

func (c *acceptanceNodeClient) delete(name string) {
	c.mu.Lock()
	old := c.nodes[name]
	delete(c.nodes, name)
	delete(c.ownedLabels, name)
	delete(c.ownedAnnotations, name)
	delete(c.foreignLabels, name)
	delete(c.foreignAnnotations, name)
	if old != nil {
		c.notify(acceptanceNodeChange{old: old})
	}
	c.mu.Unlock()
}

func (c *acceptanceNodeClient) snapshot(name string) *corev1.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nodes[name] == nil {
		return nil
	}
	return c.nodes[name].DeepCopy()
}

func (c *acceptanceNodeClient) patchCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.patches
}

func (c *acceptanceNodeClient) getCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets
}

func (c *acceptanceNodeClient) rejectedPatchCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rejectedPatches
}

// lagPatches holds the watch events of the controller's Node patches back, so
// the Node cache lags the controller's own writes until the returned function
// delivers them in order. The test's own Node changes still reach the cache at
// once, so a test makes none while the events are held.
func (c *acceptanceNodeClient) lagPatches() func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lagging = true
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, change := range c.lagged {
			c.notify(change)
		}
		c.lagged, c.lagging = nil, false
	}
}

// assignmentHistory returns each distinct assignment annotation value the
// controller's patches left on the Node, in order.
func (c *acceptanceNodeClient) assignmentHistory(name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.assignments[name])
}

func (c *acceptanceNodeClient) blockNextPatch() (<-chan struct{}, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	barrier := &acceptancePatchBarrier{started: make(chan struct{}), release: make(chan struct{})}
	c.nextPatchBarrier = barrier
	return barrier.started, func() { barrier.once.Do(func() { close(barrier.release) }) }
}

// failPatches fails each patch the fault returns an error for, as the writes of
// a leader that is stopping fail. A nil fault ends it.
func (c *acceptanceNodeClient) failPatches(fault func(name string, payload []byte) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.patchFault = fault
}

// admitPatch fails the patch when the test's fault does, and otherwise holds
// it at the barrier a test set for the next patch. A failed patch leaves the
// barrier for the next one.
func (c *acceptanceNodeClient) admitPatch(name string, payload []byte) error {
	c.mu.Lock()
	fault := c.patchFault
	c.mu.Unlock()
	if fault != nil {
		if err := fault(name, payload); err != nil {
			return err
		}
	}

	c.mu.Lock()
	barrier := c.nextPatchBarrier
	c.nextPatchBarrier = nil
	c.mu.Unlock()
	if barrier != nil {
		close(barrier.started)
		<-barrier.release
	}
	return nil
}

func (c *acceptanceNodeClient) coOwn(name string, labelKeys, annotationKeys []string) {
	c.mu.Lock()
	node := c.nodes[name]
	if node == nil {
		c.mu.Unlock()
		return
	}
	updated := node.DeepCopy()
	c.foreignLabels[name] = keySet(labelKeys)
	c.foreignAnnotations[name] = keySet(annotationKeys)
	setNodeManagedFields(updated, "foreign-controller", labelKeys, annotationKeys)
	c.nextRV++
	updated.ResourceVersion = strconv.FormatInt(c.nextRV, 10)
	c.nodes[name] = updated
	c.notify(acceptanceNodeChange{old: node, updated: updated})
	c.mu.Unlock()
}

// disown ends the other managers' ownership of the Node's metadata the way
// their next apply without those keys does: a key Mokka does not own goes
// with it.
func (c *acceptanceNodeClient) disown(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	node := c.nodes[name]
	if node == nil {
		return
	}

	updated := node.DeepCopy()
	for key := range c.foreignLabels[name] {
		if _, owned := c.ownedLabels[name][key]; !owned {
			delete(updated.Labels, key)
		}
	}
	for key := range c.foreignAnnotations[name] {
		if _, owned := c.ownedAnnotations[name][key]; !owned {
			delete(updated.Annotations, key)
		}
	}
	delete(c.foreignLabels, name)
	delete(c.foreignAnnotations, name)
	updated.ManagedFields = slices.DeleteFunc(updated.ManagedFields, func(entry metav1.ManagedFieldsEntry) bool {
		return entry.Manager != sgpuprojection.FieldManager
	})

	c.nextRV++
	updated.ResourceVersion = strconv.FormatInt(c.nextRV, 10)
	c.nodes[name] = updated
	c.notify(acceptanceNodeChange{old: node, updated: updated})
}

func findCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func applyStringMap(
	current map[string]string,
	desired map[string]*string,
	owned map[string]struct{},
	foreign map[string]struct{},
) (map[string]string, map[string]struct{}) {
	if current == nil {
		current = make(map[string]string)
	}
	for key := range owned {
		if _, retained := desired[key]; !retained {
			if _, shared := foreign[key]; !shared {
				delete(current, key)
			}
		}
	}
	nextOwned := make(map[string]struct{}, len(desired))
	for key, value := range desired {
		nextOwned[key] = struct{}{}
		if value == nil {
			current[key] = ""
			continue
		}
		current[key] = *value
	}
	return current, nextOwned
}

func keySet(keys []string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

func setAcceptanceManagedFields(node *corev1.Node, ownedLabels, ownedAnnotations map[string]struct{}) {
	managedFields := node.ManagedFields[:0]
	for _, entry := range node.ManagedFields {
		if entry.Manager != sgpuprojection.FieldManager {
			managedFields = append(managedFields, entry)
		}
	}
	node.ManagedFields = managedFields
	labels := make([]string, 0, len(ownedLabels))
	for key := range ownedLabels {
		labels = append(labels, key)
	}
	annotations := make([]string, 0, len(ownedAnnotations))
	for key := range ownedAnnotations {
		annotations = append(annotations, key)
	}
	if len(labels)+len(annotations) > 0 {
		setNodeManagedFields(node, sgpuprojection.FieldManager, labels, annotations)
	}
}

var _ corev1client.NodeInterface = (*acceptanceNodeClient)(nil)
