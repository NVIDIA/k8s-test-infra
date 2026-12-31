// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package dataplane

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
)

func capturePublication(t *testing.T, node *corev1.Node) (*nodeResourcePublisher, *kubefake.Clientset, *corev1.Node) {
	t.Helper()
	kube := kubefake.NewSimpleClientset(node)
	applied := &corev1.Node{}
	kube.PrependReactor("patch", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		patch := a.(clienttesting.PatchAction)
		require.Equal(t, "status", patch.GetSubresource())
		require.Equal(t, types.ApplyPatchType, patch.GetPatchType())
		*applied = corev1.Node{}
		return true, node, json.Unmarshal(patch.GetPatch(), applied)
	})
	return &nodeResourcePublisher{nodes: kube.CoreV1().Nodes(), recorder: record.NewFakeRecorder(5)}, kube, applied
}

func TestPublishGPUCapacity(t *testing.T) {
	t.Parallel()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "virtual", UID: "node-uid", ResourceVersion: "42"}}
	node.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
	p, kube, applied := capturePublication(t, node)
	_, conflict, err := p.publishResources(t.Context(), node, map[string]string{metadata.GPUCountLabel: "8"})
	require.NoError(t, err)
	require.False(t, conflict)
	require.Len(t, kube.Actions(), 1)
	require.Equal(t, node.UID, applied.UID)
	require.Equal(t, node.ResourceVersion, applied.ResourceVersion)
	require.Equal(t, map[string]string{metadata.GPUCountLabel: "8", metadata.PublishedLabel: "true"}, applied.Labels)
	want := corev1.ResourceList{gpuResource: resource.MustParse("8")}
	require.Equal(t, want, applied.Status.Capacity)
	require.Equal(t, want, applied.Status.Allocatable)
}

func publishedNode() *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "virtual", UID: "node-uid", ResourceVersion: "42"}}
	node.Labels = map[string]string{metadata.GPUCountLabel: "8", metadata.PublishedLabel: "true"}
	node.ManagedFields = []metav1.ManagedFieldsEntry{{
		Manager: FieldManager, Operation: metav1.ManagedFieldsOperationApply, Subresource: "status",
		FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:mokka.nvidia.com/sgpu-published":{},"f:nvidia.com/gpu.count":{}}},"f:status":{"f:allocatable":{"f:nvidia.com/gpu":{}},"f:capacity":{"f:nvidia.com/gpu":{}}}}`),
	}}
	node.Status.Capacity = corev1.ResourceList{gpuResource: resource.MustParse("8")}
	node.Status.Allocatable = node.Status.Capacity.DeepCopy()
	return node
}

func TestMatchingSourceTotalsRecheckWithoutWriting(t *testing.T) {
	t.Parallel()
	node := publishedNode()
	// Mokka owns the labels. Both GPU totals came from the Node template.
	node.ManagedFields[0].FieldsV1 = metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:mokka.nvidia.com/sgpu-published":{},"f:nvidia.com/gpu.count":{}}}}`)
	p, kube, _ := capturePublication(t, node)
	_, recheck, err := p.publishResources(t.Context(), node, map[string]string{metadata.GPUCountLabel: "8"})
	require.NoError(t, err)
	require.True(t, recheck)
	require.Empty(t, kube.Actions())
}

func TestResizeAndReleaseOwnedGPUStatus(t *testing.T) {
	t.Parallel()
	node := publishedNode()
	p, kube, applied := capturePublication(t, node)
	_, conflict, err := p.publishResources(t.Context(), node, map[string]string{metadata.GPUCountLabel: "8"})
	require.NoError(t, err)
	require.False(t, conflict)
	require.Empty(t, kube.Actions())
	_, conflict, err = p.publishResources(t.Context(), node, map[string]string{metadata.GPUCountLabel: "4"})
	require.NoError(t, err)
	require.False(t, conflict)
	require.Len(t, kube.Actions(), 1)
	require.Equal(t, "4", gpuTotal(applied.Status.Capacity))
	require.Equal(t, "4", gpuTotal(applied.Status.Allocatable))

	// On release an empty apply relinquishes our share of co-owned fields.
	node.ManagedFields = append(node.ManagedFields, metav1.ManagedFieldsEntry{Manager: "source", Subresource: "status",
		FieldsV1: metav1.NewFieldsV1(`{"f:status":{"f:capacity":{"f:nvidia.com/gpu":{}}}}`)})
	kube.ClearActions()
	_, conflict, err = p.publishResources(t.Context(), node, nil)
	require.NoError(t, err)
	require.False(t, conflict)
	require.Len(t, kube.Actions(), 1)
	require.Empty(t, applied.Labels)
	// Omitting a map can also remove resources supplied at Node creation.
	require.Equal(t, corev1.ResourceList{}, applied.Status.Capacity)
	require.Equal(t, corev1.ResourceList{}, applied.Status.Allocatable)
}
