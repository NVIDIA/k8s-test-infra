// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

// The driver API keeps a current context per thread. The mock keeps one per
// process, which is what single-threaded test workloads observe.

// Device returns a device's properties; the driver API fails before cuInit.
func (e *Engine) Device(index int) (DeviceInfo, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.initialized {
		return DeviceInfo{}, CUDAErrorNotInitialized
	}
	if index < 0 || index >= len(e.devices) {
		return DeviceInfo{}, CUDAErrorInvalidDevice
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

// CtxCreate registers handle as a new context on dev and makes it current.
// The bridge owns the handle's memory so it is a valid pointer for callers.
func (e *Engine) CtxCreate(handle uintptr, dev int) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(dev); r != CUDASuccess {
		return r
	}
	e.contexts[handle] = dev
	e.setCurrentLocked(handle, dev)
	return CUDASuccess
}

// CtxDestroy drops a context created by CtxCreate together with the memory
// allocated in it, as the driver does. It returns those pointers so the bridge
// can release the host memory behind them.
func (e *Engine) CtxDestroy(handle uintptr) ([]uintptr, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.contexts[handle]; !ok || e.isPrimaryLocked(handle) {
		return nil, CUDAErrorInvalidContext
	}
	delete(e.contexts, handle)
	if e.currentCtx == handle {
		e.currentCtx = 0
	}
	return e.dropAllocationsLocked(handle), CUDASuccess
}

// CtxSetCurrent binds a context, or unbinds with handle 0.
func (e *Engine) CtxSetCurrent(handle uintptr) CUresult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if handle == 0 {
		e.currentCtx = 0
		return CUDASuccess
	}
	dev, ok := e.contexts[handle]
	if !ok {
		return CUDAErrorInvalidContext
	}
	e.setCurrentLocked(handle, dev)
	return CUDASuccess
}

// CtxCurrent returns the bound context handle, 0 when none is bound.
func (e *Engine) CtxCurrent() uintptr {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.currentCtx
}

// CtxDevice returns the device of the bound context.
func (e *Engine) CtxDevice() (int, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.currentCtx == 0 {
		return 0, CUDAErrorInvalidContext
	}
	return e.contexts[e.currentCtx], CUDASuccess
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
// release resets it as the driver does, dropping the memory allocated in it,
// which it returns for the bridge to free. The handle stays registered, so a
// caller still holding it does not see a dangling pointer.
func (e *Engine) PrimaryCtxRelease(dev int) ([]uintptr, CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(dev); r != CUDASuccess {
		return nil, r
	}
	p, ok := e.primary[dev]
	if !ok || p.refs == 0 {
		return nil, CUDAErrorInvalidContext
	}
	p.refs--
	e.primary[dev] = p
	if p.refs > 0 {
		return nil, CUDASuccess
	}
	return e.dropAllocationsLocked(p.handle), CUDASuccess
}

// dropAllocationsLocked untracks the memory allocated in a context and
// returns it.
func (e *Engine) dropAllocationsLocked(handle uintptr) []uintptr {
	var freed []uintptr
	for ptr, a := range e.allocations {
		if a.Ctx == handle {
			delete(e.allocations, ptr)
			freed = append(freed, ptr)
		}
	}
	return freed
}

// CheckRange reports whether [ptr, ptr+n) lies inside one allocation, so a
// copy through a device pointer never touches memory the mock did not hand out.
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

// allocationAtLocked finds the allocation that contains ptr.
func (e *Engine) allocationAtLocked(ptr uintptr) (AllocationInfo, bool) {
	for base, a := range e.allocations {
		if ptr >= base && uint64(ptr-base) < a.Size {
			return a, true
		}
	}
	return AllocationInfo{}, false
}

// MemGetInfo returns free and total memory of the current device.
func (e *Engine) MemGetInfo() (free, total uint64, r CUresult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.checkDeviceLocked(e.currentDevice); r != CUDASuccess {
		return 0, 0, r
	}
	total = e.devices[e.currentDevice].TotalMem
	return total - e.usedLocked(e.currentDevice), total, CUDASuccess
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

func (e *Engine) setCurrentLocked(handle uintptr, dev int) {
	e.currentCtx = handle
	e.currentDevice = dev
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
