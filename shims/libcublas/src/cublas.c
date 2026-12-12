/*
 * Copyright 2026 NVIDIA CORPORATION
 * SPDX-License-Identifier: Apache-2.0
 *
 * libcublas.so -- a mock cuBLAS that computes on the CPU.
 *
 * The mock libcuda backs device memory with host memory, so the matrices a
 * caller hands cuBLAS are readable here and the results are exact, which lets
 * a workload check data it moved through the GPU. Only the entry points a
 * GEMM workload needs are provided; anything else fails to resolve.
 */
#include <stdint.h>
#include <stdlib.h>

typedef enum {
	CUBLAS_STATUS_SUCCESS = 0,
	CUBLAS_STATUS_NOT_INITIALIZED = 1,
	CUBLAS_STATUS_ALLOC_FAILED = 3,
	CUBLAS_STATUS_INVALID_VALUE = 7,
} cublasStatus_t;

typedef enum {
	CUBLAS_OP_N = 0,
	CUBLAS_OP_T = 1,
	CUBLAS_OP_C = 2,
} cublasOperation_t;

/* CUBLAS_VERSION as in cublas_api.h for the 12.4 release the mock mimics. */
#define MOCK_CUBLAS_VERSION 120400

struct cublasContext {
	void *stream;
};
typedef struct cublasContext *cublasHandle_t;

cublasStatus_t cublasCreate_v2(cublasHandle_t *handle)
{
	if (handle == NULL)
		return CUBLAS_STATUS_INVALID_VALUE;
	*handle = calloc(1, sizeof(**handle));
	return *handle == NULL ? CUBLAS_STATUS_ALLOC_FAILED : CUBLAS_STATUS_SUCCESS;
}

cublasStatus_t cublasDestroy_v2(cublasHandle_t handle)
{
	if (handle == NULL)
		return CUBLAS_STATUS_NOT_INITIALIZED;
	free(handle);
	return CUBLAS_STATUS_SUCCESS;
}

cublasStatus_t cublasGetVersion_v2(cublasHandle_t handle, int *version)
{
	if (handle == NULL)
		return CUBLAS_STATUS_NOT_INITIALIZED;
	if (version == NULL)
		return CUBLAS_STATUS_INVALID_VALUE;
	*version = MOCK_CUBLAS_VERSION;
	return CUBLAS_STATUS_SUCCESS;
}

/* Every call completes before it returns, so the stream only needs storing. */
cublasStatus_t cublasSetStream_v2(cublasHandle_t handle, void *stream)
{
	if (handle == NULL)
		return CUBLAS_STATUS_NOT_INITIALIZED;
	handle->stream = stream;
	return CUBLAS_STATUS_SUCCESS;
}

cublasStatus_t cublasGetStream_v2(cublasHandle_t handle, void **stream)
{
	if (handle == NULL)
		return CUBLAS_STATUS_NOT_INITIALIZED;
	if (stream == NULL)
		return CUBLAS_STATUS_INVALID_VALUE;
	*stream = handle->stream;
	return CUBLAS_STATUS_SUCCESS;
}

/* at reads element (row, col) of op(M) from column-major storage. */
static float at(const float *m, int ld, cublasOperation_t op, int row, int col)
{
	return op == CUBLAS_OP_N ? m[(int64_t)col * ld + row] : m[(int64_t)row * ld + col];
}

static int valid_op(cublasOperation_t op)
{
	return op == CUBLAS_OP_N || op == CUBLAS_OP_T || op == CUBLAS_OP_C;
}

/*
 * C = alpha * op(A) * op(B) + beta * C, column-major, alpha and beta in host
 * memory (CUBLAS_POINTER_MODE_HOST, the default). Accumulates in double so
 * the result matches a CPU reference to float rounding.
 */
cublasStatus_t cublasSgemm_v2(cublasHandle_t handle, cublasOperation_t transa,
			      cublasOperation_t transb, int m, int n, int k,
			      const float *alpha, const float *A, int lda,
			      const float *B, int ldb, const float *beta,
			      float *C, int ldc)
{
	int rows_a = transa == CUBLAS_OP_N ? m : k;
	int rows_b = transb == CUBLAS_OP_N ? k : n;

	if (handle == NULL)
		return CUBLAS_STATUS_NOT_INITIALIZED;
	if (!valid_op(transa) || !valid_op(transb) || m < 0 || n < 0 || k < 0 ||
	    alpha == NULL || beta == NULL || lda < (rows_a > 1 ? rows_a : 1) ||
	    ldb < (rows_b > 1 ? rows_b : 1) || ldc < (m > 1 ? m : 1))
		return CUBLAS_STATUS_INVALID_VALUE;
	if (m == 0 || n == 0)
		return CUBLAS_STATUS_SUCCESS;
	if (C == NULL || (k > 0 && (A == NULL || B == NULL)))
		return CUBLAS_STATUS_INVALID_VALUE;

	for (int j = 0; j < n; j++) {
		for (int i = 0; i < m; i++) {
			double sum = 0;
			/* alpha == 0 must not read A and B, which may hold NaN. */
			for (int p = 0; *alpha != 0 && p < k; p++)
				sum += (double)at(A, lda, transa, i, p) * at(B, ldb, transb, p, j);
			float *c = &C[(int64_t)j * ldc + i];
			/* beta == 0 must ignore C, which may hold NaN, as cuBLAS does. */
			*c = (float)(*alpha * sum + (*beta == 0 ? 0 : (double)*beta * *c));
		}
	}
	return CUBLAS_STATUS_SUCCESS;
}
