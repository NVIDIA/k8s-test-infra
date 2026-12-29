# Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

# Named by both the build and the runtime stage.
ARG LIB_VERSION=550.54.15
ARG GOPROXY=https://proxy.golang.org,direct
FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS lib-builder

ARG GOPROXY
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=sum.golang.org \
    GONOPROXY=none \
    GOTOOLCHAIN=local

WORKDIR /build

# The mock library is a cgo build against the root module, so it needs the root
# module's dependency graph, not this sub-module's.
COPY go.mod go.sum ./
COPY hack/retry-go-fetch.sh /usr/local/bin/retry-go-fetch
RUN --mount=type=secret,id=goauth,mode=0500 \
    if [ -f /run/secrets/goauth ]; then export GOAUTH=/run/secrets/goauth; fi; \
    retry-go-fetch go mod download
COPY pkg/ ./pkg/
COPY cmd/ ./cmd/
# The library reaches outside pkg/ for the architecture ordering, so this stage
# needs every root-module tree it imports, not only the mock's own.
COPY internal/ ./internal/

# Build via the Makefile, not a bare `go build`: it owns the SONAME and the
# symlinks. nopadding keeps the test image small.
# `clean` first: the library target has no prerequisites, so a host-built
# libnvidia-ml.so.* carried in by `COPY pkg/` would satisfy it unrebuilt.
WORKDIR /build/pkg/gpu/mocknvml
ARG LIB_VERSION
RUN make clean && make LIB_VERSION=${LIB_VERSION} BUILD_TAGS=nopadding

# Build the test binary
FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS test-builder

ARG GOPROXY
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=sum.golang.org \
    GONOPROXY=none \
    GOTOOLCHAIN=local

WORKDIR /build

# Copy the test code
COPY tests/mocknvml/go.mod tests/mocknvml/go.sum* ./
COPY hack/retry-go-fetch.sh /usr/local/bin/retry-go-fetch
RUN --mount=type=secret,id=goauth,mode=0500 \
    if [ -f /run/secrets/goauth ]; then export GOAUTH=/run/secrets/goauth; fi; \
    retry-go-fetch go mod download

COPY tests/mocknvml/*.go ./
# The ABI tests call the library's MIG entry points directly and must pass the
# structs it writes into. Copying its header beside them keeps both sides on
# one definition rather than on a copy that can drift into memory corruption.
COPY pkg/gpu/mocknvml/bridge/nvml_types.h ./
RUN CGO_ENABLED=1 go build -o mocknvml-test .

# Runtime stage
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# Install runtime dependencies
RUN apt-get update && apt-get install -y \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

# Copy the test binary
COPY --from=test-builder /build/mocknvml-test /app/

# Copy the test config fixture (a process with utilization, for the populated path).
# The Makefile points MOCK_NVML_CONFIG at this so the integration test runs against
# a real profile config rather than the env-var fallback.
COPY tests/mocknvml/util-test-config.yaml /app/util-test-config.yaml

# The fixture's MIG partition table, which is a document of its own: a board is
# MIG-capable by declaring one, and the name below is the sibling the engine
# resolves from the config path with no environment set.
#
# It is the shipped A100 table rather than a copy, because the fixture is an
# A100-SXM4-40GB and the MIG tests assert that board's real profile IDs. A copy
# would let the two drift until the bridge tests passed against numbers no
# board reports.
COPY pkg/gpu/mocknvml/configs/mock-nvml-config-a100.mig.yaml /app/util-test-config.mig.yaml

# The same fixture on a 615 driver, for the suites the Makefile runs again
# there: a call only a newer driver exports answers FUNCTION_NOT_FOUND on the
# fixture's own. grep fails the build if the fixture's driver line moves and
# sed stops matching, which would otherwise quietly rerun the suite on 580.
RUN sed 's/driver_version: "580\.65\.06"/driver_version: "615.71.09"/' /app/util-test-config.yaml > /app/util-test-config-615.yaml \
    && grep -q 'driver_version: "615.71.09"' /app/util-test-config-615.yaml

# The Confidential Compute suite needs a Hopper board with CC on. CC is one
# switch per node, so it gets a fixture of its own, run as
# `mocknvml-test coco`: the shipped H100 profile plus a
# confidential_compute block.
COPY pkg/gpu/mocknvml/configs/mock-nvml-config-h100.yaml /tmp/h100.yaml
COPY tests/mocknvml/cc-test-config.tail.yaml /tmp/cc-tail.yaml
COPY tests/mocknvml/ppcie-test-config.tail.yaml /tmp/ppcie-tail.yaml
RUN cat /tmp/h100.yaml /tmp/cc-tail.yaml > /app/cc-test-config.yaml \
    && cat /tmp/h100.yaml /tmp/ppcie-tail.yaml > /app/ppcie-test-config.yaml \
    && rm /tmp/h100.yaml /tmp/cc-tail.yaml /tmp/ppcie-tail.yaml

# The Rubin-only NVLink calls need a Rubin board on a 615 driver with a fabric,
# which is the shipped VR NVL72 profile as it stands; run as
# `mocknvml-test nvlink_rubin`. Its MIG table is the sibling the engine
# resolves from the config path.
COPY pkg/gpu/mocknvml/configs/mock-nvml-config-vrnvl72.yaml /app/vrnvl72-test-config.yaml
COPY pkg/gpu/mocknvml/configs/mock-nvml-config-vrnvl72.mig.yaml /app/vrnvl72-test-config.mig.yaml

# The NVLE bring-up calls need a driver newer than the profile's 615 and NVLE
# on: the VR NVL72 profile moved to a 620 driver, with NVLE enabled and CC in
# the NVLE multi-GPU mode; run as `mocknvml-test nvlink_nvle`. grep fails the
# build if the profile's driver line moves and sed stops matching.
COPY tests/mocknvml/nvle-test-config.tail.yaml /tmp/nvle-tail.yaml
RUN sed -e 's/driver_version: "615\.71\.09"/driver_version: "620.10"/' \
        -e 's/^nvlink:$/nvlink:\n  nvle_enabled: true/' \
        /app/vrnvl72-test-config.yaml > /app/nvle-test-config.yaml \
    && cat /tmp/nvle-tail.yaml >> /app/nvle-test-config.yaml \
    && grep -q 'driver_version: "620.10"' /app/nvle-test-config.yaml \
    && grep -q '^  nvle_enabled: true' /app/nvle-test-config.yaml \
    && cp /app/vrnvl72-test-config.mig.yaml /app/nvle-test-config.mig.yaml \
    && rm /tmp/nvle-tail.yaml

# The real file only: a wildcard also drags in the cgo header (ldconfig rejects
# it) and flattens the sonames into three 12 MiB copies.
ARG LIB_VERSION
COPY --from=lib-builder /build/pkg/gpu/mocknvml/libnvidia-ml.so.${LIB_VERSION} /usr/local/lib/
RUN ln -sf libnvidia-ml.so.${LIB_VERSION} /usr/local/lib/libnvidia-ml.so.1 \
    && ln -sf libnvidia-ml.so.1 /usr/local/lib/libnvidia-ml.so

# Update library cache
RUN ldconfig

# Set up library path
ENV LD_LIBRARY_PATH=/usr/local/lib

# Configure mock NVML
ENV MOCK_NVML_NUM_DEVICES=4
ENV MOCK_NVML_DRIVER_VERSION=550.54.15

CMD ["/app/mocknvml-test"]

