// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SGPUInventory is a set of simulated GPU racks to distribute across nodes.
//
// +kubebuilder:validation:XValidation:rule="self.spec.rackGroups.all(g, g.node.source != 'Mokka' || size(self.metadata.name) + size(g.id) <= 56)",message="the inventory name and the ID of a rack group with node source Mokka have at most 56 characters together, so the names of the Nodes the KWOK provisioner creates fit in the kubernetes.io/hostname label"
// +genclient
// +genclient:nonNamespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,categories=mokka,shortName=sinv
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Groups",type=string,JSONPath=`.status.rackGroupsSummary`
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.capacity.nodes`
// +kubebuilder:printcolumn:name="GPUs",type=integer,JSONPath=`.status.capacity.gpus`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SGPUInventory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec defines the simulated rack groups managed by this inventory.
	Spec SGPUInventorySpec `json:"spec"`

	// +optional
	// Status reports the capacity and usage currently realized by the controller.
	Status SGPUInventoryStatus `json:"status,omitempty"`
}

// SGPUInventoryList is the list wrapper for SGPUInventory.
// +kubebuilder:object:root=true
type SGPUInventoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	// Items contains the inventories in this list.
	Items []SGPUInventory `json:"items"`
}

// SGPUInventorySpec is the desired rack composition.
type SGPUInventorySpec struct {
	// RackGroups declares homogeneous sets of racks. One group can expand to
	// many racks; the controller admits at most 64 groups across all Inventories.
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	RackGroups []RackGroup `json:"rackGroups"`
}

// RackGroup is a homogeneous group of racks sharing a profile.
//
// +kubebuilder:validation:XValidation:rule="self.node.source != 'Mokka' || !has(self.placement) || !has(self.placement.nodeSelector) || !has(self.placement.nodeSelector.matchExpressions)",message="a rack group with node source Mokka selects its Nodes by matchLabels only, which the KWOK provisioner puts on the Nodes it creates"
// +kubebuilder:validation:XValidation:rule="self.node.source != 'Mokka' || !has(self.placement) || !has(self.placement.nodeSelector) || !has(self.placement.nodeSelector.matchLabels) || ['app.kubernetes.io/managed-by', 'kubernetes.io/hostname', 'kubernetes.io/os', 'kubernetes.io/arch', 'beta.kubernetes.io/os', 'beta.kubernetes.io/arch', 'mokka.nvidia.com/inventory', 'mokka.nvidia.com/rack-group', 'mokka.nvidia.com/sgpu-node', 'nvidia.com/gpu.deploy.operands'].all(k, !(k in self.placement.nodeSelector.matchLabels))",message="a rack group with node source Mokka cannot select app.kubernetes.io/managed-by, kubernetes.io/hostname, kubernetes.io/os, kubernetes.io/arch, beta.kubernetes.io/os, beta.kubernetes.io/arch, mokka.nvidia.com/inventory, mokka.nvidia.com/rack-group, mokka.nvidia.com/sgpu-node or nvidia.com/gpu.deploy.operands, which the KWOK provisioner sets"
// +kubebuilder:validation:XValidation:rule="!has(self.node.template) || !has(self.node.template.labels) || !has(self.placement) || !has(self.placement.nodeSelector) || !has(self.placement.nodeSelector.matchLabels) || self.node.template.labels.all(k, !(k in self.placement.nodeSelector.matchLabels))",message="node template labels cannot set a label that placement selects"
type RackGroup struct {
	// ID uniquely identifies this group within its inventory.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	ID string `json:"id"`

	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	// Count is the number of racks to materialize from this group.
	Count int32 `json:"count"`

	// ProfileRef names the rack profile used to materialize each rack.
	ProfileRef ProfileReference `json:"profileRef"`

	// Node describes the Nodes of this group: their type and who creates them.
	// +optional
	// +kubebuilder:default:={}
	Node RackGroupNode `json:"node,omitzero"`

	// +optional
	// Placement optionally restricts the Nodes eligible for this rack group.
	// With node source Mokka, it selects by matchLabels only, and the KWOK
	// provisioner puts these labels on the Nodes it creates. They cannot use a
	// key that the provisioner sets: app.kubernetes.io/managed-by,
	// kubernetes.io/hostname, kubernetes.io/os, kubernetes.io/arch,
	// beta.kubernetes.io/os, beta.kubernetes.io/arch,
	// mokka.nvidia.com/inventory, mokka.nvidia.com/rack-group,
	// mokka.nvidia.com/sgpu-node, mokka.nvidia.com/node-type or
	// nvidia.com/gpu.deploy.operands.
	Placement *RackPlacement `json:"placement,omitempty"`

	// +optional
	// +listType=atomic
	// NICConfigurations select the configuration NIC slots of this group's
	// racks run, so groups sharing a rack profile can run their NICs in other
	// modes. A slot no entry names runs its profile's default configuration.
	NICConfigurations []NICConfigurationChoice `json:"nicConfigurations,omitempty"`
}

// NICConfigurationChoice selects one configuration for NIC slots of a rack
// profile. Only the choice lives here; the configuration is the profile's.
type NICConfigurationChoice struct {
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// Slots are the names of the slots that run the configuration. A slot
	// appears in one choice at most.
	Slots []string `json:"slots"`

	// +kubebuilder:validation:MinLength=1
	// Configuration is one of the configurations of every listed slot's
	// profile.
	Configuration string `json:"configuration"`
}

// The rules of RackGroupNode test even defaulted fields with has(): the API
// server also runs them on the group's default node, {}, when it creates the
// CRD.

// RackGroupNode describes the Nodes that a rack group uses.
//
// +kubebuilder:validation:XValidation:rule="!has(self.source) || self.source != 'Mokka' || (has(self.type) && self.type == 'KWOK')",message="node source Mokka requires node type KWOK"
// +kubebuilder:validation:XValidation:rule="!has(self.template) || (has(self.source) && self.source == 'Mokka')",message="node template is allowed only with node source Mokka"
type RackGroupNode struct {
	// Type is fixed for the lifetime of the rack group.
	// +optional
	// +kubebuilder:default:=CPU
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="node type is immutable"
	Type NodeType `json:"type,omitempty"`

	// Source says who creates the group's Nodes: External, for Nodes created
	// outside Mokka, such as by kwokctl or a CI harness, or Mokka, for KWOK
	// Nodes that the KWOK provisioner creates, as many as the group has slots.
	// Mokka requires type KWOK. Source is fixed for the lifetime of the rack
	// group.
	// +optional
	// +kubebuilder:default:=External
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="node source is immutable"
	Source NodeSource `json:"source,omitempty"`

	// Template shapes the Nodes that the KWOK provisioner creates. It is
	// allowed only with source Mokka. Left out, the Nodes get the defaults of
	// an empty template: KWOK's taint and 110 pods. The inventory is not
	// accepted while Kubernetes would refuse the template's labels, taints or
	// capacity on a Node.
	// +optional
	Template *NodeTemplate `json:"template,omitempty"`
}

// NodeType identifies the kind of Node simulated by a rack.
// +kubebuilder:validation:Enum=CPU;KWOK
type NodeType string

// Supported rack group node types.
const (
	NodeTypeCPU  NodeType = "CPU"
	NodeTypeKWOK NodeType = "KWOK"
)

// NodeSource identifies who creates the Nodes of a rack group.
// +kubebuilder:validation:Enum=External;Mokka
type NodeSource string

// Supported rack group node sources.
const (
	NodeSourceExternal NodeSource = "External"
	NodeSourceMokka    NodeSource = "Mokka"
)

// NodeTemplate shapes the Nodes that the KWOK provisioner creates for a rack
// group.
type NodeTemplate struct {
	// Labels are put on each Node, next to the labels that the group's
	// placement selects and the labels that Mokka sets, and cannot use their
	// keys. Mokka sets app.kubernetes.io/managed-by, kubernetes.io/hostname,
	// kubernetes.io/os, kubernetes.io/arch, beta.kubernetes.io/os,
	// beta.kubernetes.io/arch, and keys under mokka.nvidia.com/, nvidia.com/
	// and feature.node.kubernetes.io/.
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.startsWith('mokka.nvidia.com/') && !k.startsWith('nvidia.com/') && !k.startsWith('feature.node.kubernetes.io/'))",message="node template labels cannot use keys under mokka.nvidia.com/, nvidia.com/ or feature.node.kubernetes.io/, which Mokka sets"
	// +kubebuilder:validation:XValidation:rule="['app.kubernetes.io/managed-by', 'kubernetes.io/hostname', 'kubernetes.io/os', 'kubernetes.io/arch', 'beta.kubernetes.io/os', 'beta.kubernetes.io/arch'].all(k, !(k in self))",message="node template labels cannot set app.kubernetes.io/managed-by, kubernetes.io/hostname, kubernetes.io/os, kubernetes.io/arch, beta.kubernetes.io/os or beta.kubernetes.io/arch, which the KWOK provisioner sets"
	Labels map[string]string `json:"labels,omitempty"`

	// Taints are put on each Node. Left out, they default to KWOK's
	// kwok.x-k8s.io/node=fake:NoSchedule, so only Pods that tolerate it run on
	// the Nodes. An empty list leaves the Nodes untainted.
	// +optional
	// +listType=atomic
	// +kubebuilder:default:={{key: "kwok.x-k8s.io/node", value: "fake", effect: "NoSchedule"}}
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(t, t.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute'])",message="node template taints must have the effect NoSchedule, PreferNoSchedule or NoExecute"
	Taints []corev1.Taint `json:"taints,omitzero"` // omitempty would drop an empty list, and the API server would store the default

	// Capacity is each Node's capacity and allocatable for resources that the
	// rack profile doesn't define, such as pods and ephemeral-storage. It must
	// set pods, and left out, it is the kubelet's default of 110 pods. CPU and
	// memory come from the profile's node.host, and nvidia.com/ resources from
	// the KWOK data plane.
	// +optional
	// +kubebuilder:default:={pods: "110"}
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="!('cpu' in self) && !('memory' in self)",message="node template capacity cannot set cpu or memory, which come from the rack profile's node.host"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.startsWith('nvidia.com/'))",message="node template capacity cannot set nvidia.com/ resources, which the KWOK data plane publishes"
	// +kubebuilder:validation:XValidation:rule="'pods' in self && (type(self.pods) == int ? self.pods >= 1 : int(self.pods) >= 1)",message="node template capacity must set pods to a whole number of at least 1"
	Capacity map[corev1.ResourceName]resource.Quantity `json:"capacity,omitempty"` // not corev1.ResourceList: controller-gen can't put MaxProperties on it
}

// TemplateWithDefaults returns a copy of the group's node template with the
// defaults that the CRD gives the fields it leaves out. A group without a
// template gets every default, as if it had an empty one.
func (n *RackGroupNode) TemplateWithDefaults() NodeTemplate {
	var template NodeTemplate
	if n.Template != nil {
		n.Template.DeepCopyInto(&template)
	}

	// The defaults repeat the markers on NodeTemplate's fields;
	// TestTemplateWithDefaultsMatchesTheCRD keeps them equal.
	if template.Taints == nil {
		template.Taints = []corev1.Taint{{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}}
	}
	if template.Capacity == nil {
		template.Capacity = map[corev1.ResourceName]resource.Quantity{corev1.ResourcePods: *resource.NewQuantity(110, resource.DecimalSI)}
	}
	return template
}

// NodeSelector returns the group's placement Node selector, or nil when none
// is set.
func (g *RackGroup) NodeSelector() *metav1.LabelSelector {
	if g.Placement == nil {
		return nil
	}
	return (*metav1.LabelSelector)(g.Placement.NodeSelector)
}

// ProfileReference targets an SGPURackProfile by name.
type ProfileReference struct {
	// +kubebuilder:validation:MinLength=1
	// Name is the name of the SGPURackProfile to use.
	Name string `json:"name"`
}

// RackPlacement constrains which nodes a rack group may materialize on.
type RackPlacement struct {
	// +optional
	// NodeSelector restricts placement to Nodes matching these labels.
	// +kubebuilder:validation:XValidation:rule="!has(self.matchLabels) || !('mokka.nvidia.com/node-type' in self.matchLabels)",message="use node.type instead of selecting mokka.nvidia.com/node-type"
	NodeSelector *RackNodeSelector `json:"nodeSelector,omitempty"`
}

// RackNodeSelector is a Kubernetes label selector for rack group placement.
// +structType=atomic
type RackNodeSelector struct {
	// MatchLabels requires each listed label to match.
	// +optional
	MatchLabels map[string]string `json:"matchLabels,omitempty"`

	// MatchExpressions requires each listed selector requirement to match.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:items:XValidation:rule="self.key != 'mokka.nvidia.com/node-type'",message="use node.type instead of selecting mokka.nvidia.com/node-type"
	MatchExpressions []metav1.LabelSelectorRequirement `json:"matchExpressions,omitempty"`
}

// SGPUInventoryStatus is the Control Plane view of realized capacity and usage.
type SGPUInventoryStatus struct {
	// RackGroupsSummary is a comma-joined rendering of rack-group IDs.
	// +optional
	RackGroupsSummary string `json:"rackGroupsSummary,omitempty"`

	// +optional
	// Capacity is the total rack, Node, and GPU capacity realized by this inventory.
	Capacity InventoryCapacity `json:"capacity,omitempty"`

	// +optional
	// Usage summarizes requested and allocated Nodes across the inventory.
	Usage InventoryUsage `json:"usage,omitempty"`

	// +optional
	// RackGroups contains per-group capacity and usage summaries.
	// +listType=map
	// +listMapKey=id
	RackGroups []RackGroupStatus `json:"rackGroups,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// Conditions report the latest inventory acceptance and programming results.
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// InventoryCapacity is realized rack/node/GPU counts.
type InventoryCapacity struct {
	// Racks is the number of materialized racks.
	Racks int32 `json:"racks"`
	// Nodes is the number of logical Nodes across those racks.
	Nodes int32 `json:"nodes"`
	// GPUs is the number of simulated GPUs across those Nodes.
	GPUs int32 `json:"gpus"`
}

// InventoryUsage summarizes eligible placement Nodes, bound rack slots, and pending allocations.
type InventoryUsage struct {
	// RequestedNodes counts eligible Nodes matching placement selectors. Inventory totals
	// deduplicate matches across groups; per-group values count each group's matches.
	RequestedNodes int32 `json:"requestedNodes"`
	// AllocatedNodes counts rack Node slots with a live matching Kubernetes Node binding.
	AllocatedNodes int32 `json:"allocatedNodes"`
	// AvailableNodes is remaining capacity after bound rack slots, never below zero.
	AvailableNodes int32 `json:"availableNodes"`
	// PendingNodes counts eligible placement requests awaiting capacity in one matching group.
	PendingNodes int32 `json:"pendingNodes"`
}

// RackGroupStatus is the per-group Capacity + Usage projection.
type RackGroupStatus struct {
	// ID identifies the rack group summarized by this status.
	ID string `json:"id"`
	// ProfileName is the name of the profile used to materialize the group.
	ProfileName string `json:"profileName"`
	// Capacity is the realized capacity for this group.
	Capacity InventoryCapacity `json:"capacity"`
	// Usage summarizes Node allocation for this group.
	Usage InventoryUsage `json:"usage"`
}

// SGPUInventory condition types.
const (
	InventoryConditionAccepted          = "Accepted"
	InventoryConditionResolvedRefs      = "ResolvedRefs"
	InventoryConditionProgrammed        = "Programmed"
	InventoryConditionRequestsSatisfied = "RequestsSatisfied"
)
