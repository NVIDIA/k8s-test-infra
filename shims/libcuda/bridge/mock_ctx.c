// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

#include <stdlib.h>

#include "mock_ctx.h"

// shortcut: a thread's stack is not freed when the thread exits; it holds a
// few handles, so this matters only for workloads that churn thousands of
// threads that each create a context.
static __thread uintptr_t *stack;
static __thread size_t depth, cap;

uintptr_t mock_ctx_get(void)
{
	return depth ? stack[depth - 1] : 0;
}

// mock_ctx_set is cuCtxSetCurrent: it replaces the top, and NULL pops it.
void mock_ctx_set(uintptr_t handle)
{
	if (handle == 0) {
		mock_ctx_pop();
	} else if (depth) {
		stack[depth - 1] = handle;
	} else {
		mock_ctx_push(handle);
	}
}

// mock_ctx_push returns -1 when the stack cannot grow.
int mock_ctx_push(uintptr_t handle)
{
	if (depth == cap) {
		size_t n = cap ? 2 * cap : 4;
		uintptr_t *grown = realloc(stack, n * sizeof(*grown));
		if (grown == NULL) {
			return -1;
		}
		stack = grown;
		cap = n;
	}
	stack[depth++] = handle;
	return 0;
}

void mock_ctx_pop(void)
{
	if (depth) {
		depth--;
	}
}
