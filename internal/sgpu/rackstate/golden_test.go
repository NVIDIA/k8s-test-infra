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

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	mokkav1alpha1 "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackrender"
	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/rackstate"
)

var update = flag.Bool("update", false, "rewrite the golden rack states from the profiles in testdata")

func TestCompiledRackStatesMatchTheGoldens(t *testing.T) {
	t.Parallel()

	goldens := []struct {
		profile string
		bound   int
	}{
		{profile: "gb300-nvl72", bound: 2},
		{profile: "a100-pcie", bound: 1},
		{profile: "l40s", bound: 1},
	}
	for _, golden := range goldens {
		t.Run(golden.profile, func(t *testing.T) {
			t.Parallel()

			rack, profile := publishedRack(t, golden.profile, golden.bound)
			state, err := rackstate.Compile(rack, profile)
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

// publishedRack renders the only rack of an inventory from the profile in
// testdata, binds its first slots and publishes its spec.
func publishedRack(t *testing.T, name string, bound int) (*mokkav1alpha1.SGPURack, *mokkav1alpha1.SGPURackProfile) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "profiles", name+".yaml"))
	require.NoError(t, err)
	profile := &mokkav1alpha1.SGPURackProfile{}
	require.NoError(t, yaml.UnmarshalStrict(data, profile))
	profile.UID = types.UID(name + "-uid")
	profile.Generation = 2
	require.NoError(t, rackrender.ValidateProfile(profile.Spec))

	inventoryUID := types.UID(name + "-inventory-uid")
	rendered, err := rackrender.RenderRack(rackrender.RackInput{
		InventoryName: "golden",
		InventoryUID:  inventoryUID,
		Group: mokkav1alpha1.RackGroup{
			ID: "compute", Count: 1, ProfileRef: mokkav1alpha1.ProfileReference{Name: profile.Name},
		},
		Profile: profile,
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

	return rack, profile
}
