# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0

# IMEX binaries image: the IMEX archive NVIDIA publishes for the image's
# platform, under /imex, on a base that has sh and cp. The nvml-mock chart's
# imex-binaries init container copies /imex into the node agent's provided
# directory (imex.binaries.image); the node agent checks the archive against
# the SHA-256 pinned in internal/agent/imex/imex.lock.json and stages it.
#
# Build it with `make imex-binaries-image`, which downloads and verifies the
# pinned archive and passes the directory holding it as the build context:
#
#   <context>/<arch>/<archive, named as NVIDIA publishes it>
#
# Mokka does not publish this image. It only copies files, so a build for
# another platform needs no emulation.
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c

ARG TARGETARCH
ARG IMEX_VERSION

LABEL org.opencontainers.image.title="mokka-imex" \
      org.opencontainers.image.description="NVIDIA IMEX archive for the Mokka node agent" \
      org.opencontainers.image.version="${IMEX_VERSION}"

COPY ${TARGETARCH}/ /imex/

USER 65534:65534
