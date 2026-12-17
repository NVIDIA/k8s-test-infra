#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

# Validate .github/security-insights.yml against the OpenSSF Security Insights
# schema it declares.
#
# Nothing in this repository reads that file, so a misspelled key, a value
# outside an allowed set or a missing required field would otherwise surface
# only when an outside tool fails to parse it.
#
# Both inputs are pinned to exact content. CUE is built from source with
# `go install`, and the module hash recorded in the binary must equal the one
# below, so a bypassed checksum database cannot substitute other code. The
# schema is fetched at its release tag and must match a sha256, so a tag that
# moves fails the check instead of validating against an unreviewed schema.

set -euo pipefail

readonly CUE_VERSION=v0.17.1
# cuelang.org/go v0.17.1 as recorded by sum.golang.org.
readonly CUE_MODULE_SUM='h1:liOkxZDqTHrzq0USJX+6bMYOZ5PSf+wzvQr15AHpDCQ='

# Must equal header.schema-version in the file. Bump the version, the digest
# and the file together.
readonly SCHEMA_VERSION=2.2.0
# spec/schema.cue at ossf/security-insights tag v2.2.0 (commit 701ac2a02ef1).
readonly SCHEMA_SHA256=4e4b61470b5484fc8969f2a8a77ffbe0712a7c8a870c2079188f246c14cd58b1
readonly SCHEMA_URL="https://raw.githubusercontent.com/ossf/security-insights/v${SCHEMA_VERSION}/spec/schema.cue"

readonly INSIGHTS_FILE=.github/security-insights.yml

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly REPO_ROOT
readonly BIN_DIR="${REPO_ROOT}/tmp/bin"
readonly CUE_BIN="${BIN_DIR}/cue"
readonly SCHEMA_FILE="${REPO_ROOT}/tmp/security-insights/schema-v${SCHEMA_VERSION}.cue"
readonly WANT_MODULE="cuelang.org/go ${CUE_VERSION} ${CUE_MODULE_SUM}"

cd "${REPO_ROOT}"

# Prints the module, version and hash the binary was built from. It reads the
# embedded build info and never runs the binary; prints nothing when it is
# missing.
cue_module() {
	{ go version -m "${CUE_BIN}" 2>/dev/null || true; } | awk '$1 == "mod" { print $2, $3, $4 }'
}

sha256_of() {
	local output
	if command -v sha256sum >/dev/null 2>&1; then
		output=$(sha256sum "$1")
	elif command -v shasum >/dev/null 2>&1; then
		output=$(shasum -a 256 "$1")
	else
		printf 'cannot verify the schema: sha256sum or shasum is required\n' >&2
		return 1
	fi
	printf '%s\n' "${output%% *}"
}

if ! command -v go >/dev/null 2>&1; then
	printf 'go is required to build cue %s\n' "${CUE_VERSION}" >&2
	exit 1
fi

if [[ $(cue_module) != "${WANT_MODULE}" ]]; then
	mkdir -p "${BIN_DIR}"
	GOBIN="${BIN_DIR}" "${REPO_ROOT}/hack/retry-go-fetch.sh" go install "cuelang.org/go/cmd/cue@${CUE_VERSION}"
	got_module=$(cue_module)
	if [[ "${got_module}" != "${WANT_MODULE}" ]]; then
		rm -f "${CUE_BIN}"
		printf 'cue module mismatch: expected %s, got %s\n' "${WANT_MODULE}" "${got_module}" >&2
		exit 1
	fi
fi

if [[ ! -f "${SCHEMA_FILE}" ]]; then
	mkdir -p "$(dirname "${SCHEMA_FILE}")"
	download=$(mktemp "${SCHEMA_FILE}.XXXXXX")
	trap 'rm -f "${download}"' EXIT
	curl --fail --silent --show-error --location --retry 3 --output "${download}" "${SCHEMA_URL}"
	mv "${download}" "${SCHEMA_FILE}"
fi

# Checked on every run, so a cached copy is held to the same pin as a download.
schema_sha256=$(sha256_of "${SCHEMA_FILE}")
if [[ "${schema_sha256}" != "${SCHEMA_SHA256}" ]]; then
	rm -f "${SCHEMA_FILE}"
	printf 'schema checksum mismatch for %s: expected %s, got %s\n' \
		"${SCHEMA_URL}" "${SCHEMA_SHA256}" "${schema_sha256}" >&2
	exit 1
fi

declared=$("${CUE_BIN}" export --out text -e 'header."schema-version"' "${INSIGHTS_FILE}")
if [[ "${declared}" != "${SCHEMA_VERSION}" ]]; then
	printf '%s declares schema-version %s, but %s pins %s. Update them together.\n' \
		"${INSIGHTS_FILE}" "${declared}" "${BASH_SOURCE[0]}" "${SCHEMA_VERSION}" >&2
	exit 1
fi

"${CUE_BIN}" vet -d '#SecurityInsights' "${SCHEMA_FILE}" "${INSIGHTS_FILE}"
printf '%s is valid against Security Insights schema v%s\n' "${INSIGHTS_FILE}" "${SCHEMA_VERSION}"
