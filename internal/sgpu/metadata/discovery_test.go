// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package metadata

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/NVIDIA/k8s-test-infra/api/v1alpha1"
)

// The fixtures are one-shot GFD v0.20.2 output from Mokka's CPU NVML,
// PCI and machine-type surfaces, with MIG profiles loaded and timestamps off.
func TestDiscoveryLabelsMatchCPUProfiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, product, family, compute, memory string
		count                                  int
		mig                                    bool
	}{
		{"a100", "NVIDIA A100-SXM4-40GB", "Ampere", "8.0", "40Gi", 8, true},
		{"t4", "NVIDIA T4", "Turing", "7.5", "16Gi", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/gfd-" + tc.name + ".json")
			require.NoError(t, err)
			want := map[string]string{}
			require.NoError(t, json.Unmarshal(raw, &want))
			want[NvidiaPCILabel] = "true"
			gpus := api.SGPUGPUs{Model: api.GPUModel{Vendor: "NVIDIA", ProductName: tc.product, Architecture: tc.family, ComputeCapability: testCapability(t, tc.compute)}, Memory: api.GPUMemory{Capacity: resource.MustParse(tc.memory)}, Capabilities: &api.GPUCapabilities{MIG: &api.MIGCapability{Supported: tc.mig}}}
			got := DiscoveryLabels(tc.count, gpus, &api.SGPUSoftware{DriverVersion: "580.65.06", CUDAVersion: "13.0"})
			require.Equal(t, want, got)
			for key := range got {
				require.Contains(t, DiscoveryLabelKeys(), key)
			}
		})
	}
}

func TestDiscoveryNamesMatchGFD(t *testing.T) {
	t.Parallel()
	labels := DiscoveryLabels(1, api.SGPUGPUs{Model: api.GPUModel{ProductName: "NVIDIA  A100 (PCIe)"}}, nil)
	require.Equal(t, "NVIDIA-A100-PCIe", labels[GPUProductLabel])
	require.Equal(t, "NVIDIA-A100-PCIe", labels["nvidia.com/gpu.machine"])
}

func TestDiscoveryLabelsWithMissingInputs(t *testing.T) {
	t.Parallel()
	gpus := api.SGPUGPUs{Memory: api.GPUMemory{Capacity: resource.MustParse("40Gi")}, PCI: api.GPUPCI{VendorID: "1234"}}
	got := DiscoveryLabels(1, gpus, nil)
	for _, key := range []string{GPUProductLabel, NvidiaPCILabel, "nvidia.com/cuda.driver-version.full", "nvidia.com/gpu.compute.major", "nvidia.com/gpu.machine", "nvidia.com/gpu.family"} {
		require.NotContains(t, got, key)
	}
	got = DiscoveryLabels(1, gpus, &api.SGPUSoftware{DriverVersion: "550.90"})
	require.Contains(t, got, "nvidia.com/cuda.driver-version.revision")
	require.Empty(t, got["nvidia.com/cuda.driver-version.revision"])
}

func TestDiscoveryFamilyWithoutComputeCapability(t *testing.T) {
	t.Parallel()
	gpus := api.SGPUGPUs{Model: api.GPUModel{Architecture: "Ampere"}}
	labels := DiscoveryLabels(1, gpus, nil)
	require.Equal(t, "ampere", labels["nvidia.com/gpu.family"])
	require.NotContains(t, labels, "nvidia.com/gpu.compute.major")
	require.NotContains(t, labels, "nvidia.com/gpu.compute.minor")
}

func TestDiscoveryGPUFamily(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ architecture, capability, family string }{
		{"ada_lovelace", "8.9", "ada-lovelace"},
		{"Ampere", "8.9", "ampere"},
		{"", "8.9", "ada-lovelace"},
		{"unknown", "7.0", "volta"},
		{"unknown", "7.5", "turing"},
		{"", "15.0", "undefined"},
	} {
		gpus := api.SGPUGPUs{Model: api.GPUModel{Architecture: tc.architecture, ComputeCapability: testCapability(t, tc.capability)}}
		got := DiscoveryLabels(1, gpus, nil)
		require.Equal(t, tc.family, got["nvidia.com/gpu.family"])
	}
}

func testCapability(t *testing.T, value string) *api.ComputeCapability {
	t.Helper()
	var cc api.ComputeCapability
	_, err := fmt.Sscanf(value, "%d.%d", &cc.Major, &cc.Minor)
	require.NoError(t, err)
	return &cc
}
