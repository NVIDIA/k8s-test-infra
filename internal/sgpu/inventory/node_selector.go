// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package inventory

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

const (
	// ManagedByLabel is KWOKProvisioner on the Nodes that the KWOK provisioner
	// creates. InventoryNameLabel and RackGroupLabel then name the rack group
	// that such a Node is for.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// KWOKProvisioner is the KWOK provisioner's value of ManagedByLabel.
	KWOKProvisioner = "mokka-kwok-provisioner"
)

// BuildNodeSelector returns the selector of the Nodes that inv's rack group can
// bind. A rack group with node source Mokka binds the Nodes that the KWOK
// provisioner created for it. No other rack group binds those, whatever its
// placement selects.
func BuildNodeSelector(inv *mokkav1alpha1.SGPUInventory, group mokkav1alpha1.RackGroup) *metav1.LabelSelector {
	if group.Node.Source == mokkav1alpha1.NodeSourceMokka {
		return &metav1.LabelSelector{MatchLabels: map[string]string{
			ManagedByLabel:     KWOKProvisioner,
			InventoryNameLabel: inv.Name,
			RackGroupLabel:     group.ID,
		}}
	}

	selector := &metav1.LabelSelector{}
	if placement := group.NodeSelector(); placement != nil {
		placement.DeepCopyInto(selector)
	}
	selector.MatchExpressions = append(selector.MatchExpressions, metav1.LabelSelectorRequirement{
		Key:      ManagedByLabel,
		Operator: metav1.LabelSelectorOpNotIn,
		Values:   []string{KWOKProvisioner},
	})

	return selector
}
