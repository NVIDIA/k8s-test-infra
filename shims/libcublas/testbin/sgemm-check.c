/*
 * Copyright 2026 NVIDIA CORPORATION
 * SPDX-License-Identifier: Apache-2.0
 *
 * sgemm-check -- runs fixed GEMMs through the mock and prints key=value
 * lines for shim_test.go.
 */
#include <math.h>
#include <stdio.h>

typedef struct cublasContext *cublasHandle_t;
int cublasCreate_v2(cublasHandle_t *);
int cublasDestroy_v2(cublasHandle_t);
int cublasGetVersion_v2(cublasHandle_t, int *);
int cublasSgemm_v2(cublasHandle_t, int, int, int, int, int, const float *,
		   const float *, int, const float *, int, const float *, float *, int);

static int same(const float *got, const float *want, int n)
{
	for (int i = 0; i < n; i++)
		if (!(fabsf(got[i] - want[i]) <= 1e-5f))
			return 0;
	return 1;
}

int main(void)
{
	cublasHandle_t h;
	int ver;
	/* Column-major 2x3 A and 3x2 B: A = [[1,2,3],[4,5,6]], B = [[7,8],[9,10],[11,12]]. */
	const float A[] = {1, 4, 2, 5, 3, 6};
	const float B[] = {7, 9, 11, 8, 10, 12};
	const float AB[] = {58, 139, 64, 154};
	const float one = 1, two = 2, zero = 0, nan = NAN;
	float C[4];

	if (cublasCreate_v2(&h) != 0 || cublasGetVersion_v2(h, &ver) != 0)
		return 1;
	printf("version=%d\n", ver);

	for (int i = 0; i < 4; i++)
		C[i] = nan;
	printf("nn=%d\n", cublasSgemm_v2(h, 0, 0, 2, 2, 3, &one, A, 2, B, 3, &zero, C, 2) == 0 && same(C, AB, 4));

	/* C = 2*A*B + 1*C doubles AB and adds the previous AB. */
	const float tripled[] = {174, 417, 192, 462};
	printf("beta=%d\n", cublasSgemm_v2(h, 0, 0, 2, 2, 3, &two, A, 2, B, 3, &one, C, 2) == 0 && same(C, tripled, 4));

	/* op(A)=T of the row-major view: B^T (2x3) times A^T (3x2) = (AB)^T. */
	const float ABt[] = {58, 64, 139, 154};
	printf("tt=%d\n", cublasSgemm_v2(h, 1, 1, 2, 2, 3, &one, B, 3, A, 2, &zero, C, 2) == 0 && same(C, ABt, 4));

	/* alpha == 0 leaves beta*C even when A holds NaN. */
	const float Anan[] = {NAN, 4, 2, 5, 3, 6};
	printf("alpha0=%d\n", cublasSgemm_v2(h, 0, 0, 2, 2, 3, &zero, Anan, 2, B, 3, &one, C, 2) == 0 && same(C, ABt, 4));

	printf("bad_ld=%d\n", cublasSgemm_v2(h, 0, 0, 2, 2, 3, &one, A, 1, B, 3, &zero, C, 2));
	printf("no_handle=%d\n", cublasSgemm_v2(NULL, 0, 0, 2, 2, 3, &one, A, 2, B, 3, &zero, C, 2));
	return cublasDestroy_v2(h);
}
