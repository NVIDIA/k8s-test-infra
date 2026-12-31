// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package inventory

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

func TestValidateInventoryRefusesNodeTemplatesThatNodesCannotCarry(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mutate func(*mokkav1alpha1.NodeTemplate)
		err    string // empty when Kubernetes accepts the Node
	}{
		"as the API server stores it": {mutate: func(*mokkav1alpha1.NodeTemplate) {}},
		"an empty label value":        {mutate: func(tmpl *mokkav1alpha1.NodeTemplate) { tmpl.Labels["pool"] = "" }},
		"a label key with a space": {
			mutate: func(tmpl *mokkav1alpha1.NodeTemplate) { tmpl.Labels["bad key"] = "gpu" },
			err:    `rack group "group": node.template.labels[bad key]: Invalid value: "bad key": `,
		},
		"a label value with a space": {
			mutate: func(tmpl *mokkav1alpha1.NodeTemplate) { tmpl.Labels["pool"] = "bad value" },
			err:    `rack group "group": node.template.labels[pool]: Invalid value: "bad value": `,
		},
		"no taints": {mutate: setTaints()},
		"a taint without a value": {
			mutate: setTaints(corev1.Taint{Key: "dedicated", Effect: corev1.TaintEffectNoExecute}),
		},
		"one taint key with two effects": {
			mutate: setTaints(
				corev1.Taint{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule},
				corev1.Taint{Key: "dedicated", Effect: corev1.TaintEffectPreferNoSchedule},
			),
		},
		"a taint key with a space": {
			mutate: setTaints(corev1.Taint{Key: "bad key", Effect: corev1.TaintEffectNoSchedule}),
			err:    `rack group "group": node.template.taints[0].key: Invalid value: "bad key": `,
		},
		"a taint value with a space": {
			mutate: setTaints(corev1.Taint{Key: "dedicated", Value: "bad value", Effect: corev1.TaintEffectNoSchedule}),
			err:    `rack group "group": node.template.taints[0].value: Invalid value: "bad value": `,
		},
		"a misspelled taint effect": {
			mutate: setTaints(corev1.Taint{Key: "dedicated", Effect: "NoSchedul"}),
			err: `rack group "group": node.template.taints[0].effect: Unsupported value: "NoSchedul": ` +
				`supported values: "NoSchedule", "PreferNoSchedule", "NoExecute"`,
		},
		"a taint without an effect": {
			mutate: setTaints(corev1.Taint{Key: "dedicated"}),
			err:    `rack group "group": node.template.taints[0].effect: Required value`,
		},
		"one taint key and effect twice": {
			mutate: setTaints(
				corev1.Taint{Key: "dedicated", Value: "a", Effect: corev1.TaintEffectNoSchedule},
				corev1.Taint{Key: "dedicated", Value: "b", Effect: corev1.TaintEffectNoSchedule},
			),
			err: `rack group "group": node.template.taints[1]: Duplicate value: "dedicated=b:NoSchedule": ` +
				`taints must be unique by key and effect pair`,
		},
		"fractions of native resources": {
			mutate: addCapacity(map[corev1.ResourceName]string{
				corev1.ResourceEphemeralStorage: "500m",
				"kubernetes.io/bandwidth":       "500m",
				"requests.example.com/fpga":     "500m",
			}),
		},
		"whole extended resources": {
			mutate: addCapacity(map[corev1.ResourceName]string{"example.com/fpga": "2", "example.com/nic": "0"}),
		},
		"a negative quantity": {
			mutate: addCapacity(map[corev1.ResourceName]string{corev1.ResourceEphemeralStorage: "-1"}),
			err:    `rack group "group": node.template.capacity[ephemeral-storage]: Invalid value: "-1": must be greater than or equal to 0`,
		},
		"a fraction of an extended resource": {
			mutate: addCapacity(map[corev1.ResourceName]string{"example.com/fpga": "500m"}),
			err:    `rack group "group": node.template.capacity[example.com/fpga]: Invalid value: "500m": must be an integer`,
		},
		"a fraction of a pod": {
			mutate: addCapacity(map[corev1.ResourceName]string{corev1.ResourcePods: "500m"}),
			err:    `rack group "group": node.template.capacity[pods]: Invalid value: "500m": must be an integer`,
		},
		"no room for Pods": {
			mutate: addCapacity(map[corev1.ResourceName]string{corev1.ResourcePods: "0"}),
			err:    `rack group "group": node.template.capacity[pods]: Invalid value: "0": must be at least 1`,
		},
		"a thousand Pods":     {mutate: addCapacity(map[corev1.ResourceName]string{corev1.ResourcePods: "1k"})},
		"a capacity left out": {mutate: func(tmpl *mokkav1alpha1.NodeTemplate) { tmpl.Capacity = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			template := storedTemplate()
			tc.mutate(template)

			err := validateInventory(templatedInventory(template))

			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestValidateInventoryAcceptsAGroupWithoutTemplate(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateInventory(templatedInventory(nil)))
}

// The error becomes the inventory's status message: if the order changed
// between reconciles, each reconcile would write the status again.
func TestValidateInventoryReportsNodeTemplateErrorsInOneOrder(t *testing.T) {
	t.Parallel()

	template := storedTemplate()
	for _, key := range []string{"c", "e", "a", "d", "b"} {
		template.Labels[key] = "bad value"
	}
	addCapacity(map[corev1.ResourceName]string{"example.com/c": "-1", "example.com/a": "-1", "example.com/b": "-1"})(template)
	inventory := templatedInventory(template)

	err := validateInventory(inventory)
	require.Error(t, err)
	want := err.Error()
	for range 20 {
		require.EqualError(t, validateInventory(inventory), want)
	}

	fields := []string{
		"labels[a]", "labels[b]", "labels[c]", "labels[d]", "labels[e]",
		"capacity[example.com/a]", "capacity[example.com/b]", "capacity[example.com/c]",
	}
	positions := make([]int, 0, len(fields))
	for _, field := range fields {
		positions = append(positions, strings.Index(want, field))
	}
	require.NotContains(t, positions, -1, want)
	require.True(t, slices.IsSorted(positions), want)
}

// storedTemplate returns a node template as the API server stores it: one
// label, and the CRD's default taints and capacity.
func storedTemplate() *mokkav1alpha1.NodeTemplate {
	return &mokkav1alpha1.NodeTemplate{
		Labels:   map[string]string{"topology.kubernetes.io/zone": "zone-a"},
		Taints:   []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}},
		Capacity: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")},
	}
}

func templatedInventory(template *mokkav1alpha1.NodeTemplate) *mokkav1alpha1.SGPUInventory {
	inventory := testInventory("inventory", "inventory-uid", "p", 1)
	inventory.Spec.RackGroups[0].Placement = nil
	inventory.Spec.RackGroups[0].Node = mokkav1alpha1.RackGroupNode{
		Type:     mokkav1alpha1.NodeTypeKWOK,
		Source:   mokkav1alpha1.NodeSourceMokka,
		Template: template,
	}
	return inventory
}

func setTaints(taints ...corev1.Taint) func(*mokkav1alpha1.NodeTemplate) {
	return func(tmpl *mokkav1alpha1.NodeTemplate) { tmpl.Taints = taints }
}

func addCapacity(quantities map[corev1.ResourceName]string) func(*mokkav1alpha1.NodeTemplate) {
	return func(tmpl *mokkav1alpha1.NodeTemplate) {
		for name, quantity := range quantities {
			tmpl.Capacity[name] = resource.MustParse(quantity)
		}
	}
}
