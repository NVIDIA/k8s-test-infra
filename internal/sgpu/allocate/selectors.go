// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package allocate

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
)

// KWOKNodeAnnotation identifies a virtual node managed by KWOK.
const KWOKNodeAnnotation = "kwok.x-k8s.io/node"

// NodeTypeLabel identifies the node type for placement.
const NodeTypeLabel = "mokka.nvidia.com/node-type"

// PlacementLabels includes the KWOK type for annotated virtual nodes even when
// their source omitted the type label. The Kubernetes object is never modified.
func PlacementLabels(node *corev1.Node) labels.Set {
	if _, ok := node.Annotations[KWOKNodeAnnotation]; !ok || node.Labels[NodeTypeLabel] == string(mokkav1alpha1.NodeTypeKWOK) {
		return node.Labels
	}
	result := make(labels.Set, len(node.Labels)+1)
	maps.Copy(result, node.Labels)
	result[NodeTypeLabel] = string(mokkav1alpha1.NodeTypeKWOK)
	return result
}

// EligibleNodeLabel gates all Mokka placement.
const EligibleNodeLabel = "mokka.nvidia.com/sgpu-node"

type compiledGroup struct {
	group    RackGroup
	selector labels.Selector
}

// CompiledGroups caches selector parsing for repeated classifications.
type CompiledGroups struct {
	groups []compiledGroup
}

// Classification is the ordered candidate set for one eligible Node.
type Classification struct {
	Node       KubernetesNode
	Candidates []RackGroupKey
}

// CompileGroups validates group identity, capacity, and selectors once.
func CompileGroups(groups []RackGroup) (CompiledGroups, error) {
	compiled := make([]compiledGroup, 0, len(groups))
	seen := make(map[RackGroupKey]struct{}, len(groups))
	for _, group := range groups {
		if err := validateGroup(group); err != nil {
			return CompiledGroups{}, err
		}
		if _, exists := seen[group.Key]; exists {
			return CompiledGroups{}, fmt.Errorf("duplicate group %s", group.Key)
		}
		seen[group.Key] = struct{}{}

		selector, err := CompilePlacementSelector(group.Selector, group.NodeType)
		if err != nil {
			return CompiledGroups{}, fmt.Errorf("compile selector for %s: %w", group.Key, err)
		}
		compiled = append(compiled, compiledGroup{group: group, selector: selector})
	}
	slices.SortFunc(compiled, func(a, b compiledGroup) int {
		return a.group.Key.Compare(b.group.Key)
	})
	return CompiledGroups{groups: compiled}, nil
}

// ValidatePlacementSelector rejects selectors whose membership can be changed
// by projecting the binding that placement creates.
func ValidatePlacementSelector(selector *metav1.LabelSelector, nodeType mokkav1alpha1.NodeType) error {
	_, err := compileUserSelector(selector, nodeType)
	return err
}

// CompilePlacementSelector validates and compiles a placement selector.
func CompilePlacementSelector(selector *metav1.LabelSelector, nodeType mokkav1alpha1.NodeType) (labels.Selector, error) {
	compiled, err := compileUserSelector(selector, nodeType)
	if err != nil {
		return nil, err
	}
	operator := selection.NotIn
	if nodeType == mokkav1alpha1.NodeTypeKWOK {
		operator = selection.In
	}
	req, err := labels.NewRequirement(NodeTypeLabel, operator, []string{string(mokkav1alpha1.NodeTypeKWOK)})
	if err != nil {
		return nil, err
	}
	return compiled.Add(*req), nil
}

func compileUserSelector(selector *metav1.LabelSelector, nodeType mokkav1alpha1.NodeType) (labels.Selector, error) {
	if selector == nil {
		return labels.Everything(), nil
	}
	reserved := sgpumetadata.ProjectionLabelKeys()
	if nodeType == mokkav1alpha1.NodeTypeKWOK {
		reserved = append(reserved, sgpumetadata.PublishedLabel)
		reserved = append(reserved, sgpumetadata.DiscoveryLabelKeys()...)
	}
	for _, key := range reserved {
		if _, exists := selector.MatchLabels[key]; exists {
			return nil, fmt.Errorf("rack-group placement selector cannot use reserved label %q", key)
		}
		for _, expression := range selector.MatchExpressions {
			if expression.Key == key {
				return nil, fmt.Errorf("rack-group placement selector cannot use reserved label %q", key)
			}
		}
	}
	compiled, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, err
	}
	return compiled, nil
}

// Classify evaluates every eligible Node against precompiled group selectors.
func Classify(nodes []KubernetesNode, groups CompiledGroups) ([]Classification, Stats) {
	classified := make([]Classification, 0, len(nodes))
	var stats Stats
	for _, node := range nodes {
		if !NodeEligible(node.Labels, node.Terminating) {
			continue
		}
		candidates := make([]RackGroupKey, 0, 1)
		nodeLabels := labels.Set(node.Labels)
		for _, group := range groups.groups {
			stats.SelectorEvaluations++
			if group.selector.Matches(nodeLabels) {
				candidates = append(candidates, group.group.Key)
			}
		}
		classified = append(classified, Classification{Node: node, Candidates: candidates})
	}
	return classified, stats
}

func validateGroup(group RackGroup) error {
	if group.Key.InventoryName == "" || group.Key.InventoryUID == "" || group.Key.RackGroup == "" {
		return errors.New("group identity must include inventory name, UID, and rack group")
	}
	if group.Racks < 0 || group.NodesPerRack < 0 {
		return fmt.Errorf("group %s capacity must not be negative", group.Key)
	}
	return nil
}

// NodeEligible reports whether a Node takes part in sGPU placement: it carries
// the eligible label and is not terminating.
func NodeEligible(labels map[string]string, terminating bool) bool {
	return !terminating && labels[EligibleNodeLabel] == "true"
}
