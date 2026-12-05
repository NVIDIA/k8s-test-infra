#!/usr/bin/env bash
# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
#
# Builds the Topograph image the Topograph e2e installs, from the commit pinned
# in tests/e2e/topograph.lock.json, with Topograph's own Dockerfile, unchanged.
#
#   hack/topograph-image.sh <dir> <image>
#
# <dir> keeps the verified archive, the source with its modules vendored, and
# the image saved as a tarball, so a cached <dir> needs no network: CI caches it
# keyed on the lock. The chart the e2e installs is <dir>/src/charts/topograph.
# Modules are vendored on the host, where the Go proxy is configured; the
# Dockerfile's `go build` then reads vendor/ instead of downloading.
set -euo pipefail

dir=${1:?usage: $0 <dir> <image>}
image=${2:?usage: $0 <dir> <image>}
lock=$(cd "$(dirname "$0")/.." && pwd)/tests/e2e/topograph.lock.json

field() { jq -er "$1" "$lock"; }
commit=$(field .commit)
url=$(field .archive.url)
sum=$(field .archive.sha256)
lldpd=$(field .api.lldpdRelease)
arch=${TOPOGRAPH_ARCH:-$(docker version --format '{{.Server.Arch}}')}

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi | cut -d' ' -f1
}

mkdir -p "$dir"
archive=$dir/topograph-$commit.tar.gz
if [[ ! -f $archive ]]; then
  echo "downloading $url" >&2
  curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors -o "$archive.part" "$url"
  mv "$archive.part" "$archive"
fi
if [[ $(sha256 "$archive") != "$sum" ]]; then
  echo "error: $archive does not match the sha256 in $lock; delete it to download again" >&2
  exit 1
fi

# The source directory is named for the commit, so a bumped lock never reuses
# an older tree; src is a link to it, the stable path the e2e reads the chart
# from.
src=$dir/src-$commit
if [[ ! -d $src ]]; then
  tmp=$(mktemp -d "$dir/src.XXXXXX")
  # A failed extract or vendor (an expired proxy token, say) leaves no
  # half-built tree behind.
  trap 'rm -rf "$tmp"' EXIT
  tar -xzf "$archive" -C "$tmp" --strip-components=1
  (cd "$tmp" && go mod vendor)
  mv "$tmp" "$src"
  trap - EXIT
fi
ln -sfn "src-$commit" "$dir/src"

# The tarball holds the image under a tag named for its inputs, not the
# requested name, so a cached build serves any name asked for. The key hashes
# the lock and this script, so a new lldpd release or build flag on the same
# commit builds afresh instead of loading a stale image.
key=$(cat "$lock" "$0" | sha256 - | cut -c1-12)
tarball=$dir/image-${commit:0:12}-$arch-$key.tar
cached=mokka-e2e-cache/topograph:${commit:0:12}-$arch-$key
if [[ -f $tarball ]]; then
  docker load -q -i "$tarball" >&2
else
  # LLDP_VERSION pins the broker's lldpcli to the lldpd release Mokka's node
  # agent runs: a mismatch makes lldpcli report no neighbors and exit 0.
  docker build -t "$cached" \
    --build-arg TARGETOS=linux --build-arg TARGETARCH="$arch" \
    --build-arg GIT_REF="${commit:0:7}" --build-arg LLDP_VERSION="$lldpd-*" \
    "$src" >&2
  docker save -o "$tarball.part" "$cached"
  mv "$tarball.part" "$tarball"
fi
docker tag "$cached" "$image"
echo "$image"
