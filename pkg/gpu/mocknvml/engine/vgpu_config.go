// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

const (
	// vgpuInstanceIDStride spaces vGPU instance IDs per physical GPU: GPU i's
	// slot s answers as (i+1)*stride + s + 1, so an ID decodes back to its GPU
	// with no lookup table and no two GPUs' IDs collide.
	vgpuInstanceIDStride = 1000

	// VirtualizationModeHostVGPU makes a GPU a vGPU host: a hypervisor's
	// physical GPU running the vGPU manager and the declared instances.
	VirtualizationModeHostVGPU = "host_vgpu"
	// VirtualizationModeVGPU makes a GPU the vGPU a VM sees.
	VirtualizationModeVGPU = "vgpu"

	// maxVgpuInstancesPerGPU is bounded by the instance ID scheme, which gives
	// each physical GPU a block of vgpuInstanceIDStride IDs.
	maxVgpuInstancesPerGPU = vgpuInstanceIDStride - 1

	// vgpuHostDriverFieldLength is the width of the version and branch fields
	// in the guest's PCI vendor capability; a longer value cannot be written.
	vgpuHostDriverFieldLength = 10

	// gridLicenseProductMaxLength leaves room for the NUL in the 128-byte
	// productName field of nvmlGridLicensableFeature_t.
	gridLicenseProductMaxLength = 127

	// maxVgpuPercent bounds a utilization or an encoder capacity.
	maxVgpuPercent = 100
)

// vgpuHypervisors are the hypervisors a host can name. Only KVM has mediated
// devices; the rest exist so a profile can make the mdev UUID unsupported.
var vgpuHypervisors = []string{VgpuHypervisorKVM, "vmware", "citrix", "hyperv"}

// Guest returns the guest block when the GPU is a vGPU guest, and nil
// otherwise — including for mode vgpu with no block, which reports the mode
// and nothing else.
func (v *VirtualizationConfig) Guest() *VGPUGuestConfig {
	if v == nil || v.Mode != VirtualizationModeVGPU || v.VGPU == nil {
		return nil
	}
	return v.VGPU.Guest
}

// Licensed reports whether the guest holds its license. A license block with
// no state is licensed: declaring a product is the common case.
func (l *VGPULicenseConfig) Licensed() bool {
	return l != nil && (l.State == "" || l.State == "licensed")
}

// validateVGPUConfig checks the virtualization block for the two vGPU modes.
// Every other mode ignores the block and reports its own virtualization mode
// (passthrough as PASSTHROUGH, none or an unrecognised one as bare metal), so
// the "N/A" host_vgpu_mode every shipped profile carries keeps loading.
func validateVGPUConfig(config *YAMLConfig) error {
	v := config.DeviceDefaults.Virtualization
	if v == nil {
		return nil
	}
	var boardMiB uint64
	if m := config.DeviceDefaults.Memory; m != nil {
		boardMiB = m.TotalBytes >> 20
	}
	var err error
	switch v.Mode {
	case VirtualizationModeHostVGPU:
		err = validateVGPUHost(v, boardMiB)
	case VirtualizationModeVGPU:
		err = validateVGPUGuest(v.VGPU)
	}
	if err != nil {
		return fmt.Errorf("device_defaults.virtualization.%w", err)
	}
	if v.Mode != VirtualizationModeHostVGPU {
		return nil
	}
	if err := validateVGPUEncoderCapacityTargets(v.VGPU); err != nil {
		return fmt.Errorf("device_defaults.virtualization.%w", err)
	}
	return validateNoMIGOnVGPUHost(config)
}

// ErrMIGOnVGPUHost is why a host cannot run MIG: with MIG on, a real host runs
// only MIG-backed vGPU types, and the time-sliced instances it declares would
// share the GPU with MIG devices. The config load refuses the pair, and so does
// a writer that finds MIG on under its lock; recordSetterWrite answers that as
// NOT_SUPPORTED.
var ErrMIGOnVGPUHost = errors.New("MIG mode is enabled on a vGPU host; MIG-backed vGPU is not simulated")

// validateNoMIGOnVGPUHost refuses MIG mode on any GPU of a host, whether the
// board-wide block or a per-device one turns it on.
func validateNoMIGOnVGPUHost(config *YAMLConfig) error {
	if m := config.DeviceDefaults.MIG; m != nil && m.ModeCurrent == migModeEnabled {
		return fmt.Errorf("device_defaults.mig.mode_current: %w", ErrMIGOnVGPUHost)
	}
	for _, dev := range config.Devices {
		if dev.MIG != nil && dev.MIG.ModeCurrent == migModeEnabled {
			return fmt.Errorf("devices[index=%d].mig.mode_current: %w", dev.Index, ErrMIGOnVGPUHost)
		}
	}
	return nil
}

func validateVGPUHost(v *VirtualizationConfig, boardMiB uint64) error {
	if v.HostVGPUMode != "sriov" && v.HostVGPUMode != "non_sriov" {
		return fmt.Errorf("host_vgpu_mode: %q is not one of sriov, non_sriov", v.HostVGPUMode)
	}
	if v.VGPU == nil || len(v.VGPU.Types) == 0 {
		return errors.New("vgpu.types: mode host_vgpu needs at least one vGPU type")
	}
	if v.VGPU.Guest != nil {
		return errors.New("vgpu.guest: only valid under mode vgpu")
	}
	types, err := validateVGPUTypes(v.VGPU.Types)
	if err != nil {
		return err
	}
	if err := validateVGPUTypesFitBoard(v.VGPU.Types, boardMiB); err != nil {
		return err
	}
	if err := validateVGPUHostState(v.VGPU); err != nil {
		return err
	}
	if err := validateVGPUHostInstances(v.VGPU, types, boardMiB); err != nil {
		return err
	}
	return validateVGPUScheduler(v.VGPU.Scheduler)
}

// validateVGPUHostInstances checks the running instances under the rules of
// the host's heterogeneous mode, then where they sit.
func validateVGPUHostInstances(v *VGPUConfig, types map[string]VGPUTypeConfig, boardMiB uint64) error {
	var err error
	if v.HeterogeneousMode {
		err = validateHeterogeneousVGPUInstances(v.Instances, types, boardMiB)
	} else {
		err = validateVGPUInstances(v.Instances, types)
	}
	if err != nil {
		return err
	}
	return validateVGPUPlacementLayout(v)
}

// validateVGPUScheduler checks the scheduler against its own capabilities, so
// a profile never reports a state its host would refuse to set.
func validateVGPUScheduler(s *VGPUSchedulerConfig) error {
	if s == nil {
		return nil
	}
	if err := validateVGPUSchedulerCapabilities(s.Capabilities); err != nil {
		return err
	}
	caps := vgpuSchedulerCapabilities(s.Capabilities)
	policy, err := validateVGPUSchedulerPolicy(caps, s.Policy)
	if err != nil {
		return err
	}
	if policy == nvml.VGPU_SCHEDULER_POLICY_BEST_EFFORT && (s.AvgFactor != 0 || s.FrequencyHz != 0) {
		return errors.New("vgpu.scheduler: avg_factor and frequency_hz apply to equal_share and fixed_share only")
	}
	if err := checkVgpuSchedulerParams(caps, s.AvgFactor, s.FrequencyHz); err != nil {
		return fmt.Errorf("vgpu.scheduler.%w", err)
	}
	if len(s.Log) > nvml.SCHEDULER_SW_MAX_LOG_ENTRIES {
		return fmt.Errorf("vgpu.scheduler.log: %d entries exceed the %d NVML reports", len(s.Log), nvml.SCHEDULER_SW_MAX_LOG_ENTRIES)
	}
	return nil
}

// validateVGPUSchedulerPolicy resolves the configured policy and checks the
// capabilities offer it. An omitted policy is named in the error as the
// best_effort it stands for.
func validateVGPUSchedulerPolicy(caps nvml.VgpuSchedulerCapabilities, name string) (uint32, error) {
	policy := vgpuSchedulerPolicyValue(name)
	switch {
	case policy == nvml.VGPU_SCHEDULER_POLICY_UNKNOWN:
		return 0, fmt.Errorf("vgpu.scheduler.policy: %q is not one of best_effort, equal_share, fixed_share", name)
	case supportsVgpuSchedulerPolicy(caps, policy):
		return policy, nil
	case name == "":
		return 0, fmt.Errorf("vgpu.scheduler.policy: %q (the default) is not in capabilities.policies", vgpuSchedulerBestEffort)
	default:
		return 0, fmt.Errorf("vgpu.scheduler.policy: %q is not in capabilities.policies", name)
	}
}

func validateVGPUSchedulerCapabilities(c *VGPUSchedulerCapabilitiesConfig) error {
	if c == nil {
		return nil
	}
	if len(c.Policies) > nvml.SUPPORTED_VGPU_SCHEDULER_POLICY_COUNT {
		return fmt.Errorf("vgpu.scheduler.capabilities.policies: %d policies exceed the %d NVML reports",
			len(c.Policies), nvml.SUPPORTED_VGPU_SCHEDULER_POLICY_COUNT)
	}
	for i, p := range c.Policies {
		switch {
		case p == "" || vgpuSchedulerPolicyValue(p) == nvml.VGPU_SCHEDULER_POLICY_UNKNOWN:
			return fmt.Errorf("vgpu.scheduler.capabilities.policies[%d]: %q is not one of best_effort, equal_share, fixed_share", i, p)
		case slices.Contains(c.Policies[:i], p):
			return fmt.Errorf("vgpu.scheduler.capabilities.policies[%d]: %q is listed twice", i, p)
		}
	}
	for _, r := range []struct {
		name string
		r    *VGPUSchedulerRange
	}{{"timeslice_ns", c.TimesliceNs}, {"frequency_hz", c.FrequencyHz}, {"avg_factor", c.AvgFactor}} {
		if err := validateVGPUSchedulerRange(r.r); err != nil {
			return fmt.Errorf("vgpu.scheduler.capabilities.%s: %w", r.name, err)
		}
	}
	return nil
}

func validateVGPUSchedulerRange(r *VGPUSchedulerRange) error {
	if r != nil && (r.Min == 0 || r.Min > r.Max) {
		return fmt.Errorf("%d..%d is not a range of positive values", r.Min, r.Max)
	}
	return nil
}

// validateVGPUHostState checks the host-wide fields that are not part of the
// type or instance lists.
func validateVGPUHostState(v *VGPUConfig) error {
	if h := v.Hypervisor; h != "" && !slices.Contains(vgpuHypervisors, h) {
		return fmt.Errorf("vgpu.hypervisor: %q is not one of %s", h, strings.Join(vgpuHypervisors, ", "))
	}
	for id, pct := range v.EncoderCapacity {
		if _, ok := parseVgpuInstanceID(id); !ok {
			return fmt.Errorf("vgpu.encoder_capacity: key %q is not a vGPU instance ID", id)
		}
		if pct > maxVgpuPercent {
			return fmt.Errorf("vgpu.encoder_capacity[%s]: %d is above %d", id, pct, maxVgpuPercent)
		}
	}
	return validateVGPUCapabilities(v)
}

// parseVgpuInstanceID accepts only the form vgpuInstanceID writes, so a key
// that could never match an instance is not mistaken for one.
func parseVgpuInstanceID(key string) (uint32, bool) {
	id, err := strconv.ParseUint(key, 10, 32)
	if err != nil || strconv.FormatUint(id, 10) != key ||
		id < vgpuInstanceIDStride || id%vgpuInstanceIDStride == 0 {
		return 0, false
	}
	return uint32(id), true
}

// validateVGPUEncoderCapacityTargets refuses a key naming a slot no GPU runs:
// every GPU runs the declared instances, in slots 1 to running. The GPU the
// key names is not checked, because the node agent sets the GPU count at
// runtime; a key for a GPU the node does not run matches nothing.
func validateVGPUEncoderCapacityTargets(v *VGPUConfig) error {
	running := vgpuRunningCount(v.Instances)
	for key := range v.EncoderCapacity {
		id, _ := parseVgpuInstanceID(key) // the host-state check refused any other key
		if slot := vgpuInstanceSlot(id); slot >= running {
			return fmt.Errorf("vgpu.encoder_capacity: key %s names no running instance; GPU %d runs %d", key, vgpuInstanceGPU(id), running)
		}
	}
	return nil
}

// vgpuRunningCount is how many instances each GPU runs: an entry without a
// count is one instance.
func vgpuRunningCount(instances []VGPUInstanceConfig) int {
	n := 0
	for _, inst := range instances {
		n += max(inst.Count, 1)
	}
	return n
}

func validateVGPUTypes(types []VGPUTypeConfig) (map[string]VGPUTypeConfig, error) {
	byName := make(map[string]VGPUTypeConfig, len(types))
	ids := make(map[uint32]bool, len(types))
	for i, t := range types {
		switch {
		case t.ID == 0:
			return nil, fmt.Errorf("vgpu.types[%d].id is required", i)
		case t.Name == "":
			return nil, fmt.Errorf("vgpu.types[%d].name is required", i)
		case ids[t.ID]:
			return nil, fmt.Errorf("vgpu.types[%d].id: %d is declared twice", i, t.ID)
		case byName[t.Name].Name != "":
			return nil, fmt.Errorf("vgpu.types[%d].name: %q is declared twice", i, t.Name)
		case t.FramebufferMiB == 0:
			return nil, fmt.Errorf("vgpu.types[%d].framebuffer_mib is required", i)
		case t.MaxInstances < 1 || t.MaxInstances > maxVgpuInstancesPerGPU:
			return nil, fmt.Errorf("vgpu.types[%d].max_instances: %d is outside 1..%d", i, t.MaxInstances, maxVgpuInstancesPerGPU)
		}
		if err := validateVGPUPlacementType(i, t); err != nil {
			return nil, err
		}
		ids[t.ID] = true
		byName[t.Name] = t
	}
	return byName, nil
}

// validateVGPUTypesFitBoard refuses a type whose max_instances cannot all fit
// the board's framebuffer, as no real type is declared. The creatable calls
// then never offer an instance the board could not hold.
func validateVGPUTypesFitBoard(types []VGPUTypeConfig, boardMiB uint64) error {
	if boardMiB == 0 {
		return nil
	}
	for i, t := range types {
		if hi, fbMiB := bits.Mul64(uint64(t.MaxInstances), t.FramebufferMiB); hi != 0 || fbMiB > boardMiB {
			return fmt.Errorf("vgpu.types[%d]: max_instances %d of %d MiB exceed the board's %d MiB of framebuffer",
				i, t.MaxInstances, t.FramebufferMiB, boardMiB)
		}
	}
	return nil
}

// validateVGPUInstances checks the running instances. Without heterogeneous
// mode a GPU runs one vGPU type at a time, which is also what makes
// max_instances a per-GPU bound on the whole layout; the type's max_instances
// fit the board (validateVGPUTypesFitBoard), so the instances' framebuffer
// does too.
func validateVGPUInstances(instances []VGPUInstanceConfig, types map[string]VGPUTypeConfig) error {
	var (
		first    string
		count    uint64
		declared VGPUTypeConfig
	)
	for i, inst := range instances {
		t, ok := types[inst.Type]
		if !ok {
			return fmt.Errorf("vgpu.instances[%d].type: %q is not a declared vGPU type", i, inst.Type)
		}
		if err := validateVGPUInstanceEntry(inst); err != nil {
			return fmt.Errorf("vgpu.instances[%d].%w", i, err)
		}
		if first == "" {
			first, declared = inst.Type, t
		} else if inst.Type != first {
			return fmt.Errorf("vgpu.instances[%d].type: %q differs from %q; a GPU runs one vGPU type at a time", i, inst.Type, first)
		}
		// Checked per entry so the running total stays at most max_instances
		// (999) before each addition and the sum cannot wrap.
		count += uint64(max(inst.Count, 1))
		if count > uint64(declared.MaxInstances) {
			return fmt.Errorf("vgpu.instances: %d instances of %q exceed its max_instances %d", count, first, declared.MaxInstances)
		}
	}
	return nil
}

// validateVGPUInstanceEntry checks one instance entry's own fields; its
// error is relative to the entry.
func validateVGPUInstanceEntry(inst VGPUInstanceConfig) error {
	if inst.Count < 0 {
		return fmt.Errorf("count: %d is negative", inst.Count)
	}
	switch inst.AccountingMode {
	case "", "enabled", "disabled":
	default:
		return fmt.Errorf("accounting_mode: %q is not one of enabled, disabled", inst.AccountingMode)
	}
	u := inst.Utilization
	if u == nil {
		return nil
	}
	for _, f := range []struct {
		name  string
		value uint32
	}{{"sm", u.SM}, {"memory", u.Memory}, {"encoder", u.Encoder}, {"decoder", u.Decoder}} {
		if f.value > maxVgpuPercent {
			return fmt.Errorf("utilization.%s: %d is above %d", f.name, f.value, maxVgpuPercent)
		}
	}
	return nil
}

// validateVGPUGuest checks the guest block when one is declared.
func validateVGPUGuest(v *VGPUConfig) error {
	if v == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"types", len(v.Types) > 0},
		{"instances", len(v.Instances) > 0},
		{"scheduler", v.Scheduler != nil},
		{"heterogeneous_mode", v.HeterogeneousMode},
		{"capabilities", len(v.Capabilities) > 0},
		{"hypervisor", v.Hypervisor != ""},
		{"encoder_capacity", len(v.EncoderCapacity) > 0},
	} {
		if f.set {
			return fmt.Errorf("vgpu.%s: only valid under mode host_vgpu", f.name)
		}
	}
	g := v.Guest
	if g == nil {
		return nil
	}
	for _, f := range []struct{ name, value string }{
		{"host_driver_version", g.HostDriverVersion},
		{"host_driver_branch", g.HostDriverBranch},
	} {
		if f.value == "" {
			return fmt.Errorf("vgpu.guest.%s is required", f.name)
		}
		if len(f.value) > vgpuHostDriverFieldLength {
			return fmt.Errorf("vgpu.guest.%s: %q is longer than %d bytes", f.name, f.value, vgpuHostDriverFieldLength)
		}
	}
	return validateVGPULicense(g.License)
}

func validateVGPULicense(l *VGPULicenseConfig) error {
	if l == nil {
		return nil
	}
	if l.State != "" && l.State != "licensed" && l.State != "unlicensed" {
		return fmt.Errorf("vgpu.guest.license.state: %q is not one of licensed, unlicensed", l.State)
	}
	if len(l.Product) > gridLicenseProductMaxLength {
		return fmt.Errorf("vgpu.guest.license.product is longer than %d bytes", gridLicenseProductMaxLength)
	}
	if l.Expiry != "" {
		if _, err := time.Parse(time.RFC3339, l.Expiry); err != nil {
			return fmt.Errorf("vgpu.guest.license.expiry: %q is not an RFC 3339 time", l.Expiry)
		}
	}
	return nil
}
