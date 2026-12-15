// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const vgpuHostYAML = `
version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 1
device_defaults:
  memory:
    total_bytes: 42949672960
  virtualization:
    mode: host_vgpu
    host_vgpu_mode: sriov
    vgpu:
      types:
        - id: 474
          name: "NVIDIA A100-4C"
          framebuffer_mib: 4096
          max_instances: 10
        - id: 475
          name: "NVIDIA A100-5C"
          framebuffer_mib: 5120
          max_instances: 8
      instances:
        - type: "NVIDIA A100-4C"
          count: 2
`

const vgpuGuestYAML = `
version: "1.0"
system:
  driver_version: "550.163.01"
  num_devices: 1
device_defaults:
  virtualization:
    mode: vgpu
    vgpu:
      guest:
        host_driver_version: "550.163.01"
        host_driver_branch: "r550_00"
        license:
          product: "NVIDIA Virtual Compute Server"
          state: licensed
          expiry: "2027-01-01T00:00:00Z"
`

func decodeVGPUConfig(t *testing.T, doc string, mutate func(v *VirtualizationConfig)) *YAMLConfig {
	t.Helper()
	var yc YAMLConfig
	require.NoError(t, yaml.Unmarshal([]byte(doc), &yc), "yaml decode")
	if mutate != nil {
		mutate(yc.DeviceDefaults.Virtualization)
	}
	return &yc
}

func TestValidateVGPU_AcceptsHostAndGuest(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHostYAML, nil)))
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuGuestYAML, nil)))
}

// A scheduler block in a profile loads as written.
func TestValidateVGPU_AcceptsSchedulerFromYAML(t *testing.T) {
	t.Parallel()
	doc := vgpuHostYAML + `      scheduler:
        policy: equal_share
        avg_factor: 20
        frequency_hz: 240
        capabilities:
          policies: [best_effort, equal_share]
          frequency_hz: {min: 100, max: 500}
        log:
          - sw_runlist_id: 1
            timestamp_ns: 1000
            time_run_total_ns: 4166666
            time_run_ns: 4166666
            target_timeslice_ns: 4166666
            cumulative_preemption_ns: 0
`
	yc := decodeVGPUConfig(t, doc, nil)
	require.NoError(t, validateYAMLConfig(yc))
	s := yc.DeviceDefaults.Virtualization.VGPU.Scheduler
	require.Equal(t, "equal_share", s.Policy)
	require.Equal(t, &VGPUSchedulerRange{Min: 100, Max: 500}, s.Capabilities.FrequencyHz)
	require.Len(t, s.Log, 1)
}

// An instance entry with no count is one instance, and counts toward
// max_instances as one.
func TestValidateVGPU_OmittedCountIsOneInstance(t *testing.T) {
	t.Parallel()
	yc := decodeVGPUConfig(t, vgpuHostYAML, func(v *VirtualizationConfig) {
		v.VGPU.Types[0].MaxInstances = 1
		v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-4C"}}
	})
	require.NoError(t, validateYAMLConfig(yc))
}

// Every shipped profile carries host_vgpu_mode "N/A" and no vgpu block, and
// must keep loading. So must a config that sets mode vgpu without a guest
// block: it reports the vGPU virtualization mode and nothing else.
func TestValidateVGPU_LeavesOtherModesAlone(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"none", "passthrough", "vgpu", "something-else"} {
		yc := decodeVGPUConfig(t, vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.Mode = mode
			v.HostVGPUMode = "N/A"
			v.VGPU = nil
		})
		require.NoError(t, validateYAMLConfig(yc), "mode %q", mode)
	}
}

func TestValidateVGPU_RejectsInconsistentBlocks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		doc    string
		mutate func(v *VirtualizationConfig)
		want   string
	}{
		"host without types": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types = nil },
			"device_defaults.virtualization.vgpu.types: mode host_vgpu needs at least one vGPU type"},
		"host without vgpu block": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU = nil },
			"device_defaults.virtualization.vgpu.types: mode host_vgpu needs at least one vGPU type"},
		"bad host_vgpu_mode": {vgpuHostYAML, func(v *VirtualizationConfig) { v.HostVGPUMode = "N/A" },
			`device_defaults.virtualization.host_vgpu_mode: "N/A" is not one of sriov, non_sriov`},
		"type without id": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].ID = 0 },
			"device_defaults.virtualization.vgpu.types[0].id is required"},
		"type without name": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].Name = "" },
			"device_defaults.virtualization.vgpu.types[0].name is required"},
		"duplicate id": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[1].ID = 474 },
			"device_defaults.virtualization.vgpu.types[1].id: 474 is declared twice"},
		"duplicate name": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[1].Name = "NVIDIA A100-4C" },
			`device_defaults.virtualization.vgpu.types[1].name: "NVIDIA A100-4C" is declared twice`},
		"no framebuffer": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].FramebufferMiB = 0 },
			"device_defaults.virtualization.vgpu.types[0].framebuffer_mib is required"},
		"max_instances out of range": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].MaxInstances = 1000 },
			"device_defaults.virtualization.vgpu.types[0].max_instances: 1000 is outside 1..999"},
		"unknown instance type": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Instances[0].Type = "NVIDIA A100-40C" },
			`device_defaults.virtualization.vgpu.instances[0].type: "NVIDIA A100-40C" is not a declared vGPU type`},
		"negative count": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Instances[0].Count = -1 },
			"device_defaults.virtualization.vgpu.instances[0].count: -1 is negative"},
		"count over max_instances": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Instances[0].Count = 11 },
			`device_defaults.virtualization.vgpu.instances: 11 instances of "NVIDIA A100-4C" exceed its max_instances 10`},
		"counts that overflow when summed": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Instances = []VGPUInstanceConfig{
				{Type: "NVIDIA A100-4C", Count: 1},
				{Type: "NVIDIA A100-4C", Count: math.MaxInt},
			}
		}, `device_defaults.virtualization.vgpu.instances: 9223372036854775808 instances of "NVIDIA A100-4C" exceed its max_instances 10`},
		"omitted counts over max_instances": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Types[0].MaxInstances = 1
			v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-4C"}, {Type: "NVIDIA A100-4C"}}
		}, `device_defaults.virtualization.vgpu.instances: 2 instances of "NVIDIA A100-4C" exceed its max_instances 1`},
		"framebuffer that overflows": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].FramebufferMiB = 1 << 63 },
			"device_defaults.virtualization.vgpu.instances: 2 instances of 9223372036854775808 MiB exceed the board's 40960 MiB of framebuffer"},
		"mixed types": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Instances = append(v.VGPU.Instances, VGPUInstanceConfig{Type: "NVIDIA A100-5C"})
		}, `device_defaults.virtualization.vgpu.instances[1].type: "NVIDIA A100-5C" differs from "NVIDIA A100-4C"; a GPU runs one vGPU type at a time`},
		"framebuffer over board memory": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].FramebufferMiB = 40960 },
			"device_defaults.virtualization.vgpu.instances: 2 instances of 40960 MiB exceed the board's 40960 MiB of framebuffer"},
		"guest block on a host": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Guest = &VGPUGuestConfig{HostDriverVersion: "550", HostDriverBranch: "r550"}
		}, "device_defaults.virtualization.vgpu.guest: only valid under mode vgpu"},
		"types on a guest": {vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.VGPU.Types = []VGPUTypeConfig{{ID: 1, Name: "x", FramebufferMiB: 1, MaxInstances: 1}}
		}, "device_defaults.virtualization.vgpu.types: only valid under mode host_vgpu"},
		"instances on a guest": {vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.VGPU.Instances = []VGPUInstanceConfig{{Type: "x"}}
		}, "device_defaults.virtualization.vgpu.instances: only valid under mode host_vgpu"},
		"scheduler on a guest": {vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{}
		}, "device_defaults.virtualization.vgpu.scheduler: only valid under mode host_vgpu"},
		"unknown scheduler policy": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: "round_robin"}
		}, `device_defaults.virtualization.vgpu.scheduler.policy: "round_robin" is not one of best_effort, equal_share, fixed_share`},
		"scheduler policy outside the capabilities": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: "fixed_share",
				Capabilities: &VGPUSchedulerCapabilitiesConfig{Policies: []string{"best_effort"}}}
		}, `device_defaults.virtualization.vgpu.scheduler.policy: "fixed_share" is not in capabilities.policies`},
		"default scheduler policy outside the capabilities": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{
				Capabilities: &VGPUSchedulerCapabilitiesConfig{Policies: []string{"equal_share"}}}
		}, `device_defaults.virtualization.vgpu.scheduler.policy: "best_effort" (the default) is not in capabilities.policies`},
		"best effort with ARR parameters": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{AvgFactor: 10}
		}, "device_defaults.virtualization.vgpu.scheduler: avg_factor and frequency_hz apply to equal_share and fixed_share only"},
		"avg factor out of range": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: "equal_share", AvgFactor: 61}
		}, "device_defaults.virtualization.vgpu.scheduler.avg_factor: 61 is outside 1..60"},
		"frequency out of the declared range": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Policy: "equal_share", FrequencyHz: 600,
				Capabilities: &VGPUSchedulerCapabilitiesConfig{FrequencyHz: &VGPUSchedulerRange{Min: 100, Max: 500}}}
		}, "device_defaults.virtualization.vgpu.scheduler.frequency_hz: 600 is outside 100..500"},
		"unknown capability policy": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{Policies: []string{"best_effort", ""}}}
		}, `device_defaults.virtualization.vgpu.scheduler.capabilities.policies[1]: "" is not one of best_effort, equal_share, fixed_share`},
		"duplicate capability policy": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{Policies: []string{"best_effort", "best_effort"}}}
		}, `device_defaults.virtualization.vgpu.scheduler.capabilities.policies[1]: "best_effort" is listed twice`},
		"inverted capability range": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Capabilities: &VGPUSchedulerCapabilitiesConfig{AvgFactor: &VGPUSchedulerRange{Min: 10, Max: 5}}}
		}, "device_defaults.virtualization.vgpu.scheduler.capabilities.avg_factor: 10..5 is not a range of positive values"},
		"scheduler log too long": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Scheduler = &VGPUSchedulerConfig{Log: make([]VGPUSchedulerLogEntryConfig, 201)}
		}, "device_defaults.virtualization.vgpu.scheduler.log: 201 entries exceed the 200 NVML reports"},
		"guest without version": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.HostDriverVersion = "" },
			"device_defaults.virtualization.vgpu.guest.host_driver_version is required"},
		"guest without branch": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.HostDriverBranch = "" },
			"device_defaults.virtualization.vgpu.guest.host_driver_branch is required"},
		"version too long": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.HostDriverVersion = "550.163.011" },
			`device_defaults.virtualization.vgpu.guest.host_driver_version: "550.163.011" is longer than 10 bytes`},
		"branch too long": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.HostDriverBranch = "r550_00_lts" },
			`device_defaults.virtualization.vgpu.guest.host_driver_branch: "r550_00_lts" is longer than 10 bytes`},
		"unknown license state": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.License.State = "expired" },
			`device_defaults.virtualization.vgpu.guest.license.state: "expired" is not one of licensed, unlicensed`},
		"bad expiry": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Guest.License.Expiry = "2027-01-01" },
			`device_defaults.virtualization.vgpu.guest.license.expiry: "2027-01-01" is not an RFC 3339 time`},
		"product too long": {vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.VGPU.Guest.License.Product = string(make([]byte, 128))
		}, "device_defaults.virtualization.vgpu.guest.license.product is longer than 127 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, validateYAMLConfig(decodeVGPUConfig(t, tc.doc, tc.mutate)), tc.want)
		})
	}
}

func TestValidateVGPU_RefusesMIGOnAHost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mutate func(yc *YAMLConfig)
		want   string
	}{
		"MIG off, as the shipped profiles carry it": {func(yc *YAMLConfig) {
			yc.DeviceDefaults.MIG = &MIGConfig{ModeCurrent: "disabled"}
		}, ""},
		"MIG on for every GPU": {func(yc *YAMLConfig) {
			yc.DeviceDefaults.MIG = &MIGConfig{ModeCurrent: "enabled"}
		}, "device_defaults.mig.mode_current: MIG mode is enabled on a vGPU host; MIG-backed vGPU is not simulated"},
		"MIG on for one GPU": {func(yc *YAMLConfig) {
			yc.Devices = []DeviceOverride{{Index: 0, MIG: &MIGConfig{ModeCurrent: "enabled"}}}
		}, "devices[index=0].mig.mode_current: MIG mode is enabled on a vGPU host; MIG-backed vGPU is not simulated"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			yc := decodeVGPUConfig(t, vgpuHostYAML, nil)
			tc.mutate(yc)
			err := validateYAMLConfig(yc)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.want)
		})
	}
}

// A guest's MIG block describes the guest's own view and is left alone.
func TestValidateVGPU_LeavesMIGOnAGuestAlone(t *testing.T) {
	t.Parallel()
	yc := decodeVGPUConfig(t, vgpuGuestYAML, nil)
	yc.DeviceDefaults.MIG = &MIGConfig{ModeCurrent: "enabled"}
	require.NoError(t, validateYAMLConfig(yc))
}

func TestVirtualizationConfig_Guest(t *testing.T) {
	t.Parallel()
	guest := decodeVGPUConfig(t, vgpuGuestYAML, nil).DeviceDefaults.Virtualization
	require.Equal(t, "r550_00", guest.Guest().HostDriverBranch)

	host := decodeVGPUConfig(t, vgpuHostYAML, nil).DeviceDefaults.Virtualization
	require.Nil(t, host.Guest(), "a host has no guest view")

	var none *VirtualizationConfig
	require.Nil(t, none.Guest())
}
