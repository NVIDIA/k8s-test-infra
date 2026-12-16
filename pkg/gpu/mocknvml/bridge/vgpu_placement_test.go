// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
)

// placementHost runs a 10C instance pinned at placement 4 and a 4C one
// beside it, in heterogeneous mode unless heterogeneous is false, in which
// case it runs only the 4C one. The 8C type's placements overlap, so its
// homogeneous placements are fewer than its heterogeneous ones.
func placementHost(heterogeneous bool) string {
	instances := `        - {type: "NVIDIA A100-4C"}
        - {type: "NVIDIA A100-10C", placements: [4]}
`
	if !heterogeneous {
		instances = `        - {type: "NVIDIA A100-4C"}
`
	}
	mode := "false"
	if heterogeneous {
		mode = "true"
	}
	return profile(driverWithSystemEvents, 1, `  memory:
    total_bytes: 42949672960
  virtualization:
    mode: host_vgpu
    host_vgpu_mode: sriov
    vgpu:
      heterogeneous_mode: `+mode+`
      types:
        - {id: 474, name: "NVIDIA A100-4C", framebuffer_mib: 4096, max_instances: 8, placement_size: 1, placements: [0, 1, 2, 3, 4, 5, 6, 7]}
        - {id: 476, name: "NVIDIA A100-10C", framebuffer_mib: 10240, max_instances: 4, placement_size: 2, placements: [0, 2, 4, 6]}
        - {id: 477, name: "NVIDIA A100-8C", framebuffer_mib: 8192, max_instances: 4, placement_size: 2, placements: [0, 1, 2, 3, 4, 5, 6]}
      instances:
`+instances)
}

// The exports write through each struct's go-nvml twin, so sizes and field
// offsets must agree with go-nvml's.
func TestVgpuPlacementStructLayouts_MatchGoNvml(t *testing.T) {
	t.Parallel()
	got := vgpuPlacementLayoutsForTest()
	require.Equal(t, unsafe.Sizeof(nvml.VgpuHeterogeneousMode{}), got["nvmlVgpuHeterogeneousMode_t"])
	require.Equal(t, unsafe.Sizeof(nvml.VgpuPlacementId{}), got["nvmlVgpuPlacementId_t"])
	require.Equal(t, unsafe.Sizeof(nvml.VgpuPlacementList{}), got["nvmlVgpuPlacementList_t"])
	require.Equal(t, unsafe.Offsetof(nvml.VgpuPlacementList{}.PlacementIds), got["nvmlVgpuPlacementList_t.placementIds"])
	require.Equal(t, unsafe.Offsetof(nvml.VgpuPlacementList{}.Mode), got["nvmlVgpuPlacementList_t.mode"])
}

// go-nvml stamps these versions; a mismatch would refuse every real caller.
func TestVgpuPlacementVersions_MatchGoNvml(t *testing.T) {
	t.Parallel()
	require.Equal(t, nvml.STRUCT_VERSION(nvml.VgpuPlacementList{}, 2), placementListVersionForTest())
	require.Equal(t, nvml.STRUCT_VERSION(nvml.VgpuHeterogeneousMode{}, 1), heterogeneousModeVersionForTest())
	require.Equal(t, nvml.STRUCT_VERSION(nvml.VgpuPlacementId{}, 1), placementIDVersionForTest())
}

func TestVgpuPlacementExports_RoundTripThroughTheCStructs(t *testing.T) {
	b := newBridgeEngine(t, placementHost(true))
	h := b.handle(t, 0)
	v2 := placementListVersionForTest()

	size, count, ids, ret := vgpuPlacementsForTest(h, 476, false, nvml.VGPU_PGPU_HETEROGENEOUS_MODE, v2, 8)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(2), size)
	require.Equal(t, uint32(4), count)
	require.Equal(t, []uint32{0, 2, 4, 6}, ids)

	size, count, _, ret = vgpuPlacementsForTest(h, 474, false, nvml.VGPU_PGPU_HETEROGENEOUS_MODE, v2, 2)
	require.Equal(t, nvml.ERROR_INSUFFICIENT_SIZE, ret)
	require.Equal(t, uint32(8), count, "a short buffer learns the count it needs")
	require.Equal(t, uint32(1), size)

	_, _, ids, ret = vgpuPlacementsForTest(h, 476, true, nvml.VGPU_PGPU_HETEROGENEOUS_MODE, v2, 4)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{2, 6}, ids, "the 4C instance took 0 and the 10C one 4..5")

	_, _, _, ret = vgpuPlacementsForTest(h, 476, false, 0, v2-1, 4)
	require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, ret)
	_, _, _, ret = vgpuPlacementsForTest(h, 999, false, 0, v2, 4)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)

	mode, ret := vgpuHeterogeneousModeForTest(h, heterogeneousModeVersionForTest())
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), mode)
	_, ret = vgpuHeterogeneousModeForTest(h, 0)
	require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, ret)
	require.Equal(t, nvml.ERROR_IN_USE,
		vgpuSetHeterogeneousModeForTest(h, heterogeneousModeVersionForTest(), uint32(nvml.FEATURE_DISABLED)))

	ids4, ret := b.device(t, 0).VgpuActiveInstanceIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Len(t, ids4, 2)
	placement, ret := vgpuPlacementIDForTest(ids4[1], placementIDVersionForTest())
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(4), placement)
	_, ret = vgpuPlacementIDForTest(ids4[1], 0)
	require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, ret)
	_, ret = vgpuPlacementIDForTest(1999, placementIDVersionForTest())
	require.Equal(t, nvml.ERROR_NOT_FOUND, ret)
}

func TestVgpuPlacementExports_HomogeneousHost(t *testing.T) {
	b := newBridgeEngine(t, placementHost(false))
	h := b.handle(t, 0)

	ids, ret := b.device(t, 0).VgpuActiveInstanceIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	placement, ret := vgpuPlacementIDForTest(ids[0], placementIDVersionForTest())
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.INVALID_VGPU_PLACEMENT_ID), placement)

	_, _, got, ret := vgpuPlacementsForTest(h, 476, false, nvml.VGPU_PGPU_HOMOGENEOUS_MODE, placementListVersionForTest(), 8)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 2, 4, 6}, got)
	_, _, got, ret = vgpuPlacementsForTest(h, 477, false, nvml.VGPU_PGPU_HOMOGENEOUS_MODE, placementListVersionForTest(), 8)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 2, 4, 6}, got, "the list's mode asks for the homogeneous placements")
	_, _, got, ret = vgpuPlacementsForTest(h, 477, false, nvml.VGPU_PGPU_HETEROGENEOUS_MODE, placementListVersionForTest(), 8)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 1, 2, 3, 4, 5, 6}, got)
	mode, ret := vgpuHeterogeneousModeForTest(h, heterogeneousModeVersionForTest())
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), mode)
}

// Setting the mode on an idle host persists it, as nvidia-smi vgpu
// --set-heterogeneous-mode expects to read back.
func TestVgpuHeterogeneousModeExport_SetPersists(t *testing.T) {
	config := strings.Replace(placementHost(false), `      instances:
        - {type: "NVIDIA A100-4C"}
`, "", 1)
	b := newBridgeEngine(t, config)
	h := b.handle(t, 0)

	require.Equal(t, nvml.SUCCESS,
		vgpuSetHeterogeneousModeForTest(h, heterogeneousModeVersionForTest(), uint32(nvml.FEATURE_ENABLED)))
	mode, ret := vgpuHeterogeneousModeForTest(h, heterogeneousModeVersionForTest())
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), mode)
	data, err := os.ReadFile(b.overridePath)
	require.NoError(t, err)
	require.Contains(t, string(data), "heterogeneous_mode: true")

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, vgpuSetHeterogeneousModeForTest(h, heterogeneousModeVersionForTest(), 9))
}

func TestVgpuCapabilityExports(t *testing.T) {
	b := newBridgeEngine(t, strings.Replace(placementHost(true), "      heterogeneous_mode: true\n",
		"      heterogeneous_mode: true\n      capabilities: {read_device_buffer_bw: 4000}\n", 1))
	h := b.handle(t, 0)

	value, ret := vgpuCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_READ_DEVICE_BUFFER_BW))
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(4000), value, "a bandwidth is a quantity, not a flag")

	value, ret = vgpuCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_HOMOGENEOUS_PLACEMENTS))
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(1), value)
	_, ret = vgpuCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_COUNT))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	_, ret = vgpuCapabilityForTest(h, 0xFFFFFFFF)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret, "a capability that arrives negative must not index the name table")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, vgpuSetCapabilityForTest(h, 0xFFFFFFFF, nvml.FEATURE_ENABLED))

	require.Equal(t, nvml.SUCCESS, vgpuSetCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_COMPUTE_MEDIA_ENGINE_GPU), nvml.FEATURE_ENABLED))
	value, ret = vgpuCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_COMPUTE_MEDIA_ENGINE_GPU))
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(1), value)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, vgpuSetCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_UVM_STUN), nvml.FEATURE_ENABLED))
}

func TestVgpuPlacementExports_NotSupportedOffAHost(t *testing.T) {
	b := newBridgeEngine(t, profile(driverWithSystemEvents, 1, ""))
	h := b.handle(t, 0)

	_, _, _, ret := vgpuPlacementsForTest(h, 474, false, 0, placementListVersionForTest(), 4)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = vgpuHeterogeneousModeForTest(h, heterogeneousModeVersionForTest())
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = vgpuCapabilityForTest(h, uint32(nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU))
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
}

// MIG-backed vGPU is not simulated, so a real GPU instance answers
// NOT_SUPPORTED once its arguments check out.
func TestGpuInstanceVgpuHeterogeneousModeExports(t *testing.T) {
	config := strings.Replace(migOffConfig, `driver_version: "550.163.01"`, `driver_version: "580.65.06"`, 1)
	device := bootMIGEngine(t, config, filepath.Join(t.TempDir(), "overrides.yaml"))
	ret, _ := migSetMode(device, nvml.DEVICE_MIG_ENABLE)
	require.Equal(t, nvml.SUCCESS, ret)
	gi, ret := migCreateGpuInstance(device, nvml.GPU_INSTANCE_PROFILE_1_SLICE, nil)
	require.Equal(t, nvml.SUCCESS, ret)
	_, _, ret = engine.GetEngine().GpuInstanceGetInfo(gi)
	require.Equal(t, nvml.SUCCESS, ret)

	for name, got := range gpuInstanceVgpuHeterogeneousModeForTest(gi, heterogeneousModeVersionForTest()) {
		require.Equal(t, nvml.ERROR_NOT_SUPPORTED, got, name)
	}
	for name, got := range gpuInstanceVgpuHeterogeneousModeForTest(gi, 0) {
		require.Equal(t, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, got, name+" with an unstamped struct")
	}
}
