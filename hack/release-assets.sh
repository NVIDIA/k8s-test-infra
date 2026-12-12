#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

# Collect the files a GitHub release carries besides its notes: the SPDX SBOM
# of every image the release published, and a checksums.txt over them. Each
# SBOM is the predicate of the attestation that the image's publish workflow
# signed at the release tag, taken only after cosign verifies that signature.
# An image is expected when its publish workflow is in the tag's tree, so a
# release tagged before a workflow existed needs no SBOM for that image. The
# release-assets workflow attests and uploads what this writes.
#
# Usage: hack/release-assets.sh X.Y.Z OUTDIR
#
# Run it from a checkout that has the tag vX.Y.Z. Read-only on the remote side:
# it resolves image tags and verifies attestations. It writes only OUTDIR, which
# must not exist yet and is created once every SBOM is in hand, so a failed run
# leaves nothing to upload. Each image prints one `ok:`, `skip:` or `FAIL:`
# line (the control plane one per platform). The exit code is 1 if any check
# failed, and 2 if the script could not run at all.
set -uo pipefail

usage() {
  echo "usage: $0 X.Y.Z OUTDIR (the release version without the leading v, e.g. 0.9.0, and a directory that does not exist yet)" >&2
  exit 2
}
# The same stable versions the publish workflows release (hack/chart-publish-version.sh).
[ $# -eq 2 ] && [ -n "$2" ] && [[ $1 =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || usage

missing=""
for tool in git docker cosign jq; do
  if ! command -v "$tool" > /dev/null; then
    missing="$missing $tool"
  elif [ "$tool" = docker ]; then
    # Without the buildx plugin every image would read "does not resolve".
    docker buildx version > /dev/null 2>&1 || missing="$missing docker-buildx"
  fi
done
if command -v sha256sum > /dev/null; then
  sha256=(sha256sum)
elif command -v shasum > /dev/null; then
  sha256=(shasum -a 256)
else
  missing="$missing sha256sum-or-shasum"
fi
if [ -n "$missing" ]; then
  echo "$0: missing required tools:$missing" >&2
  exit 2
fi

V=$1
OUT=$2
TAG=v$V
REPO=NVIDIA/k8s-test-infra
REGISTRY=ghcr.io/nvidia
ISSUER=https://token.actions.githubusercontent.com
SPDX=https://spdx.dev/Document
# A registry read can come back short: one run saw only the signature bundle
# of an image whose SBOM attestation verified seconds later. So a failed
# verification is tried three times before it counts.
ATTEMPTS=3
RETRY_DELAY=${RELEASE_ASSETS_RETRY_DELAY:-10}

if [ -e "$OUT" ]; then
  echo "$0: $OUT already exists; give a directory that does not exist yet" >&2
  exit 2
fi
if ! git cat-file -e "refs/tags/$TAG^{commit}" 2> /dev/null; then
  echo "$0: tag $TAG is not in this checkout; fetch it first: git fetch origin +refs/tags/$TAG:refs/tags/$TAG" >&2
  exit 2
fi

# The template is explicit because BSD mktemp ignores TMPDIR without one.
scratch=$(mktemp -d "${TMPDIR:-/tmp}/release-assets.XXXXXX") || exit 2
trap 'rm -rf "$scratch"' EXIT
assets=$scratch/assets
mkdir "$assets" || exit 2
out=$scratch/out
err=$scratch/err

expected=0
sboms=0
failed=0

fail() {
  failed=$((failed + 1))
  echo "FAIL: $1"
}

# tool_error <command>: the failing tool's last lines, kept off stdout so the
# report stays one line per check.
tool_error() {
  {
    echo "$1 failed:"
    tail -n 5 "$err" | sed 's/^/  /'
  } >&2
}

# sbom <image@digest> <workflow> <asset>: write the SPDX document that
# <workflow> attested for the digest at the release tag.
sbom() {
  local ref=$1 workflow=$2 asset=$3 attempt=1
  until cosign verify-attestation --type spdxjson \
    --certificate-identity "https://github.com/$REPO/.github/workflows/$workflow@refs/tags/$TAG" \
    --certificate-oidc-issuer "$ISSUER" "$ref" > "$out" 2> "$err"; do
    if [ "$attempt" -ge "$ATTEMPTS" ]; then
      tool_error "cosign verify-attestation $ref"
      fail "$asset: no SBOM attestation from $workflow@refs/tags/$TAG verifies for $ref"
      return
    fi
    echo "cosign verify-attestation $ref failed (attempt $attempt of $ATTEMPTS); retrying in ${RETRY_DELAY}s" >&2
    attempt=$((attempt + 1))
    sleep "$RETRY_DELAY"
  done
  # cosign prints one DSSE envelope per verified attestation. Only an SPDX
  # statement may become the file; when a publish step ran twice and left two,
  # the newer SBOM is taken.
  if ! jq -cs --arg type "$SPDX" '
      map(.payload | @base64d | fromjson | select(.predicateType == $type))
      | sort_by(.predicate.creationInfo.created) | last | .predicate // empty' \
    "$out" > "$assets/$asset" 2> "$err"; then
    tool_error "jq over the attestation of $ref"
    rm -f "$assets/$asset"
    fail "$asset: cannot read the attestation verified for $ref"
    return
  fi
  if [ ! -s "$assets/$asset" ]; then
    rm -f "$assets/$asset"
    fail "$asset: the attestation verified for $ref holds no SPDX document"
    return
  fi
  sboms=$((sboms + 1))
  echo "ok: $asset from $ref, attested by $workflow"
}

# collect <image> <workflow> [<platform>...]: with no platform the image's
# index digest carries its SBOM; otherwise each listed platform digest does.
collect() {
  local image=$1 workflow=$2 ref index digest platform
  shift 2
  ref=$REGISTRY/$image:$V
  if ! git cat-file -e "refs/tags/$TAG:.github/workflows/$workflow" 2> /dev/null; then
    echo "skip: $image: $TAG has no .github/workflows/$workflow"
    return
  fi
  expected=$((expected + 1))
  if ! index=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$ref" 2> "$err"); then
    tool_error "docker buildx imagetools inspect $ref"
    fail "$ref does not resolve; has the $workflow run for $TAG succeeded?"
    return
  fi
  if [ $# -eq 0 ]; then
    digest=$(jq -r '.digest // empty' <<< "$index")
    sbom "$REGISTRY/$image@$digest" "$workflow" "$image-$V.sbom.spdx.json"
    return
  fi
  for platform; do
    digest=$(jq -r --arg os "${platform%%/*}" --arg arch "${platform#*/}" \
      'first(.manifests[]? | select(.platform.os == $os and .platform.architecture == $arch) | .digest) // empty' <<< "$index")
    if [ -z "$digest" ]; then
      fail "$image-$V-${platform/\//-}.sbom.spdx.json: $ref has no $platform manifest"
      continue
    fi
    sbom "$REGISTRY/$image@$digest" "$workflow" "$image-$V-${platform/\//-}.sbom.spdx.json"
  done
}

# Where each publish workflow attests its SBOM: nvml-mock and mokka-kwok on the
# index digest, the control plane on each platform digest.
collect nvml-mock nvml-mock-publish.yaml
collect mokka-control-plane mokka-control-plane-publish.yaml linux/amd64 linux/arm64
collect mokka-kwok mokka-kwok-publish.yaml

if [ "$expected" -eq 0 ]; then
  fail "$TAG has none of the image publish workflows"
fi
if [ "$failed" -ne 0 ]; then
  echo "summary: $failed failed for $TAG; nothing written"
  exit 1
fi

# The C locale sorts the glob bytewise, so the file is the same on every machine.
if ! (export LC_ALL=C && cd "$assets" && "${sha256[@]}" -- *.sbom.spdx.json > checksums.txt); then
  echo "$0: could not checksum the SBOMs" >&2
  exit 2
fi
if ! mv "$assets" "$OUT"; then
  echo "$0: could not move the assets to $OUT" >&2
  exit 2
fi
echo "summary: $sboms SBOMs and checksums.txt written to $OUT for $TAG"
