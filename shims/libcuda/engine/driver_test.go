// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

var testGPU = DeviceInfo{
	Name:     "NVIDIA H100 80GB HBM3",
	UUID:     [16]byte{0x01, 0x00, 0x01, 0x00, 15: 0x07},
	TotalMem: 80 << 30,
	CCMajor:  9,
	SMCount:  132,
	Bus:      0x1a,
}

func twoGPUs() ([]DeviceInfo, int, error) {
	second := testGPU
	second.Bus = 0x40
	return []DeviceInfo{testGPU, second}, 13000, nil
}

func newInitEngine(t *testing.T, src DeviceSource) *Engine {
	t.Helper()
	e := newEngine(src)
	require.Equal(t, CudaSuccess, e.Init(0))
	return e
}

func TestDevicesComeFromSource(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)

	n, r := e.DriverDeviceCount()
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, 2, n)
	d, r := e.Device(1)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, "NVIDIA H100 80GB HBM3", d.Name)
	require.Equal(t, "0000:40:00.0", d.PCIBusID())

	ver, _ := e.DriverGetVersion()
	require.Equal(t, 13000, ver, "the source's CUDA version wins over the default")
}

func TestSourceFailureFallsBackToDefaults(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, func() ([]DeviceInfo, int, error) {
		return nil, 0, errors.New("no NVML")
	})

	n, _ := e.DriverDeviceCount()
	require.Equal(t, DefaultDeviceCount, n)
	d, r := e.Device(DefaultDeviceCount - 1)
	require.Equal(t, CUDASuccess, r)
	require.NotEqual(t, [16]byte{}, d.UUID)
	ver, _ := e.DriverGetVersion()
	require.Equal(t, DefaultDriverVersion, ver)
}

func TestCudaNumDevicesOverride(t *testing.T) {
	t.Setenv("MOCK_CUDA_NUM_DEVICES", "3")
	e := newInitEngine(t, twoGPUs)

	n, _ := e.DriverDeviceCount()
	require.Equal(t, 3, n, "the override grows the set past the source")
	d, _ := e.Device(2)
	require.NotEqual(t, testGPU.UUID, d.UUID)
}

func TestDriverAPIRequiresInit(t *testing.T) {
	t.Parallel()
	e := newEngine(twoGPUs)

	_, r := e.DriverDeviceCount()
	require.Equal(t, CUDAErrorNotInitialized, r)
	_, r = e.Device(0)
	require.Equal(t, CUDAErrorNotInitialized, r)
}

func TestDeviceOutOfRange(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	_, r := e.Device(2)
	require.Equal(t, CUDAErrorInvalidDevice, r)
	_, r = e.Device(-1)
	require.Equal(t, CUDAErrorInvalidDevice, r)
}

func TestAttributes(t *testing.T) {
	t.Parallel()
	for attr, want := range map[int]int{
		attrMultiprocessorCount:   132,
		attrComputeCapabilityMajr: 9,
		attrComputeCapabilityMinr: 0,
		attrPCIBusID:              0x1a,
		attrWarpSize:              32,
		attrUnifiedAddressing:     1,
		100:                       0, // not modelled reads as absent
	} {
		got, r := testGPU.Attribute(attr)
		require.Equal(t, CUDASuccess, r, "attr %d", attr)
		require.Equal(t, want, got, "attr %d", attr)
	}
	_, r := testGPU.Attribute(0)
	require.Equal(t, CUDAErrorInvalidValue, r)
	_, r = testGPU.Attribute(attrLimit)
	require.Equal(t, CUDAErrorInvalidValue, r)
}

func TestSMCount(t *testing.T) {
	t.Parallel()
	require.Equal(t, 108, SMCount(6912, 8, 0), "A100: 64 cores per SM")
	require.Equal(t, 132, SMCount(16896, 9, 0), "H100: 128 cores per SM")
	require.Equal(t, 108, SMCount(0, 8, 0), "no core count falls back to A100")
}

func TestContextLifecycle(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)

	require.Equal(t, CUDASuccess, e.CtxCreate(0x100, 1))
	require.Equal(t, uintptr(0x100), e.CtxCurrent())
	dev, r := e.CtxDevice()
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, 1, dev)

	require.Equal(t, CudaSuccess, e.TrackAllocation(0x10000, 256))
	freed, r := e.CtxDestroy(0x100)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, []uintptr{0x10000}, freed, "memory allocated in the context goes with it")
	require.Zero(t, e.AllocationCount())
	require.Zero(t, e.CtxCurrent())
	_, r = e.CtxDestroy(0x100)
	require.Equal(t, CUDAErrorInvalidContext, r)
	require.Equal(t, CUDAErrorInvalidContext, e.CtxSetCurrent(0x100))
	require.Equal(t, CUDAErrorInvalidDevice, e.CtxCreate(0x200, 2))
}

func TestPrimaryContextIsShared(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)

	h1, taken, r := e.PrimaryCtxRetain(1, 0x100)
	require.Equal(t, CUDASuccess, r)
	require.True(t, taken)
	h2, taken, _ := e.PrimaryCtxRetain(1, 0x200)
	require.False(t, taken, "second retain must reuse the first handle")
	require.Equal(t, h1, h2)

	_, r = e.CtxDestroy(h1)
	require.Equal(t, CUDAErrorInvalidContext, r, "primary context is not destroyable")
	require.Equal(t, CUDASuccess, e.CtxSetCurrent(h1))
	require.Equal(t, CudaSuccess, e.TrackAllocation(0x10000, 256))

	freed, r := e.PrimaryCtxRelease(1)
	require.Equal(t, CUDASuccess, r)
	require.Empty(t, freed, "memory stays while a reference remains")
	freed, r = e.PrimaryCtxRelease(1)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, []uintptr{0x10000}, freed, "the last release resets the context")
	_, r = e.PrimaryCtxRelease(1)
	require.Equal(t, CUDAErrorInvalidContext, r)
}

func TestCheckRange(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	require.Equal(t, CudaSuccess, e.TrackAllocation(0x10000, 256))

	require.Equal(t, CUDASuccess, e.CheckRange(0x10000, 256))
	require.Equal(t, CUDASuccess, e.CheckRange(0x10080, 128))
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(0x10080, 129), "runs past the allocation")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(0x20000, 1), "not allocated")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(0x10001, ^uint64(0)), "length must not wrap")

	require.Equal(t, CUDASuccess, e.CheckUnified(0x20000, 1<<20), "host memory is not checked")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckUnified(0x10080, 129), "device range still is")
}

func TestMemGetInfoAndOutOfMemory(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	const total = uint64(80 << 30)

	require.Equal(t, CudaSuccess, e.TrackAllocation(0x10000, 1<<30))
	free, tot, r := e.MemGetInfo()
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, total, tot)
	require.Equal(t, total-(1<<30), free)

	require.Equal(t, CudaErrorMemoryAllocation, e.TrackAllocation(0x20000, total), "exceeds what is left")
	require.True(t, e.Fits(total-(1<<30)))
	require.False(t, e.Fits(total-(1<<30)+1), "checked before the host is asked for memory")
}

func TestMemcpyRejectsUnknownDirection(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	require.Equal(t, CudaErrorInvalidMemcpyDirection, e.Memcpy(CudaMemcpyKind(5)))
	require.Equal(t, CudaSuccess, e.Memcpy(CudaMemcpyDeviceToDevice))
}

func TestParseUUID(t *testing.T) {
	t.Parallel()
	u, err := ParseUUID("GPU-4d4f434b-0000-0000-0000-0000000000ff")
	require.NoError(t, err)
	require.Equal(t, byte(0xff), u[15])

	_, err = ParseUUID("GPU-1234")
	require.Error(t, err)
}
