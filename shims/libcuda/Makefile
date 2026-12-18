# Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

DOCKER   ?= docker
CC       ?= gcc
MKDIR    ?= mkdir

# CUDA library versioning
LIB_VERSION ?= 550.163.01
LIB_NAME := libcuda.so
LIB_SONAME := $(LIB_NAME).1
LIB_REALNAME := $(LIB_NAME).$(LIB_VERSION)

REPO_ROOT := $(shell git rev-parse --show-toplevel)

.PHONY: all clean test

all: $(LIB_NAME)

$(LIB_NAME): $(LIB_REALNAME)
	ln -sf $(LIB_REALNAME) $(LIB_SONAME)
	ln -sf $(LIB_SONAME) $(LIB_NAME)

$(LIB_REALNAME): $(wildcard bridge/*.go bridge/*.c bridge/*.h engine/*.go)
	go build -buildmode=c-shared -o $(LIB_REALNAME) ./bridge

driver-smoke: testbin/driver-smoke.c $(LIB_NAME)
	$(CC) -O2 -Wall -o $@ $< -L. -lcuda -lpthread -Wl,-rpath,'$$ORIGIN'

# Needs the mock NVML built (make -C pkg/gpu/mocknvml) for the profile checks.
test: driver-smoke
	go test -tags integration -v .

clean:
	rm -f $(LIB_NAME)* driver-smoke
