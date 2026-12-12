// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

package engine

import (
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

// stateDevice declares every block the device-state setters gate on.
func stateDevice(t *testing.T) *ConfigurableDevice {
	t.Helper()
	return newTestDeviceWithConfig(t, &DeviceConfig{
		ComputeMode:      "default",
		GPUOperationMode: &GPUOperationModeConfig{Current: "all_on", Pending: "all_on"},
		Thermal:          &ThermalConfig{ShutdownThreshold_C: 92, SlowdownThreshold_C: 89, MaxOperating_C: 87, TargetTemperature_C: new(83)},
		Virtualization:   &VirtualizationConfig{Mode: "none"},
	})
}

// nvidia-smi -c changes the mode at once, so a reader sees the new one with no
// reset in between.
func TestSetComputeMode_RoundTrips(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	for _, mode := range []nvml.ComputeMode{
		nvml.COMPUTEMODE_EXCLUSIVE_PROCESS, nvml.COMPUTEMODE_PROHIBITED, nvml.COMPUTEMODE_DEFAULT,
	} {
		require.Equal(t, nvml.SUCCESS, dev.SetComputeMode(mode))
		got, ret := dev.GetComputeMode()
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, mode, got)
	}
}

func TestSetComputeMode_RefusesWhatTheDriverDoes(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetComputeMode(nvml.COMPUTEMODE_EXCLUSIVE_THREAD),
		"exclusive thread mode was removed from the driver")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetComputeMode(nvml.COMPUTEMODE_COUNT))

	got, ret := dev.GetComputeMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.COMPUTEMODE_DEFAULT, got, "a refused write must not land")
}

func TestSetComputeMode_RefusedWithMIGOn(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, a100MIGConfig())
	enableMIG(t, dev)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetComputeMode(nvml.COMPUTEMODE_PROHIBITED))
}

// --gom needs a reboot, so a write moves pending and leaves current alone.
func TestSetGpuOperationMode_TakesEffectAfterReset(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	require.Equal(t, nvml.SUCCESS, dev.SetGpuOperationMode(nvml.GOM_COMPUTE))

	current, pending, ret := dev.GetGpuOperationMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.GOM_ALL_ON, current)
	require.Equal(t, nvml.GOM_COMPUTE, pending)

	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetGpuOperationMode(nvml.GpuOperationMode(3)))
}

// A not_supported profile without the block keeps answering NOT_SUPPORTED, as
// the getter does there.
func TestSetGpuOperationMode_AbsentFromTheProfile(t *testing.T) {
	persistSetterWrites(t)
	d := shippedProfileDevice(t, "vrnvl72", "")

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetGpuOperationMode(nvml.GOM_COMPUTE))
}

func TestSetVirtualizationMode_RoundTrips(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	require.Equal(t, nvml.SUCCESS, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_PASSTHROUGH))
	got, ret := dev.GetVirtualizationMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_PASSTHROUGH, got)
}

func TestSetVirtualizationMode_Refusals(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU),
		"no vGPU types to host")
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_VGPU),
		"a GPU cannot turn itself into a guest")
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_HOST_VSGA))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetVirtualizationMode(nvml.GpuVirtualizationMode(5)))

	guest := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: &VirtualizationConfig{Mode: VirtualizationModeVGPU}})
	require.Equal(t, nvml.ERROR_NO_PERMISSION, guest.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_NONE),
		"a guest cannot change the mode the hypervisor gave it")
}

// A host whose profile declares the vGPU types can drop out of host mode and
// come back.
func TestSetVirtualizationMode_VgpuHostCanReturn(t *testing.T) {
	persistSetterWrites(t)
	host := newTestDeviceWithConfig(t, &DeviceConfig{Virtualization: vgpuHostVirtualization(0)})

	require.Equal(t, nvml.SUCCESS, host.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_NONE))
	require.False(t, host.IsVgpuHost())

	require.Equal(t, nvml.SUCCESS, host.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU))
	got, ret := host.GetVirtualizationMode()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU, got)
	require.True(t, host.IsVgpuHost())
}

// A board whose vGPU block would load as a host still cannot become one while
// MIG is on, which the config load refuses on a host too.
func TestSetVirtualizationMode_NoVgpuHostWithMIGOn(t *testing.T) {
	persistSetterWrites(t)
	cfg := a100MIGConfig()
	v := vgpuHostVirtualization(0)
	v.Mode = "none"
	cfg.Virtualization = v
	dev := newTestDeviceWithConfig(t, cfg)
	enableMIG(t, dev)

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU))
}

// Another process can turn MIG on after this one last read the document. The
// write judges MIG from the document under its lock, so it still refuses, and
// the document is left without a host.
func TestSetVirtualizationMode_NoVgpuHostWhenAnotherProcessTurnedMIGOn(t *testing.T) {
	persistSetterWrites(t)
	cfg := a100MIGConfig()
	v := vgpuHostVirtualization(0)
	v.Mode = "none"
	cfg.Virtualization = v
	dev := newTestDeviceWithConfig(t, cfg)
	// Reading the config caches the document as it stands; the frozen clock
	// keeps this process on that view after the other process writes.
	require.False(t, dev.IsVgpuHost())

	path := configOverrides.pathFn()
	require.NoError(t, os.WriteFile(path,
		[]byte("devices:\n  \"0\":\n    mig:\n      mode_current: enabled\n      mode_pending: enabled\n"), 0o600))

	require.False(t, dev.migPartitioned(), "this process must still see MIG off")

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), VirtualizationModeHostVGPU)
}

// nvidia-smi -acp: applications clocks start restricted, the driver default.
func TestAPIRestriction_RoundTrips(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	state, ret := dev.GetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.FEATURE_ENABLED, state)

	require.Equal(t, nvml.SUCCESS, dev.SetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS, nvml.FEATURE_DISABLED))
	state, ret = dev.GetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.FEATURE_DISABLED, state)

	require.Equal(t, nvml.SUCCESS, dev.SetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS, nvml.FEATURE_ENABLED))
	state, ret = dev.GetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.FEATURE_ENABLED, state)
}

func TestAPIRestriction_Refusals(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	_, ret := dev.GetAPIRestriction(nvml.RESTRICTED_API_SET_AUTO_BOOSTED_CLOCKS)
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, ret, "auto boost is not supported, as the auto-boost calls are not")
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED,
		dev.SetAPIRestriction(nvml.RESTRICTED_API_SET_AUTO_BOOSTED_CLOCKS, nvml.FEATURE_DISABLED))

	_, ret = dev.GetAPIRestriction(nvml.RESTRICTED_API_COUNT)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT,
		dev.SetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS, nvml.EnableState(2)))
}

// A bad value fails the config load, in the defaults or on one device,
// instead of silently reading as restricted.
func TestValidateYAMLConfig_RejectsUnknownAPIRestriction(t *testing.T) {
	t.Parallel()
	config := func(defaults, device string) *YAMLConfig {
		return &YAMLConfig{
			Version: "1.0",
			System:  SystemConfig{DriverVersion: "580.95.05", NumDevices: 3},
			DeviceDefaults: DeviceConfig{
				APIRestrictions: &APIRestrictionsConfig{ApplicationsClocks: defaults},
			},
			Devices: []DeviceOverride{{Index: 2, DeviceConfig: DeviceConfig{
				APIRestrictions: &APIRestrictionsConfig{ApplicationsClocks: device},
			}}},
		}
	}
	for _, state := range []string{"", apiRestricted, apiUnrestricted} {
		require.NoError(t, validateYAMLConfig(config(state, state)), state)
	}

	err := validateYAMLConfig(config("open", apiRestricted))
	require.ErrorContains(t, err, "device_defaults.api_restrictions.applications_clocks")
	require.ErrorContains(t, err, `got "open"`)

	err = validateYAMLConfig(config(apiRestricted, "open"))
	require.ErrorContains(t, err, "devices[index=2].api_restrictions.applications_clocks")
}

// A range no -gtt value fits fails the load rather than every write. An unset
// bound reads max_operating_c, so a minimum alone can empty the range too.
func TestValidateYAMLConfig_RejectsEmptyTargetTemperatureRange(t *testing.T) {
	t.Parallel()
	config := func(defaults, device *ThermalConfig) *YAMLConfig {
		return &YAMLConfig{
			Version:        "1.0",
			System:         SystemConfig{DriverVersion: "580.95.05", NumDevices: 3},
			DeviceDefaults: DeviceConfig{Thermal: defaults},
			Devices:        []DeviceOverride{{Index: 2, DeviceConfig: DeviceConfig{Thermal: device}}},
		}
	}
	valid := []*ThermalConfig{
		nil,
		{MaxOperating_C: 87},
		{MaxOperating_C: 87, TargetTemperatureMin_C: 65, TargetTemperatureMax_C: 88},
		{MaxOperating_C: 87, TargetTemperatureMin_C: 65},
		{MaxOperating_C: 87, TargetTemperatureMax_C: 90},
		{MaxOperating_C: 87, TargetTemperatureMin_C: 70, TargetTemperatureMax_C: 70},
	}
	for _, thermal := range valid {
		require.NoError(t, validateYAMLConfig(config(thermal, thermal)), "%+v", thermal)
	}

	for name, thermal := range map[string]*ThermalConfig{
		"min above max":                 {MaxOperating_C: 87, TargetTemperatureMin_C: 90, TargetTemperatureMax_C: 88},
		"min alone above max_operating": {MaxOperating_C: 87, TargetTemperatureMin_C: 90},
		"max alone below max_operating": {MaxOperating_C: 87, TargetTemperatureMax_C: 80},
	} {
		err := validateYAMLConfig(config(thermal, nil))
		require.ErrorContains(t, err, "device_defaults.thermal", name)

		err = validateYAMLConfig(config(nil, thermal))
		require.ErrorContains(t, err, "devices[index=2].thermal", name)
	}
}

// nvidia-smi -gtt moves the acoustic threshold within the range the minimum
// and maximum report. The legacy profile reads the maximum operating
// temperature until the write, which then wins.
func TestSetTemperatureThreshold_TargetRoundTrips(t *testing.T) {
	persistSetterWrites(t)
	dev := newTestDeviceWithConfig(t, &DeviceConfig{Thermal: &ThermalConfig{
		ShutdownThreshold_C: 92, SlowdownThreshold_C: 89, MaxOperating_C: 87,
		TargetTemperature_C: new(83), TargetTemperatureMin_C: 65, TargetTemperatureMax_C: 88,
	}})

	for th, want := range map[nvml.TemperatureThresholds]uint32{
		nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MIN:  65,
		nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR: 87,
		nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MAX:  88,
	} {
		got, ret := dev.GetTemperatureThreshold(th)
		require.Equal(t, nvml.SUCCESS, ret, "threshold %d", th)
		require.Equal(t, want, got, "threshold %d", th)
	}

	require.Equal(t, nvml.SUCCESS, dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 70))
	got, ret := dev.GetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(70), got)

	for _, c := range []int{64, 89} {
		require.Equal(t, nvml.ERROR_INVALID_ARGUMENT,
			dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, c), "%d C is outside 65..88", c)
	}
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_SHUTDOWN, 90),
		"only the target temperature is settable")
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT,
		dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_COUNT, 70))
}

// A profile without the range keys keeps reporting the maximum operating
// temperature for both bounds, as before the keys existed.
func TestTemperatureThreshold_RangeDefaultsToMaxOperating(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)

	for _, th := range []nvml.TemperatureThresholds{
		nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MIN, nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_MAX,
	} {
		got, ret := dev.GetTemperatureThreshold(th)
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, uint32(87), got, "threshold %d", th)
	}
	require.Equal(t, nvml.SUCCESS, dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 87))
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 86))
}

// A not_supported profile reports its configured target until a write
// replaces it.
func TestSetTemperatureThreshold_StrictProfileReadsTheTarget(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)
	dev.absentNotSupported = true

	got, ret := dev.GetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(83), got)

	require.Equal(t, nvml.SUCCESS, dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 87))
	got, ret = dev.GetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR)
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, uint32(87), got)
}

func TestSetTemperatureThreshold_AbsentFromTheProfile(t *testing.T) {
	persistSetterWrites(t)
	d := shippedProfileDevice(t, "vrnvl72", "")

	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, d.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 80))
}

// The affinity calls succeed where GetCpuAffinity answers, without pinning the
// caller to CPUs the simulated topology may not match.
func TestCpuAffinitySetters(t *testing.T) {
	t.Parallel()
	d0 := fabricDevice(t, newFabricEngine(t), 0)
	require.Equal(t, nvml.SUCCESS, d0.SetCpuAffinity())
	require.Equal(t, nvml.SUCCESS, d0.ClearCpuAffinity())

	noTopology := newTestDeviceWithConfig(t, &DeviceConfig{})
	require.Equal(t, nvml.ERROR_NOT_SUPPORTED, noTopology.SetCpuAffinity())
	require.Equal(t, nvml.SUCCESS, noTopology.ClearCpuAffinity())
}

// NVML has no getter for the polling mask, so the round trip is through the
// effective config the override document produces.
func TestSetRusdSettings_RecordsTheMask(t *testing.T) {
	persistSetterWrites(t)
	dev := stateDevice(t)
	const mask = uint64(0x8000_0000_0000_0003)

	require.Equal(t, nvml.SUCCESS, dev.SetRusdSettings_v1(nvml.RusdSettings_v1{PollMask: mask}))

	got := dev.cfg().RusdPollMask
	require.NotNil(t, got)
	require.Equal(t, mask, uint64(*got), "all 64 bits survive the override document")
}

func TestDeviceStateSetters_DeclineWithoutAWriter(t *testing.T) {
	dev := stateDevice(t)

	for name, ret := range map[string]nvml.Return{
		"SetComputeMode":          dev.SetComputeMode(nvml.COMPUTEMODE_PROHIBITED),
		"SetGpuOperationMode":     dev.SetGpuOperationMode(nvml.GOM_COMPUTE),
		"SetVirtualizationMode":   dev.SetVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_PASSTHROUGH),
		"SetAPIRestriction":       dev.SetAPIRestriction(nvml.RESTRICTED_API_SET_APPLICATION_CLOCKS, nvml.FEATURE_DISABLED),
		"SetTemperatureThreshold": dev.SetTemperatureThreshold(nvml.TEMPERATURE_THRESHOLD_ACOUSTIC_CURR, 87),
		"SetRusdSettings_v1":      dev.SetRusdSettings_v1(nvml.RusdSettings_v1{PollMask: 1}),
	} {
		require.Equal(t, nvml.ERROR_NO_PERMISSION, ret, "%s with nowhere to record the write", name)
	}
}
