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

	require.Equal(t, "3", r["before_init"], "CUDA_ERROR_NOT_INITIALIZED before cuInit")
	require.Equal(t, "ok", r["roundtrip"], "host -> device -> device -> host keeps the data")
	require.Equal(t, "8192", r["used"], "two 4 KiB allocations")
	require.Equal(t, "1", r["overrun"], "a copy past an allocation is rejected")
	require.Equal(t, "CUDA_ERROR_INVALID_VALUE", r["overrun_name"])
	require.Equal(t, "ok", r["proc_alloc"], "cuGetProcAddress resolves cuMemAlloc to the _v2 entry point")
	require.Equal(t, "500", r["missing_proc"], "CUDA_ERROR_NOT_FOUND for an unknown symbol")
	require.Equal(t, "ok", r["proc_v1"], "a CUDA 11 caller gets the four-argument cuGetProcAddress")
	require.Equal(t, "1", r["unified_overrun"], "cuMemcpy holds a device pointer to its allocation")
	require.Equal(t, "0", r["ctx_leak"], "destroying a context frees its memory")
	require.Equal(t, "0", r["primary_leak"], "the last primary-context release frees its memory")
	require.Equal(t, "2", r["over_budget"], "CUDA_ERROR_OUT_OF_MEMORY past the device budget")
	require.Equal(t, "2", r["host_oom"], "CUDA_ERROR_OUT_OF_MEMORY when the host refuses, not an abort")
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
	require.Equal(t, "ok", r["roundtrip"])
}
