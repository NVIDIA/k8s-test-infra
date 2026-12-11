// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

#ifndef MOCK_ALLOC_H
#define MOCK_ALLOC_H

#include <stdlib.h>

// cgo's C.malloc aborts the process on failure; this returns NULL instead.
static inline void *mock_try_malloc(size_t n)
{
	return malloc(n);
}

#endif
