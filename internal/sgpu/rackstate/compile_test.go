// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package rackstate_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpuassignment "github.com/NVIDIA/k8s-test-infra/internal/sgpu/assignment"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

func TestCompileRefusesInputsThePublishedStateDoesNotName(t *testing.T) {
	t.Parallel()

	hot := runtimePolicy("hot", 1, mokkav1alpha1.PolicyTargetRef{}, celsius(80))
	tests := []struct {
		name   string
		mutate func(*rackstate.Input)
	}{
		{name: "an unpublished rack", mutate: func(in *rackstate.Input) { in.Rack.Status.Published = nil }},
		{name: "a spec the published state does not cover", mutate: func(in *rackstate.Input) { in.Rack.Generation++ }},
		{name: "no inventory", mutate: func(in *rackstate.Input) { in.Inventory = nil }},
		{name: "another inventory name", mutate: func(in *rackstate.Input) { in.Inventory.Name = "other" }},
		{name: "an inventory recreated under another UID", mutate: func(in *rackstate.Input) { in.Inventory.UID = "other-uid" }},
		{name: "an inventory edited after the publication", mutate: func(in *rackstate.Input) { in.Inventory.Generation++ }},
		{name: "no profile", mutate: func(in *rackstate.Input) { in.Profile = nil }},
		{name: "another profile name", mutate: func(in *rackstate.Input) { in.Profile.Name = "other" }},
		{name: "a profile recreated under another UID", mutate: func(in *rackstate.Input) { in.Profile.UID = "other-uid" }},
		{name: "a profile edited after the publication", mutate: func(in *rackstate.Input) { in.Profile.Generation++ }},
		{
			name:   "a published policy the cache doesn't hold",
			mutate: func(in *rackstate.Input) { publish(in.Rack, hot) },
		},
		{
			name: "a published policy edited after the publication",
			mutate: func(in *rackstate.Input) {
				publish(in.Rack, hot)
				edited := hot.DeepCopy()
				edited.Generation++
				in.Policies = []*mokkav1alpha1.SGPURuntimePolicy{edited}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			in := published(t, "a100-pcie", 1)
			tt.mutate(&in)
			_, err := rackstate.Compile(in)

			require.ErrorIs(t, err, rackstate.ErrNotPublished)
		})
	}
}

func TestCompileRefusesNoRack(t *testing.T) {
	t.Parallel()

	in := published(t, "a100-pcie", 1)
	in.Rack = nil
	_, err := rackstate.Compile(in)

	require.Error(t, err)
	require.NotErrorIs(t, err, rackstate.ErrNotPublished, "a rack the reader can't find is unknown, not unpublished")
}

func TestCompileDescribesTheRackInTheProfilesTerms(t *testing.T) {
	t.Parallel()

	in := published(t, "gb300-nvl72", 2)
	state, err := rackstate.Compile(in)
	require.NoError(t, err)

	rack, profile := in.Rack, in.Profile
	require.Equal(t, rackstate.Rack{
		Name:                rack.Name,
		UID:                 rack.UID,
		PublishedGeneration: rack.Status.Published.Generation,
		SGPURackShape:       profile.Spec.Rack,
		Identity:            rack.Spec.Identity,
	}, state.Rack)
	require.Equal(t, profile.Spec.Node, state.Node, "the node is the profile's")
	require.Equal(t, profile.Spec.Software, state.Software, "the software is the profile's")
	require.Len(t, state.Nodes, len(rack.Spec.Nodes), "every slot, bound or free")
	for i, slot := range state.Nodes {
		stored := rack.Spec.Nodes[i]
		require.Equal(t, stored.Index, slot.Index)
		require.Equal(t, stored.NodeRef, slot.NodeRef)
		require.False(t, slot.Releasing)
		require.Len(t, slot.GPUs, len(stored.GPUs))
		for j, gpu := range slot.GPUs {
			require.Equal(t, stored.GPUs[j], gpu.SGPURackGPU, "the GPU is the rack's")
			require.Equal(t, *profile.Spec.Defaults.Runtime, gpu.Runtime, "no policy applies: the profile's defaults")
		}
	}
}

func TestCompileAppliesThePublishedPoliciesFromTheInventoryDownToTheGPU(t *testing.T) {
	t.Parallel()

	in := published(t, "gb300-nvl72", 2)
	inventory := runtimePolicy("inventory-warm", 1, mokkav1alpha1.PolicyTargetRef{}, &mokkav1alpha1.RuntimeState{
		Telemetry: &mokkav1alpha1.RuntimeTelemetry{
			Temperature: &mokkav1alpha1.TemperatureTelemetry{GPUCelsius: ptr.To[int32](50)},
			Power:       &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: ptr.To[int64](300000)},
		},
	})
	rackGroup := runtimePolicy("compute-bursty", 2, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"compute"}}, bursty())
	rack := runtimePolicy("rack-0-ecc-off", 3, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"compute"}, RackIndexes: []int32{0}},
		&mokkav1alpha1.RuntimeState{
			Modes:     &mokkav1alpha1.RuntimeModes{ECC: "Disabled"},
			Telemetry: &mokkav1alpha1.RuntimeTelemetry{Temperature: &mokkav1alpha1.TemperatureTelemetry{GPUCelsius: ptr.To[int32](60)}},
		})
	node := runtimePolicy("node-1-hot", 4, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{1}}, celsius(80))
	gpu := runtimePolicy("gpu-2-failed", 5, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{2}},
		&mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed})
	gpuUnpowered := runtimePolicy("gpu-2-unpowered", 6, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{2}},
		&mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
			Power: &mokkav1alpha1.PowerTelemetry{DrawMilliWatts: ptr.To[int64](0)},
		}})
	given := []*mokkav1alpha1.SGPURuntimePolicy{gpuUnpowered, gpu, node, rack, rackGroup, inventory}
	publish(in.Rack, given...)
	in.Policies = given

	state, err := rackstate.Compile(in)
	require.NoError(t, err)

	// Each policy replaces only the fields it sets in the profile's defaults.
	want := func(device mokkav1alpha1.DeviceState, celsius int32, milliwatts int64) mokkav1alpha1.RuntimeState {
		runtime := in.Profile.Spec.Defaults.Runtime.DeepCopy()
		runtime.DeviceState = device
		runtime.Modes.ECC = "Disabled"
		runtime.Telemetry.Utilization.Pattern.Type = "Bursty"
		runtime.Telemetry.Utilization.Pattern.GPUPercent = &mokkav1alpha1.PercentRange{Minimum: 20, Maximum: 90}
		runtime.Telemetry.Power.DrawMilliWatts = new(milliwatts)
		runtime.Telemetry.Temperature.GPUCelsius = new(celsius)
		return *runtime
	}
	healthy, failed := mokkav1alpha1.DeviceStateHealthy, mokkav1alpha1.DeviceStateFailed
	tests := []struct {
		name      string
		node, gpu int
		want      mokkav1alpha1.RuntimeState
	}{
		{name: "the rack policy overrides the inventory's temperature", node: 0, gpu: 0, want: want(healthy, 60, 300000)},
		{name: "the Node policy overrides the rack's temperature", node: 1, gpu: 0, want: want(healthy, 80, 300000)},
		{name: "GPU policies of one scope set different fields, both apply", node: 0, gpu: 2, want: want(failed, 60, 0)},
		{name: "every scope at once", node: 1, gpu: 2, want: want(failed, 80, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, state.Nodes[tt.node].GPUs[tt.gpu].Runtime)
		})
	}
}

func TestCompileAppliesOnlyThePoliciesThePublishedStateLists(t *testing.T) {
	t.Parallel()

	in := published(t, "a100-pcie", 1)
	listed := runtimePolicy("listed-hot", 1, mokkav1alpha1.PolicyTargetRef{}, celsius(80))
	deleted := runtimePolicy("deleted-failed", 2, mokkav1alpha1.PolicyTargetRef{},
		&mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed})
	unpublished := runtimePolicy("new-ecc-off", 3, mokkav1alpha1.PolicyTargetRef{},
		&mokkav1alpha1.RuntimeState{Modes: &mokkav1alpha1.RuntimeModes{ECC: "Disabled"}})
	publish(in.Rack, listed)
	in.Policies = []*mokkav1alpha1.SGPURuntimePolicy{deleted, listed, unpublished}

	state, err := rackstate.Compile(in)
	require.NoError(t, err)

	for _, slot := range state.Nodes {
		for _, gpu := range slot.GPUs {
			require.Equal(t, *celsius(80), gpu.Runtime,
				"a deleted policy still in the cache and a policy not published yet don't apply")
		}
	}
}

func TestCompileAppliesAListedSlotOnlyWithinTheProfilesShape(t *testing.T) {
	t.Parallel()

	// The profile has shrunk to one slot per rack, and the rack keeps slot 1
	// and its Node until the release finishes.
	in := published(t, "a100-pcie", 2)
	in.Profile.Spec.Rack.NodesPerRack = 1
	failed := runtimePolicy("inventory-failed", 1, mokkav1alpha1.PolicyTargetRef{},
		&mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed})
	hot := runtimePolicy("slots-0-1-hot", 2, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{0, 1}}, celsius(80))
	publish(in.Rack, failed, hot)
	in.Policies = []*mokkav1alpha1.SGPURuntimePolicy{failed, hot}

	state, err := rackstate.Compile(in)
	require.NoError(t, err)

	require.Len(t, state.Nodes, 2)
	require.Len(t, state.Nodes[0].GPUs, 2)
	for _, gpu := range state.Nodes[0].GPUs {
		require.Equal(t, mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed, Telemetry: celsius(80).Telemetry},
			gpu.Runtime)
	}
	require.Len(t, state.Nodes[1].GPUs, 2, "the kept slot lists its GPUs")
	for _, gpu := range state.Nodes[1].GPUs {
		require.Equal(t, mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed}, gpu.Runtime,
			"like the leader, a policy that lists slots doesn't reach a slot past the profile's shape")
	}
}

func TestCompileListsAReleasingSlotWithOnlyItsNode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		recorded  func(*testing.T, *mokkav1alpha1.SGPURack) sgpuassignment.Assignment
		releasing bool
	}{
		{
			name: "the release's tombstone above the binding",
			recorded: func(t *testing.T, _ *mokkav1alpha1.SGPURack) sgpuassignment.Assignment {
				t.Helper()
				return tombstoneOf(t, "node-0-uid", 4)
			},
			releasing: true,
		},
		{
			name: "the assignment the binding published",
			recorded: func(t *testing.T, rack *mokkav1alpha1.SGPURack) sgpuassignment.Assignment {
				t.Helper()
				return publication(t, rack, 0, 9)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			in := published(t, "gb300-nvl72", 1) // node-0-uid at assignment generation 3
			in.Assignments["node-0-uid"] = tt.recorded(t, in.Rack)
			state, err := rackstate.Compile(in)
			require.NoError(t, err)

			slot := state.Nodes[0]
			require.Equal(t, tt.releasing, slot.Releasing)
			require.Equal(t, int64(3), in.Rack.Spec.Nodes[0].NodeRef.AssignmentGeneration,
				"the rack keeps the binding's generation")
			if !tt.releasing {
				require.Equal(t, in.Rack.Spec.Nodes[0].NodeRef, slot.NodeRef, "the slot names its Node at the binding's generation")
				require.Len(t, slot.GPUs, 4)
				return
			}
			require.Empty(t, slot.GPUs, "a releasing slot lists only its Node")
			encoded, err := json.Marshal(slot)
			require.NoError(t, err)
			require.JSONEq(t,
				`{"index":0,"nodeRef":{"name":"node-0","uid":"node-0-uid","assignmentGeneration":4},"releasing":true}`,
				string(encoded), "a releasing slot names its Node at the tombstone's generation")
		})
	}
}

func TestCompileListsABoundNodeWhateverItsAnnotationRecords(t *testing.T) {
	t.Parallel()

	// node-1 is bound in slot 1 at assignment generation 2, and the rack's
	// published generation is 9. Only a release's tombstone changes the slot.
	tests := []struct {
		name   string
		mutate func(*testing.T, *rackstate.Input)
	}{
		{
			name:   "the Node publishes the binding with the rack's published generation as its minimum",
			mutate: func(*testing.T, *rackstate.Input) {},
		},
		{
			name: "the Node publishes the binding with an older minimum",
			mutate: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-1-uid"] = publication(t, in.Rack, 1, 4)
			},
		},
		{
			name:   "the cache holds no annotation for the Node",
			mutate: func(_ *testing.T, in *rackstate.Input) { delete(in.Assignments, "node-1-uid") },
		},
		{
			name: "the Node still records its previous assignment",
			mutate: func(_ *testing.T, in *rackstate.Input) {
				previous := in.Assignments["node-1-uid"]
				previous.Generation = 1
				in.Assignments["node-1-uid"] = previous
			},
		},
		{
			name: "the Node still records the tombstone of its previous release",
			mutate: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 1)
			},
		},
		{
			name: "a tombstone at the binding's generation: a rebind the Node does not publish yet",
			mutate: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 2)
			},
		},
		{
			name: "the Node moved to another rack at a newer generation",
			mutate: func(_ *testing.T, in *rackstate.Input) {
				moved := in.Assignments["node-1-uid"]
				moved.Generation = 3
				moved.Rack = sgpuassignment.ObjectReference{Name: "other-rack", UID: "other-rack-uid"}
				in.Assignments["node-1-uid"] = moved
			},
		},
		{
			name: "the annotation is another Node's",
			mutate: func(_ *testing.T, in *rackstate.Input) {
				other := in.Assignments["node-1-uid"]
				other.NodeUID = "other-uid"
				in.Assignments["node-1-uid"] = other
			},
		},
		{
			name: "the minimum is above the rack's published generation: the cached rack lags the Node",
			mutate: func(_ *testing.T, in *rackstate.Input) {
				ahead := in.Assignments["node-1-uid"]
				ahead.MinRackPublishedGeneration = 10
				in.Assignments["node-1-uid"] = ahead
			},
		},
		{
			name: "the annotation names no minimum",
			mutate: func(_ *testing.T, in *rackstate.Input) {
				unfenced := in.Assignments["node-1-uid"]
				unfenced.MinRackPublishedGeneration = 0
				in.Assignments["node-1-uid"] = unfenced
			},
		},
		{
			name: "a binding without an assignment generation",
			mutate: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Rack.Spec.Nodes[1].NodeRef.AssignmentGeneration = 0
				in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			in := published(t, "gb300-nvl72", 2)
			tt.mutate(t, &in)
			state, err := rackstate.Compile(in)

			require.NoError(t, err, "the rack holds the binding, so the Node's annotation can't refuse the rack")
			slot := state.Nodes[1]
			require.False(t, slot.Releasing)
			require.Equal(t, in.Rack.Spec.Nodes[1].NodeRef, slot.NodeRef)
			require.Len(t, slot.GPUs, 4)
		})
	}
}

func TestCompileOrdersAReleasingSlotAfterTheBoundStateItEnds(t *testing.T) {
	t.Parallel()

	// Two replicas compile the rack while node-1's release is in flight. Both
	// hold the rack at one published generation, because the release's first
	// write changes only the Node: one replica already caches its tombstone,
	// the other still caches the assignment that the binding published.
	withTombstone := published(t, "gb300-nvl72", 2)
	withTombstone.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 3)
	lagging := published(t, "gb300-nvl72", 2)

	releasing, err := rackstate.Compile(withTombstone)
	require.NoError(t, err)
	bound, err := rackstate.Compile(lagging)
	require.NoError(t, err)

	require.True(t, releasing.Nodes[1].Releasing)
	require.False(t, bound.Nodes[1].Releasing)
	require.Greater(t, releasing.Nodes[1].NodeRef.AssignmentGeneration, bound.Nodes[1].NodeRef.AssignmentGeneration,
		"a reader that applied the release refuses the bound state it ends")
}

func TestCompileServesARetiringRackOnlyOnceEveryBoundNodeShowsItsRelease(t *testing.T) {
	t.Parallel()

	// The leader publishes a rack that its inventory no longer declares at the
	// inventory's new version, whose policies may no longer select the rack's
	// GPUs, before its Nodes show their releases. node-0 is bound at
	// assignment generation 3, and node-1 at 2.
	retirements := []struct {
		name   string
		retire func(*rackstate.Input)
	}{
		{
			name:   "its rack group was removed",
			retire: func(in *rackstate.Input) { in.Inventory.Spec.RackGroups[0].ID = "other" },
		},
		{
			name: "its rack group shrank to below its index",
			retire: func(in *rackstate.Input) {
				in.Rack.Spec.Identity.RackIndex = 1
				in.Inventory.Spec.RackGroups[0].Count = 1
			},
		},
	}
	releases := []struct {
		name    string
		release func(*testing.T, *rackstate.Input)
		served  bool
	}{
		{
			name:    "neither bound Node shows its release",
			release: func(*testing.T, *rackstate.Input) {},
		},
		{
			name: "one bound Node shows its release",
			release: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-0-uid"] = tombstoneOf(t, "node-0-uid", 4)
			},
		},
		{
			name: "a bound Node shows only the tombstone of an earlier release",
			release: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-0-uid"] = tombstoneOf(t, "node-0-uid", 4)
				in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 1)
			},
		},
		{
			name: "the cache holds no annotation for a bound Node",
			release: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-0-uid"] = tombstoneOf(t, "node-0-uid", 4)
				delete(in.Assignments, "node-1-uid")
			},
		},
		{
			name: "the rack records both releases after the Nodes disappear",
			release: func(_ *testing.T, in *rackstate.Input) {
				in.Assignments = nil
				in.Rack.Status.Published.ReleasingNodes = map[types.UID]int64{"node-0-uid": 4, "node-1-uid": 3}
			},
			served: true,
		},
		{
			name: "one rack release marker belongs to an earlier binding",
			release: func(_ *testing.T, in *rackstate.Input) {
				in.Assignments = nil
				in.Rack.Status.Published.ReleasingNodes = map[types.UID]int64{"node-0-uid": 4, "node-1-uid": 2}
			},
		},
		{
			name: "both bound Nodes show their releases",
			release: func(t *testing.T, in *rackstate.Input) {
				t.Helper()
				in.Assignments["node-0-uid"] = tombstoneOf(t, "node-0-uid", 4)
				in.Assignments["node-1-uid"] = tombstoneOf(t, "node-1-uid", 3)
			},
			served: true,
		},
		{
			name: "the rack binds no Node",
			release: func(_ *testing.T, in *rackstate.Input) {
				for i := range in.Rack.Spec.Nodes {
					in.Rack.Spec.Nodes[i].NodeRef = nil
				}
			},
			served: true,
		},
	}
	for _, retirement := range retirements {
		t.Run(retirement.name, func(t *testing.T) {
			t.Parallel()

			for _, tt := range releases {
				t.Run(tt.name, func(t *testing.T) {
					t.Parallel()

					in := published(t, "gb300-nvl72", 2)
					retirement.retire(&in)
					tt.release(t, &in)
					state, err := rackstate.Compile(in)

					if !tt.served {
						require.ErrorIs(t, err, rackstate.ErrNotPublished,
							"a bound slot would lose the policies its Node runs with")
						return
					}
					require.NoError(t, err)
					require.Len(t, state.Nodes, len(in.Rack.Spec.Nodes))
					for _, slot := range state.Nodes {
						if slot.NodeRef != nil {
							require.True(t, slot.Releasing, "slot %d", slot.Index)
							require.Empty(t, slot.GPUs, "slot %d", slot.Index)
						}
					}
				})
			}
		})
	}
}

func TestCompileCarriesTheGPUFabricOnlyWhenTheProfileDeclaresOne(t *testing.T) {
	t.Parallel()

	in := published(t, "gb300-nvl72", 1)
	state, err := rackstate.Compile(in)
	require.NoError(t, err)
	require.NotNil(t, state.Node.Topology.GPUFabric)

	in.Profile.Spec.Node.Topology.GPUFabric = nil
	state, err = rackstate.Compile(in)
	require.NoError(t, err)
	require.Nil(t, state.Node.Topology.GPUFabric, "a profile without gpuFabric gives the rack no GPU fabric")
}

func TestCompileSharesNoMemoryWithItsInputs(t *testing.T) {
	t.Parallel()

	in := published(t, "gb300-nvl72", 2)
	hot := runtimePolicy("hot", 1, mokkav1alpha1.PolicyTargetRef{}, celsius(80))
	publish(in.Rack, hot)
	in.Policies = []*mokkav1alpha1.SGPURuntimePolicy{hot}
	rackBefore, profileBefore, policyBefore := in.Rack.DeepCopy(), in.Profile.DeepCopy(), hot.DeepCopy()
	state, err := rackstate.Compile(in)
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
	*state.Nodes[0].GPUs[0].Runtime.Telemetry.Temperature.GPUCelsius = 1

	require.Equal(t, rackBefore, in.Rack)
	require.Equal(t, profileBefore, in.Profile)
	require.Equal(t, policyBefore, hot)
}

func TestCompileDoesNotDependOnTheStoredOrder(t *testing.T) {
	t.Parallel()

	in := published(t, "l40s", 1)
	cool := runtimePolicy("cool", 1, mokkav1alpha1.PolicyTargetRef{}, celsius(40))
	hot := runtimePolicy("gpu-3-hot", 2, mokkav1alpha1.PolicyTargetRef{GPUIndexes: []int32{3}}, celsius(80))
	publish(in.Rack, cool, hot)
	in.Policies = []*mokkav1alpha1.SGPURuntimePolicy{cool, hot}
	inIndexOrder := make([]rackstate.Slot, 0, len(in.Rack.Spec.Nodes))
	for _, node := range in.Rack.DeepCopy().Spec.Nodes {
		slot := rackstate.Slot{Index: node.Index, NodeRef: node.NodeRef}
		for _, gpu := range node.GPUs {
			runtime := celsius(40)
			if gpu.Index == 3 {
				runtime = celsius(80)
			}
			slot.GPUs = append(slot.GPUs, rackstate.GPU{SGPURackGPU: gpu, Runtime: *runtime})
		}
		inIndexOrder = append(inIndexOrder, slot)
	}

	slices.Reverse(in.Rack.Spec.Nodes)
	for i := range in.Rack.Spec.Nodes {
		slices.Reverse(in.Rack.Spec.Nodes[i].GPUs)
	}
	slices.Reverse(in.Rack.Status.Published.AcceptedPolicies)
	slices.Reverse(in.Policies)
	state, err := rackstate.Compile(in)
	require.NoError(t, err)

	require.Equal(t, inIndexOrder, state.Nodes,
		"the slots and their GPUs come out in index order, and the policies' order changes nothing")
}
