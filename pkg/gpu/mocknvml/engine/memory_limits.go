// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// Per-cgroup GPU memory limits.
//
// The container toolkit sets a limit from its container-creation hook and the
// workload, or whatever monitors it, reads it back from another process. The
// limit is therefore recorded in the override document, the only state every
// process on the node shares. It is recorded, not enforced: nothing here makes
// a simulated allocation fail.

import (
	"maps"
	"math"
	"path"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// MemoryLimitMax is NVML_DEVICE_MEMORY_LIMIT_MAX, the hard limit that means
// there is none.
const MemoryLimitMax uint64 = math.MaxUint64

const memoryLimitsKey = "memory_limits"

// SetMemoryLimits_v1 records the soft and hard GPU memory limits of one cgroup.
// A soft limit of 0 with the maximum hard limit clears them. The cgroup path is
// not opened: the mock may be loaded where the caller's cgroup tree is not
// visible, so a path that does not resolve here says nothing about the caller.
func (d *ConfigurableDevice) SetMemoryLimits_v1(namespace string, soft, hard uint64) nvml.Return {
	const op = "nvmlDeviceSetMemoryLimits_v1"
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d (injected failure)\n", op, ret)
		return ret
	}
	if d.mig != nil {
		debugLog("[NVML] %s -> NOT_SUPPORTED (MIG device handle)\n", op)
		return nvml.ERROR_NOT_SUPPORTED
	}
	total := d.memoryInfo().Total
	if namespace == "" || !validMemoryLimits(soft, hard, total) {
		debugLog("[NVML] %s(%q, soft=%d, hard=%d) -> INVALID_ARGUMENT (total=%d)\n", op, namespace, soft, hard, total)
		return nvml.ERROR_INVALID_ARGUMENT
	}
	limit := newMemoryLimit(soft, hard)
	ret := recordSetterWrite(op, func(w OverrideWriter) error {
		return w.SetMemoryLimit(d.PhysicalIndex(), path.Clean(namespace), limit)
	})
	if ret == nvml.ERROR_NO_PERMISSION {
		// The container toolkit's hook treats a failed set as fatal, and the mock
		// does not enforce limits, so refusing would stop the container over a
		// read-back it never needed. Losing the record is the lesser failure.
		warnLog("[NVML] %s(%q): limit not recorded; answering SUCCESS so the container can start\n", op, namespace)
		return nvml.SUCCESS
	}
	return ret
}

// GetMemoryLimits_v1 returns the limits recorded for one cgroup and the GPU
// memory its processes hold on this device.
func (d *ConfigurableDevice) GetMemoryLimits_v1(namespace string) (nvml.MemoryLimits_v1, nvml.Return) {
	const op = "nvmlDeviceGetMemoryLimits_v1"
	if ret := d.tickFailure(); ret != nvml.SUCCESS {
		debugLog("[NVML] %s -> %d (injected failure)\n", op, ret)
		return nvml.MemoryLimits_v1{}, ret
	}
	if d.mig != nil {
		debugLog("[NVML] %s -> NOT_SUPPORTED (MIG device handle)\n", op)
		return nvml.MemoryLimits_v1{}, nvml.ERROR_NOT_SUPPORTED
	}
	if namespace == "" {
		debugLog("[NVML] %s -> INVALID_ARGUMENT (no namespace)\n", op)
		return nvml.MemoryLimits_v1{}, nvml.ERROR_INVALID_ARGUMENT
	}

	c := d.cfg()
	cgroup := path.Clean(namespace)
	limit := memoryLimitFor(c.MemoryLimits, cgroup)
	if limit == nil {
		debugLog("[NVML] %s(%q) -> NOT_FOUND\n", op, namespace)
		return nvml.MemoryLimits_v1{}, nvml.ERROR_NOT_FOUND
	}

	out := nvml.MemoryLimits_v1{NameSpace: namespace, SoftLimit: limit.SoftLimitBytes, HardLimit: MemoryLimitMax}
	if limit.HardLimitBytes != nil {
		out.HardLimit = *limit.HardLimitBytes
	}
	for _, p := range c.Processes {
		if cgroupContains(cgroup, p.Cgroup) {
			out.CurrentUsed += p.UsedMemoryMiB * oneMiB
		}
	}
	debugLog("[NVML] %s(%q) -> soft=%d hard=%d used=%d\n", op, namespace, out.SoftLimit, out.HardLimit, out.CurrentUsed)
	return out, nvml.SUCCESS
}

// memoryLimitFor finds the limit recorded for a cleaned cgroup path. The setter
// records cleaned paths, so its entry, a clear included, is the exact key and
// wins. A profile spells the key however its author typed it, so a miss falls
// back to an entry naming the same cgroup differently.
func memoryLimitFor(limits map[string]*MemoryLimitConfig, cgroup string) *MemoryLimitConfig {
	if limit, ok := limits[cgroup]; ok {
		return limit
	}
	for key, limit := range limits {
		if path.Clean(key) == cgroup {
			return limit
		}
	}
	return nil
}

// mergeMemoryLimits lays a device's declared limits over the defaults', cgroup
// by cgroup, into a new map: the defaults' map is shared by every device.
func mergeMemoryLimits(defaults, device map[string]*MemoryLimitConfig) map[string]*MemoryLimitConfig {
	merged := make(map[string]*MemoryLimitConfig, len(defaults)+len(device))
	maps.Copy(merged, defaults)
	maps.Copy(merged, device)
	return merged
}

// validMemoryLimits applies the header's rules: the soft limit may not exceed
// the hard one, and neither may exceed the device's memory. The maximum hard
// limit is exempt because it means there is no hard limit.
func validMemoryLimits(soft, hard, total uint64) bool {
	if soft > hard || soft > total {
		return false
	}
	return hard == MemoryLimitMax || hard <= total
}

// newMemoryLimit is the limit to record, or nil for the pair that clears.
func newMemoryLimit(soft, hard uint64) *MemoryLimitConfig {
	if hard == MemoryLimitMax {
		if soft == 0 {
			return nil
		}
		return &MemoryLimitConfig{SoftLimitBytes: soft}
	}
	return &MemoryLimitConfig{SoftLimitBytes: soft, HardLimitBytes: &hard}
}

// MemoryLimitPatch is the override a memory limit write records. Both limits
// are always written, and a clear is written as a null entry, because the patch
// is merged over what is already recorded: an omitted hard limit would inherit
// the previous write's, and a deleted entry would let a limit the profile
// declares come back.
func MemoryLimitPatch(namespace string, limit *MemoryLimitConfig) map[string]any {
	var entry any
	if limit != nil {
		var hard any
		if limit.HardLimitBytes != nil {
			hard = *limit.HardLimitBytes
		}
		entry = map[string]any{"soft_limit_bytes": limit.SoftLimitBytes, "hard_limit_bytes": hard}
	}
	return map[string]any{memoryLimitsKey: map[string]any{namespace: entry}}
}

// cgroupContains reports whether a process in cgroup child is charged to
// parent: cgroup limits cover the whole subtree, so a process in a nested
// cgroup counts against every cgroup above it.
func cgroupContains(parent, child string) bool {
	if child == "" {
		return false
	}
	child = path.Clean(child)
	return child == parent || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
}
