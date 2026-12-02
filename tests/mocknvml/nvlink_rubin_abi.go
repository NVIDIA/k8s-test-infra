// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// The depth and poll timeout the mock reports, from nvlink_telemetry_samples.go
// and nvlink_bw_mode.go.
const (
	rubinTelemetryMaxSamples = 32
	rubinAsyncPollTimeoutMs  = 5000
)

// nvlinkRubinTests drives the Rubin-only NVLink calls through the C interface
// on the shipped vrnvl72 profile: telemetry written back into caller-owned
// buffers, and the async bandwidth-mode set's output field and the fabric
// transition it starts. The layouts alone cannot catch a result written to
// the wrong slot or buffer.
func nvlinkRubinTests(_ int) []testResult {
	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		return []testResult{{"nvlink_rubin/handle", false, nvml.ErrorString(ret)}}
	}
	results := testTelemetrySamplesABI(device)
	return append(results, testBwModeAsyncABI(device)...)
}

func testTelemetrySamplesABI(device nvml.Device) []testResult {
	const name = "nvlink_rubin/telemetry"
	const sentinel = ^uint64(0)

	tx := make([]uint64, 4)
	rx := make([]uint64, 4)
	for i := range tx {
		tx[i], rx[i] = sentinel, sentinel
	}
	slots := []nvml.NvlinkTelemetrySample_v1{
		{LinkId: 0, SampleType: uint32(nvml.NVLINK_TELEMETRY_SAMPLE_TYPE_THROUGHPUT_RAW_TX), SampleCount: 4, Samples: &tx[0]},
		{LinkId: 1, SampleType: uint32(nvml.NVLINK_TELEMETRY_SAMPLE_TYPE_THROUGHPUT_RAW_RX), SampleCount: 4, Samples: &rx[0]},
		// A zero count asks for the depth and leaves the buffer alone.
		{LinkId: 0, SampleType: uint32(nvml.NVLINK_TELEMETRY_SAMPLE_TYPE_THROUGHPUT_RAW_TX)},
	}
	got, ret := device.GetNvLinkTelemetrySamples_v1(nvml.NvlinkTelemetrySamples_v1{
		TelemetryCount: uint32(len(slots)), TelemetrySamples: &slots[0],
	})
	results := []testResult{expectReturn(name, ret, nvml.SUCCESS)}
	if ret != nvml.SUCCESS {
		return results
	}
	if got.TelemetrySamples != &slots[0] {
		return append(results, testResult{name + "/slots", false, "the call replaced the caller's slot array"})
	}
	for i, buf := range [][]uint64{tx, rx} {
		label := fmt.Sprintf("%s/slot%d", name, i)
		results = append(results,
			expectReturn(label+"/return", nvml.Return(slots[i].NvmlReturn), nvml.SUCCESS),
			expectEqual(label+"/count", slots[i].SampleCount, uint32(len(buf))),
			checkTelemetryBuffer(label+"/samples", buf, sentinel))
	}
	results = append(results,
		expectReturn(name+"/depth/return", nvml.Return(slots[2].NvmlReturn), nvml.SUCCESS),
		expectEqual(name+"/depth/count", slots[2].SampleCount, uint32(rubinTelemetryMaxSamples)))

	// One bad slot fails the batch and marks only itself; the good slot's
	// buffer is not written.
	buf := []uint64{sentinel}
	bad := []nvml.NvlinkTelemetrySample_v1{
		{LinkId: 0, SampleType: uint32(nvml.NVLINK_TELEMETRY_SAMPLE_TYPE_THROUGHPUT_RAW_TX), SampleCount: 1, Samples: &buf[0]},
		{LinkId: 0, SampleType: ^uint32(0), SampleCount: 1, Samples: &buf[0]},
	}
	_, ret = device.GetNvLinkTelemetrySamples_v1(nvml.NvlinkTelemetrySamples_v1{
		TelemetryCount: uint32(len(bad)), TelemetrySamples: &bad[0],
	})
	return append(results,
		expectReturn(name+"/bad_type", ret, nvml.ERROR_INVALID_ARGUMENT),
		expectReturn(name+"/bad_type/good_slot", nvml.Return(bad[0].NvmlReturn), nvml.SUCCESS),
		expectReturn(name+"/bad_type/bad_slot", nvml.Return(bad[1].NvmlReturn), nvml.ERROR_INVALID_ARGUMENT),
		expectEqual(name+"/bad_type/buffer_untouched", buf[0], sentinel))
}

// checkTelemetryBuffer asserts every sample was written and the cumulative
// counter never runs backwards, oldest first.
func checkTelemetryBuffer(name string, buf []uint64, sentinel uint64) testResult {
	for i, v := range buf {
		if v == sentinel {
			return testResult{name, false, fmt.Sprintf("sample %d not written", i)}
		}
		if i > 0 && v < buf[i-1] {
			return testResult{name, false, fmt.Sprintf("samples %v run backwards", buf)}
		}
	}
	return testResult{name, true, fmt.Sprintf("%v", buf)}
}

func testBwModeAsyncABI(device nvml.Device) []testResult {
	const name = "nvlink_rubin/bw_mode_async"

	set := nvml.NvlinkSetBwModeAsync_v1{BwMode: 4}
	ret := device.SetNvlinkBwModeAsync_v1(&set)
	results := []testResult{expectReturn(name, ret, nvml.SUCCESS)}
	if ret != nvml.SUCCESS {
		return results
	}
	results = append(results, expectEqual(name+"/poll_timeout", set.AsyncPollTimeoutMs, uint32(rubinAsyncPollTimeoutMs)))

	mode, ret := device.GetNvlinkBwMode()
	results = append(results, expectReturn(name+"/get_mode", ret, nvml.SUCCESS),
		expectEqual(name+"/mode", mode.BwMode, uint8(4)))
	results = append(results, checkFabricState(name+"/settling", device, nvml.GPU_FABRIC_STATE_IN_PROGRESS)...)

	// A synchronous set returns once the mode has changed, so it ends the
	// transition the async set started.
	sync := nvml.NvlinkSetBwMode{BwMode: 0}
	sync.Version = nvml.STRUCT_VERSION(sync, 1)
	ret = device.SetNvlinkBwMode(&sync)
	results = append(results, expectReturn(name+"/sync_set", ret, nvml.SUCCESS))
	return append(results, checkFabricState(name+"/sync_set", device, nvml.GPU_FABRIC_STATE_COMPLETED)...)
}

// checkFabricState asserts both versioned fabric getters report want.
func checkFabricState(name string, device nvml.Device, want uint8) []testResult {
	v3, ret := device.GetGpuFabricInfoV().V3()
	if ret != nvml.SUCCESS {
		return []testResult{{name + "/fabric_v3", false, nvml.ErrorString(ret)}}
	}
	v4, ret := device.GetGpuFabricInfo_v4()
	if ret != nvml.SUCCESS {
		return []testResult{{name + "/fabric_v4", false, nvml.ErrorString(ret)}}
	}
	return []testResult{
		expectEqual(name+"/fabric_v3", v3.State, want),
		expectEqual(name+"/fabric_v4", v4.State, want),
	}
}
