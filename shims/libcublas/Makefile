# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0

CC      ?= gcc
CFLAGS  ?= -O2 -Wall -Wextra -fPIC -fvisibility=default
LDFLAGS ?= -shared

# The soname of the CUDA 12 cuBLAS release workloads link against.
LIB_NAME    := libcublas.so
LIB_SONAME  := $(LIB_NAME).12
LIB_VERSION ?= 12.4.5.8
LIB_REAL    := $(LIB_NAME).$(LIB_VERSION)

.PHONY: all clean test

all: $(LIB_NAME)

$(LIB_REAL): src/cublas.c
	$(CC) $(CFLAGS) $(LDFLAGS) -Wl,-soname,$(LIB_SONAME) -o $@ $<

$(LIB_NAME): $(LIB_REAL)
	@ln -sf $(LIB_REAL) $(LIB_SONAME)
	@ln -sf $(LIB_SONAME) $(LIB_NAME)

sgemm-check: testbin/sgemm-check.c $(LIB_NAME)
	$(CC) -O2 -Wall -o $@ $< -L. -lcublas -lm -Wl,-rpath,'$$ORIGIN'

test: sgemm-check
	go test -tags integration -v .

clean:
	rm -f $(LIB_NAME)* sgemm-check
