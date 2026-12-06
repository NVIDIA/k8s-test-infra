// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpupolicy "github.com/NVIDIA/k8s-test-infra/internal/sgpu/policy"
)

// ErrNotPublished reports that the rack's published state does not cover its
// current spec, that the inventory, the profile or a runtime policy is not the
// version the published state names, or that the inventory no longer declares
// the rack and a Node the rack binds does not show its release yet. A reader
// retries once its cache catches up.
var ErrNotPublished = errors.New("the rack's published state does not name these inputs")

// Input is what a rack's state is compiled from, as the caller's caches hold
// it.
type Input struct {
	Rack *mokkav1alpha1.SGPURack
	// Inventory is the rack's inventory. Its version decided which policies
	// the published state lists, so the state is compiled only while the
	// inventory is the version the published state names. Once the inventory
	// no longer declares the rack, those policies may not select the rack's
	// GPUs, so the state is compiled only after each Node the rack binds shows
	// its release.
	Inventory *mokkav1alpha1.SGPUInventory
	Profile   *mokkav1alpha1.SGPURackProfile
	// Policies are cached runtime policies, such as those that target the
	// rack's inventory. Only those the rack's published state lists apply, at
	// the generations it lists, so a deleted policy still in the cache doesn't.
	Policies []*mokkav1alpha1.SGPURuntimePolicy
	// Assignments are the assignment annotations of the rack's bound Nodes,
	// decoded and keyed by Node UID. Only a release's tombstone changes the
	// state. They must include a Node that lost the mokka.nvidia.com/sgpu-node
	// label: it stays bound until its release ends, and only its annotation
	// shows the release.
	Assignments map[types.UID]sgpuassignment.Assignment
}

// Compile builds the rack's state from the rack and the inventory, profile and
// runtime policy versions its published state names. It makes no API calls and
// copies what it takes from its inputs, so every replica compiles the same state
// from the same objects.
func Compile(in Input) (RackState, error) {
	// Not ErrNotPublished: a reader reports a rack it can't find as NotFound,
	// not as NotReady.
	if in.Rack == nil {
		return RackState{}, errors.New("no rack to compile")
	}

	if err := checkPublished(in.Rack, in.Inventory, in.Profile); err != nil {
		return RackState{}, err
	}
	if err := checkReleased(in.Rack, in.Inventory, in.Assignments); err != nil {
		return RackState{}, err
	}
	policies, err := publishedPolicies(in.Rack, in.Policies)
	if err != nil {
		return RackState{}, err
	}
	nodes, err := compileNodes(in.Rack, in.Profile, policies, in.Assignments)
	if err != nil {
		return RackState{}, err
	}

	rack, profile := in.Rack, in.Profile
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
		Nodes:    nodes,
	}, nil
}

// checkPublished reports ErrNotPublished unless the rack's published state
// covers its current spec and names the inventory's and the profile's exact
// versions.
func checkPublished(
	rack *mokkav1alpha1.SGPURack,
	inventory *mokkav1alpha1.SGPUInventory,
	profile *mokkav1alpha1.SGPURackProfile,
) error {
	published := rack.Status.Published
	if published == nil || published.RackSpecGeneration != rack.Generation {
		return fmt.Errorf("%w: rack %q has no published state for spec generation %d",
			ErrNotPublished, rack.Name, rack.Generation)
	}
	if !publishedInventory(rack, inventory) {
		return fmt.Errorf("%w: rack %q publishes SGPUInventory %q UID %q at generation %d",
			ErrNotPublished, rack.Name, rack.Spec.InventoryRef.Name, published.InventoryRef.UID,
			published.InventoryRef.Generation)
	}
	named := published.ProfileRef
	if profile == nil || profile.Name != rack.Spec.ProfileRef.Name || profile.UID != named.UID ||
		profile.Generation != named.Generation {
		return fmt.Errorf("%w: rack %q publishes SGPURackProfile %q UID %q at generation %d",
			ErrNotPublished, rack.Name, rack.Spec.ProfileRef.Name, named.UID, named.Generation)
	}
	return nil
}

// checkReleased reports ErrNotPublished while the inventory no longer declares
// the rack, through a removed rack group or a rack count at or below its
// index, and a Node the rack binds does not show its release yet. The leader
// publishes such a rack at the inventory's new version, whose policies may no
// longer select the rack's GPUs, so a bound slot served then would lose the
// policies its Node runs with.
func checkReleased(
	rack *mokkav1alpha1.SGPURack,
	inventory *mokkav1alpha1.SGPUInventory,
	assignments map[types.UID]sgpuassignment.Assignment,
) error {
	identity := rack.Spec.Identity
	if slices.ContainsFunc(inventory.Spec.RackGroups, func(group mokkav1alpha1.RackGroup) bool {
		return group.ID == identity.RackGroup && identity.RackIndex < group.Count
	}) {
		return nil
	}

	for i := range rack.Spec.Nodes {
		ref := rack.Spec.Nodes[i].NodeRef
		if ref == nil {
			continue
		}
		if _, releasing := releaseGeneration(ref, assignments); !releasing {
			return fmt.Errorf("%w: SGPUInventory %q no longer declares rack %q, and Node %q does not show its release",
				ErrNotPublished, inventory.Name, rack.Name, ref.Name)
		}
	}
	return nil
}

// publishedInventory reports whether the inventory is the rack's, at the
// version the rack's published state names.
func publishedInventory(rack *mokkav1alpha1.SGPURack, inventory *mokkav1alpha1.SGPUInventory) bool {
	named := rack.Status.Published.InventoryRef
	return inventory != nil && inventory.Name == rack.Spec.InventoryRef.Name && inventory.UID == named.UID &&
		inventory.Generation == named.Generation
}

// publishedPolicies returns the cached runtime policies the rack's published
// state lists, at the listed generations, and reports ErrNotPublished for a
// listed policy the cache lacks or holds at another generation.
func publishedPolicies(
	rack *mokkav1alpha1.SGPURack,
	cached []*mokkav1alpha1.SGPURuntimePolicy,
) ([]*mokkav1alpha1.SGPURuntimePolicy, error) {
	byUID := make(map[types.UID]*mokkav1alpha1.SGPURuntimePolicy, len(cached))
	for _, policy := range cached {
		byUID[policy.UID] = policy
	}

	listed := rack.Status.Published.AcceptedPolicies
	policies := make([]*mokkav1alpha1.SGPURuntimePolicy, 0, len(listed))
	for _, published := range listed {
		policy, found := byUID[published.UID]
		if !found || policy.Generation != published.Generation {
			return nil, fmt.Errorf("%w: rack %q publishes SGPURuntimePolicy UID %q at generation %d",
				ErrNotPublished, rack.Name, published.UID, published.Generation)
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

// compileNodes lists the rack's slots and their GPUs in index order, so that
// the state does not depend on the order the rack stores them in: both are
// lists keyed by index, which nothing keeps sorted. A slot whose binding is
// being released lists only its Node, at the generation of the release's
// tombstone; every other slot lists its GPUs, each with its effective runtime.
// A bound slot lists its GPUs whatever its Node's annotation records: the rack
// is the authority for the binding, so a Node whose projection lags or fails
// doesn't hold back a rack that its inventory declares.
func compileNodes(
	rack *mokkav1alpha1.SGPURack,
	profile *mokkav1alpha1.SGPURackProfile,
	policies []*mokkav1alpha1.SGPURuntimePolicy,
	assignments map[types.UID]sgpuassignment.Assignment,
) ([]Slot, error) {
	slots := make([]Slot, 0, len(rack.Spec.Nodes))
	for i := range rack.Spec.Nodes {
		node := &rack.Spec.Nodes[i]
		slot := Slot{Index: node.Index, NodeRef: node.NodeRef.DeepCopy()}
		generation, releasing := releaseGeneration(node.NodeRef, assignments)
		if rack.Status.Published.Releasing(node.NodeRef) {
			generation, releasing = rack.Status.Published.ReleasingNodes[node.NodeRef.UID], true
		}
		if releasing {
			// The tombstone fences the old binding even when the Node cache lags.
			slot.NodeRef.AssignmentGeneration = generation
			slot.Releasing = true
			slots = append(slots, slot)
			continue
		}
		gpus, err := compileGPUs(rack, node, profile, policies)
		if err != nil {
			return nil, err
		}
		slot.GPUs = gpus
		slots = append(slots, slot)
	}
	slices.SortFunc(slots, func(a, b Slot) int { return cmp.Compare(a.Index, b.Index) })

	return slots, nil
}

func compileGPUs(
	rack *mokkav1alpha1.SGPURack,
	node *mokkav1alpha1.SGPURackNode,
	profile *mokkav1alpha1.SGPURackProfile,
	policies []*mokkav1alpha1.SGPURuntimePolicy,
) ([]GPU, error) {
	gpus := make([]GPU, 0, len(node.GPUs))
	for _, gpu := range node.GPUs {
		at := sgpupolicy.Coordinate{
			RackGroup: rack.Spec.Identity.RackGroup,
			RackIndex: rack.Spec.Identity.RackIndex,
			NodeIndex: node.Index,
			GPUIndex:  gpu.Index,
		}
		runtime, err := sgpupolicy.Runtime(profile, policies, at)
		if err != nil {
			return nil, fmt.Errorf("runtime of GPU %d on slot %d of rack %q: %w", gpu.Index, node.Index, rack.Name, err)
		}
		gpus = append(gpus, GPU{SGPURackGPU: gpu, Runtime: runtime})
	}
	slices.SortFunc(gpus, func(a, b GPU) int { return cmp.Compare(a.Index, b.Index) })

	return gpus, nil
}

// releaseGeneration returns the generation of the release's tombstone while a
// binding is being released: the release's first write already left the
// tombstone on the Node, above the binding's generation, and the rack still
// binds the Node. A tombstone at the binding's own generation is a rebind that
// reused it from a lagging cache, not a release.
func releaseGeneration(
	ref *mokkav1alpha1.SGPUNodeReference,
	assignments map[types.UID]sgpuassignment.Assignment,
) (int64, bool) {
	if ref == nil || ref.AssignmentGeneration < 1 {
		return 0, false
	}
	recorded, found := assignments[ref.UID]
	if !found || recorded.NodeUID != ref.UID || !recorded.Tombstone() ||
		recorded.Generation <= ref.AssignmentGeneration {
		return 0, false
	}

	return recorded.Generation, true
}
