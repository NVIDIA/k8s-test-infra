// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package libcuda_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireBuilt returns the path of a Makefile-built artifact, or skips the
// test when it has not been built.
func requireBuilt(t *testing.T, path, hint string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	require.NoError(t, err)
	if _, statErr := os.Stat(abs); statErr != nil {
		t.Skipf("%s not built: %v (%s)", abs, statErr, hint)
	}
	return abs
}

// runSmoke runs driver-smoke and parses its key=value report.
func runSmoke(t *testing.T, env ...string) map[string]string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("requires linux, running on %s", runtime.GOOS)
	}
	bin := requireBuilt(t, "driver-smoke", "run make -C shims/libcuda test")

	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "driver-smoke failed: %s", stderr.String())

	report := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := bytes.Cut(sc.Bytes(), []byte("="))
		if ok {
			report[string(k)] = string(v)
		}
	}
	return report
}

func mockNVMLDir(t *testing.T) string {
	t.Helper()
	lib := requireBuilt(t, "../../pkg/gpu/mocknvml/libnvidia-ml.so.1", "run make -C pkg/gpu/mocknvml")
	return filepath.Dir(lib)
}

// The workload path is the same with or without NVML, so it is asserted once.
func TestDriverAPIWorkload(t *testing.T) {
	t.Parallel()
	r := runSmoke(t, "LD_LIBRARY_PATH="+mockNVMLDir(t))

	for key, want := range map[string]string{
		"before_init":       "3",    // CUDA_ERROR_NOT_INITIALIZED before cuInit
		"alloc_before_init": "3",    // cuMemAlloc before cuInit
		"init":              "0",    // devices are visible
		"alloc_no_ctx":      "201",  // CUDA_ERROR_INVALID_CONTEXT with no current context
		"copies":            "ok",   // every copy direction validates and succeeds
		"used":              "8192", // two 4 KiB allocations
		"overrun":           "1",    // a copy past an allocation is rejected
		"overrun_name":      "CUDA_ERROR_INVALID_VALUE",
		"unified_overrun":   "1",        // cuMemcpy holds a device pointer to its allocation
		"thread_ctx":        "ok",       // the current context is per thread
		"proc_alloc":        "ok",       // cuMemAlloc resolves to the _v2 entry point
		"missing_proc":      "0,1,null", // CUDA_SUCCESS, SYMBOL_NOT_FOUND, pfn NULL
		"proc_future":       "1",        // a version past the driver's is invalid
		"proc_v1":           "ok",       // a CUDA 11 caller gets the four-argument cuGetProcAddress
		"ctx_restored":      "ok",       // destroying a context restores the one it supplanted
		"ctx_leak":          "0",        // destroying a context frees its memory
		"primary_leak":      "0",        // the last primary-context release frees its memory
		"over_budget":       "2",        // CUDA_ERROR_OUT_OF_MEMORY past the device budget
		"full_free":         "0",        // filling the device leaves nothing free
		"full_next":         "2",        // and the next allocation fails
		"refilled":          "ok",       // a free returns the memory to cuMemGetInfo
		"rt_set":            "0",
		"rt_malloc":         "0",
		"rt_copies":         "0,0,0,0,0", // H2D, D2H, D2D, default, H2H
		"rt_host_copy":      "ok",        // host-to-host still moves data
		"rt_overrun":        "1",         // cudaErrorInvalidValue past an allocation
		"rt_over_budget":    "2",         // cudaErrorMemoryAllocation past the budget
		"rt_free":           "0",
		"rt_ctx_malloc":     "0",
		"rt_in_ctx":         "ok", // cudaMalloc uses the bound context's device and goes with it
	} {
		require.Equal(t, want, r[key], key)
	}
}

func TestNoVisibleDeviceFailsInit(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	for _, env := range []string{"CUDA_VISIBLE_DEVICES=", "MOCK_NVML_VISIBLE_DEVICES=none"} {
		r := runSmoke(t, "LD_LIBRARY_PATH="+dir, env)
		require.Equal(t, "100", r["init"], "%s: CUDA_ERROR_NO_DEVICE", env)
	}
}

func TestCudaVisibleDevicesSelectsAndOrders(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	r := runSmoke(t,
		"LD_LIBRARY_PATH="+dir,
		"MOCK_NVML_CONFIG="+filepath.Join(dir, "configs", "mock-nvml-config-gb300.yaml"),
		"CUDA_VISIBLE_DEVICES=3,1",
	)
	require.Equal(t, "2", r["count"])
	require.Equal(t, "0000:0B:00.0", r["bus"], "the last visible ordinal is NVML device 1")
}

func TestT4ReportsTuringSMs(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	r := runSmoke(t,
		"LD_LIBRARY_PATH="+dir,
		"MOCK_NVML_CONFIG="+filepath.Join(dir, "configs", "mock-nvml-config-t4.yaml"),
	)
	require.Equal(t, "40", r["sms"], "2560 cores / 64 per SM")
}

// A GPU NVML reports as lost is left out rather than replaced by defaults.
func TestLostGPUIsLeftOut(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	for doc, want := range map[string][2]string{
		"version: 1\ndevices:\n  \"1\":\n    failure:\n      mode: lost\n": {"0", "3"},
		"version: 1\nall:\n  failure:\n    mode: lost\n":                   {"100", ""},
	} {
		overrides := filepath.Join(t.TempDir(), "overrides.yaml")
		require.NoError(t, os.WriteFile(overrides, []byte(doc), 0o600))
		r := runSmoke(t,
			"LD_LIBRARY_PATH="+dir,
			"MOCK_NVML_CONFIG="+filepath.Join(dir, "configs", "mock-nvml-config-t4.yaml"),
			"MOCK_NVML_OVERRIDES="+overrides,
		)
		require.Equal(t, want[0], r["init"], doc)
		require.Equal(t, want[1], r["count"], doc)
	}
}

// CUDA_VISIBLE_DEVICES names NVML indices, so a lost GPU must not shift them.
func TestLostGPUKeepsVisibleIndices(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	overrides := filepath.Join(t.TempDir(), "overrides.yaml")
	require.NoError(t, os.WriteFile(overrides,
		[]byte("version: 1\ndevices:\n  \"1\":\n    failure:\n      mode: lost\n"), 0o600))
	env := []string{
		"LD_LIBRARY_PATH=" + dir,
		"MOCK_NVML_CONFIG=" + filepath.Join(dir, "configs", "mock-nvml-config-t4.yaml"),
		"MOCK_NVML_OVERRIDES=" + overrides,
	}
	healthy := runSmoke(t, append(env[:2:2], "CUDA_VISIBLE_DEVICES=2")...)
	r := runSmoke(t, append(env, "CUDA_VISIBLE_DEVICES=1")...)
	require.Equal(t, "100", r["init"], "the assigned GPU is lost, so nothing is visible")
	r = runSmoke(t, append(env, "CUDA_VISIBLE_DEVICES=2")...)
	require.Equal(t, "1", r["count"])
	require.Equal(t, healthy["bus"], r["bus"], "index 2 is still NVML device 2")
}

// exportedAPI is every CUDA entry point the library may export. A new export
// must be a documented CUDA entry point and be added here.
var exportedAPI = []string{
	"cuCtxCreate_v2", "cuCtxDestroy_v2", "cuCtxGetCurrent", "cuCtxGetDevice",
	"cuCtxSetCurrent", "cuCtxSynchronize", "cuDeviceGet", "cuDeviceGetAttribute",
	"cuDeviceGetCount", "cuDeviceGetName", "cuDeviceGetPCIBusId", "cuDeviceGetUuid",
	"cuDeviceGetUuid_v2", "cuDevicePrimaryCtxRelease_v2", "cuDevicePrimaryCtxRetain",
	"cuDeviceTotalMem_v2", "cuDriverGetVersion", "cuGetErrorName", "cuGetErrorString",
	"cuGetProcAddress", "cuGetProcAddress_v2", "cuInit", "cuMemAlloc_v2", "cuMemFree_v2",
	"cuMemGetInfo_v2", "cuMemcpy", "cuMemcpyDtoD_v2", "cuMemcpyDtoH_v2", "cuMemcpyHtoD_v2",
	"cudaDeviceReset", "cudaDeviceSynchronize", "cudaDriverGetVersion", "cudaFree",
	"cudaGetDevice", "cudaGetDeviceCount", "cudaGetErrorString", "cudaGetLastError",
	"cudaLaunchKernel", "cudaMalloc", "cudaMemcpy", "cudaPeekAtLastError",
	"cudaRuntimeGetVersion", "cudaSetDevice",
}

// Symbols outside the cu* namespace come from the Go toolchain and are not
// part of the API.
func TestExportsOnlyAllowedEntryPoints(t *testing.T) {
	t.Parallel()
	lib := requireBuilt(t, "libcuda.so", "run make -C shims/libcuda")
	out, err := exec.Command("nm", "-D", "--defined-only", lib).Output()
	require.NoError(t, err)

	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if name := f[len(f)-1]; strings.HasPrefix(name, "cu") {
			got = append(got, name)
		}
	}
	require.ElementsMatch(t, exportedAPI, got)
}

func TestDevicesMatchNodeProfile(t *testing.T) {
	t.Parallel()
	dir := mockNVMLDir(t)
	r := runSmoke(t,
		"LD_LIBRARY_PATH="+dir,
		"MOCK_NVML_CONFIG="+filepath.Join(dir, "configs", "mock-nvml-config-gb300.yaml"),
	)

	require.Equal(t, "4", r["count"], "gb300 profile has four GPUs")
	require.Equal(t, "13000", r["version"], "profile cuda_version 13.0")
	require.Equal(t, "NVIDIA GB300 NVL", r["name"])
	require.Equal(t, "0000:4B:00.0", r["bus"], "bus ID of the profile's last GPU")
	require.Equal(t, "b3", r["uuid0"], "GPU-b300b300-... from the profile")
	require.Equal(t, "169", r["sms"], "21632 cores / 128 per SM")
	require.Equal(t, "0,2,null", r["ctx_create_v13"],
		"CUDA 13 cuCtxCreate takes four arguments, which the mock does not export")
}

func TestWithoutNVMLFallsBackToDefaults(t *testing.T) {
	t.Parallel()
	// The loader falls back to the system NVML, so a real driver would answer.
	if out, err := exec.Command("ldconfig", "-p").Output(); err == nil && strings.Contains(string(out), "libnvidia-ml.so.1") {
		t.Skip("host has an NVML library, so the fallback cannot be observed")
	}
	r := runSmoke(t, "LD_LIBRARY_PATH=")

	require.Equal(t, "8", r["count"])
	require.Equal(t, "Mock NVIDIA A100-SXM4-40GB", r["name"])
	require.Equal(t, "ok", r["copies"])
}
