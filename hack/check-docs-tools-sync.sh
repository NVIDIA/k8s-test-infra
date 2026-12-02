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

# Keep the component reference pages and cmd/ in agreement.
#
# The failure this exists to catch: a binary is deleted or renamed and its
# reference page is left behind, or a new binary lands with no page at all.
# Neither shows up in a docs build, because a page nothing links to still
# renders and a missing page is not a broken link. The drift is only visible
# when a reader follows the documentation and finds the binary is not there.

set -euo pipefail
shopt -s nullglob

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

# Operator references can live outside docs/tools/. Register their exact paths
# so both missing documentation and references to removed commands are checked.
reference_pages=(
  mokka-kwok:docs/components/mokka-kwok.md
  nvml-mock-ctl:docs/nvml-mock-ctl.md
  mokka-kubelet-helper:docs/components/mokka-kubelet-helper.md
  mokka-procfs-hook:docs/components/mokka-procfs-hook.md
)

# is_component reports whether cmd/<name> builds a binary. Keyed on a main.go
# rather than on the directory, because `make build` finds its packages the
# same way and a helper package under cmd/ produces nothing to document.
#
# A nested cmd/foo/bar/main.go is deliberately not handled: `make build` names
# that binary foo-bar, which this would look for at docs/tools/foo.md. Nothing
# under cmd/ is nested today, and guessing at the shape of a layout nobody has
# adopted would be the wrong thing to encode.
is_component() {
  [ -n "$(find "cmd/$1" -name main.go -print -quit 2>/dev/null)" ]
}

has_reference_page() {
  local name="$1" reference
  if [ "${#reference_pages[@]}" -eq 0 ]; then
    return 1
  fi
  for reference in "${reference_pages[@]}"; do
    if [ "${reference%%:*}" = "${name}" ]; then
      [ -f "${reference#*:}" ]
      return
    fi
  done
  return 1
}

orphan_pages=()
for page in docs/tools/*.md; do
  name="$(basename "${page}" .md)"
  if [ "${name}" = "README" ]; then
    continue
  fi
  if ! is_component "${name}"; then
    orphan_pages+=("${page}")
  fi
done

undocumented=()
for dir in cmd/*/; do
  name="$(basename "${dir}")"
  if ! is_component "${name}"; then
    continue
  fi
  if [ ! -f "docs/tools/${name}.md" ] && ! has_reference_page "${name}"; then
    undocumented+=("${name}")
  fi
done

stale_references=()
missing_references=()
if [ "${#reference_pages[@]}" -gt 0 ]; then
  for reference in "${reference_pages[@]}"; do
    name="${reference%%:*}"
    page="${reference#*:}"
    if ! is_component "${name}"; then
      stale_references+=("${page}")
    elif [ ! -f "${page}" ]; then
      missing_references+=("${page}")
    fi
  done
fi

status=0

if [ "${#orphan_pages[@]}" -gt 0 ]; then
  echo "ERROR: documented under docs/tools/ but no cmd/<name> builds them:" >&2
  printf '  %s\n' "${orphan_pages[@]}" >&2
  status=1
fi

if [ "${#undocumented[@]}" -gt 0 ]; then
  echo "ERROR: built from cmd/ but documented nowhere. Add docs/tools/<name>.md," >&2
  echo "       or register its documentation path in reference_pages in $0:" >&2
  printf '  %s\n' "${undocumented[@]}" >&2
  status=1
fi

if [ "${#stale_references[@]}" -gt 0 ]; then
  echo "ERROR: registered reference pages have no cmd/<name> behind them." >&2
  echo "       Delete the page and its reference_pages entry:" >&2
  printf '  %s\n' "${stale_references[@]}" >&2
  status=1
fi

if [ "${#missing_references[@]}" -gt 0 ]; then
  echo "ERROR: registered reference pages are missing:" >&2
  printf '  %s\n' "${missing_references[@]}" >&2
  status=1
fi

if [ "${status}" -ne 0 ]; then
  exit "${status}"
fi

echo "component pages are in sync with cmd/"
