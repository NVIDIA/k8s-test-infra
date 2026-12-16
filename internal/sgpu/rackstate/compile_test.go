// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestCompileRefusesInputsThePublishedStateDoesNotName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*mokkav1alpha1.SGPURack, *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile
	}{
		{
			name: "an unpublished rack",
			mutate: func(rack *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				rack.Status.Published = nil
				return profile
			},
		},
		{
			name: "a spec the published state does not cover",
			mutate: func(rack *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				rack.Generation++
				return profile
			},
		},
		{
			name: "no profile",
			mutate: func(*mokkav1alpha1.SGPURack, *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				return nil
			},
		},
		{
			name: "another profile name",
			mutate: func(_ *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				profile.Name = "other"
				return profile
			},
		},
		{
			name: "a profile recreated under another UID",
			mutate: func(_ *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				profile.UID = "other-uid"
				return profile
			},
		},
		{
			name: "a profile edited after the publication",
			mutate: func(_ *mokkav1alpha1.SGPURack, profile *mokkav1alpha1.SGPURackProfile) *mokkav1alpha1.SGPURackProfile {
				profile.Generation++
				return profile
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rack, profile := publishedRack(t, "a100-pcie", 1)
			_, err := rackstate.Compile(rack, tt.mutate(rack, profile))

			require.ErrorIs(t, err, rackstate.ErrNotPublished)
		})
	}
}

func TestCompileRefusesNoRack(t *testing.T) {
	t.Parallel()

	_, profile := publishedRack(t, "a100-pcie", 1)
	_, err := rackstate.Compile(nil, profile)

	require.Error(t, err)
	require.NotErrorIs(t, err, rackstate.ErrNotPublished, "a rack the reader can't find is unknown, not unpublished")
}

func TestCompileDescribesTheRackInTheProfilesTerms(t *testing.T) {
	t.Parallel()

	rack, profile := publishedRack(t, "gb300-nvl72", 2)
	state, err := rackstate.Compile(rack, profile)
	require.NoError(t, err)

	require.Equal(t, rackstate.Rack{
		Name:                rack.Name,
		UID:                 rack.UID,
		PublishedGeneration: rack.Status.Published.Generation,
		SGPURackShape:       profile.Spec.Rack,
		Identity:            rack.Spec.Identity,
	}, state.Rack)
	require.Equal(t, profile.Spec.Node, state.Node, "the node is the profile's")
	require.Equal(t, profile.Spec.Software, state.Software, "the software is the profile's")
	require.Equal(t, rack.Spec.Nodes, state.Nodes, "every slot is the rack's, bound or free")
}

func TestCompileCarriesTheGPUFabricOnlyWhenTheProfileDeclaresOne(t *testing.T) {
	t.Parallel()

	rack, profile := publishedRack(t, "gb300-nvl72", 1)
	state, err := rackstate.Compile(rack, profile)
	require.NoError(t, err)
	require.NotNil(t, state.Node.Topology.GPUFabric)

	profile.Spec.Node.Topology.GPUFabric = nil
	state, err = rackstate.Compile(rack, profile)
	require.NoError(t, err)
	require.Nil(t, state.Node.Topology.GPUFabric, "a profile without gpuFabric gives the rack no GPU fabric")
}

func TestCompileSharesNoMemoryWithItsInputs(t *testing.T) {
	t.Parallel()

	rack, profile := publishedRack(t, "gb300-nvl72", 2)
	rackBefore, profileBefore := rack.DeepCopy(), profile.DeepCopy()
	state, err := rackstate.Compile(rack, profile)
	require.NoError(t, err)

	state.Rack.Identity.FabricUUID = "changed"
	state.Software.DriverVersion = "changed"
	state.Node.GPUs.Model.ProductName = "changed"
	state.Node.GPUs.Clocks.Supported[0].GraphicsMHz[0] = 1
	state.Node.GPUs.Capabilities.Attributes["nvidia.com/tensor-precisions"].Strings[0] = "changed"
	state.Node.Host.CPU.Cores = 1
	state.Node.Topology.GPUSlots[0].PCIAddress = "changed"
	state.Node.Topology.GPUFabric.Domain.GPUCount = 1
	state.Nodes[0].NodeRef.Name = "changed"
	state.Nodes[0].GPUs[0].UUID = "changed"

	require.Equal(t, rackBefore, rack)
	require.Equal(t, profileBefore, profile)
}

func TestCompileDoesNotDependOnTheStoredOrder(t *testing.T) {
	t.Parallel()

	rack, profile := publishedRack(t, "l40s", 1)
	inIndexOrder := rack.DeepCopy().Spec.Nodes

	slices.Reverse(rack.Spec.Nodes)
	for i := range rack.Spec.Nodes {
		slices.Reverse(rack.Spec.Nodes[i].GPUs)
	}
	state, err := rackstate.Compile(rack, profile)
	require.NoError(t, err)

	require.Equal(t, inIndexOrder, state.Nodes, "the slots and their GPUs come out in index order")
}
