// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRackGroupNodeSelector(t *testing.T) {
	t.Parallel()

	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "training"}}
	unconstrained := RackGroup{}
	placementWithoutSelector := RackGroup{Placement: &RackPlacement{}}
	constrained := RackGroup{Placement: &RackPlacement{NodeSelector: (*RackNodeSelector)(selector)}}

	require.Nil(t, unconstrained.NodeSelector())
	require.Nil(t, placementWithoutSelector.NodeSelector())
	require.Same(t, selector, constrained.NodeSelector())
}

func TestTemplateWithDefaults(t *testing.T) {
	t.Parallel()
	kwok := []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}}
	dedicated := []corev1.Taint{{Key: "dedicated", Value: "load-test", Effect: corev1.TaintEffectNoExecute}}

	for name, tc := range map[string]struct {
		template   *NodeTemplate
		wantTaints []corev1.Taint
		wantPods   string
	}{
		"no template":          {template: nil, wantTaints: kwok, wantPods: "110"},
		"an empty template":    {template: &NodeTemplate{}, wantTaints: kwok, wantPods: "110"},
		"an empty taints list": {template: &NodeTemplate{Taints: []corev1.Taint{}}, wantTaints: []corev1.Taint{}, wantPods: "110"},
		"taints and capacity set": {
			template:   &NodeTemplate{Taints: dedicated, Capacity: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("250")}},
			wantTaints: dedicated,
			wantPods:   "250",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			template := (&RackGroupNode{Template: tc.template}).TemplateWithDefaults()
			require.Equal(t, tc.wantTaints, template.Taints)
			pods := template.Capacity[corev1.ResourcePods]
			require.Equal(t, tc.wantPods, pods.String())
		})
	}
}

func TestTemplateWithDefaultsCopiesTheTemplate(t *testing.T) {
	t.Parallel()

	node := RackGroupNode{Template: &NodeTemplate{
		Labels:   map[string]string{"topology.kubernetes.io/zone": "zone-a"},
		Taints:   []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}},
		Capacity: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("250")},
	}}
	original := node.DeepCopy()

	template := node.TemplateWithDefaults()
	template.Labels["topology.kubernetes.io/zone"] = "zone-b"
	template.Taints[0].Key = "elsewhere"
	template.Capacity[corev1.ResourcePods] = resource.MustParse("1")

	require.Equal(t, original, &node)
}
