// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// SGPURack is the controller-owned materialization of one inventory rack.
// Its controller owner reference identifies the inventory pinned by
// spec.inventoryRef.
//
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,categories=mokka,shortName=sgpur
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Inventory",type=string,JSONPath=`.spec.inventoryRef.name`
// +kubebuilder:printcolumn:name="Rack Group",type=string,JSONPath=`.spec.identity.rackGroup`
// +kubebuilder:printcolumn:name="Rack",type=integer,JSONPath=`.spec.identity.rackIndex`
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.profileRef.name`
// +kubebuilder:printcolumn:name="Assigned",type=integer,JSONPath=`.status.assignedNodes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SGPURack struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is the rendered rack definition and its logical Node bindings.
	Spec SGPURackSpec `json:"spec"`

	// +optional
	// Status summarizes the rack's durable Node assignments.
	Status SGPURackStatus `json:"status,omitempty"`
}

// InventoryOwner returns the rack's controller reference when it names an
// SGPUInventory, and nil otherwise.
func (r *SGPURack) InventoryOwner() *metav1.OwnerReference {
	owner := metav1.GetControllerOf(r)
	if owner == nil || owner.APIVersion != GroupVersion.String() || owner.Kind != "SGPUInventory" {
		return nil
	}
	return owner
}

// OwnerMatchesInventoryRef reports whether the controlling SGPUInventory is
// the exact instance pinned by spec.inventoryRef.
func (r *SGPURack) OwnerMatchesInventoryRef() bool {
	owner := r.InventoryOwner()
	return owner != nil && owner.Name != "" && owner.UID != "" &&
		owner.Name == r.Spec.InventoryRef.Name && owner.UID == r.Spec.InventoryRef.UID
}

// SGPURackList is the list wrapper for SGPURack.
// +kubebuilder:object:root=true
type SGPURackList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// Items contains the racks in this list.
	Items []SGPURack `json:"items"`
}

// SGPURackSpec is a rendered rack with durable logical Node bindings.
type SGPURackSpec struct {
	// NodeType is inherited from the inventory rack group.
	// +optional
	// +kubebuilder:default:=CPU
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="node type is immutable"
	NodeType NodeType `json:"nodeType,omitempty"`

	// InventoryRef pins ownership to an exact inventory instance so a
	// same-name replacement cannot inherit this rack.
	InventoryRef SGPURackInventoryReference `json:"inventoryRef"`

	// ProfileRef records the exact profile revision used to render the rack.
	ProfileRef SGPURackProfileReference `json:"profileRef"`

	// Identity is the stable coordinate used by agents and topology consumers.
	Identity SGPURackIdentity `json:"identity"`

	// Nodes retain stable device identities while Kubernetes Node assignments
	// change. Fabric and network capabilities remain in the referenced profile.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1024
	// +listType=map
	// +listMapKey=index
	Nodes []SGPURackNode `json:"nodes"`
}

// NodeByIndex returns the logical Node with the given index, or nil when the
// rack has none.
func (s *SGPURackSpec) NodeByIndex(index int32) *SGPURackNode {
	for i := range s.Nodes {
		if s.Nodes[i].Index == index {
			return &s.Nodes[i]
		}
	}
	return nil
}

// WithoutBindings returns a copy of the spec with every Kubernetes Node
// binding cleared, leaving only the rendered rack.
func (s *SGPURackSpec) WithoutBindings() *SGPURackSpec {
	unbound := s.DeepCopy()

	for i := range unbound.Nodes {
		unbound.Nodes[i].NodeRef = nil
	}

	return unbound
}

// GPUCount returns the number of GPUs rendered across all logical Nodes.
func (s *SGPURackSpec) GPUCount() int {
	count := 0

	for i := range s.Nodes {
		count += len(s.Nodes[i].GPUs)
	}

	return count
}

// SGPURackInventoryReference pins a rack to an exact inventory instance.
// +kubebuilder:validation:XValidation:rule="size(self.uid) > 0",message="uid must not be empty"
type SGPURackInventoryReference struct {
	// +kubebuilder:validation:MinLength=1
	// Name is the inventory name.
	Name string `json:"name"`

	// UID pins the reference to the exact inventory instance.
	UID types.UID `json:"uid"`
}

// SGPURackProfileReference pins rendered data to an exact profile revision.
// +kubebuilder:validation:XValidation:rule="size(self.uid) > 0",message="uid must not be empty"
type SGPURackProfileReference struct {
	// +kubebuilder:validation:MinLength=1
	// Name is the profile name.
	Name string `json:"name"`

	// UID pins the reference to the exact profile instance.
	UID types.UID `json:"uid"`

	// +kubebuilder:validation:Minimum=1
	// Generation records the profile generation used for rendering.
	Generation int64 `json:"generation"`

	// Revision identifies the rendered profile content, independent of its name.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Revision string `json:"revision"`
}

// SGPURackIdentity contains deterministic rack coordinates and fabric identity.
type SGPURackIdentity struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Format=dns1123Label
	// RackGroup is the rack-group identifier within the source inventory.
	RackGroup string `json:"rackGroup"`

	// +kubebuilder:validation:Minimum=0
	// RackIndex is the zero-based rack index within its group.
	RackIndex int32 `json:"rackIndex"`

	// +kubebuilder:validation:Format=uuid
	// FabricUUID identifies the fabric domain associated with the rack.
	FabricUUID string `json:"fabricUUID"`

	// CliqueID is reserved for future multi-clique layouts and remains zero.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=0
	CliqueID int32 `json:"cliqueID"`
}

// SGPURackNode is one logical Node and its optional Kubernetes Node binding.
type SGPURackNode struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1023
	// Index is the zero-based logical Node index within the rack.
	Index int32 `json:"index"`

	// NodeRef is absent while the logical Node is unbound. Its UID distinguishes
	// a replacement Kubernetes Node that reuses the same name.
	// +optional
	NodeRef *SGPUNodeReference `json:"nodeRef,omitempty"`

	// GPUs are rendered once for the logical Node and do not depend on its binding.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=index
	GPUs []SGPURackGPU `json:"gpus"`
}

// BoundTo reports whether the logical Node is bound to the exact Kubernetes
// Node instance with the given name and UID.
func (n *SGPURackNode) BoundTo(name string, uid types.UID) bool {
	return n.NodeRef != nil && n.NodeRef.Name == name && n.NodeRef.UID == uid
}

// SGPUNodeReference identifies an exact Kubernetes Node instance.
// +kubebuilder:validation:XValidation:rule="size(self.uid) > 0",message="uid must not be empty"
type SGPUNodeReference struct {
	// +kubebuilder:validation:MinLength=1
	// Name is the Kubernetes Node name.
	Name string `json:"name"`

	// UID distinguishes this Node instance from a replacement with the same name.
	UID types.UID `json:"uid"`

	// AssignmentGeneration is this binding's generation in the Node's
	// assignment annotation. It grows each time this Node UID is bound, moved,
	// or released, so readers can tell a newer assignment from an older one.
	// Bindings recorded before assignment generations have none.
	// +optional
	// +kubebuilder:validation:Minimum=1
	AssignmentGeneration int64 `json:"assignmentGeneration,omitempty"`
}

// SGPURackGPU contains deterministic identity and structural placement.
type SGPURackGPU struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=63
	// Index is the zero-based GPU index within the logical Node.
	Index int32 `json:"index"`

	// +kubebuilder:validation:Pattern=`^GPU-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	// UUID is the stable GPU identifier.
	UUID string `json:"uuid"`

	// +kubebuilder:validation:MinLength=1
	// Serial is the GPU serial number.
	Serial string `json:"serial"`

	// +kubebuilder:validation:Minimum=0
	// MinorNumber is the device minor number exposed to workloads.
	MinorNumber int32 `json:"minorNumber"`

	// +kubebuilder:validation:Pattern=`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`
	// PCIAddress is the GPU's PCI bus address.
	PCIAddress string `json:"pciAddress"`

	// +kubebuilder:validation:Pattern=`^pci[0-9a-f]{4}:[0-9a-f]{2}$`
	// RootComplex identifies the PCI root complex connected to the GPU.
	RootComplex string `json:"rootComplex"`

	// +kubebuilder:validation:Minimum=0
	// NUMANode is the host NUMA node associated with the GPU.
	NUMANode int32 `json:"numaNode"`

	// +kubebuilder:validation:Minimum=0
	// HostProcessorIndex is the host CPU index associated with the GPU.
	HostProcessorIndex int32 `json:"hostProcessorIndex"`
}

// SGPURackStatus summarizes durable logical Node assignments.
type SGPURackStatus struct {
	// ObservedGeneration is the latest spec generation reflected by this status.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// AssignedNodes is the number of logical Nodes with an exact Kubernetes
	// Node binding.
	// +optional
	// +kubebuilder:validation:Minimum=0
	AssignedNodes int32 `json:"assignedNodes,omitempty"`

	// Published identifies the rack state that control-plane replicas may
	// serve: its generation and the exact inputs it was computed from. It does
	// not record which node daemons applied that state. It is absent until the
	// control plane first publishes the rack's state.
	// +optional
	Published *SGPURackPublication `json:"published,omitempty"`

	// UnpublishedReleases records KWOK release generations by Node UID while
	// the rack has no publication. The first publication takes over these releases.
	// +optional
	UnpublishedReleases map[types.UID]int64 `json:"unpublishedReleases,omitempty"`

	// Conditions report whether the rendered assignment is ready for agents.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// Releasing reports whether the rack has a pending release for this binding.
func (s *SGPURackStatus) Releasing(ref *SGPUNodeReference) bool {
	return s.Published.Releasing(ref) || ref != nil && s.UnpublishedReleases[ref.UID] == ref.AssignmentGeneration+1
}

// RackConditionReady reports whether the rack assignment is ready for use.
const RackConditionReady = "Ready"

// SGPURackPublication is a rack's published generation and its dependency
// manifest: the exact rack, inventory, profile, and accepted-policy revisions
// the published state was computed from. It holds no runtime state itself.
type SGPURackPublication struct {
	// Generation grows whenever a binding in the rack or an input in its
	// manifest changes. Readers order a Node's rack state by the Node's
	// assignment generation first and by this generation second. If this
	// published state is lost, the generation starts again at 1.
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`

	// ReleasingNodes records the release generation of each KWOK Node whose
	// slot is being released, keyed by Node UID. Its slot retains the name and
	// binding generation until the data plane has withdrawn its labels.
	// +optional
	ReleasingNodes map[types.UID]int64 `json:"releasingNodes,omitempty"`

	// RackSpecGeneration is the rack metadata.generation the state was
	// computed from.
	// +kubebuilder:validation:Minimum=1
	RackSpecGeneration int64 `json:"rackSpecGeneration"`

	// InventoryRef is the inventory revision the state was computed from.
	InventoryRef SGPURackDependency `json:"inventoryRef"`

	// ProfileRef is the profile revision the state was computed from.
	ProfileRef SGPURackProfileDependency `json:"profileRef"`

	// AcceptedPolicies are the accepted runtime policies that apply to the
	// rack, at the revisions the state was computed from. Readers apply these
	// policies and no others.
	// +optional
	// +listType=map
	// +listMapKey=uid
	AcceptedPolicies []SGPURackDependency `json:"acceptedPolicies,omitempty"`
}

// Releasing reports whether this publication releases the exact slot binding.
func (p *SGPURackPublication) Releasing(ref *SGPUNodeReference) bool {
	return p != nil && ref != nil && p.ReleasingNodes[ref.UID] == ref.AssignmentGeneration+1
}

// SGPURackDependency pins an input of a rack's published state to an exact
// object revision.
// +kubebuilder:validation:XValidation:rule="size(self.uid) > 0",message="uid must not be empty"
type SGPURackDependency struct {
	// UID identifies the exact object instance.
	UID types.UID `json:"uid"`

	// Generation is the object's metadata.generation.
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`
}

// SGPURackProfileDependency pins a rack's published state to an exact profile
// revision.
// +kubebuilder:validation:XValidation:rule="size(self.uid) > 0",message="uid must not be empty"
type SGPURackProfileDependency struct {
	// UID identifies the exact profile instance.
	UID types.UID `json:"uid"`

	// Generation is the profile's metadata.generation.
	// +kubebuilder:validation:Minimum=1
	Generation int64 `json:"generation"`

	// Revision identifies the rendered profile content.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Revision string `json:"revision"`
}
