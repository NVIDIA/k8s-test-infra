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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
	"github.com/stretchr/testify/require"
)

func TestNVML13SymbolsAreExportedAndVersioned(t *testing.T) {
	// A symbol is exported by the generated stubs until a hand-written export
	// replaces it, so every bridge source counts.
	sources, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var exports strings.Builder
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		exports.Write(src)
	}
	types, err := os.ReadFile("nvml_types.h")
	require.NoError(t, err)

	requiredSymbols := []struct {
		name             string
		addedDriver      string
		addedNVMLLibrary string
		requiredCType    string
	}{
		{
			name:             "nvmlDeviceGetVgpuSchedulerLog_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerLogInfo_v2_t",
		},
		{
			name:             "nvmlDeviceGetVgpuSchedulerState_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerStateInfo_v2_t",
		},
		{
			name:             "nvmlDeviceSetVgpuSchedulerState_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerState_v2_t",
		},
		{
			name:             "nvmlDeviceVgpuForceGspUnload",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
		},
		{
			name:             "nvmlGpuInstanceGetVgpuSchedulerLog_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerLogInfo_v2_t",
		},
		{
			name:             "nvmlGpuInstanceGetVgpuSchedulerState_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerStateInfo_v2_t",
		},
		{
			name:             "nvmlGpuInstanceSetVgpuSchedulerState_v2",
			addedDriver:      "580.0",
			addedNVMLLibrary: "13.0",
			requiredCType:    "nvmlVgpuSchedulerState_v2_t",
		},
	}

	registry := engine.GetFunctionRegistry()
	for _, symbol := range requiredSymbols {
		t.Run(symbol.name+"/nvml-"+symbol.addedNVMLLibrary, func(t *testing.T) {
			require.Contains(t, exports.String(), "//export "+symbol.name+"\n")

			if symbol.requiredCType != "" {
				require.Contains(t, string(types), symbol.requiredCType,
					"missing C type %s", symbol.requiredCType)
			}

			version, ok := registry[symbol.name]
			require.True(t, ok, "missing version registry entry for %s", symbol.name)
			require.Equal(t, symbol.addedDriver, version.Added)
		})
	}
}
