// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package main

/*
#cgo CFLAGS: -D_GNU_SOURCE
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include "cuda_types.h"
#include "mock_ctx.h"

static CUcontext mock_ctx(uintptr_t handle) {
	return (CUcontext)handle;
}

// mock_self_sym resolves a symbol in this library only, so cuGetProcAddress
// never hands back an entry point of another libcuda in the process.
static void *mock_self_sym(const char *name) {
	static void *self;
	if (self == NULL) {
		Dl_info info;
		if (dladdr((void *)mock_self_sym, &info) == 0) {
			return NULL;
		}
		self = dlopen(info.dli_fname, RTLD_LAZY | RTLD_NOLOAD);
		if (self == NULL) {
			return NULL;
		}
	}
	return dlsym(self, name);
}
*/
import "C"

import (
	"unsafe"

	"github.com/NVIDIA/k8s-test-infra/shims/libcuda/engine"
)

// currentCtx is the context bound to the calling thread, 0 for none.
func currentCtx() uintptr {
	return uintptr(C.mock_ctx_get())
}

func cuResult(r engine.CUresult) C.CUresult {
	return C.CUresult(r)
}

// device looks up a device, mapping the engine's error to the C result.
func device(dev C.CUdevice) (engine.DeviceInfo, C.CUresult) {
	d, r := engine.GetEngine().Device(int(dev))
	return d, cuResult(r)
}

// copyCString writes s into a caller buffer of length n, truncating and
// always NUL-terminating as the driver does.
func copyCString(dst *C.char, n C.int, s string) C.CUresult {
	if dst == nil || n <= 0 {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(dst)), int(n))
	k := copy(buf[:len(buf)-1], s)
	buf[k] = 0
	return cuResult(engine.CUDASuccess)
}

// =============================================================================
// Version and device discovery
// =============================================================================

//export cuDriverGetVersion
func cuDriverGetVersion(version *C.int) C.CUresult {
	if version == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	v, _ := engine.GetEngine().DriverGetVersion() // always succeeds
	*version = C.int(v)
	return cuResult(engine.CUDASuccess)
}

//export cuDeviceGetCount
func cuDeviceGetCount(count *C.int) C.CUresult {
	if count == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	n, r := engine.GetEngine().DriverDeviceCount()
	if r == engine.CUDASuccess {
		*count = C.int(n)
	}
	return cuResult(r)
}

//export cuDeviceGet
func cuDeviceGet(dev *C.CUdevice, ordinal C.int) C.CUresult {
	if dev == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	if _, r := device(ordinal); r != 0 {
		return r
	}
	*dev = ordinal
	return cuResult(engine.CUDASuccess)
}

//export cuDeviceGetName
func cuDeviceGetName(name *C.char, length C.int, dev C.CUdevice) C.CUresult {
	d, r := device(dev)
	if r != 0 {
		return r
	}
	return copyCString(name, length, d.Name)
}

//export cuDeviceTotalMem_v2
func cuDeviceTotalMem_v2(bytes *C.size_t, dev C.CUdevice) C.CUresult {
	if bytes == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	d, r := device(dev)
	if r == 0 {
		*bytes = C.size_t(d.TotalMem)
	}
	return r
}

//export cuDeviceGetAttribute
func cuDeviceGetAttribute(pi *C.int, attrib C.CUdevice_attribute, dev C.CUdevice) C.CUresult {
	if pi == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	d, r := device(dev)
	if r != 0 {
		return r
	}
	v, ar := d.Attribute(int(attrib))
	if ar == engine.CUDASuccess {
		*pi = C.int(v)
	}
	return cuResult(ar)
}

//export cuDeviceGetPCIBusId
func cuDeviceGetPCIBusId(busID *C.char, length C.int, dev C.CUdevice) C.CUresult {
	d, r := device(dev)
	if r != 0 {
		return r
	}
	return copyCString(busID, length, d.PCIBusID())
}

//export cuDeviceGetUuid
func cuDeviceGetUuid(uuid *C.CUuuid, dev C.CUdevice) C.CUresult {
	if uuid == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	d, r := device(dev)
	if r != 0 {
		return r
	}
	for i, b := range d.UUID {
		uuid.bytes[i] = C.char(b)
	}
	return cuResult(engine.CUDASuccess)
}

// cuDeviceGetUuid_v2 differs from v1 only for MIG instances, which the
// driver API mock does not expose.
//
//export cuDeviceGetUuid_v2
func cuDeviceGetUuid_v2(uuid *C.CUuuid, dev C.CUdevice) C.CUresult {
	return cuDeviceGetUuid(uuid, dev)
}

// =============================================================================
// Contexts
// =============================================================================

// newCtxHandle allocates a byte so a context handle is a real, unique pointer.
func newCtxHandle() unsafe.Pointer {
	return C.malloc(1)
}

//export cuCtxCreate_v2
func cuCtxCreate_v2(pctx *C.CUcontext, flags C.uint, dev C.CUdevice) C.CUresult {
	if pctx == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	// Scheduling flags change nothing when no kernel runs.
	debugLog("[CUDA] cuCtxCreate(flags=%d, dev=%d)\n", flags, dev)
	h := newCtxHandle()
	if h == nil {
		return cuResult(engine.CUDAErrorOutOfMemory)
	}
	e := engine.GetEngine()
	if r := e.CtxCreate(uintptr(h), int(dev)); r != engine.CUDASuccess {
		C.free(h)
		return cuResult(r)
	}
	// The new context supplants the current one, which a later pop restores.
	if C.mock_ctx_push(C.uintptr_t(uintptr(h))) != 0 {
		e.CtxDestroy(uintptr(h))
		C.free(h)
		return cuResult(engine.CUDAErrorOutOfMemory)
	}
	*pctx = C.CUcontext(h)
	return cuResult(engine.CUDASuccess)
}

//export cuCtxDestroy_v2
func cuCtxDestroy_v2(ctx C.CUcontext) C.CUresult {
	h := uintptr(unsafe.Pointer(ctx))
	r := engine.GetEngine().CtxDestroy(h)
	if r == engine.CUDASuccess {
		// Popping restores the context that was current before it.
		if currentCtx() == h {
			C.mock_ctx_pop()
		}
		C.free(unsafe.Pointer(ctx))
	}
	return cuResult(r)
}

//export cuCtxSetCurrent
func cuCtxSetCurrent(ctx C.CUcontext) C.CUresult {
	h := uintptr(unsafe.Pointer(ctx))
	if h != 0 {
		if _, r := engine.GetEngine().CtxDevice(h); r != engine.CUDASuccess {
			return cuResult(r)
		}
	}
	C.mock_ctx_set(C.uintptr_t(h))
	return cuResult(engine.CUDASuccess)
}

//export cuCtxGetCurrent
func cuCtxGetCurrent(pctx *C.CUcontext) C.CUresult {
	if pctx == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	*pctx = C.mock_ctx(C.uintptr_t(currentCtx()))
	return cuResult(engine.CUDASuccess)
}

//export cuCtxGetDevice
func cuCtxGetDevice(dev *C.CUdevice) C.CUresult {
	if dev == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	d, r := engine.GetEngine().CtxDevice(currentCtx())
	if r == engine.CUDASuccess {
		*dev = C.CUdevice(d)
	}
	return cuResult(r)
}

// cuCtxSynchronize succeeds at once: the mock runs no asynchronous work.
//
//export cuCtxSynchronize
func cuCtxSynchronize() C.CUresult {
	return cuResult(engine.CUDASuccess)
}

//export cuDevicePrimaryCtxRetain
func cuDevicePrimaryCtxRetain(pctx *C.CUcontext, dev C.CUdevice) C.CUresult {
	if pctx == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	h := newCtxHandle()
	if h == nil {
		return cuResult(engine.CUDAErrorOutOfMemory)
	}
	got, taken, r := engine.GetEngine().PrimaryCtxRetain(int(dev), uintptr(h))
	if !taken {
		C.free(h)
	}
	if r == engine.CUDASuccess {
		*pctx = C.mock_ctx(C.uintptr_t(got))
	}
	return cuResult(r)
}

//export cuDevicePrimaryCtxRelease_v2
func cuDevicePrimaryCtxRelease_v2(dev C.CUdevice) C.CUresult {
	return cuResult(engine.GetEngine().PrimaryCtxRelease(int(dev)))
}

// =============================================================================
// Memory
// =============================================================================

// Device memory is an opaque address range: it is counted against the device
// budget and range-checked, but holds no bytes, so the node spends no RAM on it.
//
//export cuMemAlloc_v2
func cuMemAlloc_v2(dptr *C.CUdeviceptr, size C.size_t) C.CUresult {
	if dptr == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	p, r := engine.GetEngine().MemAlloc(currentCtx(), uint64(size))
	if r == engine.CUDASuccess {
		*dptr = C.CUdeviceptr(p)
	}
	return cuResult(r)
}

//export cuMemFree_v2
func cuMemFree_v2(dptr C.CUdeviceptr) C.CUresult {
	if err := engine.GetEngine().Free(uintptr(dptr)); err != engine.CudaSuccess {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	return cuResult(engine.CUDASuccess)
}

//export cuMemGetInfo_v2
func cuMemGetInfo_v2(free, total *C.size_t) C.CUresult {
	if free == nil || total == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	f, t, r := engine.GetEngine().MemGetInfo(currentCtx())
	if r == engine.CUDASuccess {
		*free, *total = C.size_t(f), C.size_t(t)
	}
	return cuResult(r)
}

func checkDev(ptr C.CUdeviceptr, n C.size_t) engine.CUresult {
	return engine.GetEngine().CheckRange(uintptr(ptr), uint64(n))
}

//export cuMemcpyHtoD_v2
func cuMemcpyHtoD_v2(dst C.CUdeviceptr, src unsafe.Pointer, n C.size_t) C.CUresult {
	if src == nil || checkDev(dst, n) != engine.CUDASuccess {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	return cuResult(engine.CUDASuccess)
}

//export cuMemcpyDtoH_v2
func cuMemcpyDtoH_v2(dst unsafe.Pointer, src C.CUdeviceptr, n C.size_t) C.CUresult {
	if dst == nil || checkDev(src, n) != engine.CUDASuccess {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	return cuResult(engine.CUDASuccess)
}

//export cuMemcpyDtoD_v2
func cuMemcpyDtoD_v2(dst, src C.CUdeviceptr, n C.size_t) C.CUresult {
	if checkDev(dst, n) != engine.CUDASuccess || checkDev(src, n) != engine.CUDASuccess {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	return cuResult(engine.CUDASuccess)
}

// cuMemcpy takes unified addresses, which may be host or device memory, so
// only a pointer into an allocation is held to its bounds. Like the other
// copies it validates its arguments and moves no data.
//
//export cuMemcpy
func cuMemcpy(dst, src C.CUdeviceptr, n C.size_t) C.CUresult {
	e := engine.GetEngine()
	if dst == 0 || src == 0 ||
		e.CheckUnified(uintptr(dst), uint64(n)) != engine.CUDASuccess ||
		e.CheckUnified(uintptr(src), uint64(n)) != engine.CUDASuccess {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	return cuResult(engine.CUDASuccess)
}

// =============================================================================
// Errors and entry-point lookup
// =============================================================================

//export cuGetErrorName
func cuGetErrorName(err C.CUresult, pStr **C.char) C.CUresult {
	if pStr == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	s, ok := engine.DriverErrorName(engine.CUresult(err))
	if !ok {
		*pStr = nil
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	*pStr = internCString(s)
	return cuResult(engine.CUDASuccess)
}

//export cuGetErrorString
func cuGetErrorString(err C.CUresult, pStr **C.char) C.CUresult {
	if pStr == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	s, ok := engine.DriverErrorString(engine.CUresult(err))
	if !ok {
		*pStr = nil
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	*pStr = internCString(s)
	return cuResult(engine.CUDASuccess)
}

// Values of CUdriverProcAddressQueryResult, from
// https://docs.nvidia.com/cuda/cuda-driver-api/group__CUDA__TYPES.html
const (
	procAddressSuccess             = 0
	procAddressSymbolNotFound      = 1
	procAddressVersionInsufficient = 2
)

// v2Since is the CUDA version that switched a name to its "_v2" ABI, for the
// names this library exports in both forms with different signatures.
var v2Since = map[string]C.int{
	"cuGetProcAddress": 12000,
	"cuDeviceGetUuid":  11040,
}

// unsupportedSince is the CUDA version from which a name means an ABI this
// library does not export. CUDA 13 documents cuCtxCreate with four arguments
// (https://docs.nvidia.com/cuda/cuda-driver-api/group__CUDA__CTX.html), and
// only the three-argument cuCtxCreate_v2 is here.
var unsupportedSince = map[string]C.int{
	"cuCtxCreate": 13000,
}

// cuGetProcAddress resolves a driver entry point in this library. Callers ask
// for the base name and get the ABI of the CUDA version they were built for:
// "<name>_v2" wins over "<name>" unless v2Since says the caller predates it.
// As documented in
// https://docs.nvidia.com/cuda/cuda-driver-api/group__CUDA__DRIVER__ENTRY__POINT.html
// a symbol it cannot give returns CUDA_SUCCESS with pfn NULL and the reason in
// symbolStatus. Per-thread-stream flags are not modelled.
//
//export cuGetProcAddress
func cuGetProcAddress(symbol *C.char, pfn *unsafe.Pointer, cudaVersion C.int, flags C.cuuint64_t) C.CUresult {
	return cuGetProcAddress_v2(symbol, pfn, cudaVersion, flags, nil)
}

//export cuGetProcAddress_v2
func cuGetProcAddress_v2(
	symbol *C.char, pfn *unsafe.Pointer, cudaVersion C.int, flags C.cuuint64_t, symbolStatus *C.int,
) C.CUresult {
	debugLog("[CUDA] cuGetProcAddress(version=%d, flags=%d)\n", cudaVersion, flags)
	if symbol == nil || pfn == nil {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	if v, _ := engine.GetEngine().DriverGetVersion(); int(cudaVersion) > v {
		return cuResult(engine.CUDAErrorInvalidValue)
	}
	name := C.GoString(symbol)
	p, status := resolveProc(name, cudaVersion)
	*pfn = p
	debugLog("[CUDA] cuGetProcAddress(%s) -> status %d\n", name, status)
	if symbolStatus != nil {
		*symbolStatus = status
	}
	return cuResult(engine.CUDASuccess)
}

// resolveProc finds name's entry point for a caller built for cudaVersion.
func resolveProc(name string, cudaVersion C.int) (unsafe.Pointer, C.int) {
	if since, ok := unsupportedSince[name]; ok && cudaVersion >= since {
		return nil, procAddressVersionInsufficient
	}
	candidates := []string{name + "_v2", name}
	if since, ok := v2Since[name]; ok && cudaVersion < since {
		candidates = candidates[1:]
	}
	for _, candidate := range candidates {
		cs := C.CString(candidate)
		p := C.mock_self_sym(cs)
		C.free(unsafe.Pointer(cs))
		if p != nil {
			return p, procAddressSuccess
		}
	}
	return nil, procAddressSymbolNotFound
}
