// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package publication lists the exact inputs a rack's runtime state is
// computed from, its dependency manifest, and tells whether they changed since
// the rack's state was published. It makes no API calls and never modifies its
// inputs.
package publication

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpupolicy "github.com/NVIDIA/k8s-test-infra/internal/sgpu/policy"
)

// ErrStaleInputs means the inventory or profile is not the one the rack was
// rendered from. It lasts until the rack re-renders, so callers retry then
// instead of publishing a manifest that mixes revisions.
var ErrStaleInputs = errors.New("inputs do not match the rendered rack")

// Manifest is a rack's dependency manifest: the exact revision of every input
// its runtime state is computed from. A rack's published state records it
// together with the published generation, which only the leader assigns.
type Manifest struct {
	// RackSpecGeneration is the rack's metadata.generation, which also changes
	// when a Node is bound, moved, or released.
	RackSpecGeneration int64
	InventoryRef       mokkav1alpha1.SGPURackDependency
	ProfileRef         mokkav1alpha1.SGPURackProfileDependency
	// AcceptedPolicies are the accepted runtime policies that select at least
	// one of the rack's GPUs, ordered by UID.
	AcceptedPolicies []mokkav1alpha1.SGPURackDependency
}

// RackManifest lists the exact revision of every input of a rack's runtime
// state. It returns an error wrapping ErrStaleInputs while the inventory and
// profile are not the ones the rack was rendered from. The caller must build
// evaluation from these same inventory and profile objects: RackManifest can
// only check that evaluation has the inventory's UID.
func RackManifest(
	rack *mokkav1alpha1.SGPURack,
	inventory *mokkav1alpha1.SGPUInventory,
	profile *mokkav1alpha1.SGPURackProfile,
	evaluation *sgpupolicy.Evaluation,
) (Manifest, error) {
	if rack == nil || evaluation == nil {
		return Manifest{}, errors.New("rack manifest requires a rack and the evaluation of its inventory's policies")
	}

	if err := renderedFrom(rack, inventory, profile); err != nil {
		return Manifest{}, err
	}

	if evaluation.InventoryUID != inventory.UID {
		return Manifest{}, fmt.Errorf("%w: the runtime policies were evaluated against another SGPUInventory %q",
			ErrStaleInputs, evaluation.InventoryName)
	}

	return Manifest{
		RackSpecGeneration: rack.Generation,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: inventory.UID, Generation: inventory.Generation},
		// Rendering computed the revision from this exact profile generation.
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID:        profile.UID,
			Generation: profile.Generation,
			Revision:   rack.Spec.ProfileRef.Revision,
		},
		AcceptedPolicies: appliedPolicies(rack, evaluation),
	}, nil
}

// renderedFrom checks that the inventory and profile are the observations the
// rack was rendered from. The rack spec names no inventory generation, so the
// rack group must not name another profile: after an edit that switches it,
// policy decisions already use the group's new shape. A removed rack group
// is not refused: its racks never re-render, and they retire with their
// profile while no policy selects them.
func renderedFrom(
	rack *mokkav1alpha1.SGPURack,
	inventory *mokkav1alpha1.SGPUInventory,
	profile *mokkav1alpha1.SGPURackProfile,
) error {
	inventoryRef, profileRef := rack.Spec.InventoryRef, rack.Spec.ProfileRef

	if inventory == nil || inventory.Name != inventoryRef.Name || inventory.UID != inventoryRef.UID {
		return fmt.Errorf("%w: SGPUInventory %q is no longer UID %q", ErrStaleInputs, inventoryRef.Name, inventoryRef.UID)
	}

	rackGroup := rack.Spec.Identity.RackGroup
	if switched := slices.IndexFunc(inventory.Spec.RackGroups, func(group mokkav1alpha1.RackGroup) bool {
		return group.Name == rackGroup && group.ProfileRef.Name != profileRef.Name
	}); switched >= 0 {
		return fmt.Errorf("%w: SGPUInventory %q switched rack group %q from SGPURackProfile %q to %q",
			ErrStaleInputs, inventoryRef.Name, rackGroup, profileRef.Name,
			inventory.Spec.RackGroups[switched].ProfileRef.Name)
	}

	if profile == nil || profile.Name != profileRef.Name || profile.UID != profileRef.UID ||
		profile.Generation != profileRef.Generation {
		return fmt.Errorf("%w: SGPURackProfile %q is no longer generation %d of UID %q",
			ErrStaleInputs, profileRef.Name, profileRef.Generation, profileRef.UID)
	}

	return nil
}

// appliedPolicies lists the accepted policies that select at least one of the
// rack's GPUs: exactly the policies its runtime state applies.
func appliedPolicies(
	rack *mokkav1alpha1.SGPURack,
	evaluation *sgpupolicy.Evaluation,
) []mokkav1alpha1.SGPURackDependency {
	applied := make(map[types.UID]mokkav1alpha1.SGPURackDependency)

	for _, node := range rack.Spec.Nodes {
		for _, gpu := range node.GPUs {
			at := sgpupolicy.Coordinate{
				RackGroup: rack.Spec.Identity.RackGroup,
				RackIndex: rack.Spec.Identity.RackIndex,
				NodeIndex: node.Index,
				GPUIndex:  gpu.Index,
			}

			for _, policy := range evaluation.Applied(at) {
				applied[policy.UID] = mokkav1alpha1.SGPURackDependency{UID: policy.UID, Generation: policy.Generation}
			}
		}
	}

	return slices.SortedFunc(maps.Values(applied), compareUIDs)
}

// ChangedSince reports whether the manifest differs from the one a rack's
// published state records. A rack that was never published has changed.
func (m Manifest) ChangedSince(published *mokkav1alpha1.SGPURackPublication) bool {
	if published == nil {
		return true
	}

	// Accepted policies are a map list keyed by UID, so their order means nothing.
	return m.RackSpecGeneration != published.RackSpecGeneration ||
		m.InventoryRef != published.InventoryRef ||
		m.ProfileRef != published.ProfileRef ||
		!slices.Equal(sortedByUID(m.AcceptedPolicies), sortedByUID(published.AcceptedPolicies))
}

// Behind reports whether published records a newer revision of an input than
// the manifest: the same inventory, profile or accepted policy at a higher
// generation. A manifest listed from caches that lag the writer of published
// stays behind until they catch up. A policy that only one side lists has no
// revision to compare, so it never makes the manifest behind. The rack spec
// generation is not compared: published is read with the rack it is stored
// on, and a writer records that rack's own generation, so a later one means a
// record copied from an earlier rack of the same name or edited by hand, and
// the manifest replaces it.
func (m Manifest) Behind(published *mokkav1alpha1.SGPURackPublication) bool {
	if published == nil {
		return false
	}

	inventory, profile := published.InventoryRef, published.ProfileRef
	if (inventory.UID == m.InventoryRef.UID && inventory.Generation > m.InventoryRef.Generation) ||
		(profile.UID == m.ProfileRef.UID && profile.Generation > m.ProfileRef.Generation) {
		return true
	}

	listed := make(map[types.UID]int64, len(m.AcceptedPolicies))
	for _, policy := range m.AcceptedPolicies {
		listed[policy.UID] = policy.Generation
	}

	return slices.ContainsFunc(published.AcceptedPolicies, func(policy mokkav1alpha1.SGPURackDependency) bool {
		generation, ok := listed[policy.UID]
		return ok && policy.Generation > generation
	})
}

// Next returns the published state that records the manifest. It returns
// published itself while the manifest has not changed since or is behind it,
// so a later generation never records an older revision of an inventory,
// profile or policy that published also names. Otherwise it returns the
// manifest under the next published generation, which starts at 1. The caller
// owns the result.
func (m Manifest) Next(published *mokkav1alpha1.SGPURackPublication) *mokkav1alpha1.SGPURackPublication {
	if !m.ChangedSince(published) || m.Behind(published) {
		return published.DeepCopy()
	}

	var generation int64
	if published != nil {
		generation = published.Generation
	}

	return m.Publication(generation + 1)
}

// Publication returns the published state that records the manifest under a
// published generation.
func (m Manifest) Publication(generation int64) *mokkav1alpha1.SGPURackPublication {
	return &mokkav1alpha1.SGPURackPublication{
		Generation:         generation,
		RackSpecGeneration: m.RackSpecGeneration,
		InventoryRef:       m.InventoryRef,
		ProfileRef:         m.ProfileRef,
		AcceptedPolicies:   slices.Clone(m.AcceptedPolicies),
	}
}

func sortedByUID(dependencies []mokkav1alpha1.SGPURackDependency) []mokkav1alpha1.SGPURackDependency {
	return slices.SortedFunc(slices.Values(dependencies), compareUIDs)
}

func compareUIDs(a, b mokkav1alpha1.SGPURackDependency) int {
	return cmp.Compare(a.UID, b.UID)
}
