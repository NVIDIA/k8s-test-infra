/*
 * Copyright 2026 NVIDIA CORPORATION
 * SPDX-License-Identifier: Apache-2.0
 *
 * driver-smoke -- walks the driver API the way discovery code and a simple
 * workload do, printing key=value lines for shim_test.go to assert on.
 */
#include <stdio.h>
#include <string.h>
#include <sys/resource.h>

#include "../bridge/cuda_types.h"

CUresult cuInit(unsigned int);
CUresult cuDriverGetVersion(int *);
CUresult cuDeviceGetCount(int *);
CUresult cuDeviceGet(CUdevice *, int);
CUresult cuDeviceGetName(char *, int, CUdevice);
CUresult cuDeviceGetPCIBusId(char *, int, CUdevice);
CUresult cuDeviceGetUuid_v2(CUuuid *, CUdevice);
CUresult cuDeviceTotalMem_v2(size_t *, CUdevice);
CUresult cuDeviceGetAttribute(int *, CUdevice_attribute, CUdevice);
CUresult cuDevicePrimaryCtxRetain(CUcontext *, CUdevice);
CUresult cuCtxSetCurrent(CUcontext);
CUresult cuMemAlloc_v2(CUdeviceptr *, size_t);
CUresult cuMemFree_v2(CUdeviceptr);
CUresult cuMemGetInfo_v2(size_t *, size_t *);
CUresult cuMemcpyHtoD_v2(CUdeviceptr, const void *, size_t);
CUresult cuMemcpyDtoD_v2(CUdeviceptr, CUdeviceptr, size_t);
CUresult cuMemcpyDtoH_v2(void *, CUdeviceptr, size_t);
CUresult cuGetErrorName(CUresult, const char **);
CUresult cuGetProcAddress(const char *, void **, int, cuuint64_t);
CUresult cuMemcpy(CUdeviceptr, CUdeviceptr, size_t);
CUresult cuCtxCreate_v2(CUcontext *, unsigned int, CUdevice);
CUresult cuCtxDestroy_v2(CUcontext);
CUresult cuDevicePrimaryCtxRelease_v2(CUdevice);

#define CHECK(call)                                                       \
	do {                                                              \
		CUresult r_ = (call);                                     \
		if (r_ != 0) {                                            \
			fprintf(stderr, "%s failed: %d\n", #call, r_);    \
			return 1;                                         \
		}                                                         \
	} while (0)

int main(void)
{
	int ver, count, sms, n = 4096;
	char name[96], bus[16];
	CUuuid uuid;
	size_t total, free_mem, free_after;
	CUdevice dev;
	CUcontext ctx, own;
	CUdeviceptr a, b, c;
	void *proc;
	unsigned char in[4096], out[4096];
	const char *err_name;
	CUresult (*alloc)(CUdeviceptr *, size_t);

	printf("before_init=%d\n", cuDeviceGetCount(&count));
	CHECK(cuInit(0));
	CHECK(cuDriverGetVersion(&ver));
	CHECK(cuDeviceGetCount(&count));
	CHECK(cuDeviceGet(&dev, count - 1));
	CHECK(cuDeviceGetName(name, sizeof(name), dev));
	CHECK(cuDeviceGetPCIBusId(bus, sizeof(bus), dev));
	CHECK(cuDeviceGetUuid_v2(&uuid, dev));
	CHECK(cuDeviceTotalMem_v2(&total, dev));
	CHECK(cuDeviceGetAttribute(&sms, 16, dev));
	printf("version=%d\ncount=%d\nname=%s\nbus=%s\nuuid0=%02x\ntotal=%zu\nsms=%d\n",
	       ver, count, name, bus, (unsigned char)uuid.bytes[0], total, sms);

	CHECK(cuDevicePrimaryCtxRetain(&ctx, dev));
	CHECK(cuCtxSetCurrent(ctx));
	for (int i = 0; i < n; i++)
		in[i] = (unsigned char)(i * 7);
	CHECK(cuMemAlloc_v2(&a, n));
	CHECK(cuMemAlloc_v2(&b, n));
	CHECK(cuMemcpyHtoD_v2(a, in, n));
	CHECK(cuMemcpyDtoD_v2(b, a, n));
	CHECK(cuMemcpyDtoH_v2(out, b, n));
	printf("roundtrip=%s\n", memcmp(in, out, n) == 0 ? "ok" : "mismatch");
	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	printf("used=%zu\n", total - free_mem);
	printf("overrun=%d\n", cuMemcpyDtoH_v2(out, a + 1, n));

	cuGetErrorName(cuMemcpyDtoH_v2(out, a + 1, n), &err_name);
	printf("overrun_name=%s\n", err_name);
	CHECK(cuGetProcAddress("cuMemAlloc", (void **)&alloc, 12000, 0));
	CHECK(alloc(&c, 64));
	CHECK(cuMemFree_v2(c));
	printf("proc_alloc=ok\n");
	printf("missing_proc=%d\n", cuGetProcAddress("cuNoSuchCall", (void **)&alloc, 12000, 0));
	CHECK(cuGetProcAddress("cuGetProcAddress", &proc, 11030, 0));
	printf("proc_v1=%s\n", proc == (void *)cuGetProcAddress ? "ok" : "v2");
	printf("unified_overrun=%d\n", cuMemcpy(a + 1, a, n));
	CHECK(cuMemFree_v2(a));
	CHECK(cuMemFree_v2(b));

	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	CHECK(cuCtxCreate_v2(&own, 0, dev));
	CHECK(cuMemAlloc_v2(&c, n));
	CHECK(cuCtxDestroy_v2(own));
	CHECK(cuMemGetInfo_v2(&free_after, &total));
	printf("ctx_leak=%zu\n", free_mem - free_after);

	/* The primary context is held once from above; the last release resets it. */
	CHECK(cuDevicePrimaryCtxRetain(&own, dev));
	CHECK(cuCtxSetCurrent(own));
	CHECK(cuMemAlloc_v2(&c, n));
	CHECK(cuDevicePrimaryCtxRelease_v2(dev));
	CHECK(cuDevicePrimaryCtxRelease_v2(dev));
	CHECK(cuMemGetInfo_v2(&free_after, &total));
	printf("primary_leak=%zu\n", free_mem - free_after);

	/* Past the device budget, and past what the host will hand out: both
	 * must come back as CUDA_ERROR_OUT_OF_MEMORY rather than end the process. */
	printf("over_budget=%d\n", cuMemAlloc_v2(&c, free_after + 1));
	struct rlimit lim = {3UL << 30, 3UL << 30};
	if (setrlimit(RLIMIT_AS, &lim) == 0)
		printf("host_oom=%d\n", cuMemAlloc_v2(&c, 4UL << 30));
	return 0;
}
