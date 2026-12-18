// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package controller

import (
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	sgpumetadata "github.com/NVIDIA/k8s-test-infra/internal/sgpu/metadata"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

// ErrRackNotFound reports that the replica caches no rack under the requested
// name and UID: the rack is unknown, or it was recreated and the reader and
// the replica know different instances of it.
var ErrRackNotFound = errors.New("no rack with this name and UID")

// ErrRackNotReady reports that the replica's caches lag what the rack's state
// needs. A reader retries, at this replica or at another one.
var ErrRackNotReady = errors.New("rack state is not ready on this replica")

// RackStateRequest names the exact rack a reader asks for, and the lowest
// published generation it accepts.
type RackStateRequest struct {
	Name                   string
	UID                    types.UID
	MinPublishedGeneration int64
}

// RackState compiles the requested rack's state from this replica's caches;
// the leader and a standby serve alike. It serves the rack only while the
// cache holds it at or above the requested published generation, with every
// input version its published state names. Otherwise it reports
// ErrRackNotReady, or ErrRackNotFound for a rack it caches under no such name
// and UID.
func (c *Controller) RackState(request RackStateRequest) (rackstate.RackState, error) {
	if request.Name == "" || request.UID == "" {
		return rackstate.RackState{}, errors.New("rack state requires an exact rack name and UID")
	}
	if c == nil || !c.CacheReady() || c.rackStates == nil {
		return rackstate.RackState{}, fmt.Errorf("%w: %w", ErrRackNotReady, ErrCacheNotReady)
	}
	return c.rackStates.compile(request)
}

// rackStateView compiles rack states from a replica's informer caches. It
// needs no event handlers, so a standby replica serves what the leader does.
type rackStateView struct {
	racks   cache.Indexer
	runtime *runtimePolicyView
	// nodes are the stores of both Node informers: the eligible Nodes, and
	// the Nodes that lost mokka.nvidia.com/sgpu-node=true but still carry an
	// assignment annotation.
	nodes []cache.Store
}

func (v *rackStateView) compile(request RackStateRequest) (rackstate.RackState, error) {
	rack, err := v.rack(request)
	if err != nil {
		return rackstate.RackState{}, err
	}

	published := rack.Status.Published
	if published == nil || published.Generation < request.MinPublishedGeneration {
		return rackstate.RackState{}, fmt.Errorf("%w: rack %q is not published at generation %d or above",
			ErrRackNotReady, rack.Name, request.MinPublishedGeneration)
	}

	input, err := v.input(rack)
	if err != nil {
		return rackstate.RackState{}, err
	}
	state, err := rackstate.Compile(input)
	if errors.Is(err, rackstate.ErrNotPublished) {
		return rackstate.RackState{}, fmt.Errorf("%w: %w", ErrRackNotReady, err)
	}
	if err != nil {
		return rackstate.RackState{}, fmt.Errorf("compile rack %q: %w", rack.Name, err)
	}
	return state, nil
}

// rack returns the cached rack of the requested name and UID.
func (v *rackStateView) rack(request RackStateRequest) (*mokkav1alpha1.SGPURack, error) {
	object, exists, err := v.racks.GetByKey(request.Name)
	if err != nil {
		return nil, fmt.Errorf("get rack %q from cache: %w", request.Name, err)
	}
	if !exists {
		return nil, fmt.Errorf("%w: rack %q", ErrRackNotFound, request.Name)
	}
	rack, ok := object.(*mokkav1alpha1.SGPURack)
	if !ok {
		return nil, fmt.Errorf("rack cache contained %T", object)
	}
	if rack.UID != request.UID {
		return nil, fmt.Errorf("%w: rack %q has UID %q, not %q", ErrRackNotFound, request.Name, rack.UID, request.UID)
	}
	return rack, nil
}

// input gathers what the rack's state is compiled from. An inventory or
// profile missing from the cache stays nil, and the compiler refuses it.
func (v *rackStateView) input(rack *mokkav1alpha1.SGPURack) (rackstate.Input, error) {
	inventory, err := v.runtime.inventories.Get(rack.Spec.InventoryRef.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return rackstate.Input{}, fmt.Errorf("get inventory %q from cache: %w", rack.Spec.InventoryRef.Name, err)
	}
	profile, err := v.runtime.profiles.Get(rack.Spec.ProfileRef.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return rackstate.Input{}, fmt.Errorf("get profile %q from cache: %w", rack.Spec.ProfileRef.Name, err)
	}
	policies, err := v.runtime.targeting(rack.Spec.InventoryRef.Name)
	if err != nil {
		return rackstate.Input{}, err
	}

	assignments := make(map[types.UID]sgpuassignment.Assignment, len(rack.Spec.Nodes))
	for i := range rack.Spec.Nodes {
		ref := rack.Spec.Nodes[i].NodeRef
		if ref == nil {
			continue
		}
		assignment, found, err := v.nodeAssignment(ref)
		if err != nil {
			return rackstate.Input{}, err
		}
		if found {
			assignments[ref.UID] = assignment
		}
	}

	return rackstate.Input{
		Rack: rack, Inventory: inventory, Profile: profile, Policies: policies, Assignments: assignments,
	}, nil
}

// nodeAssignment returns the newest assignment annotation that a cached copy
// of the exact Node carries. While a Node moves from one Node watch to the
// other, both stores can hold a copy for a moment. The annotations published
// for one Node UID have increasing generations, so the higher one is newer.
func (v *rackStateView) nodeAssignment(
	ref *mokkav1alpha1.SGPUNodeReference,
) (sgpuassignment.Assignment, bool, error) {
	var newest sgpuassignment.Assignment
	found := false
	for _, store := range v.nodes {
		node, err := cachedNode(store, ref.Name)
		if err != nil {
			return sgpuassignment.Assignment{}, false, err
		}
		if node == nil || node.UID != ref.UID || node.Annotations[sgpumetadata.AssignmentAnnotation] == "" {
			continue
		}

		// A value this version can't read shows no release; the leader
		// reports it as a metadata conflict on the Node.
		assignment, err := sgpuassignment.DecodeAssignment(node.Annotations[sgpumetadata.AssignmentAnnotation])
		if err != nil || assignment.NodeUID != ref.UID {
			continue
		}
		if !found || assignment.Generation > newest.Generation {
			newest, found = assignment, true
		}
	}
	return newest, found, nil
}

// cachedNode returns the store's copy of the named Node, or nil.
func cachedNode(store cache.Store, name string) (*corev1.Node, error) {
	object, exists, err := store.GetByKey(name)
	if err != nil {
		return nil, fmt.Errorf("get Node %q from cache: %w", name, err)
	}
	if !exists {
		return nil, nil
	}
	node, ok := object.(*corev1.Node)
	if !ok {
		return nil, fmt.Errorf("Node cache contained %T", object)
	}
	return node, nil
}
