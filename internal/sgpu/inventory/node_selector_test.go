// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package inventory

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/labels"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
)

// Each Node of the KWOK provisioner is for one rack group, even when another rack
// group would select every Node or the Node's own labels.
func TestBuildNodeSelector(t *testing.T) {
	t.Parallel()
	const kwok = string(mokkav1alpha1.NodeTypeKWOK)

	provisioned := func(inventory, group string) labels.Set {
		return labels.Set{
			ManagedByLabel:         KWOKProvisioner,
			InventoryNameLabel:     inventory,
			RackGroupLabel:         group,
			allocate.NodeTypeLabel: kwok,
			"pool":                 "a",
		}
	}
	nodes := map[string]labels.Set{
		"provisioned for this group":        provisioned("inventory", "group"),
		"provisioned for another group":     provisioned("inventory", "other"),
		"provisioned for another inventory": provisioned("other", "group"),
		"kwokctl's in pool a":               {allocate.NodeTypeLabel: kwok, "pool": "a"},
		"kwokctl's in pool b":               {allocate.NodeTypeLabel: kwok, "pool": "b"},
		"kwokctl's with this group's name":  {allocate.NodeTypeLabel: kwok, InventoryNameLabel: "inventory", RackGroupLabel: "group"},
		"a machine in pool a":               {"pool": "a"},
	}
	poolA := &mokkav1alpha1.RackPlacement{NodeSelector: &mokkav1alpha1.RackNodeSelector{MatchLabels: map[string]string{"pool": "a"}}}

	for name, tc := range map[string]struct {
		kind      mokkav1alpha1.NodeType
		source    mokkav1alpha1.NodeSource
		placement *mokkav1alpha1.RackPlacement
		want      []string
	}{
		"Mokka's KWOK Nodes": {
			kind: mokkav1alpha1.NodeTypeKWOK, source: mokkav1alpha1.NodeSourceMokka,
			want: []string{"provisioned for this group"},
		},
		"external KWOK Nodes": {
			kind: mokkav1alpha1.NodeTypeKWOK, source: mokkav1alpha1.NodeSourceExternal,
			want: []string{"kwokctl's in pool a", "kwokctl's in pool b", "kwokctl's with this group's name"},
		},
		"external KWOK Nodes of a pool": {
			kind: mokkav1alpha1.NodeTypeKWOK, source: mokkav1alpha1.NodeSourceExternal, placement: poolA,
			want: []string{"kwokctl's in pool a"},
		},
		"machines of a pool": {
			kind: mokkav1alpha1.NodeTypeCPU, source: mokkav1alpha1.NodeSourceExternal, placement: poolA,
			want: []string{"a machine in pool a"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inventory := testInventory("inventory", "inventory-uid", "profile", 1)
			group := inventory.Spec.RackGroups[0]
			group.Node = mokkav1alpha1.RackGroupNode{Type: tc.kind, Source: tc.source}
			group.Placement = tc.placement

			selector, err := allocate.CompilePlacementSelector(BuildNodeSelector(inventory, group), group.Node.Type)
			require.NoError(t, err)
			var selected []string
			for node, nodeLabels := range nodes {
				if selector.Matches(nodeLabels) {
					selected = append(selected, node)
				}
			}
			require.ElementsMatch(t, tc.want, selected)
		})
	}
}

// The control plane builds selectors from its informer's cached objects, which
// it must never change.
func TestBuildNodeSelectorLeavesThePlacementAlone(t *testing.T) {
	t.Parallel()

	inventory := testInventory("inventory", "inventory-uid", "profile", 1)
	before := inventory.DeepCopy()

	selector := BuildNodeSelector(inventory, inventory.Spec.RackGroups[0])
	selector.MatchLabels["pool"] = "other"

	require.Equal(t, before, inventory)
}
