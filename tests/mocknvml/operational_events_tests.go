// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// operationalEventXid is the Xid the suite injects and expects back out of the
// event's legacy-Xid context record.
const operationalEventXid = 48

// testGpuOperationalEvents drives the structured GPU Operational Events API
// through the built library, the way a health checker moving off
// nvmlEventSetWait_v2 would: subscribe a GPU, wait with nvmlEventSetWait_v3,
// and read the Xid back from the event's context record. Every call takes a
// struct go-nvml lays out itself, so this is where a layout that drifted from
// the bridge's would show.
//
// The API is newer than every 580 driver, so on the default fixture the right
// answer is that it does not exist. The Makefile runs this suite again on the
// 615 copy of the fixture, where it injects an Xid of its own.
func testGpuOperationalEvents(deviceCount int) []testResult {
	const name = "operational_events"
	if deviceCount == 0 {
		return nil
	}

	driver, ret := nvml.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("SystemGetDriverVersion: %v", nvml.ErrorString(ret))}}
	}
	var major int
	if _, err := fmt.Sscanf(driver, "%d", &major); err != nil {
		return []testResult{{name, false, fmt.Sprintf("driver version %q: %v", driver, err)}}
	}

	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("GetHandleByIndex(0): %v", nvml.ErrorString(ret))}}
	}
	uuid, ret := device.GetUUID()
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("GetUUID: %v", nvml.ErrorString(ret))}}
	}
	set, ret := nvml.EventSetCreate()
	if ret != nvml.SUCCESS {
		return []testResult{{name, false, fmt.Sprintf("EventSetCreate: %v", nvml.ErrorString(ret))}}
	}
	defer func() {
		if ret := set.Free(); ret != nvml.SUCCESS {
			log.Printf("  WARN  %s/set_free: %v", name, nvml.ErrorString(ret))
		}
	}()

	var config nvml.GpuOperationalEventConfig_v1
	for i := range len(uuid) {
		config.Uuid[i] = int8(uuid[i])
	}
	registered := set.RegisterGpuOperationalEvents_v1(&config)

	if major < 615 {
		_, waited := set.Wait_v3(0)
		return []testResult{{name + "/absent_before_615",
			registered == nvml.ERROR_FUNCTION_NOT_FOUND && waited == nvml.ERROR_FUNCTION_NOT_FOUND,
			fmt.Sprintf("on driver %s: register -> %v, wait -> %v; want FUNCTION_NOT_FOUND, the API arrived with r615",
				driver, nvml.ErrorString(registered), nvml.ErrorString(waited))}}
	}

	results := []testResult{{name + "/register", registered == nvml.SUCCESS, nvml.ErrorString(registered)}}

	_, ret = set.GetContextCount_v1()
	results = append(results, testResult{name + "/no_context_before_first_event", ret == nvml.ERROR_NOT_FOUND,
		fmt.Sprintf("GetContextCount_v1 -> %v; want NOT_FOUND", nvml.ErrorString(ret))})

	path := migOverridePath()
	if path == "" {
		return append(results, skippedResult(name+"/delivery", "no override document configured"))
	}
	injection := fmt.Sprintf("version: 1\nall:\n  failure:\n    mode: ecc_uncorrectable\n    after_calls: 1\n"+
		"    xid:\n      code: %d\n", operationalEventXid)
	if err := os.WriteFile(path, []byte(injection), 0o600); err != nil {
		return append(results, testResult{name + "/inject", false, err.Error()})
	}
	defer func() {
		if err := os.Remove(path); err != nil {
			log.Printf("  WARN  %s/remove_override: %v", name, err)
		}
	}()

	event, ret := waitForInjectedXid(device, set)
	if ret != nvml.SUCCESS {
		return append(results, testResult{name + "/delivery", false,
			fmt.Sprintf("Wait_v3 -> %v; the injected Xid never arrived", nvml.ErrorString(ret))})
	}
	results = append(results,
		testResult{name + "/structured_format",
			event.DataType == uint32(nvml.EVENT_DATA_TYPE_GPU_OPERATIONAL_EVENT) && event.EventType == nvml.EventTypeNone,
			fmt.Sprintf("dataType=%d eventType=%#x", event.DataType, event.EventType)},
		testResult{name + "/names_the_gpu", int8ArrayToString(event.Uuid[:]) == uuid,
			fmt.Sprintf("uuid %q, want %q", int8ArrayToString(event.Uuid[:]), uuid)},
	)

	count, ret := set.GetContextCount_v1()
	results = append(results, testResult{name + "/context_count", ret == nvml.SUCCESS && count.Count == 1,
		fmt.Sprintf("%v, count=%d; want 1", nvml.ErrorString(ret), count.Count)})

	info, ret := set.GetContextInfo_v1(0)
	results = append(results, testResult{name + "/context_info",
		ret == nvml.SUCCESS &&
			info.NvmlGpuOperationalEventContextType == uint32(nvml.GPU_OPERATIONAL_EVENT_CONTEXT_TYPE_LEGACY_XID),
		fmt.Sprintf("%v, type=%d size=%d", nvml.ErrorString(ret), info.NvmlGpuOperationalEventContextType, info.DataSize)})

	xid, ret := set.GetGpuOperationalEventContextLegacyXid_v1(0)
	results = append(results, testResult{name + "/legacy_xid", ret == nvml.SUCCESS && xid == operationalEventXid,
		fmt.Sprintf("%v, xid=%d; want %d", nvml.ErrorString(ret), xid, operationalEventXid)})

	// The raw payload goes through a caller-owned buffer, the one argument
	// here the bridge writes through a pointer of the caller's.
	buffer := make([]byte, 16)
	data, ret := set.GetContextData_v1(nvml.GetContextData_v1{Data: &buffer[0], DataSize: uint32(len(buffer))})
	results = append(results, testResult{name + "/context_data",
		ret == nvml.SUCCESS && data.DataSize == info.DataSize &&
			binary.NativeEndian.Uint32(buffer) == operationalEventXid,
		fmt.Sprintf("%v, dataSize=%d payload=% x", nvml.ErrorString(ret), data.DataSize, buffer[:4])})

	_, ret = set.Wait_v3(0)
	return append(results, testResult{name + "/delivered_once", ret == nvml.ERROR_TIMEOUT,
		fmt.Sprintf("second Wait_v3 -> %v; want TIMEOUT", nvml.ErrorString(ret))})
}

// waitForInjectedXid waits for the Xid the override document configures. The
// library re-reads that document on a timer and trips a failure only on a
// guarded device call, never on the wait, so each round makes one such call
// and then waits briefly.
func waitForInjectedXid(device nvml.Device, set nvml.EventSet) (nvml.EventSetWaitData_v3, nvml.Return) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		// Only the call matters; the fixture's reading is checked elsewhere.
		_, _ = device.GetTemperature(nvml.TEMPERATURE_GPU)
		event, ret := set.Wait_v3(250)
		if ret != nvml.ERROR_TIMEOUT || time.Now().After(deadline) {
			return event, ret
		}
	}
}

// int8ArrayToString reads a NUL-terminated C string out of a go-nvml char array.
func int8ArrayToString(raw []int8) string {
	out := make([]byte, 0, len(raw))
	for _, c := range raw {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	return string(out)
}
