#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

set -euo pipefail

release=https://github.com/kubernetes-sigs/kwok/releases/download/v0.8.0
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"

# Each installation needs a fresh redirect to GitHub's signed release assets.
for manifest in kwok.yaml stage-fast.yaml; do
  curl --fail --silent --show-error --location --retry 4 --retry-all-errors \
    --connect-timeout 10 --max-time 45 --output "$manifest" \
    "$release/$manifest?download=$(date +%s)"
done
shasum -a 256 --check <<'SUMS'
a4c16e6431e382dcb5c1903139344b7a68652f16a6460337fe17a678a426f405  kwok.yaml
2f28d95564ec43056c0873f7a25ac7d2a5bba4c8496c72f8b3ee73fd4f54ee24  stage-fast.yaml
SUMS

# The Stage CRD exceeds the size limit for the client-side apply annotation.
kubectl --context "$KWOK_CONTEXT" apply --server-side -f kwok.yaml
kubectl --context "$KWOK_CONTEXT" wait --for=condition=Established crd/stages.kwok.x-k8s.io --timeout=90s
kubectl --context "$KWOK_CONTEXT" apply -f stage-fast.yaml
