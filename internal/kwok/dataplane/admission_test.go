// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

func TestPublishAdmissionAfterDurableWrite(t *testing.T) {
	t.Parallel()
	p := boundTestPod("train", "worker")
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, p)
	_, err := f.kube.CoreV1().Pods(p.Namespace).Create(t.Context(), p, metav1.CreateOptions{})
	require.NoError(t, err)
	offline := true
	f.mokka.PrependReactor("update", "sgpurackallocations", func(clienttesting.Action) (bool, runtime.Object, error) {
		if offline {
			return true, nil, errors.New("write conflict")
		}
		return false, nil, nil
	})
	get := func() *corev1.Pod {
		t.Helper()
		pod, err := f.kube.CoreV1().Pods(p.Namespace).Get(t.Context(), p.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return pod
	}
	require.Error(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Empty(t, get().Annotations)
	offline = false
	broken := true
	f.kube.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if broken {
			return true, nil, errors.New("Pod update unavailable")
		}
		return false, nil, nil
	})
	require.Error(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Len(t, f.record(t), 1)
	broken = false
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	granted := get()
	require.JSONEq(t, `{"main":["gpu-a"]}`, granted.Annotations["mokka.nvidia.com/gpu-allocation"])
	require.Equal(t, string(p.UID), granted.Annotations["mokka.nvidia.com/gpu-allocation-pod-uid"])
}

func TestAdmissionRepairsCopiedGrant(t *testing.T) {
	t.Parallel()
	p := pendingTestPod("train")
	p.Annotations = map[string]string{
		gpuAllocationAnnotation:       `{"main":["gpu-a"]}`,
		gpuAllocationPodUIDAnnotation: "previous-pod",
	}
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, p)
	pods := f.kube.CoreV1().Pods(p.Namespace)
	_, err := pods.Create(t.Context(), p, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	granted, err := pods.Get(t.Context(), p.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, string(p.UID), granted.Annotations[gpuAllocationPodUIDAnnotation])
	require.True(t, allocationChanged(p, granted, false))

	for _, key := range []string{gpuAllocationAnnotation, gpuAllocationPodUIDAnnotation} {
		damaged := granted.DeepCopy()
		delete(damaged.Annotations, key)
		require.True(t, allocationChanged(granted, damaged, false))
		_, err = pods.Update(t.Context(), damaged, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.NoError(t, f.allocator.views.pods.Update(damaged))
		require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
		repaired, err := pods.Get(t.Context(), p.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, granted.Annotations, repaired.Annotations)
	}
}

func TestAdmissionWaitsForIPAndConfirmsShortage(t *testing.T) {
	t.Parallel()
	p := boundTestPod("too-large", "worker")
	p.Spec.Containers = []corev1.Container{requestingContainer("trainer", "2")}
	p.Status.Phase = corev1.PodPending
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, p)
	pods := f.kube.CoreV1().Pods(p.Namespace)
	_, err := pods.Create(t.Context(), p, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	check := func() *corev1.Pod {
		t.Helper()
		observed, err := pods.Get(t.Context(), p.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return observed
	}
	require.Equal(t, corev1.PodPending, check().Status.Phase)
	initialized := p.DeepCopy()
	initialized.Status.PodIP = "10.1.2.3"
	require.True(t, allocationChanged(p, initialized, false))
	_, err = pods.UpdateStatus(t.Context(), initialized, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.allocator.views.pods.Update(initialized))
	fail := true
	f.kube.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("temporary API outage")
		}
		return false, nil, nil
	})
	require.Error(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Equal(t, corev1.PodPending, check().Status.Phase)
	fail = false
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	observed := check()
	require.Equal(t, corev1.PodFailed, observed.Status.Phase)
	require.Equal(t, "UnexpectedAdmissionError", observed.Status.Reason)
	require.Equal(t, "Pod was rejected: Allocate failed due to requested number of devices unavailable for nvidia.com/gpu. Requested: 2, Available: 1, which is unexpected", observed.Status.Message)
	require.NotContains(t, observed.Annotations, gpuAllocationAnnotation)
	require.Empty(t, f.record(t))
}

func TestAdmissionWithResourceClaims(t *testing.T) {
	t.Parallel()
	claim := pendingTestPod("claim")
	name := "external-device"
	claim.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "device", ResourceClaimName: &name}}
	mixed := claim.DeepCopy()
	mixed.Name, mixed.UID = "mixed", "mixed-uid"
	claim.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, claim, mixed)
	pods := f.kube.CoreV1().Pods(claim.Namespace)
	for _, p := range []*corev1.Pod{claim, mixed} {
		_, err := pods.Create(t.Context(), p, metav1.CreateOptions{})
		require.NoError(t, err)
		require.True(t, allocationChanged(nil, p, false))
	}
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	for name, grant := range map[string]string{"claim": "{}", "mixed": `{"main":["gpu-a"]}`} {
		p, err := pods.Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.JSONEq(t, grant, p.Annotations[gpuAllocationAnnotation])
	}
	require.Equal(t, []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(mixed, "gpu-a")}}}, f.record(t))
}

func pendingTestPod(name string) *corev1.Pod {
	p := boundTestPod(name, "worker")
	p.Status.Phase = corev1.PodPending
	p.Status.PodIP = "10.1.0.1"
	return p
}

func TestTerminatingPodCannotTakeFirstGPU(t *testing.T) {
	t.Parallel()
	deleting := pendingTestPod("a-deleting")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test.example.com/drain"}
	waiting := pendingTestPod("b-waiting")
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, deleting, waiting)
	pods := f.kube.CoreV1().Pods(waiting.Namespace)
	for _, pod := range []*corev1.Pod{deleting, waiting} {
		_, err := pods.Create(t.Context(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
	require.Equal(t, []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(waiting, "gpu-a")}}}, f.record(t))
	got, err := pods.Get(t.Context(), waiting.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.JSONEq(t, `{"main":["gpu-a"]}`, got.Annotations[gpuAllocationAnnotation])
}

func TestPendingPodWithdrawsAndRestoresDisputedGrant(t *testing.T) {
	t.Parallel()
	p := pendingTestPod("train")
	p.Annotations = map[string]string{"example.com/owner": "team"}
	f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, p)
	f.allocator.recorder = record.NewFakeRecorder(10)
	pods := f.kube.CoreV1().Pods(p.Namespace)
	_, err := pods.Create(t.Context(), p, metav1.CreateOptions{})
	require.NoError(t, err)
	reconcile := func() *corev1.Pod {
		t.Helper()
		require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
		got, err := pods.Get(t.Context(), p.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, f.allocator.views.pods.Update(got))
		return got
	}
	require.Contains(t, reconcile().Annotations, gpuAllocationAnnotation)
	updated := f.rack.DeepCopy()
	updated.Spec.Nodes[0].GPUs[0].UUID = "gpu-b"
	require.NoError(t, f.allocator.racks.Update(updated))
	require.Equal(t, map[string]string{"example.com/owner": "team"}, reconcile().Annotations)
	orphan := p.DeepCopy()
	orphan.Annotations[gpuAllocationPodUIDAnnotation] = string(p.UID)
	_, err = pods.Update(t.Context(), orphan, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.allocator.views.pods.Update(orphan))
	require.Equal(t, map[string]string{"example.com/owner": "team"}, reconcile().Annotations)
	require.Equal(t, []api.NodeAllocation{{Name: "worker", Pods: []api.PodAllocation{savedPod(p, "gpu-a")}}}, f.record(t))
	require.NoError(t, f.allocator.racks.Update(f.rack))
	require.JSONEq(t, `{"main":["gpu-a"]}`, reconcile().Annotations[gpuAllocationAnnotation])
}

func TestDenialWaitsForCurrentRackAndNode(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"rack generation", "node binding"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := pendingTestPod("train")
			p.Spec.Containers = []corev1.Container{requestingContainer("trainer", "2")}
			f := newAllocationFixture(t, nil, map[string][]string{"worker": {"gpu-a"}}, p)
			pods := f.kube.CoreV1().Pods(p.Namespace)
			_, err := pods.Create(t.Context(), p, metav1.CreateOptions{})
			require.NoError(t, err)
			f.kube.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				if change == "rack generation" {
					newer := f.rack.DeepCopy()
					newer.Status.Published.Generation++
					_, err := f.allocator.rackAPI.UpdateStatus(t.Context(), newer, metav1.UpdateOptions{})
					require.NoError(t, err)
				} else {
					node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "worker-uid"}}
					require.NoError(t, f.kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""))
				}
				return false, nil, nil
			})
			require.NoError(t, f.allocator.reconcile(t.Context(), f.rack.Name))
			got, err := pods.Get(t.Context(), p.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, corev1.PodPending, got.Status.Phase)
		})
	}
}
