# Copyright 2026 NVIDIA CORPORATION
#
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

# Runs distroless/static (unlike nvml-mock's debian:bookworm-slim), because the
# control plane is a pure Go binary with no runtime libraries, no shell scripts,
# and no auxiliary tools to launch — the smaller, non-root base is the
# Kubernetes-idiomatic default for stateless services. Revisit if the CP later
# needs CGO (for example for Redis TLS with a custom CA closure).

FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder
# Dependency resolution mirrors deployments/nvml-mock/Dockerfile: public by
# default, Artifactory when the build supplies GOPROXY and mounts the
# credential. See that file's header for why it arrives as a secret.
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=sum.golang.org \
    GONOPROXY=none \
    GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
COPY hack/retry-go-fetch.sh /usr/local/bin/retry-go-fetch
RUN --mount=type=secret,id=goauth,mode=0500 \
    if [ -f /run/secrets/goauth ]; then export GOAUTH=/run/secrets/goauth; fi; \
    retry-go-fetch go mod download
COPY api/ api/
COPY pkg/ pkg/
COPY internal/ internal/
COPY cmd/ cmd/
RUN CGO_ENABLED=0 go build \
    -ldflags="-s -w" \
    -o /dist/control-plane ./cmd/control-plane

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /dist/control-plane /usr/local/bin/control-plane
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/control-plane"]
