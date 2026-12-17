// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mockctl

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// The inventory lists every GPU of the profile under each name a target
// accepts: the index, and the UUID, serial and bus ID the profile declares.
// The values are copied from gb200.yaml, whose superchips share a serial.
func TestInventory(t *testing.T) {
	t.Parallel()

	require.Equal(t, []GPU{
		{Index: 0, UUID: "GPU-b200b200-0000-0000-0000-000000000000", Serial: "1562849103700", BDF: "0000:0A:00.0"},
		{Index: 1, UUID: "GPU-b200b200-0000-0000-0000-000000000001", Serial: "1562849103700", BDF: "0000:0B:00.0"},
		{Index: 2, UUID: "GPU-b200b200-0000-0000-0000-000000000002", Serial: "1562849103701", BDF: "0000:4A:00.0"},
		{Index: 3, UUID: "GPU-b200b200-0000-0000-0000-000000000003", Serial: "1562849103701", BDF: "0000:4B:00.0"},
	}, Inventory(loadProfile(t, "gb200")))
}

// Each name the inventory lists for a GPU resolves back to that GPU, in every
// shipped profile and in one that leaves bus IDs to the mock: the bus ID and
// UUID always, and the serial unless another GPU shares it, which is
// ambiguous. A GPU that declares no pci.bus_id is listed at the address the
// engine serves it at, the one it inherits from the base mock (R14).
func TestInventoryNamesResolveBack(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join(shippedProfiles, "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			requireNamesResolveBack(t, cfg)
		})
	}

	t.Run("a GPU without pci.bus_id", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-00000000-0000-0000-0000-000000000000"
    serial: "1000"
    pci:
      bus_id: "0000:1A:00.0"
  - index: 1
    uuid: "GPU-00000000-0000-0000-0000-000000000001"
    serial: "1001"
`), 0o600))
		cfg, err := LoadConfig(path)
		require.NoError(t, err)

		require.Equal(t, []GPU{
			{Index: 0, UUID: "GPU-00000000-0000-0000-0000-000000000000", Serial: "1000", BDF: "0000:1A:00.0"},
			{Index: 1, UUID: "GPU-00000000-0000-0000-0000-000000000001", Serial: "1001", BDF: "0000:01:00.0"},
		}, Inventory(cfg))
		requireNamesResolveBack(t, cfg)
	})

	// The engine also reads a short BB:DD.F bus ID, as domain 0, and the
	// inventory lists it as the profile spells it, so bdf: takes that form
	// too.
	t.Run("a short pci.bus_id", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: "1.0"
system:
  driver_version: "550.163.01"
devices:
  - index: 0
    uuid: "GPU-00000000-0000-0000-0000-000000000000"
    serial: "1000"
    pci:
      bus_id: "1A:00.0"
  - index: 1
    uuid: "GPU-00000000-0000-0000-0000-000000000001"
    serial: "1001"
    pci:
      bus_id: "0000:1B:00.0"
`), 0o600))
		cfg, err := LoadConfig(path)
		require.NoError(t, err)

		require.Equal(t, []GPU{
			{Index: 0, UUID: "GPU-00000000-0000-0000-0000-000000000000", Serial: "1000", BDF: "1A:00.0"},
			{Index: 1, UUID: "GPU-00000000-0000-0000-0000-000000000001", Serial: "1001", BDF: "0000:1B:00.0"},
		}, Inventory(cfg))
		requireNamesResolveBack(t, cfg)
	})
}

// requireNamesResolveBack checks that each name Inventory lists for a GPU of
// cfg resolves to that GPU.
func requireNamesResolveBack(t *testing.T, cfg *engine.Config) {
	t.Helper()
	gpus := Inventory(cfg)
	require.Len(t, gpus, cfg.NumDevices)

	sharing := map[string]int{}
	for _, gpu := range gpus {
		sharing[gpu.Serial]++
	}
	for _, gpu := range gpus {
		want := Target{Index: gpu.Index}
		for _, spec := range []string{"bdf:" + gpu.BDF, gpu.UUID} {
			got, err := ResolveTarget(spec, cfg)
			require.NoError(t, err, "GPU %d by %q", gpu.Index, spec)
			require.Equal(t, want, got, "GPU %d by %q", gpu.Index, spec)
		}

		spec := "serial:" + gpu.Serial
		got, err := ResolveTarget(spec, cfg)
		if sharing[gpu.Serial] > 1 {
			require.ErrorIs(t, err, ErrAmbiguousTarget, "GPU %d by %q, which another GPU shares", gpu.Index, spec)
			continue
		}
		require.NoError(t, err, "GPU %d by %q", gpu.Index, spec)
		require.Equal(t, want, got, "GPU %d by %q", gpu.Index, spec)
	}
}

// Without a profile only the indices are known, and without a config not
// even those.
func TestInventoryWithoutAProfile(t *testing.T) {
	t.Parallel()

	require.Equal(t, []GPU{{Index: 0}, {Index: 1}}, Inventory(&engine.Config{NumDevices: 2}))
	require.Empty(t, Inventory(nil))
}

// The JSON names are the wire form. The index and UUID are always present; a
// serial or bus ID the profile leaves unset is left out.
func TestGPUJSON(t *testing.T) {
	t.Parallel()

	full, err := json.Marshal(GPU{Index: 1, UUID: "GPU-b", Serial: "1562849103700", BDF: "0000:0B:00.0"})
	require.NoError(t, err)
	require.JSONEq(t, `{"index":1,"uuid":"GPU-b","serial":"1562849103700","bdf":"0000:0B:00.0"}`, string(full))

	bare, err := json.Marshal(GPU{})
	require.NoError(t, err)
	require.JSONEq(t, `{"index":0,"uuid":""}`, string(bare))
}
