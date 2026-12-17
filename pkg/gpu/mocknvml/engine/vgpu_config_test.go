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

// Every GPU runs the declared instances, so a key may name any of them.
func TestValidateVGPU_AcceptsEncoderCapacityOnEveryGPU(t *testing.T) {
	t.Parallel()
	yc := decodeVGPUConfig(t, vgpuHostYAML, func(v *VirtualizationConfig) {
		v.VGPU.EncoderCapacity = map[string]uint32{"1001": 40, "1002": 0, "2002": 60}
	})
	yc.System.NumDevices = 2
	require.NoError(t, validateYAMLConfig(yc))
}

// The GPU count is not the profile's to fix: the engine creates eight GPUs
// when it names none, and the node agent stamps num_devices from the GPUs it
// runs. A key for a GPU the node does not run loads and matches nothing.
func TestValidateVGPU_AcceptsEncoderCapacityWhateverTheGPUCount(t *testing.T) {
	t.Parallel()
	for name, numDevices := range map[string]int{"count omitted": 0, "fewer GPUs than keys": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			yc := decodeVGPUConfig(t, vgpuHostYAML, func(v *VirtualizationConfig) {
				v.VGPU.EncoderCapacity = map[string]uint32{"1001": 40, "8002": 60}
			})
			yc.System.NumDevices = numDevices
			require.NoError(t, validateYAMLConfig(yc))
		})
	}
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
			"device_defaults.virtualization.vgpu.types[0]: max_instances 10 of 9223372036854775808 MiB exceed the board's 40960 MiB of framebuffer"},
		"mixed types": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Instances = append(v.VGPU.Instances, VGPUInstanceConfig{Type: "NVIDIA A100-5C"})
		}, `device_defaults.virtualization.vgpu.instances[1].type: "NVIDIA A100-5C" differs from "NVIDIA A100-4C"; a GPU runs one vGPU type at a time`},
		"framebuffer over board memory": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Types[0].FramebufferMiB = 40960 },
			"device_defaults.virtualization.vgpu.types[0]: max_instances 10 of 40960 MiB exceed the board's 40960 MiB of framebuffer"},
		"unknown hypervisor": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Hypervisor = "xen" },
			`device_defaults.virtualization.vgpu.hypervisor: "xen" is not one of kvm, vmware, citrix, hyperv`},
		"encoder capacity over 100": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"1001": 101}
		}, "device_defaults.virtualization.vgpu.encoder_capacity[1001]: 101 is above 100"},
		"encoder capacity keyed by a non-ID": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"first": 50}
		}, `device_defaults.virtualization.vgpu.encoder_capacity: key "first" is not a vGPU instance ID`},
		"encoder capacity keyed by a non-canonical ID": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"01001": 50}
		}, `device_defaults.virtualization.vgpu.encoder_capacity: key "01001" is not a vGPU instance ID`},
		"encoder capacity keyed by ID 0": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"0": 50}
		}, `device_defaults.virtualization.vgpu.encoder_capacity: key "0" is not a vGPU instance ID`},
		"encoder capacity keyed by slot 0": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"1000": 50}
		}, `device_defaults.virtualization.vgpu.encoder_capacity: key "1000" is not a vGPU instance ID`},
		"encoder capacity for a slot beyond the instances": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"1003": 50}
		}, "device_defaults.virtualization.vgpu.encoder_capacity: key 1003 names no running instance; GPU 0 runs 2"},
		"utilization over 100": {vgpuHostYAML, func(v *VirtualizationConfig) {
			v.VGPU.Instances[0].Utilization = &VGPUUtilizationConfig{Decoder: 101}
		}, "device_defaults.virtualization.vgpu.instances[0].utilization.decoder: 101 is above 100"},
		"unknown accounting mode": {vgpuHostYAML, func(v *VirtualizationConfig) { v.VGPU.Instances[0].AccountingMode = "on" },
			`device_defaults.virtualization.vgpu.instances[0].accounting_mode: "on" is not one of enabled, disabled`},
		"hypervisor on a guest": {vgpuGuestYAML, func(v *VirtualizationConfig) { v.VGPU.Hypervisor = "kvm" },
			"device_defaults.virtualization.vgpu.hypervisor: only valid under mode host_vgpu"},
		"encoder capacity on a guest": {vgpuGuestYAML, func(v *VirtualizationConfig) {
			v.VGPU.EncoderCapacity = map[string]uint32{"1001": 50}
		}, "device_defaults.virtualization.vgpu.encoder_capacity: only valid under mode host_vgpu"},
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

const vgpuHeterogeneousHostYAML = `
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
      heterogeneous_mode: true
      types:
        - id: 474
          name: "NVIDIA A100-4C"
          framebuffer_mib: 4096
          max_instances: 8
          placement_size: 1
          placements: [0, 1, 2, 3, 4, 5, 6, 7]
        - id: 476
          name: "NVIDIA A100-10C"
          framebuffer_mib: 10240
          max_instances: 4
          placement_size: 2
          placements: [0, 2, 4, 6]
        - id: 475
          name: "NVIDIA A100-5C"
          framebuffer_mib: 5120
          max_instances: 8
      instances:
        - type: "NVIDIA A100-4C"
          count: 2
        - type: "NVIDIA A100-10C"
          placements: [4]
`

func TestValidateVGPU_AcceptsHeterogeneousHost(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHeterogeneousHostYAML, nil)))
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHeterogeneousHostYAML, func(v *VirtualizationConfig) {
		v.VGPU.Capabilities = map[string]uint32{"read_device_buffer_bw": 4000, "mini_quarter_gpu": 1}
	})))
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHeterogeneousHostYAML, func(v *VirtualizationConfig) {
		v.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_profiles": 0}
	})), "heterogeneous sizes alone allow types of differing sizes")
}

// Equal-size mode can pack more instances than the mixed-size placements fit
// side by side, as an A10-8C does: three on a GPU running only that type, two
// beside other types.
func TestValidateVGPU_AcceptsDeclaredHomogeneousPlacements(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHeterogeneousHostYAML, func(v *VirtualizationConfig) {
		v.VGPU.HeterogeneousMode = false
		v.VGPU.Types[1].MaxInstances = 3
		v.VGPU.Types[1].PlacementSize = 4
		v.VGPU.Types[1].Placements = []uint32{0, 4}
		v.VGPU.Types[1].HomogeneousPlacements = []uint32{0, 4, 8}
		v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-10C", Count: 3}}
	})))
}

func TestValidateVGPU_RejectsBadPlacements(t *testing.T) {
	t.Parallel()
	const prefix = "device_defaults.virtualization."
	for name, tc := range map[string]struct {
		mutate func(v *VirtualizationConfig)
		want   string
	}{
		"placements without a size": {func(v *VirtualizationConfig) { v.VGPU.Types[0].PlacementSize = 0 },
			"vgpu.types[0].placement_size is required with placements"},
		"a size without placements": {func(v *VirtualizationConfig) { v.VGPU.Types[0].Placements = nil },
			"vgpu.types[0].placements: placement_size 1 needs at least one placement"},
		"unordered placements": {func(v *VirtualizationConfig) { v.VGPU.Types[1].Placements = []uint32{0, 4, 2} },
			"vgpu.types[1].placements[2]: 2 does not follow 4; list placements in ascending order"},
		"placement past the last slot": {func(v *VirtualizationConfig) { v.VGPU.Types[1].Placements = []uint32{65534} },
			"vgpu.types[1].placements[0]: 65534 plus placement_size 2 passes the last placement slot, 65534"},
		"type without placements": {func(v *VirtualizationConfig) {
			v.VGPU.Instances = append(v.VGPU.Instances, VGPUInstanceConfig{Type: "NVIDIA A100-5C"})
		}, `vgpu.instances[2].type: "NVIDIA A100-5C" declares no placements, which heterogeneous_mode needs`},
		"type over max_instances": {func(v *VirtualizationConfig) { v.VGPU.Instances[1].Count = 5 },
			`vgpu.instances: 5 instances of "NVIDIA A100-10C" exceed its max_instances 4`},
		"framebuffer over board memory": {func(v *VirtualizationConfig) { v.VGPU.Instances[1].Count = 4 },
			"vgpu.instances: the instances' framebuffer exceeds the board's 40960 MiB"},
		"more homogeneous instances than placements fit": {func(v *VirtualizationConfig) {
			v.VGPU.HeterogeneousMode = false
			v.VGPU.Types[1].Placements = []uint32{0, 2}
			v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-10C", Count: 3}}
		}, `vgpu.instances: 3 instances of "NVIDIA A100-10C" exceed its 2 homogeneous placements`},
		"type whose max_instances exceed the board": {func(v *VirtualizationConfig) { v.VGPU.Types[1].FramebufferMiB = 12288 },
			"vgpu.types[1]: max_instances 4 of 12288 MiB exceed the board's 40960 MiB of framebuffer"},
		"homogeneous placements closer than placement_size": {func(v *VirtualizationConfig) {
			v.VGPU.Types[1].HomogeneousPlacements = []uint32{0, 1}
		}, "vgpu.types[1].homogeneous_placements[1]: 1 overlaps the instance at 0; list placements in ascending order, placement_size 2 apart"},
		"homogeneous placement past the last slot": {func(v *VirtualizationConfig) {
			v.VGPU.Types[1].HomogeneousPlacements = []uint32{65534}
		}, "vgpu.types[1].homogeneous_placements[0]: 65534 plus placement_size 2 passes the last placement slot, 65534"},
		"homogeneous placements without a size": {func(v *VirtualizationConfig) {
			v.VGPU.Types[2].HomogeneousPlacements = []uint32{0}
		}, "vgpu.types[2].placement_size is required with placements"},
		"mixed sizes with heterogeneous sizes off": {func(v *VirtualizationConfig) {
			v.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_sizes": 0}
		}, `vgpu.instances: "NVIDIA A100-4C" and "NVIDIA A100-10C" differ in framebuffer size, which capabilities.heterogeneous_timeslice_sizes turns off`},
		"mixed types of one size with heterogeneous profiles off": {func(v *VirtualizationConfig) {
			v.VGPU.Types = append(v.VGPU.Types, VGPUTypeConfig{ID: 480, Name: "NVIDIA A100-4Q", FramebufferMiB: 4096, MaxInstances: 8,
				PlacementSize: 1, Placements: []uint32{0, 1, 2, 3, 4, 5, 6, 7}})
			v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-4C"}, {Type: "NVIDIA A100-4Q"}}
			v.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_profiles": 0}
		}, `vgpu.instances: "NVIDIA A100-4C" and "NVIDIA A100-4Q" are different types, which capabilities.heterogeneous_timeslice_profiles turns off`},
		"utilization over 100": {func(v *VirtualizationConfig) {
			v.VGPU.Instances[1].Utilization = &VGPUUtilizationConfig{SM: 101}
		}, "vgpu.instances[1].utilization.sm: 101 is above 100"},
		"unknown accounting mode": {func(v *VirtualizationConfig) { v.VGPU.Instances[1].AccountingMode = "on" },
			`vgpu.instances[1].accounting_mode: "on" is not one of enabled, disabled`},
		"more placements than instances": {func(v *VirtualizationConfig) { v.VGPU.Instances[1].Placements = []uint32{4, 6} },
			"vgpu.instances[1].placements: 2 placements for 1 instances"},
		"placement the type lacks": {func(v *VirtualizationConfig) { v.VGPU.Instances[1].Placements = []uint32{3} },
			`vgpu.instances[1].placements[0]: 3 is not a placement of "NVIDIA A100-10C"`},
		"overlapping placements": {func(v *VirtualizationConfig) {
			v.VGPU.Instances[0].Placements = []uint32{0, 5}
		}, "vgpu.instances[1].placements[0]: 4 overlaps another instance"},
		"no placement left": {func(v *VirtualizationConfig) {
			v.VGPU.Instances = []VGPUInstanceConfig{
				{Type: "NVIDIA A100-4C", Count: 3, Placements: []uint32{1, 5, 7}},
				{Type: "NVIDIA A100-10C", Count: 1, Placements: []uint32{2}},
				{Type: "NVIDIA A100-10C", Count: 1},
			}
		}, `vgpu.instances[2]: no placement of "NVIDIA A100-10C" is left free for instance 0`},
		"placements without heterogeneous mode": {func(v *VirtualizationConfig) {
			v.VGPU.HeterogeneousMode = false
			v.VGPU.Instances = []VGPUInstanceConfig{{Type: "NVIDIA A100-10C", Placements: []uint32{4}}}
		}, "vgpu.instances[0].placements: only valid with heterogeneous_mode"},
		"heterogeneous mode the capabilities rule out": {func(v *VirtualizationConfig) {
			v.VGPU.Capabilities = map[string]uint32{"heterogeneous_timeslice_profiles": 0, "heterogeneous_timeslice_sizes": 0}
		}, "vgpu.heterogeneous_mode: capabilities turn off both heterogeneous_timeslice_profiles and heterogeneous_timeslice_sizes"},
		"unknown capability": {func(v *VirtualizationConfig) { v.VGPU.Capabilities = map[string]uint32{"turbo": 1} },
			`vgpu.capabilities: "turbo" is not one of fractional_multi_vgpu, heterogeneous_timeslice_profiles, ` +
				`heterogeneous_timeslice_sizes, read_device_buffer_bw, write_device_buffer_bw, device_streaming, mini_quarter_gpu, ` +
				`compute_media_engine_gpu, warm_update, homogeneous_placements, mig_timeslicing_supported, mig_timeslicing_enabled, uvm_stun`},
		"flag capability above 1": {func(v *VirtualizationConfig) { v.VGPU.Capabilities = map[string]uint32{"warm_update": 2} },
			"vgpu.capabilities.warm_update: 2 is not 0 or 1"},
		"MIG time-slicing enabled but unsupported": {func(v *VirtualizationConfig) {
			v.VGPU.Capabilities = map[string]uint32{"mig_timeslicing_enabled": 1}
		}, "vgpu.capabilities.mig_timeslicing_enabled: needs mig_timeslicing_supported"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuHeterogeneousHostYAML, tc.mutate)), prefix+tc.want)
		})
	}
}

func TestValidateVGPU_RejectsHostFieldsOnAGuest(t *testing.T) {
	t.Parallel()
	require.EqualError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuGuestYAML, func(v *VirtualizationConfig) {
		v.VGPU.HeterogeneousMode = true
	})), "device_defaults.virtualization.vgpu.heterogeneous_mode: only valid under mode host_vgpu")
	require.EqualError(t, validateYAMLConfig(decodeVGPUConfig(t, vgpuGuestYAML, func(v *VirtualizationConfig) {
		v.VGPU.Capabilities = map[string]uint32{"warm_update": 1}
	})), "device_defaults.virtualization.vgpu.capabilities: only valid under mode host_vgpu")
}
