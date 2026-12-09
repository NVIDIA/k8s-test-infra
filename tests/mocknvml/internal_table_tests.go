// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

// Internal export-table tests. nvidia-smi reaches several per-device queries
// through nvmlInternalGetExportTable rather than the public NVML API, so this
// surface has no go-nvml coverage and can only be driven by calling the table's
// function pointers directly, the way nvidia-smi does.

package main

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    unsigned int before;
    unsigned int value;
    unsigned int after;
} mockScalarOutput;

typedef unsigned int (*mockSlotFn)(void*, void*, void*, void*);

// mockExportTable returns the internal export table for the GUID nvidia-smi
// asks for, or NULL. The library is already loaded through go-nvml, so this
// dlopen only fetches a handle to it.
static void* mockExportTable(void) {
    void* lib = dlopen("libnvidia-ml.so.1", RTLD_LAZY | RTLD_GLOBAL);
    if (lib == NULL) {
        return NULL;
    }
    unsigned int (*getTable)(void**, void*) =
        (unsigned int (*)(void**, void*))dlsym(lib, "nvmlInternalGetExportTable");
    if (getTable == NULL) {
        return NULL;
    }
    // 6c3efec4-8fc9-4e6c-a327-ee696e12f7c4, in the byte order the library
    // compares against: first three groups little-endian, the rest in order.
    unsigned char guid[16] = {
        0xc4, 0xfe, 0x3e, 0x6c, 0xc9, 0x8f, 0x6c, 0x4e,
        0xa3, 0x27, 0xee, 0x69, 0x6e, 0x12, 0xf7, 0xc4,
    };
    void* table = NULL;
    if (getTable(&table, guid) != 0) {
        return NULL;
    }
    return table;
}

static unsigned int mockCallSlot(void* table, unsigned int slot, void* a0, void* a1, void* a2, void* a3) {
    mockSlotFn fn = (mockSlotFn)((void**)table)[slot];
    if (fn == NULL) {
        return 0xFFFFFFFFu;
    }
    return fn(a0, a1, a2, a3);
}

// mockCallSlotScalar is mockCallSlot for a slot whose second argument is a
// value rather than a pointer.
static unsigned int mockCallSlotScalar(void* table, unsigned int slot, void* a0, uintptr_t a1, void* a2) {
    return mockCallSlot(table, slot, a0, (void*)a1, a2, NULL);
}

// mockCallSlotIndex makes a call whose first argument is an index by value.
static unsigned int mockCallSlotIndex(void* table, unsigned int slot, uintptr_t a0, void* a1) {
    return mockCallSlot(table, slot, (void*)a0, a1, NULL, NULL);
}

// mockDeviceHandle asks the table for device index's handle, the value every
// other per-device slot expects as its first argument. The out array is two
// pointers wide so a handle struct larger than one pointer still fits.
static void* mockDeviceHandle(void* table, unsigned int slot, unsigned int index) {
    void* out[2] = {NULL, NULL};
    if (mockCallSlot(table, slot, (void*)(uintptr_t)index, out, (void*)0x22, NULL) != 0) {
        return NULL;
    }
    return out[0];
}
*/
import "C"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Export-table slots, as table index (byte offset / 8). Duplicated from the
// library on purpose: these tests pin the slots nvidia-smi calls, so a change on
// either side has to be deliberate.
const (
	slotGpuReset            = 20
	slotTopoMatrixLevel     = 23
	slotDeviceHandleByIndex = 81
	slotGpuResetComplete    = 197
	slotProcessListFirst    = 213
	slotProcessListLast     = 215
	slotHostMaxPcieLinkGen  = 230
	slotSparseOperationMode = 249
	slotSetPersistenceMode  = 251
	slotExcludedCount       = 270
	slotExcludedInfo        = 271
	// slot580TableEnd is one past the last slot of the 580.65.06 table. Later
	// slots belong to a newer nvidia-smi and decline what they do not
	// implement (see the bridge's export table tests).
	slot580TableEnd = 256
)

// Process-entry layout written by the internal process-list call, documented on
// mockInternalFillProcessList.
const (
	procEntryPidOffset    = 0
	procEntryMemoryOffset = 8
	procEntryNameOffset   = 32
	procEntrySize         = 4128
)

// Fixture values from util-test-config.yaml, device 0.
const (
	wantProcessPID       = 4242
	wantProcessName      = "python"
	wantProcessMemoryMiB = 6000
	wantMaxPcieLinkGen   = 4
)

// Fixture GPUs from util-test-config.yaml's pcie_topology, as NVML spells their
// bus IDs: the first two of NUMA node 1, and one of NUMA node 0.
const (
	topoNode0GPU  = "00000000:07:00.0"
	topoNode1GPU  = "00000000:87:00.0"
	topoNode1Peer = "00000000:90:00.0"
)

// `nvidia-smi topo -m` cells as slot 23 encodes them.
const (
	topoMatrixPIX = 0
	topoMatrixSYS = 4
)

// guardFill is written across a buffer no call is allowed to touch, so a stray
// write shows up as a mismatch rather than as a crash whose symptom depends on
// what the address happened to be.
const guardFill = 0xAA

// testInternalExportTable drives the export table the way nvidia-smi does.
func testInternalExportTable() []testResult {
	var results []testResult

	table := C.mockExportTable()
	if table == nil {
		return append(results, testResult{"internal/export_table", false,
			"nvmlInternalGetExportTable returned no table for the nvidia-smi GUID"})
	}
	results = append(results, testResult{"internal/export_table", true, ""})

	handle := C.mockDeviceHandle(table, C.uint(slotDeviceHandleByIndex), 0)
	if handle == nil {
		return append(results, testResult{"internal/device_handle", false,
			fmt.Sprintf("slot %d did not return a handle for device 0", slotDeviceHandleByIndex)})
	}
	results = append(results, testResult{"internal/device_handle", true, ""})

	results = append(results, testInternalProcessList(table, handle)...)
	results = append(results, testInternalHostMaxPcieLinkGen(table, handle))
	results = append(results, testInternalHostMaxPcieLinkGenProfiles()...)
	results = append(results, testInternalSparseMode(table)...)
	results = append(results, testInternalGpuReset(table, handle)...)
	results = append(results, testInternalSetPersistenceMode(table, handle)...)
	results = append(results, testInternalExcludedDevices(table)...)
	results = append(results, testInternalTopoMatrixLevel(table)...)
	results = append(results, testInternalOtherSlotsDoNotWrite(table, handle)...)
	return results
}

// testInternalTopoMatrixLevel checks the slot `nvidia-smi topo -m` fills each
// cell with: two bus IDs as strings and the level as a scalar out. A GPU pair
// reads the level the profile gives it; a pair the mock cannot place reads SYS
// and still succeeds, since nvidia-smi drops the whole matrix on any error. No
// call may write past the scalar.
func testInternalTopoMatrixLevel(table unsafe.Pointer) []testResult {
	const name = "internal/topo_matrix_level"
	if os.Getenv("MOCK_NVML_CONFIG") == "" {
		return []testResult{skippedResult(name, "needs MOCK_NVML_CONFIG for the fixture's PCIe topology")}
	}
	const unanswered = 0xDEADBEEF
	for _, tc := range []struct {
		a, b string
		want uint32
	}{
		{topoNode0GPU, topoNode1GPU, topoMatrixSYS},
		{topoNode1GPU, topoNode1Peer, topoMatrixPIX},
		{topoNode1GPU, "00ff:01:00.0", topoMatrixSYS}, // no such function on the bus
	} {
		ca, cb := C.CString(tc.a), C.CString(tc.b)
		const sentinel = 0xA5A5A5A5
		output := C.mockScalarOutput{before: sentinel, value: unanswered, after: sentinel}
		ret := C.mockCallSlot(table, C.uint(slotTopoMatrixLevel), unsafe.Pointer(ca), unsafe.Pointer(cb), unsafe.Pointer(&output.value), nil)
		C.free(unsafe.Pointer(ca))
		C.free(unsafe.Pointer(cb))
		switch {
		case ret != 0:
			return []testResult{{name, false, fmt.Sprintf("slot %d (%s, %s) returned %d, want NVML_SUCCESS", slotTopoMatrixLevel, tc.a, tc.b, ret)}}
		case output.before != sentinel || output.after != sentinel:
			return []testResult{{name, false, fmt.Sprintf("slot %d overwrote a sentinel next to the level", slotTopoMatrixLevel)}}
		case uint32(output.value) != tc.want:
			return []testResult{{name, false, fmt.Sprintf("slot %d (%s, %s) wrote %#x, want %#x", slotTopoMatrixLevel, tc.a, tc.b, uint32(output.value), tc.want)}}
		}
	}
	return []testResult{{name, true, ""}}
}

func testInternalSparseMode(table unsafe.Pointer) []testResult {
	const name = "internal/sparse_mode"
	if os.Getenv("MOCK_NVML_CONFIG") == "" {
		return []testResult{skippedResult(name, "needs the fixture config")}
	}
	var results []testResult
	for _, tc := range []struct {
		index uint
		value uint32
		ret   nvml.Return
	}{
		{0, 0, nvml.SUCCESS},
		{3, 1, nvml.SUCCESS},
		{5, 0, nvml.SUCCESS},
	} {
		handle := C.mockDeviceHandle(table, slotDeviceHandleByIndex, C.uint(tc.index))
		value := C.uint(0xdeadbeef)
		ret := nvml.Return(C.mockCallSlot(table, slotSparseOperationMode, handle, unsafe.Pointer(&value), nil, nil))
		results = append(results, testResult{fmt.Sprintf("%s/gpu%d", name, tc.index),
			handle != nil && ret == tc.ret && uint32(value) == tc.value,
			fmt.Sprintf("ret=%v value=%d, want ret=%v value=%d", ret, value, tc.ret, tc.value)})
	}
	return results
}

// testInternalSetPersistenceMode checks the slot behind `nvidia-smi -pm`,
// which never calls the public nvmlDeviceSetPersistenceMode. Its second
// argument is the mode by value, so DISABLED arrives as a NULL pointer: the
// catch-all used to acknowledge it without recording anything, and nvidia-smi
// printed "Disabled persistence mode" for a GPU the next process still read as
// enabled. Each write is read back through the public getter, and the guard
// buffer must come back untouched, since the slot takes no third argument.
func testInternalSetPersistenceMode(table, handle unsafe.Pointer) []testResult {
	const name = "internal/set_persistence_mode"
	var results []testResult
	if os.Getenv("MOCK_NVML_CONFIG") == "" {
		return results
	}
	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return append(results, testResult{name, false, fmt.Sprintf("DeviceGetHandleByIndex(0) returned %v", ret)})
	}

	const guardSize = 64
	guard := C.malloc(guardSize)
	if guard == nil {
		return append(results, testResult{name, false, "malloc failed"})
	}
	defer C.free(guard)
	C.memset(guard, guardFill, guardSize)
	want := bytes.Repeat([]byte{guardFill}, guardSize)

	for _, mode := range []nvml.EnableState{nvml.FEATURE_DISABLED, nvml.FEATURE_ENABLED} {
		ret := C.mockCallSlotScalar(table, C.uint(slotSetPersistenceMode), handle, C.uintptr_t(mode), guard)
		if ret != 0 {
			return append(results, testResult{name, false,
				fmt.Sprintf("slot %d with mode %d returned %d, want NVML_SUCCESS", slotSetPersistenceMode, mode, ret)})
		}
		if got, ret := device.GetPersistenceMode(); ret != nvml.SUCCESS || got != mode {
			return append(results, testResult{name, false,
				fmt.Sprintf("after slot %d with mode %d, GetPersistenceMode = %d (%v)", slotSetPersistenceMode, mode, got, ret)})
		}
	}
	if !bytes.Equal(C.GoBytes(guard, C.int(guardSize)), want) {
		return append(results, testResult{name, false,
			fmt.Sprintf("slot %d wrote into a buffer it was never given", slotSetPersistenceMode)})
	}
	return append(results, testResult{name, true, ""})
}

// testInternalHostMaxPcieLinkGen checks the slot behind nvidia-smi's "Host Max"
// PCIe generation row. The integration fixture explicitly configures a Gen4
// host maximum. A missing host maximum returns NOT_SUPPORTED without touching
// the output; the fresh-process cases below cover that and an independent host
// generation. Neither path may write past the scalar or through arg2, which is
// a stale register value when the caller supplies only two arguments.
func testInternalHostMaxPcieLinkGen(table, handle unsafe.Pointer) testResult {
	const name = "internal/host_max_pcie_link_gen"
	if os.Getenv("MOCK_NVML_CONFIG") == "" {
		return skippedResult(name, "needs MOCK_NVML_CONFIG for the explicit host maximum")
	}
	return checkInternalHostMaxPcieLinkGen(table, handle, name, wantMaxPcieLinkGen, nvml.SUCCESS)
}

func checkInternalHostMaxPcieLinkGen(table, handle unsafe.Pointer, name string, wantGen uint32, wantRet nvml.Return) testResult {
	const guardSize = 2 * procEntrySize
	guard := C.malloc(guardSize)
	if guard == nil {
		return testResult{name, false, "malloc failed"}
	}
	defer C.free(guard)
	C.memset(guard, guardFill, guardSize)
	want := bytes.Repeat([]byte{guardFill}, guardSize)

	const sentinel = 0xA5A5A5A5
	output := C.mockScalarOutput{before: sentinel, value: 65535, after: sentinel}
	ret := C.mockCallSlot(table, C.uint(slotHostMaxPcieLinkGen), handle, unsafe.Pointer(&output.value), guard, nil)

	switch {
	case nvml.Return(ret) != wantRet:
		return testResult{name, false,
			fmt.Sprintf("slot %d returned %d, want %v", slotHostMaxPcieLinkGen, ret, wantRet)}
	case output.before != sentinel || output.after != sentinel:
		return testResult{name, false, "slot 230 overwrote a sentinel adjacent to the scalar output"}
	case !bytes.Equal(C.GoBytes(guard, C.int(guardSize)), want):
		return testResult{name, false,
			fmt.Sprintf("slot %d wrote into a buffer it was never given", slotHostMaxPcieLinkGen)}
	case uint32(output.value) != wantGen:
		return testResult{name, false,
			fmt.Sprintf("slot %d wrote %d, want %d", slotHostMaxPcieLinkGen, output.value, wantGen)}
	}
	return testResult{name, true, ""}
}

const hostMaxCaseArg = "--host-max-pcie-case="

// The loaded shared library owns a process-global engine. Changing its config
// environment after Init cannot exercise another profile, so each case starts
// this binary again and runs only the host-max probe against a small fixture.
func testInternalHostMaxPcieLinkGenProfiles() []testResult {
	return []testResult{
		testInternalHostMaxPcieLinkGenProfile("unsupported", ""),
		testInternalHostMaxPcieLinkGenProfile("independent", "    host_max_link_gen: 3\n"),
	}
}

func testInternalHostMaxPcieLinkGenProfile(caseName, hostSetting string) testResult {
	name := "internal/host_max_pcie_link_gen/" + caseName
	dir, err := os.MkdirTemp("", "mocknvml-host-max-")
	if err != nil {
		return testResult{name, false, err.Error()}
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "remove host-max fixture: %v\n", err)
		}
	}()
	config := "version: \"1.0\"\nsystem:\n  driver_version: \"580.65.06\"\n" +
		"device_defaults:\n  pcie:\n    max_link_gen: 4\n" + hostSetting +
		"devices:\n  - index: 0\n    uuid: GPU-host-max-abi\n"
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		return testResult{name, false, err.Error()}
	}
	executable, err := os.Executable()
	if err != nil {
		return testResult{name, false, err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, hostMaxCaseArg+caseName)
	cmd.Env = append(os.Environ(), "MOCK_NVML_CONFIG="+configPath,
		"MOCK_NVML_OVERRIDES="+filepath.Join(dir, "overrides.yaml"))
	if output, err := cmd.CombinedOutput(); err != nil {
		return testResult{name, false, fmt.Sprintf("fresh-process probe: %v\n%s", err, output)}
	}
	return testResult{name, true, ""}
}

// runInternalHostMaxPcieLinkGenCase runs only after main initializes NVML in
// the child. Expected values are fixed here, independently of the YAML writer.
func runInternalHostMaxPcieLinkGenCase(caseName string) error {
	var wantGen uint32
	var wantRet nvml.Return
	switch caseName {
	case "unsupported":
		wantGen, wantRet = 65535, nvml.ERROR_NOT_SUPPORTED
	case "independent":
		wantGen, wantRet = 3, nvml.SUCCESS
	default:
		return fmt.Errorf("unknown host-max case %q", caseName)
	}
	if err := checkHostMaxPcieFixture(); err != nil {
		return err
	}
	table := C.mockExportTable()
	if table == nil {
		return errors.New("nvmlInternalGetExportTable returned no table")
	}
	handle := C.mockDeviceHandle(table, C.uint(slotDeviceHandleByIndex), 0)
	if handle == nil {
		return errors.New("internal device lookup returned no handle")
	}
	result := checkInternalHostMaxPcieLinkGen(table, handle, caseName, wantGen, wantRet)
	if !result.passed {
		return errors.New(result.detail)
	}
	return nil
}

// checkHostMaxPcieFixture rejects a missing or misloaded child fixture before
// probing the slot, and keeps the device maximum fixed independently of it.
func checkHostMaxPcieFixture() error {
	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return fmt.Errorf("DeviceGetHandleByIndex: %v", ret)
	}
	if uuid, ret := device.GetUUID(); ret != nvml.SUCCESS || uuid != "GPU-host-max-abi" {
		return fmt.Errorf("fixture UUID = %q (%v), want GPU-host-max-abi", uuid, ret)
	}
	if gen, ret := device.GetGpuMaxPcieLinkGeneration(); ret != nvml.SUCCESS || gen != 4 {
		return fmt.Errorf("device maximum = %d (%v), want Gen4", gen, ret)
	}
	return nil
}

// testInternalGpuReset checks the two slots behind `nvidia-smi --gpu-reset`
// (`-r`). They are the exception to the zero-count rule the sweep below
// enforces: nvidia-smi passes no count to either, so the second argument holds a
// leftover register value rather than a caller's capacity. Writing a zero
// through it is what made every reset die with a SIGSEGV, and the fault landed
// ahead of the slot's debug print, so it left no trace of its own and looked
// like nvidia-smi crashing on driver state a mock cannot supply.
//
// The count is therefore asserted to come back untouched, not zeroed — that is
// the whole point of excluding these two slots. The guard buffer still has to be
// untouched, and both slots still have to report success, or nvidia-smi abandons
// the reset and prints "GPU Reset couldn't run".
//
// Slot 20 performs a real reset, which against this fixture means clearing
// device 0's runtime overrides. There is no overrides file here, so it resolves
// to a no-op that still exercises the device lookup and the path resolution.
func testInternalGpuReset(table, handle unsafe.Pointer) []testResult {
	var results []testResult

	const guardSize = 2 * procEntrySize
	guard := C.malloc(guardSize)
	if guard == nil {
		return append(results, testResult{"internal/gpu_reset", false, "malloc failed"})
	}
	defer C.free(guard)
	want := bytes.Repeat([]byte{guardFill}, guardSize)

	for _, slot := range []int{slotGpuReset, slotGpuResetComplete} {
		name := fmt.Sprintf("internal/gpu_reset_slot_%d", slot)
		C.memset(guard, guardFill, guardSize)
		// The same value nvidia-smi's uninitialized variable held on the call
		// that faulted, so a stray write shows up as a change from it.
		const notACount = 65535
		count := C.uint(notACount)

		ret := C.mockCallSlot(table, C.uint(slot), handle, unsafe.Pointer(&count), guard, nil)

		switch {
		case ret != 0:
			results = append(results, testResult{name, false,
				fmt.Sprintf("slot %d returned %d, want NVML_SUCCESS: nvidia-smi renders anything "+
					"else as a reset that could not run", slot, ret)})
		case !bytes.Equal(C.GoBytes(guard, C.int(guardSize)), want):
			results = append(results, testResult{name, false,
				fmt.Sprintf("slot %d wrote into a buffer it was never given", slot)})
		case count != notACount:
			results = append(results, testResult{name, false,
				fmt.Sprintf("slot %d wrote %d through an argument that carries no count: "+
					"this is the write that segfaulted every reset", slot, count)})
		default:
			results = append(results, testResult{name, true, ""})
		}
	}

	// A slot 20 call carrying anything other than a registered device handle is
	// a probe, not a reset, and the dispatcher's catch-all requires those to see
	// NVML_SUCCESS: nvidia-smi aborts `topo -m` on any error. Serving the reset
	// ahead of that guard without checking the handle turned a failed device
	// lookup into NVML_ERROR_OPERATING_SYSTEM, indistinguishable from a reset
	// attempted on a real device that failed. The guard buffer is a live
	// allocation never registered as a device, so it exercises that path.
	{
		const name = "internal/gpu_reset_non_device_handle"
		const notACount = 65535
		C.memset(guard, guardFill, guardSize)
		count := C.uint(notACount)

		ret := C.mockCallSlot(table, C.uint(slotGpuReset), guard, unsafe.Pointer(&count), guard, nil)

		switch {
		case ret != 0:
			results = append(results, testResult{name, false,
				fmt.Sprintf("slot %d returned %d for a handle that is not a device, want NVML_SUCCESS: "+
					"a probe must not read as a reset that could not run", slotGpuReset, ret)})
		case count != notACount:
			results = append(results, testResult{name, false,
				fmt.Sprintf("slot %d wrote %d through an argument that carries no count", slotGpuReset, count)})
		default:
			results = append(results, testResult{name, true, ""})
		}
	}
	return results
}

// testInternalProcessList checks that the process-list slots report the
// configured process. Only meaningful against the fixture config.
func testInternalProcessList(table, handle unsafe.Pointer) []testResult {
	var results []testResult
	if os.Getenv("MOCK_NVML_CONFIG") == "" {
		return results
	}

	for slot := slotProcessListFirst; slot <= slotProcessListLast; slot++ {
		name := fmt.Sprintf("internal/process_list_slot_%d", slot)

		const capacity = 4
		buf := C.calloc(capacity, procEntrySize)
		if buf == nil {
			return append(results, testResult{name, false, "calloc failed"})
		}
		count := C.uint(capacity)

		ret := C.mockCallSlot(table, C.uint(slot), handle, unsafe.Pointer(&count), buf, nil)
		entries := readProcessEntries(buf, int(count))
		C.free(buf)

		switch {
		case ret != 0:
			results = append(results, testResult{name, false, fmt.Sprintf("returned %d, want NVML_SUCCESS", ret)})
		case len(entries) != 1:
			results = append(results, testResult{name, false,
				fmt.Sprintf("reported %d processes, want the 1 configured on device 0", len(entries))})
		case entries[0].pid != wantProcessPID || entries[0].name != wantProcessName ||
			entries[0].memoryMiB() != wantProcessMemoryMiB:
			results = append(results, testResult{name, false,
				fmt.Sprintf("entry = pid %d %q %d MiB; want pid %d %q %d MiB",
					entries[0].pid, entries[0].name, entries[0].memoryMiB(),
					wantProcessPID, wantProcessName, wantProcessMemoryMiB)})
		default:
			results = append(results, testResult{name, true, ""})
		}
	}
	return results
}

// testInternalOtherSlotsDoNotWrite is the regression guard for the fault that
// `nvidia-smi -q` hit whenever a process was configured. Slots outside the
// process-list range take fewer arguments, so their third register holds a
// leftover value rather than a caller buffer: deciding what to write from the
// argument shape alone turned those calls into writes through a pointer the
// caller never passed. Every such slot must leave the buffer alone and report
// zero entries.
//
// The slots with a known meaning are excluded: the process list writes entries,
// the host-max PCIe generation writes a scalar reading, and the two reset slots
// take no count at all. Each is covered by its own test above, so anything still
// in this loop is a slot we have not identified and must therefore keep treating
// as a list count.
// hasDedicatedTest reports whether a slot's meaning is known, which is what
// keeps it out of the unidentified-slot sweep: each of these is asserted
// against its real contract by one of the tests above.
func hasDedicatedTest(slot int) bool {
	switch {
	case slot >= slotProcessListFirst && slot <= slotProcessListLast:
		return true
	case slot == slotHostMaxPcieLinkGen:
		return true
	case slot == slotGpuReset, slot == slotGpuResetComplete:
		return true
	case slot == slotTopoMatrixLevel:
		return true
	case slot == slotSetPersistenceMode:
		return true
	case slot == slotSparseOperationMode, slot == slotExcludedCount, slot == slotExcludedInfo:
		return true
	default:
		return false
	}
}

func testInternalOtherSlotsDoNotWrite(table, handle unsafe.Pointer) []testResult {
	const name = "internal/other_slots_no_write"
	var results []testResult

	const guardSize = 2 * procEntrySize
	guard := C.malloc(guardSize)
	if guard == nil {
		return append(results, testResult{name, false, "malloc failed"})
	}
	defer C.free(guard)
	want := bytes.Repeat([]byte{guardFill}, guardSize)

	for slot := 1; slot < slot580TableEnd; slot++ {
		if hasDedicatedTest(slot) {
			continue
		}
		C.memset(guard, guardFill, guardSize)
		// 65535 is what nvidia-smi's uninitialized output variable held on the
		// call that faulted, and it sits inside any plausible capacity range.
		count := C.uint(65535)

		ret := C.mockCallSlot(table, C.uint(slot), handle, unsafe.Pointer(&count), guard, nil)
		got := C.GoBytes(guard, C.int(guardSize))

		switch {
		case !bytes.Equal(got, want):
			return append(results, testResult{name, false,
				fmt.Sprintf("slot %d wrote into a buffer it was never given (first bytes: %x)",
					slot, got[:16])})
		case ret != 0:
			return append(results, testResult{name, false,
				fmt.Sprintf("slot %d returned %d, want NVML_SUCCESS", slot, ret)})
		case count != 0:
			return append(results, testResult{name, false,
				fmt.Sprintf("slot %d left the count at %d, want 0: nvidia-smi then walks its "+
					"own uninitialized array and renders phantom processes", slot, count)})
		}
	}
	return append(results, testResult{name, true, ""})
}

// processEntry is one decoded entry of the internal process-list array.
type processEntry struct {
	pid       uint32
	usedBytes uint64
	name      string
}

func (e processEntry) memoryMiB() uint64 { return e.usedBytes / (1024 * 1024) }

func readProcessEntries(buf unsafe.Pointer, count int) []processEntry {
	entries := make([]processEntry, 0, count)
	for i := range count {
		e := unsafe.Add(buf, i*procEntrySize)
		entries = append(entries, processEntry{
			pid:       *(*uint32)(unsafe.Add(e, procEntryPidOffset)),
			usedBytes: *(*uint64)(unsafe.Add(e, procEntryMemoryOffset)),
			name:      C.GoString((*C.char)(unsafe.Add(e, procEntryNameOffset))),
		})
	}
	return entries
}

// testInternalExcludedDevices checks the two slots nvidia-smi 615 asks for the
// GPUs on the bus that NVML does not list, before `--gpu-reset` reports what it
// reset. Slot 270 fills {version, count}; slot 271 fills
// {version, nvmlPciInfo_t} for entry arg0. Leaving the count unwritten had
// nvidia-smi walk its uninitialised 65535 and print as many "Unlisted GPU ...
// was successfully reset" lines. The count must agree with the public
// excluded-device API, and the version must be left as the caller stamped it.
func testInternalExcludedDevices(table unsafe.Pointer) []testResult {
	const name = "internal/unlisted_gpus"

	want, ret := nvml.GetExcludedDeviceCount()
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, "GetExcludedDeviceCount: " + nvml.ErrorString(ret)}}
	}

	countStruct := (*[2]C.uint)(C.malloc(8))
	defer C.free(unsafe.Pointer(countStruct))
	countStruct[0], countStruct[1] = unlistedCountVersion, 65535
	if ret := C.mockCallSlot(table, C.uint(slotExcludedCount), unsafe.Pointer(countStruct), nil, nil, nil); ret != 0 {
		return []testResult{{name, false, fmt.Sprintf("slot %d returned %d, want NVML_SUCCESS", slotExcludedCount, ret)}}
	}
	if countStruct[0] != unlistedCountVersion || int(countStruct[1]) != want {
		return []testResult{{name, false, fmt.Sprintf("slot %d left {version 0x%x, count %d}, want {0x%x, %d}",
			slotExcludedCount, countStruct[0], countStruct[1], unlistedCountVersion, want)}}
	}

	countStruct[0] = 0
	if ret := nvml.Return(C.mockCallSlot(table, C.uint(slotExcludedCount), unsafe.Pointer(countStruct), nil, nil, nil)); ret != nvml.ERROR_ARGUMENT_VERSION_MISMATCH {
		return []testResult{{name, false, fmt.Sprintf("slot %d with version 0 returned %v, want ERROR_ARGUMENT_VERSION_MISMATCH",
			slotExcludedCount, nvml.ErrorString(ret))}}
	}

	info := (*C.uint)(C.malloc(unlistedInfoSize))
	defer C.free(unsafe.Pointer(info))
	*info = unlistedInfoVersion
	ret = nvml.Return(C.mockCallSlotIndex(table, C.uint(slotExcludedInfo), C.uintptr_t(want), unsafe.Pointer(info)))
	if ret != nvml.ERROR_INVALID_ARGUMENT {
		return []testResult{{name, false, fmt.Sprintf("slot %d at index %d (one past the end) returned %v, want ERROR_INVALID_ARGUMENT",
			slotExcludedInfo, want, nvml.ErrorString(ret))}}
	}
	return []testResult{{name, true, fmt.Sprintf("%d unlisted", want)}}
}

// Version tags of the two unlisted-GPU structs, as nvidia-smi 615 stamps them:
// size in the low bits, version 1 in the top byte.
const (
	unlistedCountVersion = 0x1000008
	unlistedInfoVersion  = 0x1000048
	unlistedInfoSize     = 0x48
)
