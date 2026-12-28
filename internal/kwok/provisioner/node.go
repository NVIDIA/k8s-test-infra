// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

// Package provisioner creates the KWOK Nodes of the rack groups whose node
// source is Mokka.
package provisioner

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kubeletapis "k8s.io/kubelet/pkg/apis"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/allocate"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/inventory"
)

const (
	// ManagedByLabel is set to ManagedBy on the Nodes the provisioner creates,
	// which it counts and watches by that label.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// ManagedBy is the provisioner's value of ManagedByLabel.
	ManagedBy = "mokka-kwok-provisioner"

	// GPUOperandsLabel set to "false" keeps the GPU Operator from scheduling its
	// DaemonSets on a Node.
	GPUOperandsLabel = "nvidia.com/gpu.deploy.operands"

	// kwokNodeValue is the value of allocate.KWOKNodeAnnotation that KWOK's
	// default annotation selector matches.
	kwokNodeValue = "fake"
	// kubeletVersion is the kubelet version that KWOK's own Node templates
	// report.
	kubeletVersion = "fake"
)

// ErrInvalidHost reports a rack profile whose node.host can't shape a KWOK
// Node: it lacks the CPU architecture, the CPU cores or the memory, or its
// architecture isn't a valid label value.
var ErrInvalidHost = errors.New("the KWOK provisioner takes a Node's CPU architecture, CPU cores and memory from the rack profile's node.host")

// NewNode returns the Node that the KWOK provisioner creates for group, a rack
// group of inv whose node source is Mokka and whose racks use profile. The
// Node is named after the inventory, the rack group and suffix, which the caller
// picks at random and picks again when the name is taken.
func NewNode(inv *mokkav1alpha1.SGPUInventory, group *mokkav1alpha1.RackGroup, profile *mokkav1alpha1.SGPURackProfile, suffix string) (*corev1.Node, error) {
	hostCapacity, architecture, err := nodeShape(profile)
	if err != nil {
		return nil, err
	}

	name := inv.Name + "-" + group.ID + "-" + suffix
	template := group.Node.TemplateWithDefaults()

	labels := map[string]string{}
	maps.Copy(labels, template.Labels)
	maps.Copy(labels, map[string]string{
		ManagedByLabel:               ManagedBy,
		inventory.InventoryNameLabel: inv.Name,
		inventory.RackGroupLabel:     group.ID,
		allocate.EligibleNodeLabel:   "true",
		allocate.NodeTypeLabel:       string(mokkav1alpha1.NodeTypeKWOK),
		GPUOperandsLabel:             "false",
		corev1.LabelHostname:         name,
		corev1.LabelOSStable:         string(corev1.Linux),
		corev1.LabelArchStable:       architecture,
		// Kubelets still set the deprecated beta labels.
		kubeletapis.LabelOS:   string(corev1.Linux),
		kubeletapis.LabelArch: architecture,
	})

	capacity := corev1.ResourceList(template.Capacity)
	maps.Copy(capacity, hostCapacity)

	return &corev1.Node{
		Name:        name,
		Labels:      labels,
		Annotations: map[string]string{allocate.KWOKNodeAnnotation: kwokNodeValue},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion:         mokkav1alpha1.GroupVersion.String(),
			Kind:               "SGPUInventory",
			Name:               inv.Name,
			UID:                inv.UID,
			BlockOwnerDeletion: new(false),
		}},
		Spec: corev1.NodeSpec{Taints: template.Taints},
		Status: corev1.NodeStatus{
			Capacity:    capacity,
			Allocatable: capacity.DeepCopy(), // no kubelet reserves any of it
			NodeInfo: corev1.NodeSystemInfo{
				Architecture:    architecture,
				OperatingSystem: string(corev1.Linux),
				KubeletVersion:  kubeletVersion,
			},
		},
	}, nil
}

// nodeShape returns the CPU and memory capacity and the architecture of each
// Node of profile's racks.
func nodeShape(profile *mokkav1alpha1.SGPURackProfile) (corev1.ResourceList, string, error) {
	var cpu mokkav1alpha1.HostCPU
	var memory resource.Quantity
	if host := profile.Spec.Node.Host; host != nil {
		if host.CPU != nil {
			cpu = *host.CPU
		}
		if host.Memory != nil {
			memory = host.Memory.Capacity
		}
	}

	var missing []string
	// Without an architecture, KWOK's node stage reports amd64, even for a
	// Grace host.
	if cpu.Architecture == "" {
		missing = append(missing, "node.host.cpu.architecture")
	}
	if cpu.Cores <= 0 {
		missing = append(missing, "node.host.cpu.cores")
	}
	if memory.Sign() <= 0 {
		missing = append(missing, "node.host.memory")
	}
	if len(missing) > 0 {
		return nil, "", fmt.Errorf("rack profile %s sets no %s: %w", profile.Name, strings.Join(missing, " or "), ErrInvalidHost)
	}
	if msgs := validation.IsValidLabelValue(cpu.Architecture); len(msgs) > 0 {
		return nil, "", fmt.Errorf("rack profile %s sets node.host.cpu.architecture to %q, which can't be a Node's %s label: %s: %w",
			profile.Name, cpu.Architecture, corev1.LabelArchStable, strings.Join(msgs, "; "), ErrInvalidHost)
	}

	capacity := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(int64(cpu.Cores), resource.DecimalSI),
		corev1.ResourceMemory: memory.DeepCopy(),
	}
	return capacity, cpu.Architecture, nil
}
