#!/usr/bin/env bash

# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0

# Cuts the standalone host tarball from a Mokka image: the image's /usr/local
# tree, the shipped GPU profiles, the systemd unit and an example agent.env.
# A host without Kubernetes unpacks it to /opt/mokka and runs the node agent
# from there (docs/guides/standalone-host.md). Cutting it from the image keeps
# the payload the agent stages identical to the one the DaemonSet stages.
#
# Usage: hack/standalone-tarball.sh <image> <version> <arch> <outdir>
# Writes <outdir>/mokka-<version>-linux-<arch>.tar.gz and its .sha256.

set -euo pipefail

if [ "$#" -ne 4 ]; then
  echo "usage: $0 <image> <version> <arch> <outdir>" >&2
  exit 2
fi
IMAGE=$1
VERSION=$2
ARCH=$3
OUTDIR=$4

# The design ships x86_64 only.
if [ "${ARCH}" != "amd64" ]; then
  echo "unsupported arch ${ARCH}: the standalone tarball ships for amd64 only" >&2
  exit 2
fi

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
FILE="mokka-${VERSION}-linux-${ARCH}.tar.gz"

if ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
  docker pull --platform "linux/${ARCH}" "${IMAGE}"
fi
# A local image built for another platform would ship the wrong binaries
# under an amd64 name.
image_arch=$(docker image inspect --format '{{.Architecture}}' "${IMAGE}")
if [ "${image_arch}" != "${ARCH}" ]; then
  echo "${IMAGE} is built for ${image_arch}, not ${ARCH}" >&2
  exit 1
fi

STAGE=$(mktemp -d)
CONTAINER=""
cleanup() {
  if [ -n "${CONTAINER}" ]; then
    docker rm "${CONTAINER}" >/dev/null
  fi
  rm -rf "${STAGE}"
}
trap cleanup EXIT
# mktemp makes the directory 0700, and the tarball's top entry would carry
# that mode onto the directory it is unpacked into.
chmod 0755 "${STAGE}"

CONTAINER=$(docker create "${IMAGE}")
mkdir -p "${STAGE}/usr"
docker cp "${CONTAINER}:/usr/local" "${STAGE}/usr/"

# An absolute link into the image's own /usr/local/libexec. Staging recreates
# it under the payload root, pointing at the nvidia-smi it stages, and needs
# only its directory, usr/local/bin, which stays.
rm -f "${STAGE}/usr/local/bin/nvidia-smi"

# An absolute link resolves against the host's root once unpacked, not the
# payload root: rewrite each one into /usr/local as a relative link, and fail
# on any other, since its target is not in the tarball.
outside=()
while IFS= read -r -d '' link; do
  target=$(readlink "${link}")
  case "${target}" in
    /usr/local | /usr/local/*)
      in_image="/${link#"${STAGE}"/}"
      relative=$(realpath --canonicalize-missing --no-symlinks \
        --relative-to="$(dirname "${in_image}")" "${target}")
      ln -sfn "${relative}" "${link}"
      ;;
    /*)
      outside+=("/${link#"${STAGE}"/} -> ${target}")
      ;;
  esac
done < <(find "${STAGE}" -type l -print0)
if [ "${#outside[@]}" -gt 0 ]; then
  echo "absolute symlinks pointing outside /usr/local in ${IMAGE}:" >&2
  printf '  %s\n' "${outside[@]}" >&2
  exit 1
fi

cp -R "${ROOT}/deployments/nvml-mock/helm/nvml-mock/profiles" "${STAGE}/profiles"
install -D -m 0644 "${ROOT}/deployments/standalone/mokka-agent.service" \
  "${STAGE}/share/systemd/mokka-agent.service"
install -D -m 0644 "${ROOT}/deployments/standalone/agent.env" \
  "${STAGE}/share/mokka/agent.env"

mkdir -p "${OUTDIR}"
tar --owner=0 --group=0 --numeric-owner -C "${STAGE}" -czf "${OUTDIR}/${FILE}" .
(cd "${OUTDIR}" && sha256sum "${FILE}" >"${FILE}.sha256")
echo "wrote ${OUTDIR}/${FILE} and ${OUTDIR}/${FILE}.sha256"
