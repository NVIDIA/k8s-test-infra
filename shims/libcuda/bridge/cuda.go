// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package main provides CUDA Runtime/Driver API bridge functions.
// Built as a c-shared library to produce libcuda.so.1.
package main

/*
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include "cuda_types.h"

// Device addresses are integers with nothing behind them; the cast stays in C.
static void *mock_dev_ptr(uintptr_t p) { return (void *)p; }
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/k8s-test-infra/shims/libcuda/engine"
)

// =============================================================================
// Initialization
// =============================================================================

//export cuInit
func cuInit(flags C.uint) C.CUresult {
	return C.CUresult(engine.GetEngine().Init(uint(flags)))
}

//export cudaDriverGetVersion
func cudaDriverGetVersion(driverVersion *C.int) C.cudaError_t {
	if driverVersion == nil {
		return C.cudaErrorInvalidValue
	}
	ver, err := engine.GetEngine().DriverGetVersion()
	if err != engine.CudaSuccess {
		return toCudaError(err)
	}
	*driverVersion = C.int(ver)
	return C.cudaSuccess
}

// =============================================================================
// Device Management
// =============================================================================

//export cudaGetDeviceCount
func cudaGetDeviceCount(count *C.int) C.cudaError_t {
	if count == nil {
		return C.cudaErrorInvalidValue
	}
	c, err := engine.GetEngine().GetDeviceCount()
	if err != engine.CudaSuccess {
		return toCudaError(err)
	}
	*count = C.int(c)
	return C.cudaSuccess
}

//export cudaSetDevice
func cudaSetDevice(device C.int) C.cudaError_t {
	return toCudaError(engine.GetEngine().SetDevice(int(device)))
}

// =============================================================================
// Memory Management
// =============================================================================

//export cudaMalloc
func cudaMalloc(devPtr *unsafe.Pointer, size C.size_t) C.cudaError_t {
	if devPtr == nil {
		return C.cudaErrorInvalidValue
	}
	// The runtime works in the context current to the thread when there is
	// one; otherwise in the current device, standing in for its primary context.
	e := engine.GetEngine()
	if ctx := currentCtx(); ctx != 0 {
		ptr, r := e.MemAlloc(ctx, uint64(size))
		if r != engine.CUDASuccess {
			// MemAlloc's codes (1, 2, 3, 201) have the same values in cudaError_t.
			return C.cudaError_t(r)
		}
		*devPtr = C.mock_dev_ptr(C.uintptr_t(ptr))
		return C.cudaSuccess
	}
	ptr, err := e.Malloc(uint64(size))
	if err != engine.CudaSuccess {
		return toCudaError(err)
	}
	*devPtr = C.mock_dev_ptr(C.uintptr_t(ptr))
	return C.cudaSuccess
}

//export cudaFree
func cudaFree(devPtr unsafe.Pointer) C.cudaError_t {
	return toCudaError(engine.GetEngine().Free(uintptr(devPtr)))
}

//export cudaMemcpy
func cudaMemcpy(dst unsafe.Pointer, src unsafe.Pointer, count C.size_t, kind C.cudaMemcpyKind) C.cudaError_t {
	if count == 0 {
		return C.cudaSuccess
	}
	if err := engine.GetEngine().Memcpy(engine.CudaMemcpyKind(kind)); err != engine.CudaSuccess {
		return toCudaError(err)
	}
	if dst == nil || src == nil || !cudaMemcpyInBounds(dst, src, uint64(count), engine.CudaMemcpyKind(kind)) {
		return C.cudaErrorInvalidValue
	}
	// Only a host-to-host copy moves data; device memory holds no bytes.
	if kind == C.cudaMemcpyHostToHost {
		C.memcpy(dst, src, count)
	}
	return C.cudaSuccess
}

// cudaMemcpyInBounds holds the device side of a copy, as kind names it, to
// its allocation.
func cudaMemcpyInBounds(dst, src unsafe.Pointer, n uint64, kind engine.CudaMemcpyKind) bool {
	e := engine.GetEngine()
	dev := func(p unsafe.Pointer) bool { return e.CheckRange(uintptr(p), n) == engine.CUDASuccess }
	unified := func(p unsafe.Pointer) bool { return e.CheckUnified(uintptr(p), n) == engine.CUDASuccess }
	switch kind {
	case engine.CudaMemcpyHostToDevice:
		return dev(dst)
	case engine.CudaMemcpyDeviceToHost:
		return dev(src)
	case engine.CudaMemcpyDeviceToDevice:
		return dev(dst) && dev(src)
	case engine.CudaMemcpyDefault:
		return unified(dst) && unified(src)
	default:
		return true
	}
}

// =============================================================================
// Execution
// =============================================================================

//
//export cudaLaunchKernel
//nolint:revive // cgo //export requires distinct param names for the generated C header; the mock ignores the launch args and just marks a synchronous no-op success
func cudaLaunchKernel(
	funcPtr unsafe.Pointer,
	gridDim C.dim3,
	blockDim C.dim3,
	args *unsafe.Pointer,
	sharedMem C.size_t,
	stream C.cudaStream_t,
) C.cudaError_t {
	return toCudaError(engine.GetEngine().LaunchKernel())
}

//export cudaDeviceSynchronize
func cudaDeviceSynchronize() C.cudaError_t {
	return toCudaError(engine.GetEngine().DeviceSynchronize())
}

// =============================================================================
// Error Handling
// =============================================================================

//export cudaGetErrorString
func cudaGetErrorString(err C.cudaError_t) *C.char {
	return errStrings.get(engine.CudaError(err))
}

//export cudaGetLastError
func cudaGetLastError() C.cudaError_t {
	return C.cudaSuccess
}

//export cudaPeekAtLastError
func cudaPeekAtLastError() C.cudaError_t {
	return C.cudaSuccess
}

// =============================================================================
// Additional stubs commonly needed by GPU Operator Validator
// =============================================================================

//export cudaGetDevice
func cudaGetDevice(device *C.int) C.cudaError_t {
	if device == nil {
		return C.cudaErrorInvalidValue
	}
	d, err := engine.GetEngine().GetDevice()
	if err != engine.CudaSuccess {
		return toCudaError(err)
	}
	*device = C.int(d)
	return C.cudaSuccess
}

//export cudaDeviceReset
func cudaDeviceReset() C.cudaError_t {
	return C.cudaSuccess
}

//export cudaRuntimeGetVersion
func cudaRuntimeGetVersion(runtimeVersion *C.int) C.cudaError_t {
	if runtimeVersion == nil {
		return C.cudaErrorInvalidValue
	}
	// Return same as driver version for simplicity
	ver, err := engine.GetEngine().DriverGetVersion()
	if err != engine.CudaSuccess {
		return toCudaError(err)
	}
	*runtimeVersion = C.int(ver)
	return C.cudaSuccess
}
