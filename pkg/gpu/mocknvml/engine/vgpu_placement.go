// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// vGPU placements, heterogeneous mode and the device vGPU capabilities.
//
// A host GPU's framebuffer is a row of placement slots. A vGPU type occupies
// placement_size consecutive slots, starting at one of the placements it
// declares. Without heterogeneous mode a GPU runs one type at a time and its
// instances report no placement; the running instances fill the type's
// homogeneous placements in order. In heterogeneous mode instances of
// different types share the GPU, each at a placement of its own that no other
// instance overlaps, as far as the heterogeneous capabilities allow the mix.
//
// As with the rest of the vGPU surface, the getters do not advance the
// failure-injection counter; the setters do.

// ErrVgpuHeterogeneousModeInUse is why heterogeneous mode cannot change: the
// driver changes it only while no vGPU instance runs. recordSetterWrite
// answers it as IN_USE, which is what the header documents.
var ErrVgpuHeterogeneousModeInUse = errors.New("vGPU instances are running on the GPU, so its heterogeneous mode cannot change")

// ErrVgpuCapabilityUnsupported is why a device vGPU capability cannot be set:
// it is query-only, or what it enables is not supported. recordSetterWrite
// answers it as NOT_SUPPORTED.
var ErrVgpuCapabilityUnsupported = errors.New("the device vGPU capability cannot be set to that value")

// vgpuCapabilityNames are the config names of the device vGPU capabilities,
// indexed by their NVML value.
var vgpuCapabilityNames = [nvml.DEVICE_VGPU_CAP_COUNT]string{
	nvml.DEVICE_VGPU_CAP_FRACTIONAL_MULTI_VGPU:            "fractional_multi_vgpu",
	nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES: "heterogeneous_timeslice_profiles",
	nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_SIZES:    "heterogeneous_timeslice_sizes",
	nvml.DEVICE_VGPU_CAP_READ_DEVICE_BUFFER_BW:            "read_device_buffer_bw",
	nvml.DEVICE_VGPU_CAP_WRITE_DEVICE_BUFFER_BW:           "write_device_buffer_bw",
	nvml.DEVICE_VGPU_CAP_DEVICE_STREAMING:                 "device_streaming",
	nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU:                 "mini_quarter_gpu",
	nvml.DEVICE_VGPU_CAP_COMPUTE_MEDIA_ENGINE_GPU:         "compute_media_engine_gpu",
	nvml.DEVICE_VGPU_CAP_WARM_UPDATE:                      "warm_update",
	nvml.DEVICE_VGPU_CAP_HOMOGENEOUS_PLACEMENTS:           "homogeneous_placements",
	nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_SUPPORTED:        "mig_timeslicing_supported",
	nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_ENABLED:          "mig_timeslicing_enabled",
	nvml.DEVICE_VGPU_CAP_UVM_STUN:                         "uvm_stun",
}

// vgpuCapabilitySettable marks the capabilities the header documents as
// settable; the rest only report what the GPU can do.
var vgpuCapabilitySettable = map[nvml.DeviceVgpuCapability]bool{
	nvml.DEVICE_VGPU_CAP_MINI_QUARTER_GPU:         true,
	nvml.DEVICE_VGPU_CAP_COMPUTE_MEDIA_ENGINE_GPU: true,
	nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_ENABLED:  true,
}

// vgpuCapabilityValued marks the capabilities that report a quantity, in
// megabytes per second, rather than a 0 or 1 flag.
var vgpuCapabilityValued = map[nvml.DeviceVgpuCapability]bool{
	nvml.DEVICE_VGPU_CAP_READ_DEVICE_BUFFER_BW:  true,
	nvml.DEVICE_VGPU_CAP_WRITE_DEVICE_BUFFER_BW: true,
}

func vgpuCapabilityByName(name string) (nvml.DeviceVgpuCapability, bool) {
	for i, n := range vgpuCapabilityNames {
		if n == name {
			return nvml.DeviceVgpuCapability(i), true //nolint:gosec // i < DEVICE_VGPU_CAP_COUNT
		}
	}
	return 0, false
}

// declaresPlacements reports whether any type has placements, which is what
// makes a host support placements and heterogeneous mode by default.
func (v *VGPUConfig) declaresPlacements() bool {
	for _, t := range v.Types {
		if t.PlacementSize > 0 {
			return true
		}
	}
	return false
}

// vgpuCapability resolves one capability: the configured value, or the
// driver's. A host whose types declare placements supports heterogeneous
// profiles and sizes and reports homogeneous placements; nothing else is on
// unless the config says so.
func vgpuCapability(v *VGPUConfig, c nvml.DeviceVgpuCapability) uint32 {
	if value, ok := v.Capabilities[vgpuCapabilityNames[c]]; ok {
		return value
	}
	if vgpuCapabilityFromPlacements[c] && v.declaresPlacements() {
		return 1
	}
	return 0
}

// vgpuCapabilityFromPlacements marks the capabilities a host has by default
// once its types declare placements.
var vgpuCapabilityFromPlacements = map[nvml.DeviceVgpuCapability]bool{
	nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES: true,
	nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_SIZES:    true,
	nvml.DEVICE_VGPU_CAP_HOMOGENEOUS_PLACEMENTS:           true,
}

// supportsHeterogeneousMode reports whether the host can run instances of
// differing types or framebuffer sizes at once.
func (v *VGPUConfig) supportsHeterogeneousMode() bool {
	return vgpuCapability(v, nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES) != 0 ||
		vgpuCapability(v, nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_SIZES) != 0
}

// heterogeneousMixError reports why instances of a and b cannot share a GPU,
// or nil when they can. Each heterogeneous capability allows its own kind of
// mix, as the header defines them: types of differing framebuffer sizes need
// heterogeneous sizes, and differing types of one size heterogeneous profiles.
func heterogeneousMixError(v *VGPUConfig, a, b VGPUTypeConfig) error {
	switch {
	case a.ID == b.ID:
		return nil
	case a.FramebufferMiB != b.FramebufferMiB:
		if vgpuCapability(v, nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_SIZES) == 0 {
			return fmt.Errorf("%q and %q differ in framebuffer size, which capabilities.heterogeneous_timeslice_sizes turns off", a.Name, b.Name)
		}
	default:
		if vgpuCapability(v, nvml.DEVICE_VGPU_CAP_HETEROGENEOUS_TIMESLICE_PROFILES) == 0 {
			return fmt.Errorf("%q and %q are different types, which capabilities.heterogeneous_timeslice_profiles turns off", a.Name, b.Name)
		}
	}
	return nil
}

// heterogeneousMixFits reports whether an instance of t may join the running
// types under the host's heterogeneous capabilities.
func heterogeneousMixFits(v *VGPUConfig, running []VGPUTypeConfig, t VGPUTypeConfig) bool {
	for _, r := range running {
		if heterogeneousMixError(v, r, t) != nil {
			return false
		}
	}
	return true
}

// validateHeterogeneousVGPUMix checks that every pair of types the instances
// run may share the GPU.
func validateHeterogeneousVGPUMix(v *VGPUConfig) error {
	types := vgpuTypesByName(v)
	var running []VGPUTypeConfig
	for _, inst := range v.Instances {
		t, ok := types[inst.Type]
		if !ok || slices.ContainsFunc(running, func(r VGPUTypeConfig) bool { return r.ID == t.ID }) {
			continue
		}
		for _, r := range running {
			if err := heterogeneousMixError(v, r, t); err != nil {
				return fmt.Errorf("vgpu.instances: %w", err)
			}
		}
		running = append(running, t)
	}
	return nil
}

// homogeneousPlacements are where instances start on a GPU running only the
// type: its declared homogeneous_placements, or else the densest packing of
// its placements.
func homogeneousPlacements(t VGPUTypeConfig) []uint32 {
	if len(t.HomogeneousPlacements) > 0 {
		return slices.Clone(t.HomogeneousPlacements)
	}
	var out []uint32
	var next uint32
	for _, p := range t.Placements {
		if len(out) > 0 && p < next {
			continue
		}
		out = append(out, p)
		next = p + t.PlacementSize
	}
	return out
}

// vgpuPlacementMap tracks which placement slots running instances occupy.
// Placements and sizes are bounded below INVALID_VGPU_PLACEMENT_ID, so a
// bitmap of that many slots covers every valid layout.
type vgpuPlacementMap []uint64

func newVgpuPlacementMap() vgpuPlacementMap {
	return make(vgpuPlacementMap, (nvml.INVALID_VGPU_PLACEMENT_ID+63)/64)
}

func (m vgpuPlacementMap) free(start, size uint32) bool {
	if uint64(start)+uint64(size) > nvml.INVALID_VGPU_PLACEMENT_ID {
		return false
	}
	for s := start; s < start+size; s++ {
		if m[s/64]&(1<<(s%64)) != 0 {
			return false
		}
	}
	return true
}

func (m vgpuPlacementMap) take(start, size uint32) {
	for s := start; s < start+size; s++ {
		m[s/64] |= 1 << (s % 64)
	}
}

// vgpuLayoutSlot is one expanded instance as the layout sees it.
type vgpuLayoutSlot struct {
	entry, index int // the instances entry and the instance's offset within it
	typ          VGPUTypeConfig
	placement    uint32
}

// vgpuHeterogeneousLayout places a heterogeneous host's instances: first the
// ones an entry pins, in declaration order, then each of the others at the
// first placement of its type still free. It expands the entries as
// vgpuInstances does, so slot i is instance slot i. A slot that cannot be
// placed keeps INVALID_VGPU_PLACEMENT_ID, and the first such conflict is
// returned, naming the field, for the load to refuse; a runtime override that
// bypassed validation still gets the rest of its layout.
func vgpuHeterogeneousLayout(v *VGPUConfig) ([]vgpuLayoutSlot, vgpuPlacementMap, error) {
	slots := expandVgpuLayoutSlots(v)
	taken := newVgpuPlacementMap()
	pinErr := placePinnedVgpuSlots(v, slots, taken)
	fillErr := placeFreeVgpuSlots(v, slots, taken)
	if pinErr != nil {
		return slots, taken, pinErr
	}
	return slots, taken, fillErr
}

// expandVgpuLayoutSlots lists one slot per running instance, unplaced.
func expandVgpuLayoutSlots(v *VGPUConfig) []vgpuLayoutSlot {
	types := vgpuTypesByName(v)
	var slots []vgpuLayoutSlot
	for i, entry := range v.Instances {
		t, ok := types[entry.Type]
		if !ok {
			continue
		}
		for j := range max(entry.Count, 1) {
			if len(slots) >= maxVgpuInstancesPerGPU {
				return slots
			}
			slots = append(slots, vgpuLayoutSlot{entry: i, index: j, typ: t, placement: nvml.INVALID_VGPU_PLACEMENT_ID})
		}
	}
	return slots
}

// pinned is the placement the slot's entry pins it to, if any.
func (s vgpuLayoutSlot) pinned(v *VGPUConfig) (uint32, bool) {
	pins := v.Instances[s.entry].Placements
	if s.index >= len(pins) {
		return 0, false
	}
	return pins[s.index], true
}

// placePinnedVgpuSlots takes the placements the entries pin, returning the
// first that is not the type's or overlaps an earlier one.
func placePinnedVgpuSlots(v *VGPUConfig, slots []vgpuLayoutSlot, taken vgpuPlacementMap) error {
	var firstErr error
	for k := range slots {
		s := &slots[k]
		p, ok := s.pinned(v)
		if !ok {
			continue
		}
		var err error
		field := fmt.Sprintf("vgpu.instances[%d].placements[%d]", s.entry, s.index)
		switch {
		case !slices.Contains(s.typ.Placements, p):
			err = fmt.Errorf("%s: %d is not a placement of %q", field, p, s.typ.Name)
		case !taken.free(p, s.typ.PlacementSize):
			err = fmt.Errorf("%s: %d overlaps another instance", field, p)
		default:
			taken.take(p, s.typ.PlacementSize)
			s.placement = p
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// placeFreeVgpuSlots puts each unpinned slot at the first placement of its
// type still free, returning the first slot left without one.
func placeFreeVgpuSlots(v *VGPUConfig, slots []vgpuLayoutSlot, taken vgpuPlacementMap) error {
	var firstErr error
	for k := range slots {
		s := &slots[k]
		if _, ok := s.pinned(v); ok {
			continue
		}
		if p, ok := firstFreePlacement(s.typ, taken); ok {
			taken.take(p, s.typ.PlacementSize)
			s.placement = p
		} else if firstErr == nil {
			firstErr = fmt.Errorf("vgpu.instances[%d]: no placement of %q is left free for instance %d", s.entry, s.typ.Name, s.index)
		}
	}
	return firstErr
}

func firstFreePlacement(t VGPUTypeConfig, taken vgpuPlacementMap) (uint32, bool) {
	for _, p := range t.Placements {
		if taken.free(p, t.PlacementSize) {
			return p, true
		}
	}
	return 0, false
}

// vgpuPlacementIDs is the placement each instance slot reports: its place in
// the heterogeneous layout, or INVALID_VGPU_PLACEMENT_ID without
// heterogeneous mode, as the header documents.
func (d *ConfigurableDevice) vgpuPlacementIDs(v *VGPUConfig) []uint32 {
	if !v.HeterogeneousMode {
		return nil
	}
	slots, _, err := vgpuHeterogeneousLayout(v)
	if err != nil {
		warnLog("GPU %d: vGPU placement layout: %v; the instance reports no placement\n", d.index, err)
	}
	ids := make([]uint32, len(slots))
	for i, s := range slots {
		ids[i] = s.placement
	}
	return ids
}

// validateVGPUPlacementType checks a type's placement fields.
func validateVGPUPlacementType(i int, t VGPUTypeConfig) error {
	field := fmt.Sprintf("vgpu.types[%d]", i)
	switch {
	case t.PlacementSize == 0 && (len(t.Placements) > 0 || len(t.HomogeneousPlacements) > 0):
		return fmt.Errorf("%s.placement_size is required with placements", field)
	case t.PlacementSize > 0 && len(t.Placements) == 0:
		return fmt.Errorf("%s.placements: placement_size %d needs at least one placement", field, t.PlacementSize)
	}
	if err := validateVGPUPlacementList(field+".placements", t.Placements, t.PlacementSize, 1); err != nil {
		return err
	}
	// Homogeneous instances run side by side, so their placements are a
	// whole placement_size apart.
	return validateVGPUPlacementList(field+".homogeneous_placements", t.HomogeneousPlacements, t.PlacementSize, t.PlacementSize)
}

// validateVGPUPlacementList checks that each placement starts at least gap
// slots after the one before and that an instance there stays within the
// placement slots.
func validateVGPUPlacementList(field string, placements []uint32, size, gap uint32) error {
	for j, p := range placements {
		if j > 0 && uint64(p) < uint64(placements[j-1])+uint64(gap) {
			if gap == 1 {
				return fmt.Errorf("%s[%d]: %d does not follow %d; list placements in ascending order", field, j, p, placements[j-1])
			}
			return fmt.Errorf("%s[%d]: %d overlaps the instance at %d; list placements in ascending order, placement_size %d apart",
				field, j, p, placements[j-1], gap)
		}
		if uint64(p)+uint64(size) > nvml.INVALID_VGPU_PLACEMENT_ID {
			return fmt.Errorf("%s[%d]: %d plus placement_size %d passes the last placement slot, %d",
				field, j, p, size, nvml.INVALID_VGPU_PLACEMENT_ID-1)
		}
	}
	return nil
}

// validateHeterogeneousVGPUInstances checks a heterogeneous host's instances:
// each type within its own max_instances and the framebuffer of them all
// within the board's. Where they sit is validateVGPUPlacementLayout's.
func validateHeterogeneousVGPUInstances(instances []VGPUInstanceConfig, types map[string]VGPUTypeConfig, boardMiB uint64) error {
	perType := map[string]uint64{}
	var total, fbMiB uint64
	for i, inst := range instances {
		t, err := heterogeneousVGPUEntryType(i, inst, types)
		if err != nil {
			return err
		}
		n := uint64(max(inst.Count, 1))
		// Each bound is checked before the next addition, so no count wraps.
		perType[inst.Type] += n
		if perType[inst.Type] > uint64(t.MaxInstances) {
			return fmt.Errorf("vgpu.instances: %d instances of %q exceed its max_instances %d", perType[inst.Type], inst.Type, t.MaxInstances)
		}
		total += n
		if total > maxVgpuInstancesPerGPU {
			return fmt.Errorf("vgpu.instances: %d instances exceed the %d a GPU holds", total, maxVgpuInstancesPerGPU)
		}
		hi, entryMiB := bits.Mul64(n, t.FramebufferMiB)
		var carry uint64
		fbMiB, carry = bits.Add64(fbMiB, entryMiB, 0)
		if boardMiB != 0 && (hi != 0 || carry != 0 || fbMiB > boardMiB) {
			return fmt.Errorf("vgpu.instances: the instances' framebuffer exceeds the board's %d MiB", boardMiB)
		}
	}
	return nil
}

// heterogeneousVGPUEntryType checks one instances entry of a heterogeneous
// host and resolves its type.
func heterogeneousVGPUEntryType(i int, inst VGPUInstanceConfig, types map[string]VGPUTypeConfig) (VGPUTypeConfig, error) {
	t, ok := types[inst.Type]
	if !ok {
		return t, fmt.Errorf("vgpu.instances[%d].type: %q is not a declared vGPU type", i, inst.Type)
	}
	if err := validateVGPUInstanceEntry(inst); err != nil {
		return t, fmt.Errorf("vgpu.instances[%d].%w", i, err)
	}
	switch {
	case t.PlacementSize == 0:
		return t, fmt.Errorf("vgpu.instances[%d].type: %q declares no placements, which heterogeneous_mode needs", i, inst.Type)
	case len(inst.Placements) > max(inst.Count, 1):
		return t, fmt.Errorf("vgpu.instances[%d].placements: %d placements for %d instances", i, len(inst.Placements), max(inst.Count, 1))
	}
	return t, nil
}

// validateVGPUPlacementLayout checks that a heterogeneous host's instances
// fit side by side, and that a host without heterogeneous mode pins none.
func validateVGPUPlacementLayout(v *VGPUConfig) error {
	if !v.HeterogeneousMode {
		return validateHomogeneousVGPUPlacements(v)
	}
	if !v.supportsHeterogeneousMode() {
		return errors.New("vgpu.heterogeneous_mode: capabilities turn off both heterogeneous_timeslice_profiles and heterogeneous_timeslice_sizes")
	}
	if err := validateHeterogeneousVGPUMix(v); err != nil {
		return err
	}
	_, _, err := vgpuHeterogeneousLayout(v)
	return err
}

// validateHomogeneousVGPUPlacements checks that a host without heterogeneous
// mode pins no instance, and that its instances fit the running type's
// homogeneous placements, so the creatable types and placements agree.
func validateHomogeneousVGPUPlacements(v *VGPUConfig) error {
	for i, inst := range v.Instances {
		if len(inst.Placements) > 0 {
			return fmt.Errorf("vgpu.instances[%d].placements: only valid with heterogeneous_mode", i)
		}
	}
	if len(v.Instances) == 0 {
		return nil
	}
	t, ok := vgpuTypesByName(v)[v.Instances[0].Type]
	if !ok || t.PlacementSize == 0 {
		return nil
	}
	running, fit := 0, len(homogeneousPlacements(t))
	for _, inst := range v.Instances {
		running += max(inst.Count, 1)
	}
	if running > fit {
		return fmt.Errorf("vgpu.instances: %d instances of %q exceed its %d homogeneous placements", running, t.Name, fit)
	}
	return nil
}

// validateVGPUCapabilities checks the capabilities block against the names
// and values NVML defines.
func validateVGPUCapabilities(v *VGPUConfig) error {
	for name, value := range v.Capabilities {
		c, ok := vgpuCapabilityByName(name)
		if !ok {
			return fmt.Errorf("vgpu.capabilities: %q is not one of %s", name, strings.Join(vgpuCapabilityNames[:], ", "))
		}
		if !vgpuCapabilityValued[c] && value > 1 {
			return fmt.Errorf("vgpu.capabilities.%s: %d is not 0 or 1", name, value)
		}
	}
	if vgpuCapability(v, nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_ENABLED) != 0 &&
		vgpuCapability(v, nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_SUPPORTED) == 0 {
		return errors.New("vgpu.capabilities.mig_timeslicing_enabled: needs mig_timeslicing_supported")
	}
	return nil
}

func vgpuTypeConfig(v *VGPUConfig, id uint32) (VGPUTypeConfig, bool) {
	for _, t := range v.Types {
		if t.ID == id {
			return t, true
		}
	}
	return VGPUTypeConfig{}, false
}

// vgpuPlacementType resolves the type a placement query names: an unknown one
// is INVALID_ARGUMENT, and one with no placements NOT_SUPPORTED.
func (d *ConfigurableDevice) vgpuPlacementType(op string, typeID uint32) (*VGPUConfig, VGPUTypeConfig, nvml.Return) {
	v, ret := d.vgpuHost()
	if ret != nvml.SUCCESS {
		return nil, VGPUTypeConfig{}, ret
	}
	t, ok := vgpuTypeConfig(v.VGPU, typeID)
	if !ok {
		debugLog("[NVML] %s(type=%d) -> INVALID_ARGUMENT (unknown type)\n", op, typeID)
		return nil, VGPUTypeConfig{}, nvml.ERROR_INVALID_ARGUMENT
	}
	if t.PlacementSize == 0 {
		debugLog("[NVML] %s(type=%d) -> NOT_SUPPORTED (no placements declared)\n", op, typeID)
		return nil, VGPUTypeConfig{}, nvml.ERROR_NOT_SUPPORTED
	}
	return v.VGPU, t, nvml.SUCCESS
}

// VgpuTypeSupportedPlacements lists where an instance of the type may start:
// every declared placement in heterogeneous mode, or the homogeneous packing
// of them, and the slots one instance occupies.
func (d *ConfigurableDevice) VgpuTypeSupportedPlacements(typeID uint32, homogeneous bool) (uint32, []uint32, nvml.Return) {
	_, t, ret := d.vgpuPlacementType("nvmlDeviceGetVgpuTypeSupportedPlacements", typeID)
	if ret != nvml.SUCCESS {
		return 0, nil, ret
	}
	if homogeneous {
		return t.PlacementSize, homogeneousPlacements(t), nvml.SUCCESS
	}
	return t.PlacementSize, append([]uint32(nil), t.Placements...), nvml.SUCCESS
}

// VgpuTypeCreatablePlacements lists where an instance of the type could start
// now. In heterogeneous mode that is every placement no running instance
// overlaps, until the type reaches max_instances. Without it the running
// instances fill the homogeneous placements in order, and only the running
// type, or any type on an idle GPU, can be created.
func (d *ConfigurableDevice) VgpuTypeCreatablePlacements(typeID uint32) (uint32, []uint32, nvml.Return) {
	v, t, ret := d.vgpuPlacementType("nvmlDeviceGetVgpuTypeCreatablePlacements", typeID)
	if ret != nvml.SUCCESS {
		return 0, nil, ret
	}
	if !v.HeterogeneousMode {
		creatable, ret := d.VgpuCreatableTypeIDs()
		if ret != nvml.SUCCESS {
			return 0, nil, ret
		}
		if !slices.Contains(creatable, typeID) {
			return t.PlacementSize, []uint32{}, nvml.SUCCESS
		}
		running := len(d.vgpuInstances(v))
		placements := homogeneousPlacements(t)
		return t.PlacementSize, placements[min(running, len(placements)):], nvml.SUCCESS
	}
	return t.PlacementSize, heterogeneousCreatable(v, t, d.vgpuBoardMiB()), nvml.SUCCESS
}

// heterogeneousCreatable is where one more instance of t fits beside the
// running ones. It applies every bound validateHeterogeneousVGPUInstances
// and validateHeterogeneousVGPUMix do, so an instance it offers is one the
// profile could declare.
func heterogeneousCreatable(v *VGPUConfig, t VGPUTypeConfig, boardMiB uint64) []uint32 {
	slots, taken, _ := vgpuHeterogeneousLayout(v)
	running := 0
	var fbMiB uint64
	runningTypes := make([]VGPUTypeConfig, 0, len(slots))
	for _, s := range slots {
		if s.typ.ID == t.ID {
			running++
		}
		fbMiB += s.typ.FramebufferMiB
		runningTypes = append(runningTypes, s.typ)
	}
	out := []uint32{}
	if running >= int(t.MaxInstances) || len(slots) >= maxVgpuInstancesPerGPU ||
		(boardMiB != 0 && t.FramebufferMiB > boardMiB-min(fbMiB, boardMiB)) ||
		!heterogeneousMixFits(v, runningTypes, t) {
		return out
	}
	for _, p := range t.Placements {
		if taken.free(p, t.PlacementSize) {
			out = append(out, p)
		}
	}
	return out
}

// GetVgpuHeterogeneousMode overrides the embedded mock. A host whose
// capabilities rule heterogeneous mode out answers NOT_SUPPORTED, as one
// with MIG on does.
func (d *ConfigurableDevice) GetVgpuHeterogeneousMode() (nvml.VgpuHeterogeneousMode, nvml.Return) {
	v, ret := d.vgpuHeterogeneousHost("nvmlDeviceGetVgpuHeterogeneousMode")
	if ret != nvml.SUCCESS {
		return nvml.VgpuHeterogeneousMode{}, ret
	}
	mode := nvml.VgpuHeterogeneousMode{Mode: uint32(nvml.FEATURE_DISABLED)}
	if v.HeterogeneousMode {
		mode.Mode = uint32(nvml.FEATURE_ENABLED)
	}
	debugLog("[NVML] nvmlDeviceGetVgpuHeterogeneousMode -> %d\n", mode.Mode)
	return mode, nvml.SUCCESS
}

// SetVgpuHeterogeneousMode overrides the embedded mock. The mode changes only
// while no instance runs on the GPU, and the change is recorded in the
// runtime override document.
func (d *ConfigurableDevice) SetVgpuHeterogeneousMode(mode nvml.VgpuHeterogeneousMode) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetVgpuHeterogeneousMode(mode=%d)", mode.Mode)
	v, ret := d.vgpuHeterogeneousHost(op)
	if ret != nvml.SUCCESS {
		return ret
	}
	var enabled bool
	switch nvml.EnableState(mode.Mode) {
	case nvml.FEATURE_ENABLED:
		enabled = true
	case nvml.FEATURE_DISABLED:
	default:
		debugLog("[NVML] %s -> INVALID_ARGUMENT (unknown mode)\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	if len(d.vgpuInstances(v)) > 0 {
		debugLog("[NVML] %s -> IN_USE (vGPU instances running)\n", op)
		return nvml.ERROR_IN_USE
	}
	return recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetVgpuHeterogeneousMode(d.PhysicalIndex(), enabled, d.BaseConfig())
	})
}

// vgpuHeterogeneousHost returns the vGPU block of a host that supports
// heterogeneous mode with MIG off.
func (d *ConfigurableDevice) vgpuHeterogeneousHost(op string) (*VGPUConfig, nvml.Return) {
	v, ret := d.vgpuHost()
	if ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d\n", op, ret)
		return nil, ret
	}
	if d.migPartitioned() {
		debugLog("[NVML] %s -> NOT_SUPPORTED (MIG on)\n", op)
		return nil, nvml.ERROR_NOT_SUPPORTED
	}
	if !v.VGPU.supportsHeterogeneousMode() {
		debugLog("[NVML] %s -> NOT_SUPPORTED (no heterogeneous vGPU capability)\n", op)
		return nil, nvml.ERROR_NOT_SUPPORTED
	}
	return v.VGPU, nvml.SUCCESS
}

// VgpuHeterogeneousModeSettable reports why the heterogeneous mode of a GPU
// with this config cannot change, or nil when it can. A writer judges it
// under its lock, since another process may have started instances or turned
// MIG on since the caller looked.
func (c *DeviceConfig) VgpuHeterogeneousModeSettable() error {
	if !c.IsVgpuHost() {
		return ErrNotVgpuHost
	}
	if c.MIGEnabled() {
		return ErrMIGOnVGPUHost
	}
	if len(c.Virtualization.VGPU.Instances) > 0 {
		return ErrVgpuHeterogeneousModeInUse
	}
	if !c.Virtualization.VGPU.supportsHeterogeneousMode() {
		return fmt.Errorf("heterogeneous mode: %w", ErrVgpuCapabilityUnsupported)
	}
	return nil
}

// VgpuCapability reports one device vGPU capability of a host.
func (d *ConfigurableDevice) VgpuCapability(c nvml.DeviceVgpuCapability) (uint32, nvml.Return) {
	v, ret := d.vgpuHost()
	if ret != nvml.SUCCESS {
		return 0, ret
	}
	if !validVgpuCapability(c) {
		debugLog("[NVML] nvmlDeviceGetVgpuCapabilities(%d) -> INVALID_ARGUMENT (unknown capability)\n", c)
		return 0, nvml.ERROR_INVALID_ARGUMENT
	}
	value := vgpuCapability(v.VGPU, c)
	debugLog("[NVML] nvmlDeviceGetVgpuCapabilities(%s) -> %d\n", vgpuCapabilityNames[c], value)
	return value, nvml.SUCCESS
}

// validVgpuCapability reports whether c names a capability. The enum is
// signed in Go while the C caller passes it unsigned, so a large value
// arrives negative.
func validVgpuCapability(c nvml.DeviceVgpuCapability) bool {
	return c >= 0 && c < nvml.DEVICE_VGPU_CAP_COUNT
}

// GetVgpuCapabilities overrides the embedded mock, which reports only
// whether the capability is non-zero.
func (d *ConfigurableDevice) GetVgpuCapabilities(c nvml.DeviceVgpuCapability) (bool, nvml.Return) {
	value, ret := d.VgpuCapability(c)
	return value != 0, ret
}

// SetVgpuCapabilities overrides the embedded mock. Only the capabilities the
// header documents as settable change, and MIG time-slicing reporting only
// on a GPU that supports it; the change is recorded in the runtime override
// document.
func (d *ConfigurableDevice) SetVgpuCapabilities(c nvml.DeviceVgpuCapability, state nvml.EnableState) nvml.Return {
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		return ret
	}
	op := fmt.Sprintf("nvmlDeviceSetVgpuCapabilities(capability=%d, state=%d)", c, state)
	if _, ret := d.vgpuHost(); ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d\n", op, ret)
		return ret
	}
	if !validVgpuCapability(c) || (state != nvml.FEATURE_ENABLED && state != nvml.FEATURE_DISABLED) {
		debugLog("[NVML] %s -> INVALID_ARGUMENT\n", op)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	var value uint32
	if state == nvml.FEATURE_ENABLED {
		value = 1
	}
	name := vgpuCapabilityNames[c]
	if err := d.cfg().VgpuCapabilitySettable(name, value); err != nil {
		debugLog("[NVML] %s -> NOT_SUPPORTED: %v\n", op, err)
		return nvml.ERROR_NOT_SUPPORTED
	}
	return recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetVgpuCapability(d.PhysicalIndex(), name, value, d.BaseConfig())
	})
}

// VgpuCapabilitySettable reports why the named capability of a GPU with this
// config cannot take value, or nil when it can. A writer judges it under its
// lock, since another process may have changed what the GPU supports.
func (c *DeviceConfig) VgpuCapabilitySettable(name string, value uint32) error {
	if !c.IsVgpuHost() {
		return ErrNotVgpuHost
	}
	capability, ok := vgpuCapabilityByName(name)
	if !ok || !vgpuCapabilitySettable[capability] {
		return fmt.Errorf("%w: %s is query-only", ErrVgpuCapabilityUnsupported, name)
	}
	if capability == nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_ENABLED && value != 0 &&
		vgpuCapability(c.Virtualization.VGPU, nvml.DEVICE_VGPU_CAP_MIG_TIMESLICING_SUPPORTED) == 0 {
		return fmt.Errorf("%w: MIG time-slicing is not supported", ErrVgpuCapabilityUnsupported)
	}
	return nil
}
