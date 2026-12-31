// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package allocate

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
)

func TestClassifyEligibleNodes(t *testing.T) {
	groups, err := CompileGroups([]RackGroup{
		{
			Key:      groupKey("inventory-a", "red"),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "red"}},
		},
		{
			Key: groupKey("inventory-b", "fast"),
			Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "speed", Operator: metav1.LabelSelectorOpIn, Values: []string{"fast"},
			}}},
		},
		{Key: groupKey("inventory-c", "all")},
	})
	require.NoError(t, err)

	classified, stats := Classify([]KubernetesNode{
		node("red-fast", "1", 1, map[string]string{EligibleNodeLabel: "true", "pool": "red", "speed": "fast"}),
		node("red-slow", "2", 2, map[string]string{EligibleNodeLabel: "true", "pool": "red", "speed": "slow"}),
		node("unlabelled", "3", 3, map[string]string{"pool": "red"}),
		node("wrong-value", "4", 4, map[string]string{EligibleNodeLabel: "TRUE", "pool": "red"}),
	}, groups)

	require.Equal(t, []Classification{
		{
			Node: node("red-fast", "1", 1, map[string]string{EligibleNodeLabel: "true", "pool": "red", "speed": "fast"}),
			Candidates: []RackGroupKey{
				groupKey("inventory-a", "red"),
				groupKey("inventory-b", "fast"),
				groupKey("inventory-c", "all"),
			},
		},
		{
			Node: node("red-slow", "2", 2, map[string]string{EligibleNodeLabel: "true", "pool": "red", "speed": "slow"}),
			Candidates: []RackGroupKey{
				groupKey("inventory-a", "red"),
				groupKey("inventory-c", "all"),
			},
		},
	}, classified)
	require.Equal(t, int64(6), stats.SelectorEvaluations)
}

func TestCompileGroupsRejectsInvalidAndDuplicateSelectors(t *testing.T) {
	_, err := CompileGroups([]RackGroup{
		{
			Key: groupKey("inventory-a", "invalid"),
			Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      "pool",
				Operator: metav1.LabelSelectorOpIn,
			}}},
		},
	})
	require.ErrorContains(t, err, "inventory-a/invalid")

	_, err = CompileGroups([]RackGroup{
		{Key: groupKey("inventory-a", "same")},
		{Key: groupKey("inventory-a", "same")},
	})
	require.ErrorContains(t, err, "duplicate group")
}

func TestValidatePlacementSelectorRejectsProjectedLabels(t *testing.T) {
	expressions := []metav1.LabelSelectorRequirement{
		{Operator: metav1.LabelSelectorOpIn, Values: []string{"value"}},
		{Operator: metav1.LabelSelectorOpNotIn, Values: []string{"value"}},
		{Operator: metav1.LabelSelectorOpExists},
		{Operator: metav1.LabelSelectorOpDoesNotExist},
	}
	for _, key := range []string{sgpumetadata.AssignedLabel, sgpumetadata.CliqueLabel, sgpumetadata.AssignmentRecordedLabel} {
		t.Run(key+"/matchLabels", func(t *testing.T) {
			err := ValidatePlacementSelector(&metav1.LabelSelector{MatchLabels: map[string]string{key: "value"}}, mokkav1.NodeTypeCPU)
			require.EqualError(t, err, `rack-group placement selector cannot use reserved label "`+key+`"`)
		})
		for _, expression := range expressions {
			expression.Key = key
			t.Run(key+"/"+string(expression.Operator), func(t *testing.T) {
				err := ValidatePlacementSelector(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{expression}}, mokkav1.NodeTypeCPU)
				require.EqualError(t, err, `rack-group placement selector cannot use reserved label "`+key+`"`)
			})
		}
	}
}

func TestValidatePlacementSelectorAcceptsOperatorOwnedLabels(t *testing.T) {
	selector := &metav1.LabelSelector{
		MatchLabels: map[string]string{"pool": "gpu"},
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "speed", Operator: metav1.LabelSelectorOpIn, Values: []string{"fast"}},
			{Key: "zone", Operator: metav1.LabelSelectorOpExists},
		},
	}
	require.NoError(t, ValidatePlacementSelector(selector, mokkav1.NodeTypeCPU))
	require.NoError(t, ValidatePlacementSelector(nil, mokkav1.NodeTypeCPU))
}

func TestEmptySelectorMatchesEveryEligibleNode(t *testing.T) {
	groups, err := CompileGroups([]RackGroup{{
		Key:      groupKey("inventory-a", "all"),
		Selector: &metav1.LabelSelector{},
	}})
	require.NoError(t, err)

	classified, _ := Classify([]KubernetesNode{
		node("eligible", "eligible-uid", 1, eligibleLabels()),
		node("not-eligible", "not-eligible-uid", 2, nil),
	}, groups)
	require.Equal(t, []Classification{{
		Node:       node("eligible", "eligible-uid", 1, eligibleLabels()),
		Candidates: []RackGroupKey{groupKey("inventory-a", "all")},
	}}, classified)
}

func TestNodeEligibleRequiresLabelAndLiveNode(t *testing.T) {
	t.Parallel()

	require.True(t, NodeEligible(eligibleLabels(), false))
	require.False(t, NodeEligible(eligibleLabels(), true), "a terminating Node is never placed")
	require.False(t, NodeEligible(map[string]string{EligibleNodeLabel: "false"}, false))
	require.False(t, NodeEligible(nil, false))
}

func groupKey(inventory, rackGroup string) RackGroupKey {
	return RackGroupKey{InventoryName: inventory, InventoryUID: types.UID(inventory + "-uid"), RackGroup: rackGroup}
}

func TestDiscoveryLabelPlacementDependsOnNodeType(t *testing.T) {
	t.Parallel()
	for _, key := range append([]string{sgpumetadata.PublishedLabel}, sgpumetadata.DiscoveryLabelKeys()...) {
		selector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: metav1.LabelSelectorOpDoesNotExist}}}
		require.NoError(t, ValidatePlacementSelector(selector, mokkav1.NodeTypeCPU))
		require.ErrorContains(t, ValidatePlacementSelector(selector, mokkav1.NodeTypeKWOK), key)
	}
}
