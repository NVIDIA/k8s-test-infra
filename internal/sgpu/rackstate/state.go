// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package rackstate compiles a rack's state: what the GPUs of its Nodes
// report, from the rack and the profile version its published state names.
// The state uses the domain's declarative terms, the same types the profile
// and the rack declare, so a rack's state and a Node's state are one schema.
// The node daemon and the KWOK data plane both read it, so Nodes bound to
// slots of the same profile get the same facts.
package rackstate

import (
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// APIVersion is the version of the state's JSON types, which the responses
// that carry a rack's state name.
const APIVersion = "v1alpha1"

// RackState is the compiled state of a rack in the profile's terms: the rack,
// the node and software its profile declares, and the rack's slots as
// SGPURack stores them, each GPU with its effective runtime. A Node's state is
// the same document with only its slot in Nodes. Readers order a Node's states
// by its slot's assignment generation first and by the rack's published
// generation second.
//
// A slot is the binding the rack published, which its Node may not have
// confirmed: while the cache lags a release, the rack can bind the Node at
// the generation of that release. Callers send a Node its slot only when the
// Node's assignment annotation names that slot at that exact generation.
type RackState struct {
	Rack     Rack                        `json:"rack"`
	Node     mokkav1alpha1.SGPUNode      `json:"node"`
	Software *mokkav1alpha1.SGPUSoftware `json:"software,omitzero"`
	Nodes    []Slot                      `json:"nodes"`
}

// Slot is one logical Node slot as SGPURack stores it. A slot whose binding is
// being released lists only its Node, marked releasing, so a reader removes
// what it published for the Node before the control plane frees the slot. Its
// NodeRef then carries the generation of the release's tombstone, above the
// binding's, so readers order it after the bound state it ends.
type Slot struct {
	Index     int32                            `json:"index"`
	NodeRef   *mokkav1alpha1.SGPUNodeReference `json:"nodeRef,omitempty"`
	Releasing bool                             `json:"releasing,omitzero"`
	GPUs      []GPU                            `json:"gpus,omitzero"`
}

// GPU is one GPU as SGPURack stores it, with its effective runtime: the
// profile's default runtime with the published runtime policies applied. The
// DeepCopy it gets from SGPURackGPU copies only the rack's part.
type GPU struct {
	mokkav1alpha1.SGPURackGPU
	Runtime mokkav1alpha1.RuntimeState `json:"runtime,omitzero"`
}

// Rack is the rack a state describes: the profile's rack block, and the rack's
// name, UID, identity and published generation. The identity's fabric UUID
// and clique describe a fabric only when Node declares a GPU fabric.
type Rack struct {
	Name                string    `json:"name"`
	UID                 types.UID `json:"uid"`
	PublishedGeneration int64     `json:"publishedGeneration"`
	mokkav1alpha1.SGPURackShape
	Identity mokkav1alpha1.SGPURackIdentity `json:"identity"`
}
