// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

#ifndef MOCK_CTX_H
#define MOCK_CTX_H

#include <stdint.h>

// Each CPU thread has its own context stack, whose top is the current
// context. Hidden so the library exports only CUDA entry points.
__attribute__((visibility("hidden"))) uintptr_t mock_ctx_get(void);
__attribute__((visibility("hidden"))) void mock_ctx_set(uintptr_t handle);
__attribute__((visibility("hidden"))) int mock_ctx_push(uintptr_t handle);
__attribute__((visibility("hidden"))) void mock_ctx_pop(void);

#endif
