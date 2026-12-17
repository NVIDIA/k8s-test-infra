// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// ErrNotPublished reports that the rack's published state does not cover its
// current spec, or that the profile is not the version the published state
// names. A reader retries once its cache holds the published inputs.
var ErrNotPublished = errors.New("the rack's published state does not name these inputs")

// Compile builds the rack's state from the rack and the profile version its
// published state names. It makes no API calls and copies what it takes from
// its inputs, so every replica compiles the same state from the same objects.
func Compile(rack *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) (RackState, error) {
	// Not ErrNotPublished: a reader reports a rack it can't find as NotFound,
	// not as NotReady.
	if rack == nil {
		return RackState{}, errors.New("no rack to compile")
	}

	if err := checkPublished(rack, profile); err != nil {
		return RackState{}, err
	}

	return RackState{
		Rack: Rack{
			Name:                rack.Name,
			UID:                 rack.UID,
			PublishedGeneration: rack.Status.Published.Generation,
			SGPURackShape:       *profile.Spec.Rack.DeepCopy(),
			Identity:            *rack.Spec.Identity.DeepCopy(),
		},
		Node:     *profile.Spec.Node.DeepCopy(),
		Software: profile.Spec.Software.DeepCopy(),
		Nodes:    compileNodes(rack.Spec.Nodes),
	}, nil
}

// checkPublished reports ErrNotPublished unless the rack's published state
// covers its current spec and names the profile's exact version.
func checkPublished(rack *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) error {
	published := rack.Status.Published
	if published == nil || published.RackSpecGeneration != rack.Generation {
		return fmt.Errorf("%w: rack %q has no published state for spec generation %d",
			ErrNotPublished, rack.Name, rack.Generation)
	}
	named := published.ProfileRef
	if profile == nil || profile.Name != rack.Spec.ProfileRef.Name || profile.UID != named.UID ||
		profile.Generation != named.Generation {
		return fmt.Errorf("%w: rack %q publishes SGPURackProfile %q UID %q at generation %d",
			ErrNotPublished, rack.Name, rack.Spec.ProfileRef.Name, named.UID, named.Generation)
	}
	return nil
}

// compileNodes copies the rack's slots and their GPUs in index order, so that
// the state does not depend on the order the rack stores them in: both are
// lists keyed by index, which nothing keeps sorted.
func compileNodes(slots []mokkav1alpha1.SGPURackNode) []mokkav1alpha1.SGPURackNode {
	nodes := make([]mokkav1alpha1.SGPURackNode, 0, len(slots))
	for i := range slots {
		node := *slots[i].DeepCopy()
		slices.SortFunc(node.GPUs, func(a, b mokkav1alpha1.SGPURackGPU) int { return cmp.Compare(a.Index, b.Index) })
		nodes = append(nodes, node)
	}
	slices.SortFunc(nodes, func(a, b mokkav1alpha1.SGPURackNode) int { return cmp.Compare(a.Index, b.Index) })

	return nodes
}
