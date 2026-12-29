// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Package main provides bridge-level integration tests for the mock NVML library.
// These tests exercise the C ABI surface through go-nvml, validating:
//   - String handling (goStringToC): buffer overflow prevention, empty strings
//   - Handle conversions: index→handle→UUID round-trip, invalid index behavior
//   - Error string caching: nvmlErrorString returns consistent, valid strings
//   - Boundary conditions: out-of-range indices, repeated init/shutdown cycles
//   - Event set wait: blocks for the caller's timeout; wait symbols exported
//
// These tests require the mock NVML .so to be built and available via
// LD_LIBRARY_PATH. They are run as part of the Docker-based integration test.

package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/dl"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// testResult tracks pass/fail for a single test case.
type testResult struct {
	name   string
	passed bool
	detail string
}

// skipPrefix marks the detail of a result that neither passed nor failed
// because its fixture is absent. The counts below are reported against no
// expected total, so a leg that returns no results at all reads as one that
// was never written; a skip keeps it visible without failing a run that was
// never asked to exercise it.
const skipPrefix = "SKIP: "

func skippedResult(name, reason string) testResult {
	return testResult{name, true, skipPrefix + reason}
}

// bridgeTests runs all bridge-level tests and returns results.
// Caller must have already called nvml.Init().
func bridgeTests(deviceCount int) []testResult {
	var results []testResult
	results = append(results, testStringHandling()...)
	results = append(results, testHandleConversions(deviceCount)...)
	results = append(results, testIdentityLookups(deviceCount)...)
	results = append(results, testErrorStrings()...)
	results = append(results, testInvalidIndices(deviceCount)...)
	results = append(results, testEventSetWait(deviceCount)...)
	results = append(results, testLegacyUnversionedSymbols()...)
	results = append(results, testGpuOperationalEvents(deviceCount)...)
	results = append(results, testInitShutdownCycles()...)
	results = append(results, testInternalExportTable()...)
	results = append(results, testFabricHealth(deviceCount)...)
	results = append(results, testFabricCliques(deviceCount)...)
	results = append(results, testBankRemapper(deviceCount)...)
	results = append(results, testThrottleCounters(deviceCount)...)
	results = append(results, testCoCoMemory(deviceCount)...)
	results = append(results, testCoCoOff(deviceCount)...)
	results = append(results, testPowerLimitSetters(deviceCount)...)
	results = append(results, testWorkloadPowerProfiles(deviceCount)...)
	results = append(results, testPowerPolicy(deviceCount)...)
	results = append(results, testMIG(deviceCount)...)
	results = append(results, testArrayContractProbesFromC(deviceCount)...)
	results = append(results, testMemoryLimitsFromC()...)
	results = append(results, testFans(deviceCount)...)
	results = append(results, testAccountingAndProcesses(deviceCount)...)
	results = append(results, testDrainLifecycle(deviceCount)...)
	results = append(results, testSessionsAndBoard(deviceCount)...)
	return results
}

// --- Workload power profile tests ---

// testWorkloadPowerProfiles drives the two workload profile getters through the
// built library. Both write caller-allocated structs, and ProfilesInfo is the
// largest one the bridge fills at ~11 KB: a 255-entry array behind two masks.
// A wrong element stride or a mask word written at the wrong offset only shows
// up on this side of the C boundary.
//
// The harness runs against the default config rather than a Blackwell profile,
// so either answer is legitimate — what it pins is that the two getters agree
// with each other. Disagreement is the failure that matters: nvidia-smi takes
// each profile's name from GetProfilesInfo's mask and its state from
// GetCurrentProfiles', so a board listing profiles through one and declining
// the other renders a profile it then cannot describe.
func testWorkloadPowerProfiles(deviceCount int) []testResult {
	var results []testResult

	for index := range min(2, deviceCount) {
		name := fmt.Sprintf("workloadprofiles/gpu%d", index)
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false,
				fmt.Sprintf("GetHandleByIndex(%d) failed: %v", index, nvml.ErrorString(ret))})
			continue
		}

		info, infoRet := device.WorkloadPowerProfileGetProfilesInfo()
		current, currentRet := device.WorkloadPowerProfileGetCurrentProfiles()
		if infoRet != currentRet {
			results = append(results, testResult{name + "/agreement", false,
				fmt.Sprintf("GetProfilesInfo returned %v but GetCurrentProfiles returned %v",
					nvml.ErrorString(infoRet), nvml.ErrorString(currentRet))})
			continue
		}
		if infoRet != nvml.SUCCESS {
			// NOT_SUPPORTED is the documented answer for a device that does
			// not model the feature; anything else is a bridge fault.
			ok := infoRet == nvml.ERROR_NOT_SUPPORTED
			results = append(results, testResult{name + "/declined", ok,
				fmt.Sprintf("both getters returned %v, want SUCCESS or NOT_SUPPORTED",
					nvml.ErrorString(infoRet))})
			continue
		}

		results = append(results, checkProfileMasksAgree(name+"/supported_mask", info, current))
		results = append(results, checkProfileEntries(name+"/entries", info))
		results = append(results, checkEnforcedWithinRequested(name+"/enforced", current))
		results = append(results, testRequestedProfileSetters(index, name, device, info)...)
	}

	return results
}

// testRequestedProfileSetters drives the three setters and reads each write
// back through GetCurrentProfiles. The read-after-write is the point: while
// they were stubs the mock reported a requested set it had no way to change, so
// `nvidia-smi power-profiles -sr` failed and a consumer could not tell a
// request that was applied from one that was ignored.
//
// All three are covered because they are not interchangeable in practice:
// nvidia-smi 580 calls the two deprecated ones, while UpdateProfiles_v1 is the
// entry point upstream directs new callers to.
func testRequestedProfileSetters(
	index int, name string, device nvml.Device, info nvml.WorkloadPowerProfileProfilesInfo,
) []testResult {
	supported := supportedProfileIDs(info)
	if len(supported) < 2 {
		return []testResult{{name + "/setters", true, ""}}
	}
	first, second := supported[0], supported[1]

	var results []testResult

	// Start from a known state rather than whatever the config requested, so
	// the assertions below do not depend on it. CLEAR of everything the board
	// advertises is the only way to get there through the deprecated pair.
	results = append(results, checkRequestedProfiles(name+"/clear_all", device,
		device.WorkloadPowerProfileClearRequestedProfiles(
			requestedProfilesMask(maskOf(supported))), nil))

	// The deprecated SET adds to the request; nvidia-smi's -sr uses this one.
	results = append(results, checkRequestedProfiles(name+"/set_requested", device,
		device.WorkloadPowerProfileSetRequestedProfiles(requestedProfilesMask(profileMask(first))),
		[]uint32{first}))

	results = append(results, checkRequestedProfiles(name+"/set_requested_adds", device,
		device.WorkloadPowerProfileSetRequestedProfiles(requestedProfilesMask(profileMask(second))),
		[]uint32{first, second}))

	// The deprecated CLEAR removes only what it names; -cr uses this one.
	results = append(results, checkRequestedProfiles(name+"/clear_requested", device,
		device.WorkloadPowerProfileClearRequestedProfiles(requestedProfilesMask(profileMask(first))),
		[]uint32{second}))

	// A profile the board never advertised must be refused rather than
	// silently requested. 254 is the last bit in the mask and is not a
	// profile any config declares.
	if ret := device.WorkloadPowerProfileSetRequestedProfiles(
		requestedProfilesMask(profileMask(254))); ret != nvml.ERROR_INVALID_ARGUMENT {
		results = append(results, testResult{name + "/reject_unsupported", false,
			fmt.Sprintf("requesting an unadvertised profile returned %v, want INVALID_ARGUMENT",
				nvml.ErrorString(ret))})
	} else {
		results = append(results, checkRequestedProfiles(name+"/reject_unsupported", device,
			nvml.SUCCESS, []uint32{second}))
	}

	// UpdateProfiles_v1 is the entry point upstream directs new callers to.
	// Drive it by symbol to check its C layout independently of go-nvml — see
	// workload_profiles_abi.go.
	results = append(results, testUpdateProfilesV1ABI(index, device, supported)...)

	return results
}

// checkRequestedProfiles folds a setter's return and the read-back into one
// result, since a request is only applied if both agree.
func checkRequestedProfiles(name string, device nvml.Device, setRet nvml.Return, want []uint32) testResult {
	if setRet != nvml.SUCCESS {
		return testResult{name, false, fmt.Sprintf("update failed: %v", nvml.ErrorString(setRet))}
	}
	current, ret := device.WorkloadPowerProfileGetCurrentProfiles()
	if ret != nvml.SUCCESS {
		return testResult{name, false,
			fmt.Sprintf("GetCurrentProfiles failed: %v", nvml.ErrorString(ret))}
	}
	got := maskProfileIDs(current.RequestedProfilesMask)
	if !slices.Equal(got, want) {
		return testResult{name, false, fmt.Sprintf("requested %v after update, want %v", got, want)}
	}
	return testResult{name, true, ""}
}

// requestedProfilesMask builds the struct the two deprecated setters take,
// stamped the way a caller built against the real header stamps it.
func requestedProfilesMask(mask nvml.Mask255) *nvml.WorkloadPowerProfileRequestedProfiles {
	return &nvml.WorkloadPowerProfileRequestedProfiles{
		Version:               nvml.STRUCT_VERSION(nvml.WorkloadPowerProfileRequestedProfiles_v1{}, 1),
		RequestedProfilesMask: mask,
	}
}

// profileMask is a mask naming a single profile.
func profileMask(id uint32) nvml.Mask255 {
	var mask nvml.Mask255
	mask.Mask[id/32] |= 1 << (id % 32)
	return mask
}

// maskOf is a mask naming every given profile.
func maskOf(ids []uint32) nvml.Mask255 {
	var mask nvml.Mask255
	for _, id := range ids {
		mask.Mask[id/32] |= 1 << (id % 32)
	}
	return mask
}

// supportedProfileIDs expands the advertised mask into ids, ascending.
func supportedProfileIDs(info nvml.WorkloadPowerProfileProfilesInfo) []uint32 {
	return maskProfileIDs(info.PerfProfilesMask)
}

// maskProfileIDs expands a mask into the profile ids it names, ascending.
func maskProfileIDs(mask nvml.Mask255) []uint32 {
	var ids []uint32
	for id := range uint32(len(mask.Mask) * 32) {
		if mask.Mask[id/32]&(1<<(id%32)) != 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// checkProfileMasksAgree pins the one invariant that spans both structs: they
// report the same supported set, so nvidia-smi cannot name a profile from one
// call that the other does not know.
func checkProfileMasksAgree(
	name string, info nvml.WorkloadPowerProfileProfilesInfo, current nvml.WorkloadPowerProfileCurrentProfiles,
) testResult {
	if info.PerfProfilesMask != current.PerfProfilesMask {
		return testResult{name, false, fmt.Sprintf(
			"GetProfilesInfo supported mask %v disagrees with GetCurrentProfiles' %v",
			info.PerfProfilesMask.Mask, current.PerfProfilesMask.Mask)}
	}
	return testResult{name, true, ""}
}

// checkProfileEntries walks the whole 255-entry array against the mask. Every
// named profile must carry its own id at that index — nvidia-smi reads
// perfProfile[id] — and every unnamed one must be zero, which is what catches
// the bridge leaving a tail of the caller's uninitialised buffer untouched.
func checkProfileEntries(name string, info nvml.WorkloadPowerProfileProfilesInfo) testResult {
	for id := range uint32(len(info.PerfProfile)) {
		supported := info.PerfProfilesMask.Mask[id/32]&(1<<(id%32)) != 0
		entry := info.PerfProfile[id]
		switch {
		case supported && entry.ProfileId != id:
			return testResult{name, false, fmt.Sprintf(
				"profile %d is in the mask but perfProfile[%d].profileId = %d", id, id, entry.ProfileId)}
		case supported && entry.Version == 0:
			return testResult{name, false, fmt.Sprintf(
				"profile %d is in the mask but perfProfile[%d] carries no version tag", id, id)}
		case !supported && (entry.Version != 0 || entry.ProfileId != 0 || entry.Priority != 0):
			return testResult{name, false, fmt.Sprintf(
				"profile %d is not in the mask but perfProfile[%d] = %+v", id, id, entry)}
		}
	}
	return testResult{name, true, ""}
}

// checkEnforcedWithinRequested pins enforced as a subset of requested, the
// relationship NVML defines between the two masks: arbitration drops conflicting
// profiles, so it can never engage one nobody asked for.
func checkEnforcedWithinRequested(name string, current nvml.WorkloadPowerProfileCurrentProfiles) testResult {
	for i := range current.EnforcedProfilesMask.Mask {
		enforced := current.EnforcedProfilesMask.Mask[i]
		if enforced&^current.RequestedProfilesMask.Mask[i] != 0 {
			return testResult{name, false, fmt.Sprintf(
				"enforced mask word %d = %#x engages profiles outside the requested %#x",
				i, enforced, current.RequestedProfilesMask.Mask[i])}
		}
	}
	return testResult{name, true, ""}
}

// --- Power limit setter tests ---

// testPowerLimitSetters drives the two cap setters through the built library.
// The read-after-write is the whole point: the getters were implemented long
// before the setters, so the mock could report a cap it had no way to change,
// and a capping controller could not tell the difference between "applied" and
// "ignored". Running it here rather than in the engine unit tests is what
// covers the C side — the limit crosses the boundary as a bare C.uint in one
// entry point and inside a padded struct in the other.
func testPowerLimitSetters(deviceCount int) []testResult {
	var results []testResult

	for index := range min(2, deviceCount) {
		name := fmt.Sprintf("powerlimit/gpu%d", index)
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false,
				fmt.Sprintf("GetHandleByIndex(%d) failed: %v", index, nvml.ErrorString(ret))})
			continue
		}

		minLimit, maxLimit, ret := device.GetPowerManagementLimitConstraints()
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name + "/constraints", false,
				fmt.Sprintf("GetPowerManagementLimitConstraints failed: %v", nvml.ErrorString(ret))})
			continue
		}
		original, ret := device.GetPowerManagementLimit()
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name + "/initial_limit", false,
				fmt.Sprintf("GetPowerManagementLimit failed: %v", nvml.ErrorString(ret))})
			continue
		}
		want := minLimit + (maxLimit-minLimit)/2

		results = append(results, checkPowerLimitApplied(name+"/set", device,
			device.SetPowerManagementLimit(want), want))

		// The enforced limit is the row nvidia-smi renders, so it has to
		// follow the cap and not just the configured profile value.
		enforced, ret := device.GetEnforcedPowerLimit()
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/enforced", false,
				fmt.Sprintf("GetEnforcedPowerLimit failed: %v", nvml.ErrorString(ret))})
		case enforced != want:
			results = append(results, testResult{name + "/enforced", false,
				fmt.Sprintf("enforced limit %d mW, want %d mW", enforced, want)})
		default:
			results = append(results, testResult{name + "/enforced", true, ""})
		}

		// Out of range must be refused without disturbing the applied cap.
		if ret := device.SetPowerManagementLimit(maxLimit + 1); ret != nvml.ERROR_INVALID_ARGUMENT {
			results = append(results, testResult{name + "/above_max", false,
				fmt.Sprintf("set %d mW returned %v, want INVALID_ARGUMENT", maxLimit+1, nvml.ErrorString(ret))})
		} else {
			results = append(results, checkPowerLimitApplied(name+"/above_max", device, nvml.SUCCESS, want))
		}

		// v2 carries the value behind a one-byte scope field, so a padding
		// mismatch between nvml_types.h and the caller's header shows up as
		// the wrong cap (or none) landing here.
		v2Want := want + 1000
		gpuScope := nvml.PowerValue_v2{
			Version:      nvml.STRUCT_VERSION(nvml.PowerValue_v2{}, 2),
			PowerScope:   nvml.POWER_SCOPE_GPU,
			PowerValueMw: v2Want,
		}
		results = append(results, checkPowerLimitApplied(name+"/set_v2", device,
			device.SetPowerManagementLimit_v2(&gpuScope), v2Want))

		moduleScope := nvml.PowerValue_v2{
			Version:      nvml.STRUCT_VERSION(nvml.PowerValue_v2{}, 2),
			PowerScope:   nvml.POWER_SCOPE_MODULE,
			PowerValueMw: minLimit,
		}
		if ret := device.SetPowerManagementLimit_v2(&moduleScope); ret != nvml.ERROR_NOT_SUPPORTED {
			results = append(results, testResult{name + "/module_scope", false,
				fmt.Sprintf("module scope returned %v, want NOT_SUPPORTED", nvml.ErrorString(ret))})
		} else {
			results = append(results, checkPowerLimitApplied(name+"/module_scope", device, nvml.SUCCESS, v2Want))
		}

		if ret := device.SetPowerManagementLimit(original); ret != nvml.SUCCESS {
			results = append(results, testResult{name + "/restore", false,
				fmt.Sprintf("restoring %d mW failed: %v", original, nvml.ErrorString(ret))})
		} else {
			results = append(results, testResult{name + "/restore", true, ""})
		}
	}

	return results
}

// checkPowerLimitApplied folds the setter's return and the read-back into one
// result, since a cap is only applied if both agree.
func checkPowerLimitApplied(name string, device nvml.Device, setRet nvml.Return, want uint32) testResult {
	if setRet != nvml.SUCCESS {
		return testResult{name, false, fmt.Sprintf("set failed: %v", nvml.ErrorString(setRet))}
	}
	got, ret := device.GetPowerManagementLimit()
	if ret != nvml.SUCCESS {
		return testResult{name, false, fmt.Sprintf("GetPowerManagementLimit failed: %v", nvml.ErrorString(ret))}
	}
	if got != want {
		return testResult{name, false, fmt.Sprintf("limit %d mW after set, want %d mW", got, want)}
	}
	return testResult{name, true, ""}
}

// --- MIG tests ---

// testMIG drives the MIG lifecycle through the built library. Everything here
// crosses the C ABI in both directions — GPU and compute instance handles are
// opaque pointers the caller holds onto, and the profile-info and attribute
// structs are caller-allocated — so a wrong offset, a dropped handle or a
// handle that outlives its instance only shows up at this level.
//
// Device 2 boots partitioned from the fixture; device 0 starts with MIG off and
// is partitioned at runtime, which is what nvidia-mig-parted does. Device 1 is
// partitioned at runtime as well, to read back what the library recorded.
//
// The instance-list leg leaves go-nvml behind: go-nvml presets the count
// argument that the C ABI documents as output-only, so only a direct C call
// sees those queries the way nvidia-smi does.
func testMIG(deviceCount int) []testResult {
	var results []testResult

	if deviceCount == 0 {
		return results
	}
	results = append(results, testMIGDeclaredPartitions()...)
	results = append(results, testMIGRuntimeLifecycle()...)
	results = append(results, testMIGInstanceListsFromC()...)
	if deviceCount > 1 {
		results = append(results, testMIGPersistence()...)
	}
	if deviceCount > 4 {
		results = append(results, testMIGProfileIDs(4)...)
	}
	return results
}

// testMIGDeclaredPartitions checks the layout device 2 declares. The uniformity
// assertion is the point: the device plugin refuses a node under
// migStrategy=single unless every MIG device on it reports identical
// attributes, so a per-device attribute leak would strand the whole node.
func testMIGDeclaredPartitions() []testResult {
	const (
		index     = 2
		want      = 7
		wantName  = "NVIDIA A100-SXM4-40GB MIG 1g.5gb"
		wantSlice = 1
	)
	name := fmt.Sprintf("mig/declared/gpu%d", index)

	device, ret := nvml.DeviceGetHandleByIndex(index)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("GetHandleByIndex: %v", nvml.ErrorString(ret))}}
	}

	current, _, ret := device.GetMigMode()
	if ret != nvml.SUCCESS || current != nvml.DEVICE_MIG_ENABLE {
		return []testResult{{name, false, fmt.Sprintf(
			"GetMigMode -> %d, %v; want DEVICE_MIG_ENABLE, SUCCESS (per-device mig override dropped?)",
			current, nvml.ErrorString(ret))}}
	}

	migDevices, err := collectMigDevices(device)
	if err != nil {
		return []testResult{{name, false, err.Error()}}
	}
	if len(migDevices) != want {
		return []testResult{{name, false, fmt.Sprintf("enumerated %d MIG devices; want %d", len(migDevices), want)}}
	}

	var results []testResult
	uuids := make(map[string]struct{}, len(migDevices))
	for i, migDevice := range migDevices {
		if err := checkMigDeviceIdentity(migDevice, device, wantName, wantSlice, uuids); err != nil {
			results = append(results, testResult{fmt.Sprintf("%s/mig%d", name, i), false, err.Error()})
			continue
		}
		results = append(results, testResult{fmt.Sprintf("%s/mig%d", name, i), true, ""})
	}
	if len(uuids) != want {
		results = append(results, testResult{name + "/unique-uuids", false,
			fmt.Sprintf("%d distinct UUIDs across %d MIG devices", len(uuids), want)})
	} else {
		results = append(results, testResult{name + "/unique-uuids", true, ""})
	}
	return results
}

// checkMigDeviceIdentity asserts the queries a consumer makes about a MIG
// device: that it says it is one, that it resolves back to its parent, and that
// its name and attributes describe the partition rather than the whole board.
func checkMigDeviceIdentity(
	migDevice, parent nvml.Device, wantName string, wantSlice uint32, uuids map[string]struct{},
) error {
	isMig, ret := migDevice.IsMigDeviceHandle()
	if ret != nvml.SUCCESS || !isMig {
		return fmt.Errorf("IsMigDeviceHandle -> %t, %v; want true, SUCCESS", isMig, nvml.ErrorString(ret))
	}

	name, ret := migDevice.GetName()
	if ret != nvml.SUCCESS || name != wantName {
		return fmt.Errorf("GetName -> %q, %v; want %q, SUCCESS", name, nvml.ErrorString(ret), wantName)
	}

	attrs, ret := migDevice.GetAttributes()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("GetAttributes: %v", nvml.ErrorString(ret))
	}
	if attrs.GpuInstanceSliceCount != wantSlice || attrs.ComputeInstanceSliceCount != wantSlice {
		return fmt.Errorf("GetAttributes -> gi=%d ci=%d slices; want %d and %d",
			attrs.GpuInstanceSliceCount, attrs.ComputeInstanceSliceCount, wantSlice, wantSlice)
	}
	if attrs.MemorySizeMB == 0 || attrs.MultiprocessorCount == 0 {
		return fmt.Errorf("GetAttributes -> %d MB, %d SMs; want both non-zero",
			attrs.MemorySizeMB, attrs.MultiprocessorCount)
	}

	uuid, ret := migDevice.GetUUID()
	if ret != nvml.SUCCESS || !strings.HasPrefix(uuid, "MIG-") {
		return fmt.Errorf("GetUUID -> %q, %v; want a MIG- prefixed UUID", uuid, nvml.ErrorString(ret))
	}
	uuids[uuid] = struct{}{}

	resolved, ret := migDevice.GetDeviceHandleFromMigDeviceHandle()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("GetDeviceHandleFromMigDeviceHandle: %v", nvml.ErrorString(ret))
	}
	parentUUID, _ := parent.GetUUID()
	resolvedUUID, _ := resolved.GetUUID()
	if resolvedUUID != parentUUID {
		return fmt.Errorf("parent resolves to %q; want %q", resolvedUUID, parentUUID)
	}
	return nil
}

// testMIGRuntimeLifecycle partitions device 0 at runtime and tears it back
// down, asserting that MIG devices appear and disappear with their instances
// and that handles to destroyed instances stop working.
func testMIGRuntimeLifecycle() []testResult {
	const index = 0
	name := "mig/lifecycle/gpu0"

	device, ret := nvml.DeviceGetHandleByIndex(index)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("GetHandleByIndex: %v", nvml.ErrorString(ret))}}
	}

	// Profiles are discoverable with MIG off; creation still requires enabled MIG.
	giInfo, ret := device.GetGpuInstanceProfileInfo(nvml.GPU_INSTANCE_PROFILE_1_SLICE)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf(
			"GetGpuInstanceProfileInfo with MIG off -> %v; want SUCCESS", nvml.ErrorString(ret))}}
	}
	if _, ret := device.CreateGpuInstance(&giInfo); ret != nvml.ERROR_NOT_SUPPORTED {
		return []testResult{{name, false, fmt.Sprintf(
			"CreateGpuInstance with MIG off -> %v; want ERROR_NOT_SUPPORTED", nvml.ErrorString(ret))}}
	}

	if ret, _ := device.SetMigMode(nvml.DEVICE_MIG_ENABLE); ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("SetMigMode(enable): %v", nvml.ErrorString(ret))}}
	}
	// Leave the device as the fixture had it, so test order cannot matter.
	defer device.SetMigMode(nvml.DEVICE_MIG_DISABLE) //nolint:errcheck // best-effort cleanup

	giInfo, ret = device.GetGpuInstanceProfileInfo(nvml.GPU_INSTANCE_PROFILE_1_SLICE)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("GetGpuInstanceProfileInfo: %v", nvml.ErrorString(ret))}}
	}
	if giInfo.SliceCount != 1 || giInfo.MemorySizeMB == 0 {
		return []testResult{{name, false, fmt.Sprintf(
			"GetGpuInstanceProfileInfo -> %d slices, %d MB; want 1 slice and non-zero memory",
			giInfo.SliceCount, giInfo.MemorySizeMB)}}
	}

	placements, ret := device.GetGpuInstancePossiblePlacements(&giInfo)
	if ret != nvml.SUCCESS || len(placements) == 0 {
		return []testResult{{name, false, fmt.Sprintf("GetGpuInstancePossiblePlacements -> %d placements, %v; want some",
			len(placements), nvml.ErrorString(ret))}}
	}

	gi, ret := device.CreateGpuInstance(&giInfo)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("CreateGpuInstance: %v", nvml.ErrorString(ret))}}
	}

	var results []testResult
	results = append(results, checkGpuInstanceInfo(name, gi, device, &giInfo))

	ciInfo, ret := gi.GetComputeInstanceProfileInfo(
		nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE, nvml.COMPUTE_INSTANCE_ENGINE_PROFILE_SHARED)
	if ret != nvml.SUCCESS {
		return append(results, testResult{name, false,
			fmt.Sprintf("GetComputeInstanceProfileInfo: %v", nvml.ErrorString(ret))})
	}
	ci, ret := gi.CreateComputeInstance(&ciInfo)
	if ret != nvml.SUCCESS {
		return append(results, testResult{name, false, fmt.Sprintf("CreateComputeInstance: %v", nvml.ErrorString(ret))})
	}

	migDevices, err := collectMigDevices(device)
	if err != nil {
		return append(results, testResult{name, false, err.Error()})
	}
	if len(migDevices) != 1 {
		return append(results, testResult{name, false,
			fmt.Sprintf("after one GI+CI: %d MIG devices; want 1", len(migDevices))})
	}
	results = append(results, testResult{name + "/create", true, ""})

	migDevice := migDevices[0]
	if giID, ret := migDevice.GetGpuInstanceId(); ret != nvml.SUCCESS || giID < 0 {
		results = append(results, testResult{name + "/instance-ids", false,
			fmt.Sprintf("GetGpuInstanceId -> %d, %v", giID, nvml.ErrorString(ret))})
	} else if ciID, ret := migDevice.GetComputeInstanceId(); ret != nvml.SUCCESS || ciID < 0 {
		results = append(results, testResult{name + "/instance-ids", false,
			fmt.Sprintf("GetComputeInstanceId -> %d, %v", ciID, nvml.ErrorString(ret))})
	} else {
		results = append(results, testResult{name + "/instance-ids", true, ""})
	}

	// Tearing the compute instance down must retire the MIG device with it: a
	// consumer holding the old handle has to start failing, not keep reading a
	// partition the driver no longer has.
	if ret := ci.Destroy(); ret != nvml.SUCCESS {
		return append(results, testResult{name, false, fmt.Sprintf("ComputeInstance.Destroy: %v", nvml.ErrorString(ret))})
	}
	if remaining, err := collectMigDevices(device); err != nil || len(remaining) != 0 {
		results = append(results, testResult{name + "/destroy-ci", false,
			fmt.Sprintf("after CI destroy: %d MIG devices, err=%v; want 0", len(remaining), err)})
	} else {
		results = append(results, testResult{name + "/destroy-ci", true, ""})
	}

	if ret := gi.Destroy(); ret != nvml.SUCCESS {
		return append(results, testResult{name, false, fmt.Sprintf("GpuInstance.Destroy: %v", nvml.ErrorString(ret))})
	}
	if _, ret := gi.GetInfo(); ret == nvml.SUCCESS {
		results = append(results, testResult{name + "/stale-handle", false,
			"GetInfo on a destroyed GPU instance succeeded; want a failure"})
	} else {
		results = append(results, testResult{name + "/stale-handle", true, ""})
	}

	instances, ret := device.GetGpuInstances(&giInfo)
	if ret != nvml.SUCCESS || len(instances) != 0 {
		results = append(results, testResult{name + "/destroy-gi", false,
			fmt.Sprintf("after GI destroy: %d instances, %v; want 0", len(instances), nvml.ErrorString(ret))})
	} else {
		results = append(results, testResult{name + "/destroy-gi", true, ""})
	}
	return results
}

// checkGpuInstanceInfo asserts nvmlGpuInstanceGetInfo fills the caller's struct,
// including the parent device handle it embeds — the field most likely to come
// back as a pointer the caller cannot safely use.
func checkGpuInstanceInfo(
	name string, gi nvml.GpuInstance, parent nvml.Device, giInfo *nvml.GpuInstanceProfileInfo,
) testResult {
	label := name + "/instance-info"

	info, ret := gi.GetInfo()
	if ret != nvml.SUCCESS {
		return testResult{label, false, fmt.Sprintf("GetInfo: %v", nvml.ErrorString(ret))}
	}
	if info.ProfileId != giInfo.Id {
		return testResult{label, false, fmt.Sprintf("GetInfo -> profile %d; want %d", info.ProfileId, giInfo.Id)}
	}
	if info.Placement.Size == 0 {
		return testResult{label, false, "GetInfo -> zero-size placement; want the profile's span"}
	}

	// The embedded device handle has to be usable, not just non-nil: before
	// the engine repointed it, this was go-nvml's bare mock device, whose
	// unset methods panic — a segfault inside libnvidia-ml.so.
	parentUUID, _ := parent.GetUUID()
	embeddedUUID, ret := info.Device.GetUUID()
	if ret != nvml.SUCCESS || embeddedUUID != parentUUID {
		return testResult{label, false, fmt.Sprintf("GetInfo -> device %q, %v; want %q",
			embeddedUUID, nvml.ErrorString(ret), parentUUID)}
	}
	return testResult{label, true, ""}
}

// collectMigDevices walks a device's MIG indices the way go-nvlib does: up to
// the board's ceiling, treating ERROR_NOT_FOUND as "nothing at this index"
// rather than as a failure.
func collectMigDevices(device nvml.Device) ([]nvml.Device, error) {
	maxCount, ret := device.GetMaxMigDeviceCount()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("GetMaxMigDeviceCount: %v", nvml.ErrorString(ret))
	}

	var migDevices []nvml.Device
	for i := range maxCount {
		migDevice, ret := device.GetMigDeviceHandleByIndex(i)
		switch ret {
		case nvml.SUCCESS:
			migDevices = append(migDevices, migDevice)
		case nvml.ERROR_NOT_FOUND:
			continue
		default:
			return nil, fmt.Errorf("GetMigDeviceHandleByIndex(%d): %v", i, nvml.ErrorString(ret))
		}
	}
	return migDevices, nil
}

// --- Confidential Compute memory tests ---

// testCoCoMemory drives the two CC memory getters through the built
// library. Both write caller-allocated C structs, so a field written at the
// wrong offset or width only shows up here.
//
// The fixture leaves CC mode off, so every device must answer with zeros —
// what nvidia-smi renders as 0 MiB, and what the reference GB300 tray reports.
// The one direction that still declines is a driver older than 525, which
// version_test.go covers. cocoOnTests covers the split with CC on.
func testCoCoMemory(deviceCount int) []testResult {
	var results []testResult

	for index := range min(2, deviceCount) {
		name := fmt.Sprintf("coco/gpu%d", index)
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("GetHandleByIndex(%d) failed: %v", index, nvml.ErrorString(ret))})
			continue
		}

		info, ret := device.GetConfComputeMemSizeInfo()
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/memsize", false,
				fmt.Sprintf("GetConfComputeMemSizeInfo failed: %v", nvml.ErrorString(ret))})
		case info.ProtectedMemSizeKib != 0 || info.UnprotectedMemSizeKib != 0:
			results = append(results, testResult{name + "/memsize", false,
				fmt.Sprintf("protected=%d KiB unprotected=%d KiB, want 0/0 with CC mode off",
					info.ProtectedMemSizeKib, info.UnprotectedMemSizeKib)})
		default:
			results = append(results, testResult{name + "/memsize", true, ""})
		}

		mem, ret := device.GetConfComputeProtectedMemoryUsage()
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/protected_usage", false,
				fmt.Sprintf("GetConfComputeProtectedMemoryUsage failed: %v", nvml.ErrorString(ret))})
		case mem.Total != 0 || mem.Used != 0 || mem.Free != 0:
			results = append(results, testResult{name + "/protected_usage", false,
				fmt.Sprintf("total=%d used=%d free=%d, want all zero with CC mode off",
					mem.Total, mem.Used, mem.Free)})
		default:
			results = append(results, testResult{name + "/protected_usage", true, ""})
		}
	}

	return results
}

// --- Throttle counter tests ---

// Field ids the simulated driver answers for the "Clocks Event Reasons
// Counters" and for power smoothing. They are stated literally rather than
// named after go-nvml constants: go-nvml (v0.13.4 on) follows the CUDA 13 header,
// which numbers the three slowdown causes 269-271 and power smoothing 251-268,
// while the driver the mock simulates (and the nvidia-smi it bundles) has the
// causes at 251-253 and power smoothing at 256-273. engine/throttle_counters.go
// and engine/power_smoothing.go use the same driver numbering. The perf-policy
// ids are the same in both and keep their go-nvml names.
const (
	fiThrottleSWPowerCap      = nvml.FI_DEV_PERF_POLICY_POWER
	fiThrottleSyncBoost       = nvml.FI_DEV_PERF_POLICY_SYNC_BOOST
	fiThrottleSWThermSlowdown = 251
	fiThrottleHWThermSlowdown = 252
	fiThrottleHWPowerBrake    = 253

	fiPwrSmoothingEnabled                = 256
	fiPwrSmoothingMaxNumPresetProfiles   = 264
	fiPwrSmoothingProfilePercentTMPFloor = 265
	fiPwrSmoothingProfileRampDownHystVal = 268
	fiPwrSmoothingActivePresetProfile    = 269

	valueTypeUnsignedLongLong = 3
)

// testThrottleCounters drives nvmlDeviceGetFieldValues and the deprecated
// nvmlDeviceGetViolationStatus through the built library. This is the only
// place the field-value marshalling runs for real: the bridge writes the
// nvmlValue_t union from C, so a counter that resolves correctly in the engine
// can still reach a consumer as the wrong union member or the wrong width.
//
// The fixture leaves device 0 unthrottled (which must read 0, not
// NOT_SUPPORTED — that is what nvidia-smi renders as N/A) and gives device 1
// five distinct per-cause values, so an id that aliased onto another cause
// fails here.
func testThrottleCounters(deviceCount int) []testResult {
	var results []testResult

	if deviceCount == 0 {
		return results
	}

	causes := []struct {
		label   string
		fieldID uint32
		// wantUS is device 1's configured value in microseconds; device 0 is
		// expected to report zero for every cause.
		wantUS uint64
	}{
		{"sw_power_cap", fiThrottleSWPowerCap, 11111},
		{"sync_boost", fiThrottleSyncBoost, 22222},
		{"sw_therm_slowdown", fiThrottleSWThermSlowdown, 33333},
		{"hw_therm_slowdown", fiThrottleHWThermSlowdown, 44444},
		{"hw_power_brake", fiThrottleHWPowerBrake, 55555},
	}

	for index := range min(2, deviceCount) {
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{
				fmt.Sprintf("throttle/gpu%d", index), false,
				fmt.Sprintf("GetHandleByIndex(%d) failed: %v", index, nvml.ErrorString(ret)),
			})
			continue
		}

		// One batch, the way nvidia-smi asks: a per-entry failure would
		// otherwise be hidden by the call as a whole succeeding.
		values := make([]nvml.FieldValue, len(causes))
		for i, cause := range causes {
			values[i].FieldId = cause.fieldID
		}
		if ret := device.GetFieldValues(values); ret != nvml.SUCCESS {
			results = append(results, testResult{
				fmt.Sprintf("throttle/gpu%d", index), false,
				fmt.Sprintf("GetFieldValues failed: %v", nvml.ErrorString(ret)),
			})
			continue
		}

		for i, cause := range causes {
			name := fmt.Sprintf("throttle/gpu%d/%s", index, cause.label)
			wantNs := uint64(0)
			if index == 1 {
				wantNs = cause.wantUS * 1000
			}
			fv := values[i]
			switch {
			case nvml.Return(fv.NvmlReturn) != nvml.SUCCESS:
				results = append(results, testResult{name, false, fmt.Sprintf(
					"field %d declined with %v; a consumer renders that as N/A",
					cause.fieldID, nvml.ErrorString(nvml.Return(fv.NvmlReturn)))})
			case fv.ValueType != valueTypeUnsignedLongLong:
				results = append(results, testResult{name, false, fmt.Sprintf(
					"valueType = %d, want UNSIGNED_LONG_LONG (%d)", fv.ValueType, valueTypeUnsignedLongLong)})
			case fieldValueULL(fv) != wantNs:
				results = append(results, testResult{name, false, fmt.Sprintf(
					"%d ns, want %d ns", fieldValueULL(fv), wantNs)})
			default:
				results = append(results, testResult{name, true, fmt.Sprintf("%d ns", wantNs)})
			}
		}

		// The deprecated getter must agree with the field values for the three
		// causes NVML maps onto a performance policy.
		for _, tc := range []struct {
			policy nvml.PerfPolicyType
			label  string
			wantUS uint64
		}{
			{nvml.PERF_POLICY_POWER, "power", 11111},
			{nvml.PERF_POLICY_THERMAL, "thermal", 33333},
			{nvml.PERF_POLICY_SYNC_BOOST, "sync_boost", 22222},
		} {
			name := fmt.Sprintf("throttle/gpu%d/violation_%s", index, tc.label)
			wantNs := uint64(0)
			if index == 1 {
				wantNs = tc.wantUS * 1000
			}
			vt, ret := device.GetViolationStatus(tc.policy)
			switch {
			case ret != nvml.SUCCESS:
				results = append(results, testResult{name, false,
					fmt.Sprintf("GetViolationStatus failed: %v", nvml.ErrorString(ret))})
			case vt.ViolationTime != wantNs:
				results = append(results, testResult{name, false,
					fmt.Sprintf("violationTime = %d ns, want %d ns", vt.ViolationTime, wantNs)})
			case vt.ReferenceTime == 0:
				results = append(results, testResult{name, false, "referenceTime is unset"})
			default:
				results = append(results, testResult{name, true, ""})
			}
		}
	}

	return results
}

// fieldValueULL reads the ullVal member of the nvmlValue_t union the bridge
// wrote. CGo hands the union over as opaque bytes, so the host byte order the
// library was built with is the one to decode with.
func fieldValueULL(fv nvml.FieldValue) uint64 {
	return binary.NativeEndian.Uint64(fv.Value[:])
}

// --- Fabric health tests ---

// fabricHealthField reads one condition out of a health mask the way a
// consumer does, via NVML_GPU_FABRIC_HEALTH_STATUS_GET.
func fabricHealthField(mask uint32, shift, width int) uint32 {
	return (mask >> uint32(shift)) & uint32(width)
}

// testFabricHealth drives nvmlDeviceGetGpuFabricInfo (v1) and
// nvmlDeviceGetGpuFabricInfoV (v2 and v3) through the built library, which is
// the only place the version dispatch runs against real caller-allocated
// buffers: go-nvml's V2() hands the bridge a 36-byte GpuFabricInfo_v2 cast to
// the 40-byte *GpuFabricInfoV, so a v2 caller must come back with its own
// version tag and no health summary, while a v3 caller gets both.
//
// The fixture's device_defaults declare a fabric with no health block (so it
// must report Healthy, not the N/A that #677 fixed) and device 1 overrides one
// condition (so a mask that ignored config, or applied a fault wholesale,
// fails here).
func testFabricHealth(deviceCount int) []testResult {
	var results []testResult

	if deviceCount == 0 {
		return results
	}

	healthyMask := uint32(nvml.GPU_FABRIC_HEALTH_MASK_DEGRADED_BW_FALSE<<nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_DEGRADED_BW |
		nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_RECOVERY_FALSE<<nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ROUTE_RECOVERY |
		nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_UNHEALTHY_FALSE<<nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ROUTE_UNHEALTHY |
		nvml.GPU_FABRIC_HEALTH_MASK_ACCESS_TIMEOUT_RECOVERY_FALSE<<nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ACCESS_TIMEOUT_RECOVERY |
		nvml.GPU_FABRIC_HEALTH_MASK_INCORRECT_CONFIGURATION_NONE<<nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_INCORRECT_CONFIGURATION)

	cases := []struct {
		index       int
		label       string
		wantMask    uint32
		wantSummary uint8
	}{
		{0, "healthy", healthyMask, nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY},
		{
			1, "route_unhealthy",
			// Only the route-unhealthy slot differs from the healthy mask.
			healthyMask ^ uint32((nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_UNHEALTHY_FALSE^nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_UNHEALTHY_TRUE)<<
				nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ROUTE_UNHEALTHY),
			nvml.GPU_FABRIC_HEALTH_SUMMARY_UNHEALTHY,
		},
	}

	for _, tc := range cases {
		if tc.index >= deviceCount {
			continue
		}
		name := "fabric/" + tc.label
		device, ret := nvml.DeviceGetHandleByIndex(tc.index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("GetHandleByIndex(%d) failed: %v", tc.index, nvml.ErrorString(ret))})
			continue
		}

		// v1 carries no health fields at all; it must keep working now that
		// the engine reports a non-zero summary.
		v1, ret := device.GetGpuFabricInfo()
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/v1", false, fmt.Sprintf("GetGpuFabricInfo failed: %v", nvml.ErrorString(ret))})
		case v1.CliqueId != 3:
			results = append(results, testResult{name + "/v1", false, fmt.Sprintf("cliqueId = %d, want 3", v1.CliqueId)})
		default:
			results = append(results, testResult{name + "/v1", true, ""})
		}

		v2, ret := device.GetGpuFabricInfoV().V2()
		wantV2Version := nvml.STRUCT_VERSION(nvml.GpuFabricInfo_v2{}, 2)
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/v2", false, fmt.Sprintf("V2 failed: %v", nvml.ErrorString(ret))})
		case v2.Version != wantV2Version:
			results = append(results, testResult{name + "/v2", false, fmt.Sprintf("version = 0x%x, want the v2 tag 0x%x", v2.Version, wantV2Version)})
		case v2.HealthMask != tc.wantMask:
			results = append(results, testResult{name + "/v2", false, fmt.Sprintf("healthMask = 0x%x, want 0x%x", v2.HealthMask, tc.wantMask)})
		default:
			results = append(results, testResult{name + "/v2", true, fmt.Sprintf("healthMask=0x%x", v2.HealthMask)})
		}

		v3, ret := device.GetGpuFabricInfoV().V3()
		switch {
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name + "/v3", false, fmt.Sprintf("V3 failed: %v", nvml.ErrorString(ret))})
		case v3.HealthMask != tc.wantMask:
			results = append(results, testResult{name + "/v3", false, fmt.Sprintf("healthMask = 0x%x, want 0x%x", v3.HealthMask, tc.wantMask)})
		case v3.HealthSummary != tc.wantSummary:
			results = append(results, testResult{name + "/v3", false, fmt.Sprintf("healthSummary = %d, want %d", v3.HealthSummary, tc.wantSummary)})
		default:
			results = append(results, testResult{name + "/v3", true, fmt.Sprintf("summary=%d", v3.HealthSummary)})
		}

		// The per-condition rows nvidia-smi renders: the injected fault must
		// be the only one that moved.
		routeUnhealthy := fabricHealthField(v3.HealthMask,
			nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ROUTE_UNHEALTHY, nvml.GPU_FABRIC_HEALTH_MASK_WIDTH_ROUTE_UNHEALTHY)
		routeRecovery := fabricHealthField(v3.HealthMask,
			nvml.GPU_FABRIC_HEALTH_MASK_SHIFT_ROUTE_RECOVERY, nvml.GPU_FABRIC_HEALTH_MASK_WIDTH_ROUTE_RECOVERY)
		wantRouteUnhealthy := uint32(nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_UNHEALTHY_FALSE)
		if tc.label == "route_unhealthy" {
			wantRouteUnhealthy = nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_UNHEALTHY_TRUE
		}
		switch {
		case routeUnhealthy != wantRouteUnhealthy:
			results = append(results, testResult{name + "/conditions", false, fmt.Sprintf("route unhealthy = %d, want %d", routeUnhealthy, wantRouteUnhealthy)})
		case routeRecovery != nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_RECOVERY_FALSE:
			results = append(results, testResult{name + "/conditions", false, fmt.Sprintf("route recovery = %d, want False (%d)", routeRecovery, nvml.GPU_FABRIC_HEALTH_MASK_ROUTE_RECOVERY_FALSE)})
		default:
			results = append(results, testResult{name + "/conditions", true, ""})
		}
	}

	return results
}

// --- Fabric clique tests ---

// testFabricCliques drives nvmlDeviceGetGpuFabricInfo_v4 through the built
// library. The struct carries no version tag, so the bridge writes all 548
// bytes of it into whatever the caller passed: this is where a layout that
// drifted from go-nvml's would show, as cliques read from the wrong offset.
//
// The fixture is an Ampere board, which reports a unicast-pointer clique only,
// so device 0 pins the derived list and device 1, whose fabric block lists
// cliques out of order, pins that the profile's entries arrive sorted. Either
// way a consumer moving off v3 must find the same fabric in both structs.
//
// The call is newer than every 580 driver, so on an older configured driver
// the right answer is that it does not exist; which branch runs is a property
// of the fixture's driver_version. The Makefile runs this suite a second time
// on a 615 copy of the fixture, so both branches run.
func testFabricCliques(deviceCount int) []testResult {
	var results []testResult

	driver, ret := nvml.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return []testResult{{"fabric_v4", false, fmt.Sprintf("SystemGetDriverVersion: %v", nvml.ErrorString(ret))}}
	}
	var major int
	if _, err := fmt.Sscanf(driver, "%d", &major); err != nil {
		return []testResult{{"fabric_v4", false, fmt.Sprintf("driver version %q: %v", driver, err)}}
	}

	cases := []struct {
		index int
		label string
		want  []nvml.GpuFabricClique_v1
	}{
		{0, "derived", []nvml.GpuFabricClique_v1{
			{Type: nvml.GPU_FABRIC_CLIQUE_TYPE_UNICAST_POINTER, Id: 3},
		}},
		{1, "profile", []nvml.GpuFabricClique_v1{
			{Type: nvml.GPU_FABRIC_CLIQUE_TYPE_UNICAST_POINTER, Id: 3},
			{Type: nvml.GPU_FABRIC_CLIQUE_TYPE_MULTICAST_POINTER, Id: 5},
			{Type: nvml.GPU_FABRIC_CLIQUE_TYPE_UNICAST_LOGICAL_ENDPOINT, Id: 2},
			{Type: nvml.GPU_FABRIC_CLIQUE_TYPE_UNICAST_LOGICAL_ENDPOINT, Id: 9},
		}},
	}

	for _, tc := range cases {
		if tc.index >= deviceCount {
			continue
		}
		name := "fabric_v4/" + tc.label
		device, ret := nvml.DeviceGetHandleByIndex(tc.index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("GetHandleByIndex(%d) failed: %v", tc.index, nvml.ErrorString(ret))})
			continue
		}
		v3, ret := device.GetGpuFabricInfoV().V3()
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("V3 failed: %v", nvml.ErrorString(ret))})
			continue
		}

		v4, ret := device.GetGpuFabricInfo_v4()
		if major < 615 {
			results = append(results, testResult{name + "/absent_before_615", ret == nvml.ERROR_FUNCTION_NOT_FOUND,
				fmt.Sprintf("on driver %s -> %v; want FUNCTION_NOT_FOUND, the call arrived with r615", driver, nvml.ErrorString(ret))})
			continue
		}
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("GetGpuFabricInfo_v4 failed: %v", nvml.ErrorString(ret))})
			continue
		}
		count := int(v4.NumCliques)
		var unused [nvml.GPU_FABRIC_CLIQUE_MAX]nvml.GpuFabricClique_v1
		switch {
		case count != len(tc.want) || !slices.Equal(v4.Cliques[:count], tc.want):
			results = append(results, testResult{name + "/cliques", false, fmt.Sprintf("cliques = %v, want %v", v4.Cliques[:min(count, len(v4.Cliques))], tc.want)})
		case !slices.Equal(v4.Cliques[count:], unused[count:]):
			results = append(results, testResult{name + "/cliques", false, "entries past numCliques are not zero"})
		default:
			results = append(results, testResult{name + "/cliques", true, fmt.Sprintf("%v", v4.Cliques[:count])})
		}

		switch {
		case v4.Cliques[0].Id != v3.CliqueId:
			results = append(results, testResult{name + "/matches_v3", false, fmt.Sprintf("first unicast-pointer clique = %d, v3 cliqueId = %d", v4.Cliques[0].Id, v3.CliqueId)})
		case v4.ClusterUuid != v3.ClusterUuid:
			results = append(results, testResult{name + "/matches_v3", false, fmt.Sprintf("clusterUuid = %x, v3 = %x", v4.ClusterUuid, v3.ClusterUuid)})
		case v4.Status != v3.Status || v4.State != v3.State:
			results = append(results, testResult{name + "/matches_v3", false, fmt.Sprintf("status/state = %d/%d, v3 = %d/%d", v4.Status, v4.State, v3.Status, v3.State)})
		case v4.HealthMask != v3.HealthMask || v4.HealthSummary != v3.HealthSummary:
			results = append(results, testResult{name + "/matches_v3", false, fmt.Sprintf("health = 0x%x/%d, v3 = 0x%x/%d", v4.HealthMask, v4.HealthSummary, v3.HealthMask, v3.HealthSummary)})
		default:
			results = append(results, testResult{name + "/matches_v3", true, ""})
		}
	}

	return results
}

// --- Bank remapper tests ---

// testBankRemapper drives nvmlDeviceGetBankRemapperStatus_v1 and the field ids
// that read the same state through the built library. The struct has no
// version tag, so the bridge writes all 20 bytes of it: a histogram written at
// the wrong offset only shows on this side of the C boundary.
//
// Device 7 is the fixture's one Rubin board, with a remap pending and a bank
// group out of spares; every other device is an Ampere board and must decline.
// As for fabric_v4, the call is newer than every 580 driver, so the fixture's
// own driver must report it absent and the Makefile runs this suite again on
// a 615 copy of the fixture.
func testBankRemapper(deviceCount int) []testResult {
	const rubin = 7
	if deviceCount <= rubin {
		return []testResult{skippedResult("bank_remapper", fmt.Sprintf("needs device %d, the fixture's Rubin board", rubin))}
	}
	driver, ret := nvml.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return []testResult{{"bank_remapper", false, fmt.Sprintf("SystemGetDriverVersion: %v", nvml.ErrorString(ret))}}
	}
	var major int
	if _, err := fmt.Sscanf(driver, "%d", &major); err != nil {
		return []testResult{{"bank_remapper", false, fmt.Sprintf("driver version %q: %v", driver, err)}}
	}

	var results []testResult
	for _, index := range []int{0, rubin} {
		name := fmt.Sprintf("bank_remapper/gpu%d", index)
		device, ret := nvml.DeviceGetHandleByIndex(index)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{name, false, fmt.Sprintf("GetHandleByIndex(%d) failed: %v", index, nvml.ErrorString(ret))})
			continue
		}
		status, ret := device.GetBankRemapperStatus_v1()
		switch {
		case major < 615:
			results = append(results, testResult{name + "/absent_before_615", ret == nvml.ERROR_FUNCTION_NOT_FOUND,
				fmt.Sprintf("on driver %s -> %v; want FUNCTION_NOT_FOUND, the call arrived with r615", driver, nvml.ErrorString(ret))})
			continue
		case index != rubin:
			results = append(results, testResult{name + "/before_rubin", ret == nvml.ERROR_NOT_SUPPORTED,
				fmt.Sprintf("-> %v; want NOT_SUPPORTED, the bank remapper is Rubin and later", nvml.ErrorString(ret))})
			continue
		case ret != nvml.SUCCESS:
			results = append(results, testResult{name, false, fmt.Sprintf("GetBankRemapperStatus_v1 failed: %v", nvml.ErrorString(ret))})
			continue
		}
		want := nvml.EccBankRemapperStatus_v1{
			ActiveRemappings:   3,
			InactiveRemappings: 1,
			BPending:           1,
			Histogram:          nvml.EccBankRemapperHistogram_v1{MaxSpareGroupCount: 250, NoSpareGroupCount: 2},
		}
		results = append(results, testResult{name + "/status", status == want, fmt.Sprintf("%+v, want %+v", status, want)})

		fields := []struct {
			id   uint32
			want uint64
		}{
			{nvml.FI_DEV_ACTIVE_BANK_REMAPPINGS, 3},
			{nvml.FI_DEV_INACTIVE_BANK_REMAPPINGS, 1},
			{nvml.FI_DEV_BANK_REMAPPER_HISTOGRAM_MAX, 250},
			{nvml.FI_DEV_BANK_REMAPPER_HISTOGRAM_NONE, 2},
			{nvml.FI_DEV_PENDING_BANK_REMAPPING, 1},
		}
		values := make([]nvml.FieldValue, len(fields))
		for i, f := range fields {
			values[i].FieldId = f.id
		}
		if ret := device.GetFieldValues(values); ret != nvml.SUCCESS {
			results = append(results, testResult{name + "/fields", false, fmt.Sprintf("GetFieldValues failed: %v", nvml.ErrorString(ret))})
			continue
		}
		for i, f := range fields {
			fv := values[i]
			fieldName := fmt.Sprintf("%s/field_%d", name, f.id)
			switch {
			case nvml.Return(fv.NvmlReturn) != nvml.SUCCESS:
				results = append(results, testResult{fieldName, false, fmt.Sprintf("declined with %v", nvml.ErrorString(nvml.Return(fv.NvmlReturn)))})
			case fv.ValueType != valueTypeUnsignedLongLong:
				results = append(results, testResult{fieldName, false, fmt.Sprintf("valueType = %d, want UNSIGNED_LONG_LONG (%d)", fv.ValueType, valueTypeUnsignedLongLong)})
			default:
				results = append(results, testResult{fieldName, fieldValueULL(fv) == f.want, fmt.Sprintf("%d, want %d", fieldValueULL(fv), f.want)})
			}
		}
	}
	return results
}

// --- Event set wait tests ---

// eventWaitSlack absorbs scheduler jitter in the container.
const eventWaitSlack = 2 * time.Second

// testEventSetWait drives nvmlEventSetWait through the built library. Clients
// loop on this call with no sleep of their own, so an immediate return spins
// their health loop — hence the timing assertions.
func testEventSetWait(deviceCount int) []testResult {
	var results []testResult

	if deviceCount == 0 {
		return results
	}

	set, ret := nvml.EventSetCreate()
	if ret != nvml.SUCCESS {
		return append(results, testResult{"event/set_create", false, fmt.Sprintf("EventSetCreate failed: %v", nvml.ErrorString(ret))})
	}
	results = append(results, testResult{"event/set_create", true, ""})
	defer func() {
		if ret := set.Free(); ret != nvml.SUCCESS {
			log.Printf("  WARN  event/set_free: %v", nvml.ErrorString(ret))
		}
	}()

	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return append(results, testResult{"event/get_device", false, fmt.Sprintf("GetHandleByIndex(0) failed: %v", nvml.ErrorString(ret))})
	}
	if ret := device.RegisterEvents(nvml.EventTypeXidCriticalError, set); ret != nvml.SUCCESS {
		results = append(results, testResult{"event/register", false, fmt.Sprintf("RegisterEvents failed: %v", nvml.ErrorString(ret))})
	} else {
		results = append(results, testResult{"event/register", true, "XidCriticalError"})
	}

	// Drain anything the config queued so the checks below measure an idle wait.
	drained := 0
	for ; drained < deviceCount; drained++ {
		if _, ret := set.Wait(0); ret != nvml.SUCCESS {
			break
		}
	}

	start := time.Now()
	_, ret = set.Wait(0)
	elapsed := time.Since(start)
	switch {
	case ret != nvml.ERROR_TIMEOUT:
		results = append(results, testResult{"event/wait_zero_timeout", false, fmt.Sprintf("expected TIMEOUT, got %v (after draining %d)", nvml.ErrorString(ret), drained)})
	case elapsed > eventWaitSlack:
		results = append(results, testResult{"event/wait_zero_timeout", false, fmt.Sprintf("zero timeout blocked for %s", elapsed)})
	default:
		results = append(results, testResult{"event/wait_zero_timeout", true, elapsed.String()})
	}

	// Regression guard: an idle wait must consume the requested timeout.
	const waitFor = 500 * time.Millisecond
	start = time.Now()
	_, ret = set.Wait(uint32(waitFor.Milliseconds()))
	elapsed = time.Since(start)
	switch {
	case ret != nvml.ERROR_TIMEOUT:
		results = append(results, testResult{"event/wait_blocks", false, fmt.Sprintf("expected TIMEOUT, got %v", nvml.ErrorString(ret))})
	case elapsed < waitFor:
		results = append(results, testResult{"event/wait_blocks", false, fmt.Sprintf("returned after %s, want at least %s (clients busy-spin on early returns)", elapsed, waitFor)})
	case elapsed > waitFor+eventWaitSlack:
		results = append(results, testResult{"event/wait_blocks", false, fmt.Sprintf("blocked for %s, want about %s", elapsed, waitFor)})
	default:
		results = append(results, testResult{"event/wait_blocks", true, elapsed.String()})
	}

	results = append(results, testEventSetWaitSymbols()...)

	return results
}

// testEventSetWaitSymbols checks the wait symbols the library claims. go-nvml
// only calls v2, so v1 and the unversioned name need an explicit dlsym.
func testEventSetWaitSymbols() []testResult {
	return testSymbolsExported("event", []string{
		"nvmlEventSetWait", "nvmlEventSetWait_v1", "nvmlEventSetWait_v2", "nvmlEventSetWait_v3",
	})
}

// testLegacyUnversionedSymbols checks the unversioned names a binary built
// against an older header resolves. go-nvml binds only the versioned names, so
// nothing else would notice one of these exports going missing.
func testLegacyUnversionedSymbols() []testResult {
	return testSymbolsExported("legacy", []string{
		"nvmlComputeInstanceGetInfo",
		"nvmlDeviceGetAttributes",
		"nvmlDeviceGetComputeRunningProcesses",
		"nvmlDeviceGetDriverModel",
		"nvmlDeviceGetGpuInstancePossiblePlacements",
		"nvmlDeviceGetGraphicsRunningProcesses",
		"nvmlDeviceGetGridLicensableFeatures",
		"nvmlDeviceGetHandleByPciBusId",
		"nvmlDeviceGetMPSComputeRunningProcesses",
		"nvmlDeviceGetNvLinkRemotePciInfo",
		"nvmlDeviceGetPciInfo",
		"nvmlDeviceRemoveGpu",
		"nvmlEventSetWait",
		"nvmlVgpuInstanceGetLicenseInfo",
	})
}

func testSymbolsExported(group string, symbols []string) []testResult {
	lib := dl.New("libnvidia-ml.so.1", dl.RTLD_LAZY|dl.RTLD_GLOBAL)
	if err := lib.Open(); err != nil {
		return []testResult{{group + "/dlopen", false, fmt.Sprintf("dlopen libnvidia-ml.so.1: %v", err)}}
	}
	defer func() {
		if err := lib.Close(); err != nil {
			log.Printf("  WARN  %s/dlclose: %v", group, err)
		}
	}()

	results := make([]testResult, 0, len(symbols))
	for _, symbol := range symbols {
		name := group + "/symbol_" + symbol
		if err := lib.Lookup(symbol); err != nil {
			results = append(results, testResult{name, false, err.Error()})
		} else {
			results = append(results, testResult{name, true, ""})
		}
	}
	return results
}

// --- String handling tests (goStringToC) ---

func testStringHandling() []testResult {
	var results []testResult

	// Test: driver version string is non-empty and properly terminated
	// This exercises goStringToC with a real version string (e.g. "550.54.15")
	version, ret := nvml.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"string/driver_version", false, fmt.Sprintf("SystemGetDriverVersion failed: %v", nvml.ErrorString(ret))})
		return results
	}
	if version == "" {
		results = append(results, testResult{"string/driver_version_nonempty", false, "driver version is empty"})
	} else if strings.Contains(version, "\x00") {
		results = append(results, testResult{"string/driver_version_no_null", false, fmt.Sprintf("driver version contains embedded null: %q", version)})
	} else {
		results = append(results, testResult{"string/driver_version_nonempty", true, version})
	}

	// Test: NVML version string
	nvmlVersion, ret := nvml.SystemGetNVMLVersion()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"string/nvml_version", false, fmt.Sprintf("SystemGetNVMLVersion failed: %v", nvml.ErrorString(ret))})
	} else if nvmlVersion == "" {
		results = append(results, testResult{"string/nvml_version_nonempty", false, "NVML version is empty"})
	} else {
		results = append(results, testResult{"string/nvml_version_nonempty", true, nvmlVersion})
	}

	// Test: device name string (exercises goStringToC with longer strings)
	if device, ret := nvml.DeviceGetHandleByIndex(0); ret == nvml.SUCCESS {
		name, ret := device.GetName()
		if ret != nvml.SUCCESS {
			results = append(results, testResult{"string/device_name", false, fmt.Sprintf("GetName failed: %v", nvml.ErrorString(ret))})
		} else if name == "" {
			results = append(results, testResult{"string/device_name_nonempty", false, "device name is empty"})
		} else if len(name) > 96 {
			// NVML_DEVICE_NAME_V2_BUFFER_SIZE is 96
			results = append(results, testResult{"string/device_name_length", false, fmt.Sprintf("device name exceeds buffer: len=%d", len(name))})
		} else {
			results = append(results, testResult{"string/device_name_valid", true, name})
		}

		// Test: UUID string format (GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx)
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS {
			results = append(results, testResult{"string/uuid", false, fmt.Sprintf("GetUUID failed: %v", nvml.ErrorString(ret))})
		} else if !strings.HasPrefix(uuid, "GPU-") {
			results = append(results, testResult{"string/uuid_format", false, fmt.Sprintf("UUID doesn't start with GPU-: %q", uuid)})
		} else if len(uuid) != 40 {
			// GPU- (4) + 8-4-4-4-12 (36) = 40
			results = append(results, testResult{"string/uuid_length", false, fmt.Sprintf("UUID unexpected length: %d (%q)", len(uuid), uuid)})
		} else {
			results = append(results, testResult{"string/uuid_format", true, uuid})
		}
	}

	return results
}

// --- Handle conversion tests ---

func testHandleConversions(deviceCount int) []testResult {
	var results []testResult

	if deviceCount == 0 {
		return results
	}

	// Test: index→handle→UUID→handle round-trip
	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/index_to_handle", false, fmt.Sprintf("GetHandleByIndex(0) failed: %v", nvml.ErrorString(ret))})
		return results
	}
	results = append(results, testResult{"handle/index_to_handle", true, ""})

	uuid, ret := device.GetUUID()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/handle_to_uuid", false, fmt.Sprintf("GetUUID failed: %v", nvml.ErrorString(ret))})
		return results
	}

	deviceByUUID, ret := nvml.DeviceGetHandleByUUID(uuid)
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/uuid_to_handle", false, fmt.Sprintf("GetHandleByUUID(%q) failed: %v", uuid, nvml.ErrorString(ret))})
		return results
	}

	uuidCheck, ret := deviceByUUID.GetUUID()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/roundtrip_uuid", false, fmt.Sprintf("GetUUID on round-tripped handle failed: %v", nvml.ErrorString(ret))})
	} else if uuidCheck != uuid {
		results = append(results, testResult{"handle/roundtrip_uuid", false, fmt.Sprintf("UUID mismatch: %q != %q", uuidCheck, uuid)})
	} else {
		results = append(results, testResult{"handle/roundtrip_uuid", true, uuid})
	}

	// Test: index→handle→PCI→handle round-trip
	pciInfo, ret := device.GetPciInfo()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/pci_roundtrip", false, fmt.Sprintf("GetPciInfo failed: %v", nvml.ErrorString(ret))})
		return results
	}

	busId := busIdToString(pciInfo.BusId)
	deviceByPCI, ret := nvml.DeviceGetHandleByPciBusId(busId)
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/pci_to_handle", false, fmt.Sprintf("GetHandleByPciBusId(%q) failed: %v", busId, nvml.ErrorString(ret))})
		return results
	}

	uuidFromPCI, ret := deviceByPCI.GetUUID()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"handle/pci_roundtrip_uuid", false, fmt.Sprintf("GetUUID from PCI handle failed: %v", nvml.ErrorString(ret))})
	} else if uuidFromPCI != uuid {
		results = append(results, testResult{"handle/pci_roundtrip_uuid", false, fmt.Sprintf("UUID mismatch via PCI: %q != %q", uuidFromPCI, uuid)})
	} else {
		results = append(results, testResult{"handle/pci_roundtrip_uuid", true, busId})
	}

	// Test: all device indices produce valid handles
	for i := range deviceCount {
		dev, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			results = append(results, testResult{fmt.Sprintf("handle/index_%d", i), false, fmt.Sprintf("failed: %v", nvml.ErrorString(ret))})
			continue
		}
		u, ret := dev.GetUUID()
		if ret != nvml.SUCCESS || u == "" {
			results = append(results, testResult{fmt.Sprintf("handle/index_%d_uuid", i), false, "handle returned but UUID empty/failed"})
		} else {
			results = append(results, testResult{fmt.Sprintf("handle/index_%d", i), true, u})
		}
	}

	return results
}

// --- Error string tests ---

func testErrorStrings() []testResult {
	var results []testResult

	// Test: common error codes return non-empty, human-readable strings
	codes := []struct {
		code nvml.Return
		name string
	}{
		{nvml.SUCCESS, "SUCCESS"},
		{nvml.ERROR_UNINITIALIZED, "UNINITIALIZED"},
		{nvml.ERROR_INVALID_ARGUMENT, "INVALID_ARGUMENT"},
		{nvml.ERROR_NOT_SUPPORTED, "NOT_SUPPORTED"},
		{nvml.ERROR_NOT_FOUND, "NOT_FOUND"},
		{nvml.ERROR_FUNCTION_NOT_FOUND, "FUNCTION_NOT_FOUND"},
	}

	for _, c := range codes {
		str := nvml.ErrorString(c.code)
		if str == "" {
			results = append(results, testResult{fmt.Sprintf("errstr/%s", c.name), false, "empty error string"})
		} else {
			results = append(results, testResult{fmt.Sprintf("errstr/%s", c.name), true, str})
		}
	}

	// Test: repeated calls return the same string (caching behavior)
	str1 := nvml.ErrorString(nvml.SUCCESS)
	str2 := nvml.ErrorString(nvml.SUCCESS)
	if str1 != str2 {
		results = append(results, testResult{"errstr/cache_consistency", false, fmt.Sprintf("%q != %q", str1, str2)})
	} else {
		results = append(results, testResult{"errstr/cache_consistency", true, ""})
	}

	return results
}

// --- Invalid index / boundary tests ---

func testInvalidIndices(deviceCount int) []testResult {
	var results []testResult

	// Test: out-of-range index returns error (not crash)
	_, ret := nvml.DeviceGetHandleByIndex(deviceCount) // one past the end
	if ret == nvml.SUCCESS {
		results = append(results, testResult{"boundary/index_oob", false, "expected error for out-of-range index, got SUCCESS"})
	} else {
		results = append(results, testResult{"boundary/index_oob", true, fmt.Sprintf("correctly returned: %v", nvml.ErrorString(ret))})
	}

	// Test: very large index
	_, ret = nvml.DeviceGetHandleByIndex(99999)
	if ret == nvml.SUCCESS {
		results = append(results, testResult{"boundary/index_huge", false, "expected error for index 99999, got SUCCESS"})
	} else {
		results = append(results, testResult{"boundary/index_huge", true, fmt.Sprintf("correctly returned: %v", nvml.ErrorString(ret))})
	}

	// Test: invalid UUID
	_, ret = nvml.DeviceGetHandleByUUID("GPU-00000000-0000-0000-0000-000000000000")
	if ret == nvml.SUCCESS {
		results = append(results, testResult{"boundary/uuid_invalid", false, "expected error for fake UUID, got SUCCESS"})
	} else {
		results = append(results, testResult{"boundary/uuid_invalid", true, fmt.Sprintf("correctly returned: %v", nvml.ErrorString(ret))})
	}

	// Test: invalid PCI Bus ID
	_, ret = nvml.DeviceGetHandleByPciBusId("0000:FF:FF.F")
	if ret == nvml.SUCCESS {
		results = append(results, testResult{"boundary/pci_invalid", false, "expected error for fake PCI Bus ID, got SUCCESS"})
	} else {
		results = append(results, testResult{"boundary/pci_invalid", true, fmt.Sprintf("correctly returned: %v", nvml.ErrorString(ret))})
	}

	return results
}

// --- Init/Shutdown cycle tests ---

func testInitShutdownCycles() []testResult {
	var results []testResult

	// We're currently initialized. Shut down, then re-init to test the cycle.
	ret := nvml.Shutdown()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"lifecycle/shutdown", false, fmt.Sprintf("Shutdown failed: %v", nvml.ErrorString(ret))})
		// Try to re-init anyway
		nvml.Init()
		return results
	}

	// Test: after shutdown, operations should fail
	_, ret = nvml.DeviceGetCount()
	if ret == nvml.SUCCESS {
		results = append(results, testResult{"lifecycle/after_shutdown", false, "DeviceGetCount succeeded after Shutdown"})
	} else {
		results = append(results, testResult{"lifecycle/after_shutdown", true, fmt.Sprintf("correctly returned: %v", nvml.ErrorString(ret))})
	}

	// Test: re-init succeeds
	ret = nvml.Init()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"lifecycle/reinit", false, fmt.Sprintf("Re-Init failed: %v", nvml.ErrorString(ret))})
		return results
	}
	results = append(results, testResult{"lifecycle/reinit", true, ""})

	// Test: after re-init, devices are accessible again
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		results = append(results, testResult{"lifecycle/reinit_devices", false, fmt.Sprintf("DeviceGetCount after re-Init failed: %v", nvml.ErrorString(ret))})
	} else if count == 0 {
		results = append(results, testResult{"lifecycle/reinit_devices", false, "no devices after re-Init"})
	} else {
		results = append(results, testResult{"lifecycle/reinit_devices", true, fmt.Sprintf("%d devices", count)})
	}

	return results
}

// runBridgeTests executes all bridge tests and reports results.
// Returns the number of failures.
func runBridgeTests(deviceCount int) int {
	log.Println("\n=== Bridge Edge-Case Tests ===")
	return report(bridgeTests(deviceCount))
}

// suites are the tests that can run alone, by the name given on the command
// line.
var suites = map[string]func(deviceCount int) []testResult{
	"fabric_v4":          testFabricCliques,
	"bank_remapper":      testBankRemapper,
	"operational_events": testGpuOperationalEvents,
	"coco":               cocoOnTests,
	"ppcie":              protectedPCIeTests,
	"nvlink_rubin":       nvlinkRubinTests,
	"nvlink_nvle":        nvlinkNvleTests,
}

// report logs each result and returns how many failed.
func report(results []testResult) int {
	failures, skips := 0, 0

	for _, r := range results {
		switch {
		case !r.passed:
			log.Printf("  FAIL  %s: %s", r.name, r.detail)
			failures++
		case strings.HasPrefix(r.detail, skipPrefix):
			log.Printf("  SKIP  %s (%s)", r.name, strings.TrimPrefix(r.detail, skipPrefix))
			skips++
		case r.detail != "":
			log.Printf("  PASS  %s (%s)", r.name, r.detail)
		default:
			log.Printf("  PASS  %s", r.name)
		}
	}

	log.Printf("\n=== Bridge Tests: %d passed, %d skipped, %d failed ===",
		len(results)-failures-skips, skips, failures)
	return failures
}
