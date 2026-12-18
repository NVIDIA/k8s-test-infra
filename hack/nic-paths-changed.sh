#!/bin/bash
# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
#
# Prints "true" when the change since BASE touches a path the NVSentinel NIC
# e2e guards, else "false". The CI pipeline runs that e2e on such changes
# only; it also runs nightly on its own schedule.
#
# Usage: hack/nic-paths-changed.sh BASE
#   BASE  a commit or ref; the change is HEAD against its merge base with
#         BASE, as a pull request's diff is. An all-zero SHA, as a new
#         branch's first push reports, or an unknown ref prints "true".
#
# Fails open: whenever the diff can't be worked out, it prints "true", so a
# NIC change is never merged untested because of a shallow clone.

set -uo pipefail

base="${1:?usage: $0 BASE}"

# Patterns are extended regular expressions on paths from the repository
# root. Keep them to code a NIC fault passes through, from nvml-mock-ctl to
# what a node daemon reads in the merged /sys, to the node agent and NRI
# plugin wiring and the chart templates that set it up, and to the e2e
# itself with the shared helpers it calls.
readonly NIC_PATHS=(
  '^cmd/nvml-mock-ctl/'
  '^cmd/node-agent/'
  '^cmd/nri-plugin/'
  '^internal/nic/'
  '^internal/nicsysfs/'
  '^internal/agent/[^/]+\.go$'
  '^internal/agent/(cri|nicfaults|netdev|sysoverlay)/'
  '^internal/syslayer/'
  '^internal/agent/install/'
  '^internal/installid/'
  '^internal/nri/'
  '^deployments/nvml-mock/helm/nvml-mock/templates/'
  '^deployments/nvml-mock/helm/nvml-mock/profiles/(gb300|vrnvl72)\.yaml$'
  '^deployments/nvml-mock/helm/nvml-mock/profiles/nics/'
  '^docs/guides/nv-sentinel/'
  '^tests/e2e/nvsentinel\.lock\.json$'
  '^tests/e2e/go/nvsentinel/'
  '^tests/e2e/go/framework/helm/'
  '^tests/e2e/go/scenario_nvsentinel'
  '^tests/e2e/go/(suite_cluster|suite_paths|scenario_nic_state|scenario_network_operator|scenario_network_operator_test|scenario_container_runtime_test)\.go$'
  '^\.github/workflows/(nvsentinel-e2e|nvml-mock-e2e-go)\.yaml$'
  '^hack/nic-paths-changed\.sh$'
)

if [[ "${base}" =~ ^0+$ ]]; then
  echo "new branch, no base to diff against" >&2
  echo true
  exit 0
fi

if ! merge_base=$(git merge-base "${base}" HEAD 2>/dev/null); then
  echo "no merge base between ${base} and HEAD" >&2
  echo true
  exit 0
fi

if ! changed=$(git diff --name-only "${merge_base}" HEAD); then
  echo "git diff ${merge_base} HEAD failed" >&2
  echo true
  exit 0
fi

pattern=$(IFS='|'; echo "${NIC_PATHS[*]}")
if matches=$(grep -E "${pattern}" <<<"${changed}"); then
  echo "NIC paths changed since ${base}:" >&2
  echo "${matches}" >&2
  echo true
else
  echo "no NIC path changed since ${base}" >&2
  echo false
fi
