// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package policy

import (
	"cmp"
	"slices"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// Coordinate identifies one simulated GPU in an inventory.
type Coordinate struct {
	RackGroup string
	RackIndex int32
	NodeIndex int32
	GPUIndex  int32
}

// layer is one accepted policy's override within a rack group.
type layer struct {
	scope   Scope
	selects groupSelection
	policy  *mokkav1alpha1.SGPURuntimePolicy
}

// layersByGroup orders each rack group's accepted overrides from the broadest
// scope to the narrowest. Accepted policies of one scope that select the same
// GPU set disjoint fields, so their relative order does not change the result.
func layersByGroup(accepted []candidate) map[string][]layer {
	layers := make(map[string][]layer)

	for _, winner := range accepted {
		for group, selected := range winner.selection {
			layers[group] = append(layers[group], layer{
				scope:   winner.decision.Scope,
				selects: selected,
				policy:  winner.decision.Policy,
			})
		}
	}

	for _, groupLayers := range layers {
		slices.SortStableFunc(groupLayers, func(a, b layer) int { return cmp.Compare(a.scope, b.scope) })
	}

	return layers
}

// Applied returns the accepted policies that select the GPU at a coordinate,
// in the order their overrides apply: from the broadest scope to the narrowest.
func (e *Evaluation) Applied(at Coordinate) []*mokkav1alpha1.SGPURuntimePolicy {
	layers := e.layers[at.RackGroup]
	applied := make([]*mokkav1alpha1.SGPURuntimePolicy, 0, len(layers))

	for _, override := range layers {
		if override.selects.contains(at) {
			applied = append(applied, override.policy)
		}
	}

	return applied
}

// Runtime returns the effective runtime state of the GPU at a coordinate: the
// profile defaults overridden by each policy Applied returns, in that order.
// The caller owns the result.
func (e *Evaluation) Runtime(
	defaults *mokkav1alpha1.RuntimeState,
	at Coordinate,
) (mokkav1alpha1.RuntimeState, error) {
	return override(defaults, e.Applied(at))
}

// Runtime returns the effective runtime state of a rack's GPU at a coordinate
// from policies an evaluation already accepted, such as the ones the rack's
// published state lists: the defaults of the rack's profile overridden, field
// by field, by each of them that selects the GPU, from the broadest scope to
// the narrowest. As in Evaluate, a listed Node or GPU index selects only within
// the profile's shape. It never decides acceptance, so a reader applies exactly
// the policies the leader published. The caller owns the result.
func Runtime(
	profile *mokkav1alpha1.SGPURackProfile,
	accepted []*mokkav1alpha1.SGPURuntimePolicy,
	at Coordinate,
) (mokkav1alpha1.RuntimeState, error) {
	nodes, gpus := profile.Spec.Rack.NodesPerRack, profile.Spec.Node.GPUs.Count
	selecting := slices.DeleteFunc(slices.Clone(accepted), func(policy *mokkav1alpha1.SGPURuntimePolicy) bool {
		return !selects(&policy.Spec.TargetRef, at, nodes, gpus)
	})
	// Accepted policies of one scope that select the same GPU set disjoint
	// fields, so their order within a scope does not change the result.
	slices.SortStableFunc(selecting, func(a, b *mokkav1alpha1.SGPURuntimePolicy) int {
		if order := cmp.Compare(scopeOf(&a.Spec.TargetRef), scopeOf(&b.Spec.TargetRef)); order != 0 {
			return order
		}
		return comparePrecedence(a, b)
	})

	var defaults *mokkav1alpha1.RuntimeState
	if profile.Spec.Defaults != nil {
		defaults = profile.Spec.Defaults.Runtime
	}

	return override(defaults, selecting)
}

// override applies each policy's runtime over the defaults, in the given order.
func override(
	defaults *mokkav1alpha1.RuntimeState,
	ordered []*mokkav1alpha1.SGPURuntimePolicy,
) (mokkav1alpha1.RuntimeState, error) {
	overrides := make([]*mokkav1alpha1.RuntimeState, 0, len(ordered))
	for _, policy := range ordered {
		overrides = append(overrides, policy.Spec.Runtime)
	}

	runtime, err := defaults.WithOverride(overrides...)
	if err != nil {
		return mokkav1alpha1.RuntimeState{}, err
	}

	return *runtime, nil
}

// selects reports whether a target selects the GPU at a coordinate of a rack
// whose profile has the given Node and GPU counts: every axis the target lists
// contains the coordinate's index, and an axis it doesn't list selects every
// index. Like within in Evaluate, a listed Node or GPU index selects only below
// those counts: a shrink keeps a slot, with its GPUs, past them until its
// release finishes, and that slot gets only the policies that don't list the
// axis. Rack indexes need no bound, because a rack's published state lists only
// the policies that select one of its GPUs, which all share its rack index.
func selects(target *mokkav1alpha1.PolicyTargetRef, at Coordinate, nodes, gpus int32) bool {
	lists := func(indexes []int32, index int32) bool {
		return len(indexes) == 0 || slices.Contains(indexes, index)
	}
	listsBelow := func(indexes []int32, index, count int32) bool {
		return len(indexes) == 0 || index < count && slices.Contains(indexes, index)
	}

	return (len(target.RackGroups) == 0 || slices.Contains(target.RackGroups, at.RackGroup)) &&
		lists(target.RackIndexes, at.RackIndex) &&
		listsBelow(target.NodeIndexes, at.NodeIndex, nodes) &&
		listsBelow(target.GPUIndexes, at.GPUIndex, gpus)
}
