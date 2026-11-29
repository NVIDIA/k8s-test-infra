# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION
ARG GOLANG_VERSION=1.27.4
FROM --platform=$BUILDPLATFORM golang:${GOLANG_VERSION}-bookworm AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} GONOPROXY=none GOSUMDB=sum.golang.org GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=goauth,mode=0500 \
    if [ -f /run/secrets/goauth ]; then export GOAUTH=/run/secrets/goauth; fi; \
    go mod download
COPY api/ api/
COPY pkg/ pkg/
COPY internal/ internal/
COPY cmd/mokka-kwok/ cmd/mokka-kwok/
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/mokka-kwok ./cmd/mokka-kwok

FROM scratch
COPY --from=builder /out/mokka-kwok /mokka-kwok
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/mokka-kwok"]
