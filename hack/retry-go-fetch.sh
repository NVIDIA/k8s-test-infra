#!/bin/bash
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
#
# Runs a Go command that downloads modules (`go install tool@version`,
# `go mod download`) and runs it again when the Go proxy answered with a 5xx or
# the connection to it broke.
#
# Go itself never retries a proxy request. A short 502/503/504 from the proxy,
# or a download cut off half way ("unexpected EOF", "connection reset by
# peer"), fails the whole job. Go writes a download to a temporary file and
# deletes it on error, so a new try starts clean. Any other failure (401, 403,
# 404, a compile error) fails at once: retrying those only delays the real
# error.
#
# Waits double after each try, plus a random part up to the same length
# (2-4s, 4-8s, 8-16s, 16-32s by default), so parallel jobs don't retry in step.
#
#   GO_FETCH_ATTEMPTS    tries in all, default 5
#   GO_FETCH_BASE_DELAY  first wait in seconds, before the random part, default 2

set -uo pipefail

attempts="${GO_FETCH_ATTEMPTS:-5}"
delay="${GO_FETCH_BASE_DELAY:-2}"

if [ "$#" -eq 0 ]; then
	echo "usage: $0 <command> [args...]" >&2
	exit 2
fi

# A transport error after a quoted proxy URL: the connection closed early
# ("EOF", "unexpected EOF"), was reset or timed out, or HTTP/2 dropped the
# stream.
network_error='"https?://[^"]+": .*(EOF|connection reset by peer|TLS handshake timeout|i/o timeout|stream error)'

err="$(mktemp)"
trap 'rm -f "${err}"' EXIT

for ((try = 1; ; try++)); do
	# stderr is held back until the command ends, so it can be searched.
	"$@" 2>"${err}"
	status=$?
	cat "${err}" >&2
	if [ "${status}" -eq 0 ]; then
		exit 0
	fi
	# Go prints proxy errors as "...: 502 Bad Gateway", and a broken connection
	# as `Get "<url>": <error>` or `read "<url>": <error>`. Network errors only
	# count after a URL, so a compile error such as "syntax error: unexpected
	# EOF" still fails at once.
	if ! grep -Eq -e ': 5[0-9]{2} [A-Za-z]' \
		-e "${network_error}" "${err}"; then
		exit "${status}"
	fi
	if [ "${try}" -ge "${attempts}" ]; then
		echo "retry-go-fetch: the Go proxy download still failed after ${attempts} tries: $*" >&2
		exit "${status}"
	fi
	wait_s=$((delay + RANDOM % (delay + 1)))
	echo "retry-go-fetch: the Go proxy download failed; try $((try + 1)) of ${attempts} in ${wait_s}s: $*" >&2
	sleep "${wait_s}"
	delay=$((delay * 2))
done
