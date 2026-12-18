/*
 * Copyright 2026 NVIDIA CORPORATION
 * SPDX-License-Identifier: Apache-2.0
 *
 * driver-smoke -- walks the driver API the way discovery code and a simple
 * workload do, printing key=value lines for shim_test.go to assert on.
 */
#include <pthread.h>
#include <stdio.h>
#include <string.h>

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
CUresult cuCtxGetCurrent(CUcontext *);
CUresult cuCtxGetDevice(CUdevice *);
CUresult cuMemAlloc_v2(CUdeviceptr *, size_t);
CUresult cuMemFree_v2(CUdeviceptr);
CUresult cuMemGetInfo_v2(size_t *, size_t *);
CUresult cuMemcpyHtoD_v2(CUdeviceptr, const void *, size_t);
CUresult cuMemcpyDtoD_v2(CUdeviceptr, CUdeviceptr, size_t);
CUresult cuMemcpyDtoH_v2(void *, CUdeviceptr, size_t);
CUresult cuGetErrorName(CUresult, const char **);
CUresult cuGetProcAddress(const char *, void **, int, cuuint64_t);
CUresult cuGetProcAddress_v2(const char *, void **, int, cuuint64_t, int *);
CUresult cuMemcpy(CUdeviceptr, CUdeviceptr, size_t);
CUresult cuCtxCreate_v2(CUcontext *, unsigned int, CUdevice);
CUresult cuCtxDestroy_v2(CUcontext);
CUresult cuDevicePrimaryCtxRelease_v2(CUdevice);
cudaError_t cudaSetDevice(int);
cudaError_t cudaMalloc(void **, size_t);
cudaError_t cudaFree(void *);
cudaError_t cudaMemcpy(void *, const void *, size_t, cudaMemcpyKind);

#define CHECK(call)                                                       \
	do {                                                              \
		CUresult r_ = (call);                                     \
		if (r_ != 0) {                                            \
			fprintf(stderr, "%s failed: %d\n", #call, r_);    \
			return 1;                                         \
		}                                                         \
	} while (0)

/* other_thread checks that a context made here is not current elsewhere. */
static void *other_thread(void *arg)
{
	CUcontext ctx = (CUcontext)1, own;
	CUdevice dev = -1;
	int ok = cuCtxGetCurrent(&ctx) == 0 && ctx == NULL &&
		 cuCtxCreate_v2(&own, 0, 0) == 0 &&
		 cuCtxGetDevice(&dev) == 0 && dev == 0 &&
		 cuCtxDestroy_v2(own) == 0;
	*(int *)arg = ok;
	return NULL;
}

int main(void)
{
	int ver, count, sms, status, thread_ok = 0, n = 4096;
	char name[96], bus[16];
	CUuuid uuid;
	size_t total, free_mem, free_after, free_back;
	CUdevice dev, cur;
	CUcontext ctx, own;
	CUdeviceptr a, b, c;
	void *proc, *d, *e;
	unsigned char in[4096], out[4096];
	const char *err_name;
	CUresult (*alloc)(CUdeviceptr *, size_t);
	pthread_t th;

	printf("before_init=%d\n", cuDeviceGetCount(&count));
	printf("alloc_before_init=%d\n", cuMemAlloc_v2(&a, n));
	printf("init=%d\n", cuInit(0));
	if (cuDeviceGetCount(&count) != 0)
		return 0; /* no device: nothing more to walk */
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
	printf("alloc_no_ctx=%d\n", cuMemAlloc_v2(&a, n));

	CHECK(cuDevicePrimaryCtxRetain(&ctx, dev));
	CHECK(cuCtxSetCurrent(ctx));
	memset(in, 7, sizeof(in));
	CHECK(cuMemAlloc_v2(&a, n));
	CHECK(cuMemAlloc_v2(&b, n));
	CHECK(cuMemcpyHtoD_v2(a, in, n));
	CHECK(cuMemcpyDtoD_v2(b, a, n));
	CHECK(cuMemcpyDtoH_v2(out, b, n));
	CHECK(cuMemcpy(a, (CUdeviceptr)in, n));
	printf("copies=ok\n");
	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	printf("used=%zu\n", total - free_mem);
	printf("overrun=%d\n", cuMemcpyDtoH_v2(out, a + 1, n));
	cuGetErrorName(cuMemcpyDtoH_v2(out, a + 1, n), &err_name);
	printf("overrun_name=%s\n", err_name);
	printf("unified_overrun=%d\n", cuMemcpy(a + 1, a, n));

	pthread_create(&th, NULL, other_thread, &thread_ok);
	pthread_join(th, NULL);
	CHECK(cuCtxGetDevice(&cur));
	printf("thread_ctx=%s\n", thread_ok && cur == dev ? "ok" : "shared");

	CHECK(cuGetProcAddress("cuMemAlloc", (void **)&alloc, 12000, 0));
	CHECK(alloc(&c, 64));
	CHECK(cuMemFree_v2(c));
	printf("proc_alloc=ok\n");
	proc = (void *)1;
	status = -1;
	printf("missing_proc=%d,", cuGetProcAddress_v2("cuNoSuchCall", &proc, 12000, 0, &status));
	printf("%d,%s\n", status, proc == NULL ? "null" : "set");
	proc = (void *)1;
	status = -1;
	printf("ctx_create_v13=%d,", cuGetProcAddress_v2("cuCtxCreate", &proc, 13000, 0, &status));
	printf("%d,%s\n", status, proc == NULL ? "null" : "set");
	printf("proc_future=%d\n", cuGetProcAddress("cuMemAlloc", &proc, ver + 10, 0));
	CHECK(cuGetProcAddress("cuGetProcAddress", &proc, 11030, 0));
	printf("proc_v1=%s\n", proc == (void *)cuGetProcAddress ? "ok" : "v2");
	CHECK(cuMemFree_v2(a));
	CHECK(cuMemFree_v2(b));

	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	CHECK(cuCtxCreate_v2(&own, 0, dev));
	CHECK(cuMemAlloc_v2(&c, n));
	CHECK(cuCtxDestroy_v2(own));
	CHECK(cuCtxGetCurrent(&own));
	printf("ctx_restored=%s\n", own == ctx ? "ok" : "lost");
	CHECK(cuMemGetInfo_v2(&free_after, &total));
	printf("ctx_leak=%zu\n", free_mem - free_after);

	/* The primary context is held once from above; the last release resets it. */
	CHECK(cuDevicePrimaryCtxRetain(&own, dev));
	CHECK(cuMemAlloc_v2(&c, n));
	CHECK(cuDevicePrimaryCtxRelease_v2(dev));
	CHECK(cuDevicePrimaryCtxRelease_v2(dev));
	CHECK(cuMemGetInfo_v2(&free_after, &total));
	printf("primary_leak=%zu\n", free_mem - free_after);

	/* Fill the device, fail one past it, free, and see the memory come back. */
	printf("over_budget=%d\n", cuMemAlloc_v2(&c, free_after + 1));
	CHECK(cuMemAlloc_v2(&c, free_after));
	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	printf("full_free=%zu\n", free_mem);
	printf("full_next=%d\n", cuMemAlloc_v2(&a, 1));
	CHECK(cuMemFree_v2(c));
	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	printf("refilled=%s\n", free_mem == free_after ? "ok" : "short");

	/* Runtime API with no context bound: every copy direction, an overrun
	 * and the budget. */
	for (CUcontext top = ctx; top != NULL; cuCtxGetCurrent(&top))
		CHECK(cuCtxSetCurrent(NULL));
	memset(out, 0, sizeof(out));
	printf("rt_set=%d\n", cudaSetDevice(0));
	printf("rt_malloc=%d\n", cudaMalloc(&d, n));
	printf("rt_copies=%d,%d,%d,%d,%d\n",
	       cudaMemcpy(d, in, n, cudaMemcpyHostToDevice),
	       cudaMemcpy(out, d, n, cudaMemcpyDeviceToHost),
	       cudaMemcpy(d, d, n, cudaMemcpyDeviceToDevice),
	       cudaMemcpy(d, in, n, cudaMemcpyDefault),
	       cudaMemcpy(out, in, n, cudaMemcpyHostToHost));
	printf("rt_host_copy=%s\n", memcmp(in, out, n) == 0 ? "ok" : "mismatch");
	printf("rt_overrun=%d\n", cudaMemcpy(out, (char *)d + 1, n, cudaMemcpyDeviceToHost));
	printf("rt_over_budget=%d\n", cudaMalloc(&e, total + 1));
	printf("rt_free=%d\n", cudaFree(d));

	/* With a context bound, the runtime allocates in it, on its device. */
	CHECK(cuCtxCreate_v2(&own, 0, dev));
	CHECK(cuMemGetInfo_v2(&free_mem, &total));
	printf("rt_ctx_malloc=%d\n", cudaMalloc(&d, n));
	CHECK(cuMemGetInfo_v2(&free_after, &total));
	CHECK(cuCtxDestroy_v2(own));
	CHECK(cuCtxCreate_v2(&own, 0, dev));
	CHECK(cuMemGetInfo_v2(&free_back, &total));
	printf("rt_in_ctx=%s\n",
	       free_mem - free_after == (size_t)n && free_back == free_mem ? "ok" : "wrong");
	return 0;
}
