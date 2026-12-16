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
	require.Equal(t, 40, SMCount(2560, 7, 5), "T4: 64 cores per SM")
	require.Equal(t, 132, SMCount(16896, 9, 0), "H100: 128 cores per SM")
	require.Equal(t, 108, SMCount(0, 8, 0), "no core count falls back to A100")
}

func TestHostMappedAndManagedMemoryAbsent(t *testing.T) {
	t.Parallel()
	for _, attr := range []int{19, 83} {
		v, r := testGPU.Attribute(attr)
		require.Equal(t, CUDASuccess, r)
		require.Zero(t, v, "attr %d: no entry point backs it", attr)
	}
}

func TestInitWithoutDevices(t *testing.T) {
	t.Parallel()
	e := newEngine(func() ([]DeviceInfo, int, error) { return []DeviceInfo{}, 13000, nil })
	require.Equal(t, CudaErrorNoDevice, e.Init(0))
	_, r := e.DriverDeviceCount()
	require.Equal(t, CUDAErrorNotInitialized, r, "a failed cuInit leaves the driver uninitialized")
}

func TestCudaVisibleDevices(t *testing.T) {
	third := testGPU
	third.Bus = 0x80
	third.UUID[15] = 0x09
	src := func() ([]DeviceInfo, int, error) {
		devs, v, err := twoGPUs()
		return append(devs, third), v, err
	}
	for list, want := range map[string][]uint32{
		"2,0":                    {0x80, 0x1a},
		"0,7,1":                  {0x1a},
		"1,1":                    {0x40},
		"":                       {},
		FormatUUID(third.UUID):   {0x80},
		"GPU-01000100,1":         {}, // ambiguous prefix
		"GPU-01000100-0000-0000": {},
	} {
		t.Run(list, func(t *testing.T) {
			t.Setenv("CUDA_VISIBLE_DEVICES", list)
			e := newEngine(src)
			n, _ := e.GetDeviceCount()
			require.Len(t, want, n)
			if n == 0 {
				return
			}
			require.Equal(t, CudaSuccess, e.Init(0))
			for i, bus := range want {
				d, _ := e.Device(i)
				require.Equal(t, bus, d.Bus, "ordinal %d", i)
			}
		})
	}
}

func TestLostGPUKeepsItsIndex(t *testing.T) {
	src := func() ([]DeviceInfo, int, error) {
		devs, v, err := twoGPUs()
		third := testGPU
		third.Bus = 0x80
		return []DeviceInfo{devs[0], {Lost: true}, third}, v, err
	}
	for list, want := range map[string][]uint32{
		"1":   {},
		"2":   {0x80},
		"2,1": {0x80},
	} {
		t.Run(list, func(t *testing.T) {
			t.Setenv("CUDA_VISIBLE_DEVICES", list)
			e := newEngine(src)
			n, _ := e.GetDeviceCount()
			require.Len(t, want, n, "a lost GPU is selected by its own index, then left out")
			for i, bus := range want {
				require.Equal(t, bus, e.devices[i].Bus)
			}
		})
	}
	t.Run("unset", func(t *testing.T) {
		e := newEngine(src)
		n, _ := e.GetDeviceCount()
		require.Equal(t, 2, n)
	})
}

func TestContextLifecycle(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)

	require.Equal(t, CUDASuccess, e.CtxCreate(0x100, 1))
	dev, r := e.CtxDevice(0x100)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, 1, dev)

	_, r = e.MemAlloc(0x100, 256)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, CUDASuccess, e.CtxDestroy(0x100))
	require.Zero(t, e.AllocationCount(), "memory allocated in the context goes with it")
	require.Equal(t, CUDAErrorInvalidContext, e.CtxDestroy(0x100))
	_, r = e.CtxDevice(0x100)
	require.Equal(t, CUDAErrorInvalidContext, r)
	require.Equal(t, CUDAErrorInvalidDevice, e.CtxCreate(0x200, 2))
}

func TestMemAllocNeedsInitAndContext(t *testing.T) {
	t.Parallel()
	e := newEngine(twoGPUs)
	_, r := e.MemAlloc(0, 256)
	require.Equal(t, CUDAErrorNotInitialized, r)
	require.Equal(t, CudaSuccess, e.Init(0))
	_, r = e.MemAlloc(0, 256)
	require.Equal(t, CUDAErrorInvalidContext, r)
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

	require.Equal(t, CUDAErrorInvalidContext, e.CtxDestroy(h1), "primary context is not destroyable")
	_, r = e.MemAlloc(h1, 256)
	require.Equal(t, CUDASuccess, r)

	require.Equal(t, CUDASuccess, e.PrimaryCtxRelease(1))
	require.Equal(t, 1, e.AllocationCount(), "memory stays while a reference remains")
	require.Equal(t, CUDASuccess, e.PrimaryCtxRelease(1))
	require.Zero(t, e.AllocationCount(), "the last release resets the context")
	require.Equal(t, CUDAErrorInvalidContext, e.PrimaryCtxRelease(1))
}

func TestCheckRange(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	require.Equal(t, CUDASuccess, e.CtxCreate(0x100, 0))
	p, _ := e.MemAlloc(0x100, 256)

	require.Equal(t, CUDASuccess, e.CheckRange(p, 256))
	require.Equal(t, CUDASuccess, e.CheckRange(p+0x80, 128))
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(p+0x80, 129), "runs past the allocation")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(p+0x100, 1), "not allocated")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckRange(p+1, ^uint64(0)), "length must not wrap")

	require.Equal(t, CUDASuccess, e.CheckUnified(0x20000, 1<<20), "host memory is not checked")
	require.Equal(t, CUDAErrorInvalidValue, e.CheckUnified(p+0x80, 129), "device range still is")
}

func TestMemGetInfoAndOutOfMemory(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	const total = uint64(80 << 30)
	require.Equal(t, CUDASuccess, e.CtxCreate(0x100, 0))

	p, r := e.MemAlloc(0x100, 1<<30)
	require.Equal(t, CUDASuccess, r)
	free, tot, r := e.MemGetInfo(0x100)
	require.Equal(t, CUDASuccess, r)
	require.Equal(t, total, tot)
	require.Equal(t, total-(1<<30), free)

	_, r = e.MemAlloc(0x100, free+1)
	require.Equal(t, CUDAErrorOutOfMemory, r, "exceeds what is left")
	_, r = e.MemAlloc(0x100, ^uint64(0))
	require.Equal(t, CUDAErrorOutOfMemory, r, "the budget check must not wrap")
	_, r = e.MemAlloc(0x100, free)
	require.Equal(t, CUDASuccess, r, "exactly what is left fits")
	require.Equal(t, CudaSuccess, e.Free(p))
	free, _, _ = e.MemGetInfo(0x100)
	require.Equal(t, uint64(1<<30), free, "a free returns the memory")
}

func TestRuntimeMallocBudget(t *testing.T) {
	t.Parallel()
	e := newInitEngine(t, twoGPUs)
	_, err := e.Malloc(80 << 30)
	require.Equal(t, CudaSuccess, err)
	_, err = e.Malloc(1)
	require.Equal(t, CudaErrorMemoryAllocation, err)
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
