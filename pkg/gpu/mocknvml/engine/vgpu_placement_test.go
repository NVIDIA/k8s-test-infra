// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// placementHost is an A100-like host whose two types share eight placement
// slots: the 4C type takes one slot at any of them, the 10C type two at even
// ones.
func placementHost(heterogeneous bool, instances ...VGPUInstanceConfig) *VirtualizationConfig {
	return &VirtualizationConfig{
		Mode:         VirtualizationModeHostVGPU,
		HostVGPUMode: "sriov",
		VGPU: &VGPUConfig{
			HeterogeneousMode: heterogeneous,
			Types: []VGPUTypeConfig{
				{ID: 474, Name: "NVIDIA A100-4C", FramebufferMiB: 4096, MaxInstances: 8,
					PlacementSize: 1, Placements: []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
				{ID: 476, Name: "NVIDIA A100-10C", FramebufferMiB: 10240, MaxInstances: 4,
					PlacementSize: 2, Placements: []uint32{0, 2, 4, 6}},
				{ID: 475, Name: "NVIDIA A100-5C", FramebufferMiB: 5120, MaxInstances: 8},
			},
			Instances: instances,
		},
	}
}

func runningPlacements(t *testing.T, d *ConfigurableDevice) []uint32 {
	t.Helper()
	v, ret := d.vgpuHost()
	require.Equal(t, nvml.SUCCESS, ret)
	insts := d.vgpuInstances(v.VGPU)
	out := make([]uint32, len(insts))
	for i, inst := range insts {
		out[i] = inst.PlacementID
	}
	return out
}

func TestVgpuPlacements_Supported(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, placementHost(false)), 0)

	size, ids, ret := d.VgpuTypeSupportedPlacements(476, false)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(2), size)
	require.Equal(t, []uint32{0, 2, 4, 6}, ids)

	_, ids, ret = d.VgpuTypeSupportedPlacements(474, true)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 1, 2, 3, 4, 5, 6, 7}, ids)

	_, _, ret = d.VgpuTypeSupportedPlacements(475, false)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "a type without placements has none to report")
	_, _, ret = d.VgpuTypeSupportedPlacements(999, false)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
}

func TestHomogeneousPlacements_PackDensely(t *testing.T) {
	t.Parallel()
	require.Equal(t, []uint32{0, 2, 4}, homogeneousPlacements(VGPUTypeConfig{PlacementSize: 2, Placements: []uint32{0, 1, 2, 3, 4}}))
}

// Without heterogeneous mode the running instances fill the homogeneous
// placements in order, report no placement, and lock out every other type.
func TestVgpuPlacements_HomogeneousHost(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, placementHost(false, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 1})), 0)

	_, ids, ret := d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{2, 4, 6}, ids)
	_, ids, ret = d.VgpuTypeCreatablePlacements(474)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, ids, "another type cannot join a homogeneous GPU")

	require.Equal(t, []uint32{nvml.INVALID_VGPU_PLACEMENT_ID}, runningPlacements(t, d))

	mode, ret := d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), mode.Mode)
}

// Pinned instances take their placements first; the rest take the first free
// one, and what is left is creatable.
func TestVgpuPlacements_HeterogeneousHost(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, placementHost(true,
		VGPUInstanceConfig{Type: "NVIDIA A100-4C", Count: 2},
		VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 1, Placements: []uint32{0}},
	)), 0)

	require.Equal(t, []uint32{2, 3, 0}, runningPlacements(t, d))
	v, ret := d.vgpuHost()
	require.Equal(t, nvml.SUCCESS, ret)
	got, ok := d.vgpuInstance(v.VGPU, 2)
	require.True(t, ok, "a lookup by slot places the instance as the listing does")
	require.Equal(t, uint32(0), got.PlacementID)

	_, ids, ret := d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{4, 6}, ids)
	_, ids, ret = d.VgpuTypeCreatablePlacements(474)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{4, 5, 6, 7}, ids)

	creatable, ret := d.VgpuCreatableTypeIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{474, 476}, creatable, "a type without placements cannot run in heterogeneous mode")

	mode, ret := d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), mode.Mode)
}

func TestVgpuPlacements_FullTypeIsNotCreatable(t *testing.T) {
	t.Parallel()
	v := placementHost(true, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 1})
	v.VGPU.Types[1].MaxInstances = 1
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	_, ids, ret := d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, ids)
}

func TestVgpuCapabilities_Defaults(t *testing.T) {
	t.Parallel()
	d := vgpuDevice(t, newVgpuEngine(t, 1, placementHost(false)), 0)
	for c, want := range map[nvml.DeviceVgpuCapability]uint32{
		nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES: 1,
		nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_SIZES:    1,
		nvml.DEVICE_VGPU_CAP_HOMOGENEOUS_PLACEMENTS:           1,
		nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU:                 0,
		nvml.DEVICE_VGPU_CAP_READ_DEVICE_BUFFER_BW:            0,
	} {
		got, ret := d.VgpuCapability(c)
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, want, got, vgpuCapabilityNames[c])
	}
	_, ret := d.VgpuCapability(nvml.DEVICE_VGPU_CAP_COUNT)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)

	// A host whose types declare no placements cannot mix them.
	plain := vgpuDevice(t, newVgpuEngine(t, 1, vgpuHostVirtualization(1)), 0)
	got, ret := plain.VgpuCapability(nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Zero(t, got)
	_, ret = plain.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
}

func TestVgpuCapabilities_Configured(t *testing.T) {
	t.Parallel()
	v := placementHost(false)
	v.VGPU.Capabilities = map[string]uint32{"read_device_buffer_bw": 2_000_000, "homogeneous_placements": 0}
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	got, ret := d.VgpuCapability(nvml.DEVICE_VGPU_CAP_READ_DEVICE_BUFFER_BW)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(2_000_000), got)
	got, ret = d.VgpuCapability(nvml.DEVICE_VGPU_CAP_HOMOGENEOUS_PLACEMENTS)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Zero(t, got)
}

func TestVgpuPlacementExports_NotSupportedOffAHost(t *testing.T) {
	t.Parallel()
	d := newTestDeviceWithConfig(t, &DeviceConfig{})
	_, _, ret := d.VgpuTypeSupportedPlacements(474, false)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
	_, ret = d.VgpuCapability(nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret)
}

func TestVgpuHeterogeneousMode_SetRoundTrips(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: placementHost(false)})

	require.Equal(t, nvml.SUCCESS, d.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{Mode: uint32(nvml.FEATURE_ENABLED)}))
	mode, ret := d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_ENABLED), mode.Mode)
	data, err := os.ReadFile(configOverrides.pathFn())
	require.NoError(t, err)
	require.Contains(t, string(data), "heterogeneous_mode: true")

	require.Equal(t, nvml.SUCCESS, d.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{Mode: uint32(nvml.FEATURE_DISABLED)}))
	mode, ret = d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(nvml.FEATURE_DISABLED), mode.Mode)

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{Mode: 7}))
}

func TestVgpuHeterogeneousMode_SetRefusedWhileInstancesRun(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{
		Virtualization: placementHost(false, VGPUInstanceConfig{Type: "NVIDIA A100-4C", Count: 1}),
	})
	require.Equal(t, nvml.ERROR_IN_USE, d.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{Mode: uint32(nvml.FEATURE_ENABLED)}))
}

func TestVgpuHeterogeneousModeSettable(t *testing.T) {
	t.Parallel()
	idle := &DeviceConfig{Virtualization: placementHost(false)}
	require.NoError(t, idle.VgpuHeterogeneousModeSettable())

	busy := &DeviceConfig{Virtualization: placementHost(false, VGPUInstanceConfig{Type: "NVIDIA A100-4C"})}
	require.ErrorIs(t, busy.VgpuHeterogeneousModeSettable(), ErrVgpuHeterogeneousModeInUse)

	require.ErrorIs(t, (&DeviceConfig{}).VgpuHeterogeneousModeSettable(), ErrNotVgpuHost)

	incapable := &DeviceConfig{Virtualization: placementHost(false)}
	incapable.Virtualization.VGPU.Capabilities = map[string]uint32{
		"heterogeneous_timeslice_profiles": 0,
		"heterogeneous_timeslice_sizes":    0,
	}
	require.ErrorIs(t, incapable.VgpuHeterogeneousModeSettable(), ErrVgpuCapabilityUnsupported,
		"a writer must refuse the mode once an override has turned the capability off")
}

func TestVgpuCapabilities_SetRoundTrips(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: placementHost(false)})

	require.Equal(t, nvml.SUCCESS, d.SetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU, nvml.FEATURE_ENABLED))
	on, ret := d.GetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU)
	require.Equal(t, nvml.SUCCESS, ret)
	require.True(t, on)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_WARM_UPDATE, nvml.FEATURE_ENABLED),
		"a query-only capability cannot be set")
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_ENABLED, nvml.FEATURE_ENABLED),
		"MIG time-slicing needs the GPU to support it")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_COUNT, nvml.FEATURE_ENABLED))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuCapabilities(nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU, 5))
}

// The writer re-checks under its lock, so instances another process started
// since the caller looked still refuse the change.
func TestVgpuHeterogeneousMode_WriterSeesInstancesStartedElsewhere(t *testing.T) {
	persistSetterWrites(t)
	require.NoError(t, os.WriteFile(configOverrides.pathFn(), []byte(
		"devices:\n  \"0\":\n    virtualization:\n      vgpu:\n        instances:\n          - type: \"NVIDIA A100-4C\"\n"), 0o600))
	w := &fileOverrideWriter{path: configOverrides.pathFn()}
	err := w.SetVgpuHeterogeneousMode(0, true, &DeviceConfig{Virtualization: placementHost(false)})
	require.ErrorIs(t, err, ErrVgpuHeterogeneousModeInUse)
}

func TestVgpuCapabilities_RejectNegativeCapability(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: placementHost(false)})

	_, ret := d.VgpuCapability(-1)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, d.SetVgpuCapabilities(-1, nvml.FEATURE_ENABLED))
}

func TestVgpuPlacements_HomogeneousFullPlacementsAreNotCreatable(t *testing.T) {
	t.Parallel()
	v := placementHost(false, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 2})
	v.VGPU.Types[1].Placements = []uint32{0, 2}
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	_, ids, ret := d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, ids)
	creatable, ret := d.VgpuCreatableTypeIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, creatable, "a type whose placements are all taken is not creatable, below max_instances or not")
}

func TestVgpuPlacements_HeterogeneousCreatableRespectsFramebuffer(t *testing.T) {
	t.Parallel()
	// 40 GiB board: three 12 GiB instances leave 4 GiB, room for a 4C but no
	// 8C, although the 8C placement 6 is still free.
	v := placementHost(true, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 3})
	v.VGPU.Types[1].FramebufferMiB = 12288
	v.VGPU.Types[1].MaxInstances = 3
	v.VGPU.Types = append(v.VGPU.Types, VGPUTypeConfig{ID: 477, Name: "NVIDIA A100-8C", FramebufferMiB: 8192, MaxInstances: 4,
		PlacementSize: 2, Placements: []uint32{0, 2, 4, 6}})
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	_, ids, ret := d.VgpuTypeCreatablePlacements(477)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, ids)
	_, ids, ret = d.VgpuTypeCreatablePlacements(474)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{6, 7}, ids)
	creatable, ret := d.VgpuCreatableTypeIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{474}, creatable)
}

// Declared homogeneous placements replace the packing of the mixed-size ones,
// in the supported list and in what a homogeneous GPU can still create.
func TestVgpuPlacements_DeclaredHomogeneousPlacements(t *testing.T) {
	t.Parallel()
	v := placementHost(false, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Count: 2})
	v.VGPU.Types[1].MaxInstances = 3
	v.VGPU.Types[1].PlacementSize = 4
	v.VGPU.Types[1].Placements = []uint32{0, 4}
	v.VGPU.Types[1].HomogeneousPlacements = []uint32{0, 4, 8}
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	_, ids, ret := d.VgpuTypeSupportedPlacements(476, true)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 4, 8}, ids)
	_, ids, ret = d.VgpuTypeSupportedPlacements(476, false)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{0, 4}, ids)

	_, ids, ret = d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{8}, ids, "a third instance fits in equal-size mode")
	creatable, ret := d.VgpuCreatableTypeIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{476}, creatable)
}

// Each heterogeneous capability allows its own kind of mix, so a GPU running
// 4C offers no 10C placement with heterogeneous sizes off.
func TestVgpuPlacements_HeterogeneousCreatableRespectsCapabilities(t *testing.T) {
	t.Parallel()
	v := placementHost(true, VGPUInstanceConfig{Type: "NVIDIA A100-4C"})
	v.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_sizes": 0}
	d := vgpuDevice(t, newVgpuEngine(t, 1, v), 0)

	_, ids, ret := d.VgpuTypeCreatablePlacements(476)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Empty(t, ids)
	_, ids, ret = d.VgpuTypeCreatablePlacements(474)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{1, 2, 3, 4, 5, 6, 7}, ids, "more of the running type is no mix")
	creatable, ret := d.VgpuCreatableTypeIDs()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, []uint32{474}, creatable)
}

// A runtime override is not validated, so a placement whose instance runs
// past the last slot must be refused by the layout rather than index past
// its bitmap.
func TestVgpuHeterogeneousLayout_PlacementPastTheLastSlot(t *testing.T) {
	t.Parallel()
	v := placementHost(true, VGPUInstanceConfig{Type: "NVIDIA A100-10C", Placements: []uint32{65533}})
	v.VGPU.Types[1].PlacementSize = 4
	v.VGPU.Types[1].Placements = []uint32{65533}

	slots, _, err := vgpuHeterogeneousLayout(v.VGPU)
	require.EqualError(t, err, "vgpu.instances[0].placements[0]: 65533 overlaps another instance")
	require.Equal(t, uint32(nvml.INVALID_VGPU_PLACEMENT_ID), slots[0].placement)
	require.Empty(t, heterogeneousCreatable(v.VGPU, v.VGPU.Types[1], 0))
}

// Instances another process started since the device last read the document
// refuse the change end to end, as IN_USE.
func TestVgpuHeterogeneousMode_SetSeesInstancesStartedElsewhere(t *testing.T) {
	persistSetterWrites(t)
	d := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: placementHost(false)})
	_, ret := d.GetVgpuHeterogeneousMode()
	require.Equal(t, nvml.SUCCESS, ret)

	require.NoError(t, os.WriteFile(configOverrides.pathFn(), []byte(
		"devices:\n  \"0\":\n    virtualization:\n      vgpu:\n        instances:\n          - type: \"NVIDIA A100-4C\"\n"), 0o600))
	require.Equal(t, nvml.ERROR_IN_USE, d.SetVgpuHeterogeneousMode(nvml.VgpuHeterogeneousMode{Mode: uint32(nvml.FEATURE_ENABLED)}))
}

// A type is exclusive only for the mixes its host refuses: in heterogeneous
// mode, each heterogeneous capability that is on lifts one exclusivity.
func TestVgpuTypeCapabilities_FollowHeterogeneousMode(t *testing.T) {
	t.Parallel()
	exclusivity := func(t *testing.T, v *VirtualizationConfig) [2]bool {
		t.Helper()
		got, ret := newVgpuEngine(t, 1, v).VgpuType(474)
		require.Equal(t, nvml.SUCCESS, ret)
		return [2]bool{got.Capabilities[nvml.VGPU_CAP_EXCLUSIVE_TYPE], got.Capabilities[nvml.VGPU_CAP_EXCLUSIVE_SIZE]}
	}
	require.Equal(t, [2]bool{true, true}, exclusivity(t, placementHost(false)), "a homogeneous GPU runs one type")
	require.Equal(t, [2]bool{false, false}, exclusivity(t, placementHost(true)))

	sizesOff := placementHost(true)
	sizesOff.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_sizes": 0}
	require.Equal(t, [2]bool{false, true}, exclusivity(t, sizesOff))

	pinned := placementHost(true)
	on := true
	pinned.VGPU.Types[0].Capabilities = &VGPUTypeCapabilities{ExclusiveType: &on}
	require.Equal(t, [2]bool{true, false}, exclusivity(t, pinned), "the type's own setting wins")
}
