// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

func TestObservedPodDeletionSurvivesAllocationConflict(t *testing.T) {
	t.Parallel()
	old := boundTestPod("train", "worker")
	saved := []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(old, "A")}}}
	f := newAllocationFixture(t, saved, map[string][]string{"worker": {"A"}}, old)
	pods := f.allocator.views.pods
	require.NoError(t, pods.Delete(old))
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	require.NoError(t, pods.Add(replacement))

	// A failed write leaves the deleted UID in the rack record for the retry.
	conflict := true
	f.mokka.PrependReactor("update", "sgpurackallocations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if !conflict {
			return false, nil, nil
		}
		return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), f.rack.Name, errors.New("concurrent update"))
	})
	require.Error(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Equal(t, saved, f.record(t))
	conflict = false
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Equal(t, []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{{
		Pod: "team/train", UID: "replacement", Containers: []api.ContainerAllocation{{Name: "main", GPUs: []string{"A"}}},
	}}}}, f.record(t))
	_, deleted := pods.allocationSnapshot("worker")
	require.Empty(t, deleted)
	for _, action := range f.kube.Actions() {
		require.False(t, action.Matches("get", "pods") || action.Matches("list", "pods"), "unexpected Pod read: %v", action)
	}
}

func TestObservedPodDeletionDoesNotReleaseUnseenReplacement(t *testing.T) {
	t.Parallel()
	old := boundTestPod("train", "worker")
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	// Another replica recorded the replacement before this watch saw it.
	saved := []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(replacement, "A")}}}
	f := newAllocationFixture(t, saved, map[string][]string{"worker": {"A"}}, old)
	require.NoError(t, f.kube.Tracker().Add(replacement))
	require.NoError(t, f.allocator.views.pods.Delete(old))
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Equal(t, saved, f.record(t))
	actions := f.kube.Actions()
	require.NotEmpty(t, actions)
	require.True(t, actions[0].Matches("get", "pods"))
}
