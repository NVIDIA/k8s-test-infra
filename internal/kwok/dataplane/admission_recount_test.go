// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

func TestAdmissionRecountsLiveGPUHolders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		deleted bool
	}{
		{name: "holder still running"},
		{name: "holder deleted before the watch catches up", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			holder := boundTestPod("holder", "worker")
			holder.Status.Phase = corev1.PodRunning
			waiting := pendingTestPod("waiting")
			saved := []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(holder, "gpu-a")}}}
			f := newAllocationFixture(t, saved, map[string][]string{"worker": {"gpu-a"}}, holder, waiting)
			pods := f.kube.CoreV1().Pods(waiting.Namespace)
			for _, pod := range []*corev1.Pod{holder, waiting} {
				_, err := pods.Create(t.Context(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			if tc.deleted {
				require.NoError(t, pods.Delete(t.Context(), holder.Name, metav1.DeleteOptions{}))
			}
			reconcile := func() *corev1.Pod {
				t.Helper()
				require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
				got, err := pods.Get(t.Context(), waiting.Name, metav1.GetOptions{})
				require.NoError(t, err)
				return got
			}

			got := reconcile()
			require.Equal(t, saved, f.record(t))
			require.NotContains(t, got.Annotations, gpuAllocationAnnotation)
			if !tc.deleted {
				require.Equal(t, corev1.PodFailed, got.Status.Phase)
				require.Equal(t, "UnexpectedAdmissionError", got.Status.Reason)
				return
			}

			require.Equal(t, corev1.PodPending, got.Status.Phase)
			require.NoError(t, f.allocator.views.pods.Delete(holder))
			require.JSONEq(t, `{"main":["gpu-a"]}`, reconcile().Annotations[gpuAllocationAnnotation])
			require.Equal(t, []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(waiting, "gpu-a")}}}, f.record(t))
		})
	}
}
