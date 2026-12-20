// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// The driver binds the current context to the calling CPU thread, so the
// bridge keeps it in a C thread-local and passes it to the calls below.

// Device returns a device's properties; the driver API fails before cuInit.
func (e *Engine) Device(index int) (DeviceInfo, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(index); r != CUDASuccess {
		return DeviceInfo{}, r
	}
	return e.devices[index], CUDASuccess
}

// DriverDeviceCount is cuDeviceGetCount: the device count, after cuInit.
func (e *Engine) DriverDeviceCount() (int, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.initialized {
		return 0, CUDAErrorNotInitialized
	}
	return len(e.devices), CUDASuccess
}

// CtxCreate registers handle as a new context on dev. The bridge owns the
// handle's memory so it is a valid pointer for callers.
func (e *Engine) CtxCreate(handle uintptr, dev int) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(dev); r != CUDASuccess {
		return r
	}
	e.contexts[handle] = dev
	return CUDASuccess
}

// CtxDestroy drops a context created by CtxCreate together with the memory
// allocated in it, as the driver does.
func (e *Engine) CtxDestroy(handle uintptr) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.contexts[handle]; !ok || e.isPrimaryLocked(handle) {
		return CUDAErrorInvalidContext
	}
	delete(e.contexts, handle)
	e.dropAllocationsLocked(handle)
	return CUDASuccess
}

// CtxDevice returns the device of a context; handle 0 means none is bound.
func (e *Engine) CtxDevice(handle uintptr) (int, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ctxDeviceLocked(handle)
}

// PrimaryCtxRetain returns dev's primary context, registering newHandle the
// first time. It reports whether newHandle was taken so the bridge can free
// an unused one.
func (e *Engine) PrimaryCtxRetain(dev int, newHandle uintptr) (uintptr, bool, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(dev); r != CUDASuccess {
		return 0, false, r
	}
	p, ok := e.primary[dev]
	taken := !ok
	if taken {
		p.handle = newHandle
		e.contexts[newHandle] = dev
	}
	p.refs++
	e.primary[dev] = p
	return p.handle, taken, CUDASuccess
}

// PrimaryCtxRelease drops one reference to dev's primary context. The last
// release resets it as the driver does, dropping the memory allocated in it.
// The handle stays registered, so a caller still holding it does not see a
// dangling pointer.
func (e *Engine) PrimaryCtxRelease(dev int) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(dev); r != CUDASuccess {
		return r
	}
	p, ok := e.primary[dev]
	if !ok || p.refs == 0 {
		return CUDAErrorInvalidContext
	}
	p.refs--
	e.primary[dev] = p
	if p.refs == 0 {
		e.dropAllocationsLocked(p.handle)
	}
	return CUDASuccess
}

// MemAlloc is cuMemAlloc: an opaque device address in ctx's device budget.
func (e *Engine) MemAlloc(ctx uintptr, size uint64) (uintptr, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, r := e.ctxDeviceLocked(ctx)
	if r != CUDASuccess {
		return 0, r
	}
	if size == 0 {
		return 0, CUDAErrorInvalidValue
	}
	ptr, ok := e.allocLocked(dev, ctx, size)
	if !ok {
		return 0, CUDAErrorOutOfMemory
	}
	return ptr, CUDASuccess
}

func (e *Engine) dropAllocationsLocked(handle uintptr) {
	for ptr, a := range e.allocations {
		if a.Ctx == handle {
			delete(e.allocations, ptr)
		}
	}
}

// CheckRange reports whether [ptr, ptr+n) lies inside one allocation, so a
// copy through a device pointer is held to what the mock handed out.
func (e *Engine) CheckRange(ptr uintptr, n uint64) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	// shortcut: linear scan over allocations, fine for test workloads; index
	// by address if a workload holds thousands of live allocations.
	if a, ok := e.allocationAtLocked(ptr); ok && n <= a.Size-uint64(ptr-a.Ptr) {
		return CUDASuccess
	}
	return CUDAErrorInvalidValue
}

// CheckUnified is CheckRange for a unified address: a pointer into an
// allocation must stay inside it, and any other pointer is host memory.
func (e *Engine) CheckUnified(ptr uintptr, n uint64) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a, ok := e.allocationAtLocked(ptr); ok && n > a.Size-uint64(ptr-a.Ptr) {
		return CUDAErrorInvalidValue
	}
	return CUDASuccess
}

func (e *Engine) allocationAtLocked(ptr uintptr) (AllocationInfo, bool) {
	for base, a := range e.allocations {
		if ptr >= base && uint64(ptr-base) < a.Size {
			return a, true
		}
	}
	return AllocationInfo{}, false
}

// MemGetInfo returns free and total memory of ctx's device.
func (e *Engine) MemGetInfo(ctx uintptr) (free, total uint64, r CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	dev, r := e.ctxDeviceLocked(ctx)
	if r != CUDASuccess {
		return 0, 0, r
	}
	total = e.devices[dev].TotalMem
	return total - e.usedLocked(dev), total, CUDASuccess
}

func (e *Engine) checkDeviceLocked(dev int) CUresult {
	if !e.initialized {
		return CUDAErrorNotInitialized
	}
	if dev < 0 || dev >= len(e.devices) {
		return CUDAErrorInvalidDevice
	}
	return CUDASuccess
}

func (e *Engine) ctxDeviceLocked(handle uintptr) (int, CUresult) {
	if !e.initialized {
		return 0, CUDAErrorNotInitialized
	}
	dev, ok := e.contexts[handle]
	if !ok {
		return 0, CUDAErrorInvalidContext
	}
	return dev, CUDASuccess
}

func (e *Engine) isPrimaryLocked(handle uintptr) bool {
	for _, p := range e.primary {
		if p.handle == handle {
			return true
		}
	}
	return false
}

func (e *Engine) usedLocked(dev int) uint64 {
	var used uint64
	for _, a := range e.allocations {
		if a.DeviceID == dev {
			used += a.Size
		}
	}
	return used
}
