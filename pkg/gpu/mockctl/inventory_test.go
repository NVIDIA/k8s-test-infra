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
