// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package publication

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	sgpupolicy "github.com/NVIDIA/k8s-test-infra/internal/sgpu/policy"
)

func TestRackManifestListsTheRevisionOfEveryInput(t *testing.T) {
	t.Parallel()

	manifest, err := testWorld().manifest()
	require.NoError(t, err)

	require.Equal(t, Manifest{
		RackSpecGeneration: 7,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: "dev-uid", Generation: 3},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: "large-uid", Generation: 2, Revision: "large-revision-2",
		},
		AcceptedPolicies: []mokkav1alpha1.SGPURackDependency{
			{UID: "inventory-warm-uid", Generation: 5},
			{UID: "rack-hot-uid", Generation: 1},
		},
	}, manifest, "only the accepted policies that select one of the rack's GPUs are inputs")
}

func TestRackManifestChangesOnlyWithInputsThatCanAlterTheRack(t *testing.T) {
	t.Parallel()

	baseline, err := testWorld().manifest()
	require.NoError(t, err)
	published := baseline.Publication(1)

	tests := []struct {
		name    string
		change  func(w *world)
		changed bool
	}{
		{
			name: "a Node is bound to the rack",
			change: func(w *world) {
				w.rack.Spec.Nodes[1].NodeRef = &mokkav1alpha1.SGPUNodeReference{
					Name: "worker", UID: "worker-uid", AssignmentGeneration: 1,
				}
				w.rack.Generation++
			},
			changed: true,
		},
		{
			name: "the inventory changes",
			change: func(w *world) {
				w.inventory.Spec.RackGroups[1].Count++
				w.inventory.Generation++
			},
			changed: true,
		},
		{
			name: "the rack re-renders from a new profile revision",
			change: func(w *world) {
				w.profiles["large"].Generation++
				w.rack.Spec.ProfileRef.Generation++
				w.rack.Spec.ProfileRef.Revision = "large-revision-3"
				w.rack.Generation++
			},
			changed: true,
		},
		{
			name: "an accepted policy that selects the rack is added",
			change: func(w *world) {
				w.add(testPolicy("node-1-ecc-off", 6, mokkav1alpha1.PolicyTargetRef{NodeIndexes: []int32{1}}, eccDisabled()))
			},
			changed: true,
		},
		{
			name: "an accepted policy that selects the rack is edited",
			change: func(w *world) {
				w.policies["inventory-warm"].Spec.Runtime = gpuCelsius(55)
				w.policies["inventory-warm"].Generation++
			},
			changed: true,
		},
		{
			name: "a policy is edited to select the rack",
			change: func(w *world) {
				w.policies["rack-1-failed"].Spec.TargetRef.RackIndexes = []int32{0, 1}
				w.policies["rack-1-failed"].Generation++
			},
			changed: true,
		},
		{
			name:    "an accepted policy that selects the rack is deleted",
			change:  func(w *world) { delete(w.policies, "inventory-warm") },
			changed: true,
		},
		{
			name:    "an accepted policy is deleted and the challenger it rejected takes over its fields",
			change:  func(w *world) { delete(w.policies, "rack-hot") },
			changed: true,
		},
		{
			name: "an accepted policy is deleted and a broader policy takes over its fields",
			change: func(w *world) {
				// Without its challenger, rack-hot's fields fall back to inventory-warm.
				delete(w.policies, "rack-cool")
				delete(w.policies, "rack-hot")
			},
			changed: true,
		},
		{
			name:   "nothing changes",
			change: func(*world) {},
		},
		{
			name: "status-only updates",
			change: func(w *world) {
				w.rack.Status.Published = published.DeepCopy()
				w.rack.ResourceVersion = "2"
				w.inventory.Status.RackGroupsSummary = "training,inference"
				w.inventory.ResourceVersion = "2"
				w.policies["rack-hot"].Status.Conditions = []metav1.Condition{{
					Type: mokkav1alpha1.RuntimePolicyConditionAccepted, Status: metav1.ConditionTrue, Reason: "Accepted",
				}}
				w.policies["rack-hot"].ResourceVersion = "2"
			},
		},
		{
			name: "a rejected policy that selects the rack is edited",
			change: func(w *world) {
				w.policies["rack-cool"].Spec.Runtime = gpuCelsius(30)
				w.policies["rack-cool"].Generation++
			},
		},
		{
			name: "a policy that selects another rack is edited",
			change: func(w *world) {
				w.policies["rack-1-failed"].Spec.Runtime = gpuCelsius(95)
				w.policies["rack-1-failed"].Generation++
			},
		},
		{
			name:   "a policy that selects another rack group is deleted",
			change: func(w *world) { delete(w.policies, "inference-failed") },
		},
		{
			name: "an invalid policy that names the rack is added",
			change: func(w *world) {
				w.add(testPolicy("missing-gpu", 6, mokkav1alpha1.PolicyTargetRef{
					RackGroups: []string{"training"}, RackIndexes: []int32{0}, GPUIndexes: []int32{7},
				}, failedGPU()))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := testWorld()
			tt.change(w)

			manifest, err := w.manifest()
			require.NoError(t, err)
			require.Equal(t, tt.changed, manifest.ChangedSince(published))
		})
	}
}

func TestRackManifestRefusesInputsTheRackWasNotRenderedFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		change func(w *world)
	}{
		{
			name:   "the profile changed and the rack has yet to re-render",
			change: func(w *world) { w.profiles["large"].Generation++ },
		},
		{
			name:   "the profile was recreated",
			change: func(w *world) { w.profiles["large"].UID = "large-uid-2" },
		},
		{
			name:   "the profile is not in the cache",
			change: func(w *world) { delete(w.profiles, "large") },
		},
		{
			name:   "the inventory was recreated",
			change: func(w *world) { w.inventory.UID = "dev-uid-2" },
		},
		{
			name:   "the inventory is not in the cache",
			change: func(w *world) { w.inventory = nil },
		},
		{
			// The cache keeps the rack's profile while another rack group
			// uses it, so only the rack group shows the switch.
			name: "the rack group switched to another profile and the rack has yet to re-render",
			change: func(w *world) {
				w.inventory.Spec.RackGroups[0].ProfileRef.Name = "small"
				w.inventory.Spec.RackGroups = append(w.inventory.Spec.RackGroups, mokkav1alpha1.RackGroup{
					ID: "spare", Count: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: "large"},
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			w := testWorld()
			tt.change(w)

			_, err := w.manifest()
			require.ErrorIs(t, err, ErrStaleInputs)
		})
	}
}

func TestRackManifestListsTheInventoryThatRemovedTheRacksGroup(t *testing.T) {
	t.Parallel()

	// The rack keeps its profile while it retires, and no policy reaches a
	// rack group that the inventory no longer has.
	w := testWorld()
	w.inventory.Spec.RackGroups = w.inventory.Spec.RackGroups[1:]
	w.inventory.Generation++

	manifest, err := w.manifest()
	require.NoError(t, err, "a removed rack group never re-renders its racks, so they can't wait for it")

	require.Equal(t, Manifest{
		RackSpecGeneration: 7,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: "dev-uid", Generation: 4},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: "large-uid", Generation: 2, Revision: "large-revision-2",
		},
	}, manifest)
}

func TestRackManifestRefusesPoliciesEvaluatedAgainstAnotherInventory(t *testing.T) {
	t.Parallel()

	w := testWorld()
	recreated := w.inventory.DeepCopy()
	recreated.UID = "dev-uid-2"
	evaluation, err := sgpupolicy.Evaluate("dev", recreated, w.profiles, slices.Collect(maps.Values(w.policies)))
	require.NoError(t, err)

	_, err = RackManifest(w.rack, w.inventory, w.profiles["large"], evaluation)
	require.ErrorIs(t, err, ErrStaleInputs)
}

func TestChangedSinceComparesEveryRecordedRevision(t *testing.T) {
	t.Parallel()

	manifest := Manifest{
		RackSpecGeneration: 7,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: "dev-uid", Generation: 3},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: "large-uid", Generation: 2, Revision: "large-revision-2",
		},
		AcceptedPolicies: []mokkav1alpha1.SGPURackDependency{
			{UID: "inventory-warm-uid", Generation: 5},
			{UID: "rack-hot-uid", Generation: 1},
		},
	}
	require.True(t, manifest.ChangedSince(nil), "a rack that was never published has changed")

	tests := []struct {
		name    string
		record  func(published *mokkav1alpha1.SGPURackPublication)
		changed bool
	}{
		{name: "the same revisions", record: func(*mokkav1alpha1.SGPURackPublication) {}},
		{name: "a later published generation", record: func(p *mokkav1alpha1.SGPURackPublication) { p.Generation = 9 }},
		{
			name:   "the policies in another order",
			record: func(p *mokkav1alpha1.SGPURackPublication) { slices.Reverse(p.AcceptedPolicies) },
		},
		{
			name:    "another rack spec generation",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.RackSpecGeneration = 6 },
			changed: true,
		},
		{
			name:    "another inventory UID",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.InventoryRef.UID = "dev-uid-0" },
			changed: true,
		},
		{
			name:    "another inventory generation",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.InventoryRef.Generation = 2 },
			changed: true,
		},
		{
			name:    "another profile UID",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.ProfileRef.UID = "large-uid-0" },
			changed: true,
		},
		{
			name:    "another profile generation",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.ProfileRef.Generation = 1 },
			changed: true,
		},
		{
			name:    "another profile revision",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.ProfileRef.Revision = "large-revision-1" },
			changed: true,
		},
		{
			name:    "another policy generation",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.AcceptedPolicies[1].Generation = 2 },
			changed: true,
		},
		{
			name: "one more policy",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.AcceptedPolicies = append(p.AcceptedPolicies, mokkav1alpha1.SGPURackDependency{UID: "deleted-uid", Generation: 1})
			},
			changed: true,
		},
		{
			name:    "one policy fewer",
			record:  func(p *mokkav1alpha1.SGPURackPublication) { p.AcceptedPolicies = p.AcceptedPolicies[:1] },
			changed: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			published := manifest.Publication(1)
			tt.record(published)

			require.Equal(t, tt.changed, manifest.ChangedSince(published))
		})
	}
}

func TestBehindWhenTheRecordNamesANewerRevisionOfAnInput(t *testing.T) {
	t.Parallel()

	manifest := Manifest{
		RackSpecGeneration: 7,
		InventoryRef:       mokkav1alpha1.SGPURackDependency{UID: "dev-uid", Generation: 3},
		ProfileRef: mokkav1alpha1.SGPURackProfileDependency{
			UID: "large-uid", Generation: 2, Revision: "large-revision-2",
		},
		AcceptedPolicies: []mokkav1alpha1.SGPURackDependency{
			{UID: "inventory-warm-uid", Generation: 5},
			{UID: "rack-hot-uid", Generation: 1},
		},
	}
	require.False(t, manifest.Behind(nil), "a rack that was never published has no newer record")

	tests := []struct {
		name   string
		record func(published *mokkav1alpha1.SGPURackPublication)
		behind bool
	}{
		{name: "the same revisions", record: func(*mokkav1alpha1.SGPURackPublication) {}},
		{
			name: "older revisions of every input",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.RackSpecGeneration, p.InventoryRef.Generation, p.ProfileRef.Generation = 6, 2, 1
				p.AcceptedPolicies[0].Generation = 4
			},
		},
		{
			name:   "a later rack spec, which only a copied record names",
			record: func(p *mokkav1alpha1.SGPURackPublication) { p.RackSpecGeneration = 8 },
		},
		{
			name:   "a later inventory generation",
			record: func(p *mokkav1alpha1.SGPURackPublication) { p.InventoryRef.Generation = 4 },
			behind: true,
		},
		{
			name:   "a later profile generation",
			record: func(p *mokkav1alpha1.SGPURackPublication) { p.ProfileRef.Generation = 3 },
			behind: true,
		},
		{
			name:   "a later policy generation",
			record: func(p *mokkav1alpha1.SGPURackPublication) { p.AcceptedPolicies[1].Generation = 2 },
			behind: true,
		},
		{
			name: "a later inventory generation beside an older rack spec",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.RackSpecGeneration, p.InventoryRef.Generation = 6, 4
			},
			behind: true,
		},
		{
			name: "another inventory at a later generation",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.InventoryRef = mokkav1alpha1.SGPURackDependency{UID: "dev-uid-0", Generation: 9}
			},
		},
		{
			name: "another profile at a later generation",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.ProfileRef.UID, p.ProfileRef.Generation = "large-uid-0", 9
			},
		},
		{
			name: "a policy only the record lists",
			record: func(p *mokkav1alpha1.SGPURackPublication) {
				p.AcceptedPolicies = append(p.AcceptedPolicies, mokkav1alpha1.SGPURackDependency{UID: "new-uid", Generation: 9})
			},
		},
		{
			name:   "a policy only the manifest lists",
			record: func(p *mokkav1alpha1.SGPURackPublication) { p.AcceptedPolicies = p.AcceptedPolicies[:1] },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			published := manifest.Publication(1)
			tt.record(published)

			require.Equal(t, tt.behind, manifest.Behind(published))
		})
	}
}

func TestNextPublishesOnlyAChangedManifestUnderTheNextGeneration(t *testing.T) {
	t.Parallel()

	manifest, err := testWorld().manifest()
	require.NoError(t, err)
	changed := manifest
	changed.RackSpecGeneration++

	require.Equal(t, manifest.Publication(1), manifest.Next(nil), "the first publication is generation 1")

	published := manifest.Publication(4)
	next := manifest.Next(published)
	require.Equal(t, published, next, "an unchanged manifest keeps its generation")
	require.NotSame(t, published, next)

	require.Equal(t, changed.Publication(5), changed.Next(published))

	behind := changed
	behind.InventoryRef.Generation--
	require.Equal(t, published, behind.Next(published),
		"a manifest that names an older inventory never replaces the record, even beside a newer rack spec")
}

// world holds the cached inputs of one rack's runtime state.
type world struct {
	rack      *mokkav1alpha1.SGPURack
	inventory *mokkav1alpha1.SGPUInventory
	profiles  map[string]*mokkav1alpha1.SGPURackProfile
	policies  map[string]*mokkav1alpha1.SGPURuntimePolicy
}

// testWorld holds rack 0 of rack group training, whose 2 racks have 2 Nodes of
// 2 GPUs; rack group inference has 1 rack. inventory-warm and rack-hot select
// the rack and are accepted, rack-cool selects it too but conflicts with
// rack-hot, and the other policies select other racks.
func testWorld() *world {
	w := &world{
		rack: &mokkav1alpha1.SGPURack{
			ObjectMeta: metav1.ObjectMeta{Name: "dev-training-0", UID: "rack-uid", Generation: 7},
			Spec: mokkav1alpha1.SGPURackSpec{
				InventoryRef: mokkav1alpha1.SGPURackInventoryReference{Name: "dev", UID: "dev-uid"},
				ProfileRef: mokkav1alpha1.SGPURackProfileReference{
					Name: "large", UID: "large-uid", Generation: 2, Revision: "large-revision-2",
				},
				Identity: mokkav1alpha1.SGPURackIdentity{RackGroup: "training", RackIndex: 0},
				Nodes: []mokkav1alpha1.SGPURackNode{
					{Index: 0, GPUs: []mokkav1alpha1.SGPURackGPU{{Index: 0}, {Index: 1}}},
					{Index: 1, GPUs: []mokkav1alpha1.SGPURackGPU{{Index: 0}, {Index: 1}}},
				},
			},
		},
		inventory: &mokkav1alpha1.SGPUInventory{
			ObjectMeta: metav1.ObjectMeta{Name: "dev", UID: "dev-uid", Generation: 3},
			Spec: mokkav1alpha1.SGPUInventorySpec{RackGroups: []mokkav1alpha1.RackGroup{
				{ID: "training", Count: 2, ProfileRef: mokkav1alpha1.ProfileReference{Name: "large"}},
				{ID: "inference", Count: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: "small"}},
			}},
		},
		profiles: map[string]*mokkav1alpha1.SGPURackProfile{
			"large": testProfile("large", 2, 2, 2),
			"small": testProfile("small", 1, 1, 2),
		},
		policies: map[string]*mokkav1alpha1.SGPURuntimePolicy{},
	}

	training := []string{"training"}
	warm := testPolicy("inventory-warm", 1, mokkav1alpha1.PolicyTargetRef{}, gpuCelsius(50))
	warm.Generation = 5
	w.add(
		warm,
		testPolicy("rack-hot", 2, mokkav1alpha1.PolicyTargetRef{RackGroups: training, RackIndexes: []int32{0}}, gpuCelsius(90)),
		testPolicy("rack-cool", 3, mokkav1alpha1.PolicyTargetRef{RackGroups: training, RackIndexes: []int32{0}}, gpuCelsius(40)),
		testPolicy("rack-1-failed", 4, mokkav1alpha1.PolicyTargetRef{RackGroups: training, RackIndexes: []int32{1}}, failedGPU()),
		testPolicy("inference-failed", 5, mokkav1alpha1.PolicyTargetRef{RackGroups: []string{"inference"}}, failedGPU()),
	)

	return w
}

func (w *world) add(policies ...*mokkav1alpha1.SGPURuntimePolicy) {
	for _, policy := range policies {
		w.policies[policy.Name] = policy
	}
}

// manifest evaluates the inventory's policies against the cached inventory and
// profiles, then lists the rack's inputs.
func (w *world) manifest() (Manifest, error) {
	evaluation, err := sgpupolicy.Evaluate(
		w.rack.Spec.InventoryRef.Name, w.inventory, w.profiles, slices.Collect(maps.Values(w.policies)),
	)
	if err != nil {
		return Manifest{}, err
	}

	return RackManifest(w.rack, w.inventory, w.profiles[w.rack.Spec.ProfileRef.Name], evaluation)
}

func testProfile(name string, generation int64, nodesPerRack, gpus int32) *mokkav1alpha1.SGPURackProfile {
	return &mokkav1alpha1.SGPURackProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Generation: generation},
		Spec: mokkav1alpha1.SGPURackProfileSpec{
			Rack: mokkav1alpha1.SGPURackShape{NodesPerRack: nodesPerRack},
			Node: mokkav1alpha1.SGPUNode{GPUs: mokkav1alpha1.SGPUGPUs{Count: gpus}},
		},
	}
}

// testPolicy targets inventory dev at generation 1. It is created at the given
// second, and its UID follows its name.
func testPolicy(
	name string,
	created int64,
	target mokkav1alpha1.PolicyTargetRef,
	runtime *mokkav1alpha1.RuntimeState,
) *mokkav1alpha1.SGPURuntimePolicy {
	target.Group, target.Kind, target.Name = mokkav1alpha1.GroupName, "SGPUInventory", "dev"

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

func gpuCelsius(celsius int32) *mokkav1alpha1.RuntimeState {
	return &mokkav1alpha1.RuntimeState{Telemetry: &mokkav1alpha1.RuntimeTelemetry{
		Temperature: &mokkav1alpha1.TemperatureTelemetry{GPUCelsius: new(celsius)},
	}}
}

func failedGPU() *mokkav1alpha1.RuntimeState {
	return &mokkav1alpha1.RuntimeState{DeviceState: mokkav1alpha1.DeviceStateFailed}
}

func eccDisabled() *mokkav1alpha1.RuntimeState {
	return &mokkav1alpha1.RuntimeState{Modes: &mokkav1alpha1.RuntimeModes{ECC: "Disabled"}}
}
