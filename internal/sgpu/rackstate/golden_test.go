// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

var update = flag.Bool("update", false, "rewrite the golden rack states from the profiles in testdata")

func TestCompiledRackStatesMatchTheGoldens(t *testing.T) {
	t.Parallel()

	goldens := []struct {
		profile string
		bound   int
		extras  func(*testing.T, *rackstate.Input)
	}{
		{profile: "gb300-nvl72", bound: 2, extras: func(t *testing.T, in *rackstate.Input) {
			// MEP0008's example: a bursty Node, a failed GPU and a slot being released.
			policies := []*mokkav1alpha1.SGPURuntimePolicy{
				runtimePolicy("node-0-bursty", 1, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{0}}, bursty()),
				runtimePolicy("node-0-gpu-2-failed", 2, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{0}, GPUIndexes: []int32{2}},
					&mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed}),
			}
			publish(in.Rack, policies...)
			in.Policies = policies
			in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 3)
		}},
		{profile: "a100-pcie", bound: 1},
		{profile: "l40s", bound: 1},
	}
	for _, golden := range goldens {
		t.Run(golden.profile, func(t *testing.T) {
			t.Parallel()

			in := published(t, golden.profile, golden.bound)
			if golden.extras != nil {
				golden.extras(t, &in)
			}
			state, err := rackstate.Compile(in)
			require.NoError(t, err)
			compiled, err := json.MarshalIndent(state, "", "  ")
			require.NoError(t, err)
			compiled = append(compiled, '\n')

			path := filepath.Join("testdata", golden.profile+".json")
			if *update {
				require.NoError(t, os.WriteFile(path, compiled, 0o644))
			}
			want, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, string(want), string(compiled), "regenerate with: go test ./internal/sgpu/rackstate -update")
		})
	}
}

// published renders the only rack of an inventory from the profile in
// testdata, binds its first slots, publishes its spec at generation 9, and
// publishes each binding on its Node with that minimum, with no runtime
// policy.
func published(t *testing.T, name string, bound int) rackstate.Input {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "profiles", name+".yaml"))
	require.NoError(t, err)
	profile := &mokkav1alpha1.SGPURackProfile{}
	require.NoError(t, yaml.UnmarshalStrict(data, profile))
	profile.UID = types.UID(name + "-uid")
	profile.Generation = 2
	require.NoError(t, rackrender.ValidateProfile(profile.Spec))

	inventoryUID := types.UID(name + "-inventory-uid")
	group := mokkav1alpha1.RackGroup{
		ID: "compute", Count: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: profile.Name},
	}
	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: "golden",
		InventoryUID:  inventoryUID,
		Group:         group,
		Profile:       profile,
	})
	require.NoError(t, err)
	rack := &mokkav1alpha1.SGPURack{
		ObjectMeta: metav1.ObjectMeta{Name: rendered.Name, UID: "golden-rack-uid", Generation: 4},
		Spec:       rendered.Spec,
	}
	for i := range bound {
		rack.Spec.Nodes[i].NodeRef = &mokkav1alpha1.SGPUNodeReference{
			Name:                 fmt.Sprintf("node-%d", i),
			UID:                  types.UID(fmt.Sprintf("node-%d-uid", i)),
			AssignmentGeneration: int64(3 - i),
		}
	}
	rack.Status.Published = &mokkav1alpha1.SGPURackPublication{
		Generation:         9,
		RackSpecGeneration: rack.Generation,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: inventoryUID, Generation: 1},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: profile.UID, Generation: profile.Generation, Revision: rack.Spec.ProfileRef.Revision,
		},
	}
	assignments := make(map[types.UID]sgpuassignment.Assignment, bound)
	for i := range bound {
		assignments[rack.Spec.Nodes[i].NodeRef.UID] = publication(t, rack, i, rack.Status.Published.Generation)
	}
	inventory := &mokkav1alpha1.SGPUInventory{
		ObjectMeta: metav1.ObjectMeta{Name: "golden", UID: inventoryUID, Generation: 1},
		Spec:       mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{group}},
	}

	return rackstate.Input{Rack: rack, Inventory: inventory, Profile: profile, Assignments: assignments}
}

// runtimePolicy targets inventory golden at generation 1, created at the given
// second.
func runtimePolicy(
	name string,
	created int64,
	target mokkav1alpha1.PolicyTargetRef,
	runtime *mokkav1alpha1.RuntimeState,
) *mokkav1alpha1.SGPURuntimePolicy {
	target.Group, target.Kind, target.Name = mokkav1alpha1.GroupName, "SGPUInventory", "golden"
	return &mokkav1alpha1.SGPURuntimePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			UID:               types.UID(name + "-uid"),
			Generation:        1,
			CreationTimestamp: metav1.NewTime(time.Unix(created, 0)),
		},
		Spec: mokkav1alpha1.SGPURuntimePolicySpec{TargetRef: target, Runtime: runtime},
	}
}

// publish lists the policies in the rack's published state, as the leader
// does for accepted policies that select the rack's GPUs.
func publish(rack *mokkav1alpha1.SGPURack, policies ...*mokkav1alpha1.SGPURuntimePolicy) {
	for _, policy := range policies {
		rack.Status.Published.AcceptedPolicies = append(rack.Status.Published.AcceptedPolicies,
			mokkav1alpha1.SGPURackDependency{UID: policy.UID, Generation: policy.Generation})
	}
}

func celsius(gpu int32) *mokkav1alpha1.RuntimeState {
	return &mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
		Temperature: &mokkav1alpha1.TemperatureTelemetry{GPUCelsius: ptr.To(gpu)},
	}}
}

func bursty() *mokkav1alpha1.RuntimeState {
	return &mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
		Utilization: &mokkav1alpha1.UtilizationTelemetry{
			Mode: "Pattern",
			Pattern: &mokkav1alpha1.UtilizationPattern{
				Type: "Bursty", GPUPercent: &mokkav1alpha1.PercentRange{Minimum: 20, Maximum: 90},
			},
		},
	}}
}

// tombstoneOf returns the Node's decoded annotation after a release wrote its
// tombstone at the given generation.
func tombstoneOf(t *testing.T, node types.UID, generation int64) sgpuassignment.Assignment {
	t.Helper()
	encoded, err := sgpuassignment.EncodeTombstone(node, generation)
	require.NoError(t, err)
	decoded, err := sgpuassignment.DecodeAssignment(encoded)
	require.NoError(t, err)
	return decoded
}

// publication returns the decoded annotation that publishes the binding in
// the rack's slot at the given index on its Node.
func publication(t *testing.T, rack *mokkav1alpha1.SGPURack, index int, minimum int64) sgpuassignment.Assignment {
	t.Helper()
	encoded, err := sgpuassignment.EncodeAssignment(rack, &rack.Spec.Nodes[index], minimum)
	require.NoError(t, err)
	decoded, err := sgpuassignment.DecodeAssignment(encoded)
	require.NoError(t, err)
	return decoded
}
