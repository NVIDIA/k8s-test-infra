// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package policy

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

func TestEvaluationRuntimeComposesAcceptedPoliciesFieldByField(t *testing.T) {
	t.Parallel()

	training := []string{"training"}
	evaluation := mustEvaluate(t, "dev", testInventory(), testProfiles(), []*mokkav1alpha1.SGPURuntimePolicy{
		testPolicy("inventory-warm", 1, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(50)),
		testPolicy("training-unpowered", 2, mokkav1alpha1.PolicyTargetRef{RackGroups: training},
			&mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
				Power: &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: ptr.To[int64](0)},
			}}),
		testPolicy("rack-1-hot", 3, mokkav1alpha1.PolicyTargetRef{RackGroups: training, RackIndexes: []int32{1}}, gpuCelsius(70)),
		testPolicy("gpu-2-failed", 4, mokkav1alpha1.PolicyTargetRef{RackGroups: training, GPUIndexes: []int32{2}}, failedGPU()),
		testPolicy("node-0-ecc-off", 5, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{0}},
			&mokkav1alpha1.RuntimeState{Modes: &mokkav1alpha1.RuntimeModes{ECC: "Disabled"}}),
		testPolicy("inventory-conflicted", 6, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(99)),
	})
	require.Equal(t, Conflicted, outcomes(evaluation)["inventory-conflicted"])

	state := func(
		device mokkav1alpha1.DeviceState, celsius int32, milliwatts int64, ecc string,
	) mokkav1alpha1.RuntimeState {
		want := testDefaults()
		want.DeviceState = device
		want.Telemetry.Temperature.GPUCelsius = ptr.To(celsius)
		want.Telemetry.Power.DrawMilliWatts = ptr.To(milliwatts)
		if ecc != "" {
			want.Modes = &mokkav1alpha1.RuntimeModes{ECC: ecc}
		}
		return *want
	}
	healthy, failed := mokkav1alpha1.DeviceStateHealthy, mokkav1alpha1.DeviceStateFailed
	tests := []struct {
		name string
		at   Coordinate
		want mokkav1alpha1.RuntimeState
	}{
		{
			name: "inventory scope overrides the profile defaults",
			at:   Coordinate{RackGroup: "inference", RackIndex: 0, NodeIndex: 1, GPUIndex: 2},
			want: state(healthy, 50, 175000, ""),
		},
		{
			name: "narrower scopes override only the fields they set, explicit zero included",
			at:   Coordinate{RackGroup: "training", RackIndex: 1, NodeIndex: 1, GPUIndex: 0},
			want: state(healthy, 70, 0, ""),
		},
		{
			name: "GPU scope applies only to the GPUs it selects",
			at:   Coordinate{RackGroup: "training", RackIndex: 0, NodeIndex: 1, GPUIndex: 2},
			want: state(failed, 50, 0, ""),
		},
		{
			name: "every accepted policy that selects the GPU contributes its fields",
			at:   Coordinate{RackGroup: "training", RackIndex: 1, NodeIndex: 0, GPUIndex: 2},
			want: state(failed, 70, 0, "Disabled"),
		},
		{
			name: "broad policies reach a retiring rack beyond the declared count",
			at:   Coordinate{RackGroup: "training", RackIndex: 7, NodeIndex: 1, GPUIndex: 0},
			want: state(healthy, 50, 0, ""),
		},
		{
			name: "rack group the inventory no longer declares keeps the profile defaults",
			at:   Coordinate{RackGroup: "retired", RackIndex: 0, NodeIndex: 0, GPUIndex: 0},
			want: *testDefaults(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, mustRuntime(t, evaluation, testDefaults(), tt.at))
		})
	}

	require.Equal(t, *gpuCelsius(50), mustRuntime(t, evaluation, nil, Coordinate{RackGroup: "inference", NodeIndex: 1}),
		"without profile defaults the policies alone make up the state")
}

func TestEvaluationAppliedListsSelectingPoliciesInOverrideOrder(t *testing.T) {
	t.Parallel()

	gpu := testPolicy("gpu-2-failed", 1, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{2}}, failedGPU())
	inventory := testPolicy("inventory-warm", 2, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(50))
	rackGroup := testPolicy("training-hot", 3, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"training"}}, hotGPU())
	conflicted := testPolicy("inventory-cool", 4, mokkav1alpha1.PolicyTargetRef{}, coolGPU())
	evaluation := mustEvaluate(t, "dev", testInventory(), testProfiles(),
		[]*mokkav1alpha1.SGPURuntimePolicy{gpu, inventory, rackGroup, conflicted})

	require.Equal(t, []*mokkav1alpha1.SGPURuntimePolicy{inventory, rackGroup, gpu},
		evaluation.Applied(Coordinate{RackGroup: "training", GPUIndex: 2}),
		"accepted policies apply from the broadest scope to the narrowest")
	require.Equal(t, []*mokkav1alpha1.SGPURuntimePolicy{inventory},
		evaluation.Applied(Coordinate{RackGroup: "inference", GPUIndex: 3}))
}

func TestEvaluationRuntimeIsOwnedByTheCaller(t *testing.T) {
	t.Parallel()

	policy := testPolicy("hot", 1, mokkav1alpha1.PolicyTargetRef{}, hotGPU())
	defaults := testDefaults()
	evaluation := mustEvaluate(t, "dev", testInventory(), testProfiles(), []*mokkav1alpha1.SGPURuntimePolicy{policy})

	state := mustRuntime(t, evaluation, defaults, Coordinate{RackGroup: "training"})
	*state.Telemetry.Temperature.GPUCelsius = 1
	*state.Telemetry.Power.DrawMilliWatts = 1

	require.Equal(t, hotGPU(), policy.Spec.Runtime)
	require.Equal(t, testDefaults(), defaults)
}

func TestRuntimeOfThePublishedPoliciesMatchesTheEvaluationForEveryGPU(t *testing.T) {
	t.Parallel()

	training := []string{"training"}
	policies := []*mokkav1alpha1.SGPURuntimePolicy{
		testPolicy("inventory-warm", 1, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(50)),
		testPolicy("training-unpowered", 2, mokkav1alpha1.PolicyTargetRef{RackGroups: training},
			&mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
				Power: &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: ptr.To[int64](0)},
			}}),
		testPolicy("rack-3-hot", 3, mokkav1alpha1.PolicyTargetRef{RackIndexes: []int32{3}}, gpuCelsius(70)),
		testPolicy("gpu-2-failed", 4, mokkav1alpha1.PolicyTargetRef{RackGroups: training, GPUIndexes: []int32{2}}, failedGPU()),
		// Inference has slot 1 but not slot 5, and training has GPU 3 but not
		// GPU 7: each of these selects GPUs of both groups.
		testPolicy("node-1-5-ecc-off", 5, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{1, 5}},
			&mokkav1alpha1.RuntimeState{Modes: &mokkav1alpha1.RuntimeModes{ECC: "Disabled"}}),
		testPolicy("gpu-3-7-hot", 6, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{3, 7}}, hotGPU()),
		testPolicy("inventory-conflicted", 7, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(99)),
		testPolicy("gpu-2-conflicted", 8, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{2}},
			&mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateDegraded}),
	}
	profiles := testProfiles()
	for _, profile := range profiles {
		profile.Spec.Defaults = &mokkav1alpha1.SGPURackProfileDefaults{Runtime: testDefaults()}
	}
	evaluation := mustEvaluate(t, "dev", testInventory(), profiles, policies)
	require.Equal(t, Conflicted, outcomes(evaluation)["inventory-conflicted"])
	require.Equal(t, Conflicted, outcomes(evaluation)["gpu-2-conflicted"])

	var accepted []*mokkav1alpha1.SGPURuntimePolicy
	for _, decision := range evaluation.Decisions {
		if decision.Outcome.Accepted() {
			accepted = append(accepted, decision.Policy)
		}
	}
	slices.Reverse(accepted)

	// A shrink keeps a slot, with its GPUs, past its group's shape until its
	// release finishes, so every group's coordinates reach the largest shape:
	// eight slots of eight GPUs.
	for _, group := range testInventory().Spec.RackGroups {
		profile := profiles[group.ProfileRef.Name]
		if profile == nil {
			continue
		}
		for rack := range group.Count {
			for node := range int32(8) {
				for gpu := range int32(8) {
					at := Coordinate{RackGroup: group.ID, RackIndex: rack, NodeIndex: node, GPUIndex: gpu}
					want := mustRuntime(t, evaluation, testDefaults(), at)
					got, err := Runtime(profile, accepted, at)
					require.NoError(t, err)
					require.Equal(t, want, got, "GPU %+v", at)
				}
			}
		}
	}
}

func TestRuntimeAppliesTheGivenPoliciesThatSelectTheGPUFromTheBroadestScope(t *testing.T) {
	t.Parallel()

	gpu := testPolicy("gpu-0-hot", 1, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"training"}, GPUIndexes: []int32{0}}, hotGPU())
	rack := testPolicy("rack-1-cool", 2, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"training"}, RackIndexes: []int32{1}}, coolGPU())
	inventory := testPolicy("inventory-failed", 3, mokkav1alpha1.PolicyTargetRef{}, failedGPU())
	given := []*mokkav1alpha1.SGPURuntimePolicy{gpu, rack, inventory}

	tests := []struct {
		name string
		at   Coordinate
		want mokkav1alpha1.RuntimeState
	}{
		{
			name: "every scope selects the GPU: the narrowest sets the temperature",
			at:   Coordinate{RackGroup: "training", RackIndex: 1, GPUIndex: 0},
			want: mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed, Telemetry: hotGPU().Telemetry},
		},
		{
			name: "a GPU index the GPU policy doesn't list",
			at:   Coordinate{RackGroup: "training", RackIndex: 1, GPUIndex: 1},
			want: mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed, Telemetry: coolGPU().Telemetry},
		},
		{
			name: "a rack group neither narrower policy lists",
			at:   Coordinate{RackGroup: "inference", RackIndex: 1, GPUIndex: 0},
			want: mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := Runtime(testProfile("large", 8, 4), given, tt.at)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRuntimeAppliesAListedNodeOrGPUIndexOnlyWithinTheProfilesShape(t *testing.T) {
	t.Parallel()

	// The profile has shrunk to two slots of four GPUs. A shrink keeps a slot
	// past them, with its GPUs, until its release finishes.
	profile := testProfile("shrunk", 2, 4)
	given := []*mokkav1alpha1.SGPURuntimePolicy{
		testPolicy("inventory-failed", 1, mokkav1alpha1.PolicyTargetRef{}, failedGPU()),
		testPolicy("nodes-0-3-hot", 2, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{0, 3}}, hotGPU()),
		testPolicy("gpus-1-6-unpowered", 3, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{1, 6}},
			&mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
				Power: &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: new(int64(0))},
			}}),
	}

	hot, unpowered := hotGPU().Telemetry.Temperature, &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: new(int64(0))}
	tests := []struct {
		name string
		at   Coordinate
		want *mokkav1alpha1.RuntimeTelemetry
	}{
		{
			name: "a slot and a GPU within the shape",
			at:   Coordinate{RackGroup: "training", NodeIndex: 0, GPUIndex: 1},
			want: &mokkav1alpha1.RuntimeTelemetry{Temperature: hot, Power: unpowered},
		},
		{
			name: "a kept slot gets no policy that lists slots",
			at:   Coordinate{RackGroup: "training", NodeIndex: 3, GPUIndex: 1},
			want: &mokkav1alpha1.RuntimeTelemetry{Power: unpowered},
		},
		{
			name: "a kept GPU gets no policy that lists GPUs",
			at:   Coordinate{RackGroup: "training", NodeIndex: 0, GPUIndex: 6},
			want: &mokkav1alpha1.RuntimeTelemetry{Temperature: hot},
		},
		{
			name: "a kept slot's kept GPU gets only the policies that list neither",
			at:   Coordinate{RackGroup: "training", NodeIndex: 3, GPUIndex: 6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := Runtime(profile, given, tt.at)
			require.NoError(t, err)
			require.Equal(t, mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed, Telemetry: tt.want}, got)
		})
	}
}
