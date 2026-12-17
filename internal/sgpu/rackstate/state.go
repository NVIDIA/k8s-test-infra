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
// SGPURack stores them. A Node's state is the same document with only its
// slot in Nodes. Readers order a Node's states by its slot's assignment
// generation first and by the rack's published generation second.
//
// A slot is the binding the rack published, which its Node may not have
// confirmed: while the cache lags a release, the rack can bind the Node at
// the generation of that release. Callers send a Node its slot only when the
// Node's assignment annotation names that slot at that exact generation.
type RackState struct {
	Rack     Rack                         `json:"rack"`
	Node     mokkav1alpha1.SGPUNode       `json:"node"`
	Software *mokkav1alpha1.SGPUSoftware  `json:"software,omitzero"`
	Nodes    []mokkav1alpha1.SGPURackNode `json:"nodes"`
}

// Rack is the rack a state describes: the profile's rack block, and the rack's
// name, UID, identity and published generation. The identity always names a
// fabric UUID and clique; they describe a fabric only when Node declares a
// GPU fabric.
type Rack struct {
	Name                string    `json:"name"`
	UID                 types.UID `json:"uid"`
	PublishedGeneration int64     `json:"publishedGeneration"`
	mokkav1alpha1.SGPURackShape
	Identity mokkav1alpha1.SGPURackIdentity `json:"identity"`
}
