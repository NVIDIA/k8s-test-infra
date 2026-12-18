#!/usr/bin/env bash
# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
#
# Demo: prove that NVIDIA NVSentinel DETECTS a GPU thermal condition on mock
# GPUs and REMEDIATES the node (cordon + drain), then AUTO-RECOVERS it (uncordon)
# once the GPU cools down — all on a local Kind cluster with no physical GPUs.
#
# The fault under test is a THERMAL MARGIN violation. NVSentinel's
# GpuThermalMarginWatch compares each GPU's live signed T.Limit margin
# (DCGM field 153) against the per-GPU hardware slowdown offset that the
# metadata-collector reads once from NVML field 194
# (NVML_FI_DEV_TEMPERATURE_SLOWDOWN_TLIMIT) and publishes to gpu_metadata.json.
# When the margin drops below that offset the GPU is unhealthy; when it recovers
# the check clears on its own — no DCGM restart required (unlike latched XID/ECC
# faults).
#
# Pipeline exercised:
#   nvml-mock (fake libnvidia-ml) --> GPU Operator standalone DCGM (nv-hostengine)
#     --> NVSentinel GPU Health Monitor (GpuThermalMarginWatch, field 153 vs the
#         slowdown offset from metadata-collector) --> platform-connector
#     --> MongoDB --> fault-quarantine (cordon) --> node-drainer (drain)
#   cool down --> margin re-opens --> healthy events --> fault-quarantine UNCORDON
#
# Topology: 1 control-plane + 2 workers. The mock GPUs + GPU Operator operands
# run on the workers (labeled nvml-mock-gpu=true); the NVSentinel control-plane
# pipeline + MongoDB are pinned to the control-plane so draining a GPU worker
# never evicts the pipeline doing the draining. When one worker's GPU overheats,
# NVSentinel cordons/drains it and the sample GPU workload reschedules onto the
# second, healthy worker.
#
# This is a green-path demo: every phase is expected to succeed, and the script
# exits non-zero at the first one that does not. It is re-runnable (reuses the
# cluster unless FORCE_RECREATE=true).
set -euo pipefail

# --- Configuration (override via env) ----------------------------------------
CLUSTER_NAME="${CLUSTER_NAME:-nvml-mock-nvsentinel}"
KUBE_CONTEXT="kind-${CLUSTER_NAME}"
IMAGE_NAME="${IMAGE_NAME:-nvml-mock:nvsentinel-demo}"
CHART_PATH="deployments/nvml-mock/helm/nvml-mock"
DEMO_DIR="docs/guides/nv-sentinel"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"

: "${GPU_PROFILE:=h100}"
: "${FORCE_RECREATE:=false}"
: "${KIND_NODE_IMAGE:=kindest/node:v1.35.0}"
# NVSentinel's NIC health monitor exits when the metadata collector finds no
# NIC, so run it only on a profile that declares NIC slots (gb300, vrnvl72).
if [[ -z "${NIC_HEALTH_MONITOR:-}" ]]; then
  NIC_HEALTH_MONITOR=false
  grep -q '^nics:' "${REPO_ROOT}/deployments/nvml-mock/helm/nvml-mock/profiles/${GPU_PROFILE}.yaml" 2>/dev/null \
    && NIC_HEALTH_MONITOR=true
fi

: "${NAMESPACE:=mokka}"
: "${WORKLOAD_NAMESPACE:=default}"
: "${GPU_OPERATOR_NAMESPACE:=gpu-operator}"
: "${GPU_OPERATOR_VERSION:=v26.7.3}"
: "${CERT_MANAGER_VERSION:=v1.19.1}"
: "${NVSENTINEL_NAMESPACE:=nvsentinel}"
: "${NVSENTINEL_VERSION:=v1.36.0}"
: "${NVSENTINEL_CHART:=oci://ghcr.io/nvidia/nvsentinel}"

# The GPU (index) overheated on the target worker.
: "${TARGET_GPU:=0}"
# Temperature (C) to pin on the target GPU. It must be strictly ABOVE the mock
# profile's slowdown threshold: GpuThermalMarginWatch fails only once the
# T.Limit margin (DCGM field 153) drops BELOW the slowdown offset, so pinning
# exactly at the threshold leaves a margin of 0 and never trips. Thresholds vary
# per profile (h100 slows down at 87C, gb300 at 90C), so this is set well clear
# of every profile rather than tuned to one board.
: "${HOT_TEMP_C:=142}"
# Node label that pins the mock + GPU operands to the GPU workers.
GPU_NODE_LABEL="nvml-mock-gpu=true"

info() { echo "==> $*"; }
warn() { echo "WARN: $*" >&2; }
fail() { echo "ERROR: $*" >&2; exit 1; }
kubectl_ctx() { command kubectl --context "${KUBE_CONTEXT}" "$@"; }
observe() { echo "--- \$ $* ---"; "$@" 2>&1 || warn "(non-fatal) command failed: $*"; }
is_cordoned() {
  [[ "$(kubectl_ctx get node "$1" -o jsonpath='{.spec.unschedulable}' 2>/dev/null || true)" == "true" ]]
}
# Each GPU worker's cordon state and the NVSentinel checks failing on it (its
# Gpu* node conditions that are True), so a failed phase shows the cause.
report_workers() {
  local node
  for node in "${WORKERS[@]}"; do
    if is_cordoned "${node}"; then echo "--- ${node}: cordoned ---"; else echo "--- ${node}: schedulable ---"; fi
    kubectl_ctx get node "${node}" \
      -o jsonpath='{range .status.conditions[?(@.status=="True")]}{.type}{": "}{.message}{"\n"}{end}' 2>/dev/null \
      | grep '^Gpu' || echo "(no failing NVSentinel checks)"
  done
}
# On any exit: drop the chart pulled below and, if a phase failed while the GPU
# was still pinned hot, cool it so that a re-run starts from a healthy node.
gpu_hot=false
cleanup() {
  if [[ "${gpu_hot}" == "true" ]]; then
    warn "cooling GPU ${TARGET_GPU} on ${TARGET_NODE} before exiting"
    kubectl_ctx -n "${NAMESPACE}" exec "${MOCK_POD}" -- nvml-mock-ctl reset --gpu "${TARGET_GPU}" || true
  fi
  if [[ -n "${NVSENTINEL_CHART_DIR:-}" ]]; then
    rm -rf "${NVSENTINEL_CHART_DIR}"
  fi
}
trap cleanup EXIT

# --- Preflight ----------------------------------------------------------------
for bin in docker kind kubectl helm; do
  command -v "${bin}" >/dev/null 2>&1 || fail "${bin} is required"
done
# The chart takes the image repository and tag separately.
[[ "${IMAGE_NAME##*/}" == *:* ]] || fail "IMAGE_NAME must be repository:tag, got '${IMAGE_NAME}'"
IMAGE_REPOSITORY="${IMAGE_NAME%:*}"
IMAGE_TAG="${IMAGE_NAME##*:}"

# --- Kind cluster -------------------------------------------------------------
if kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
  if [[ "${FORCE_RECREATE}" == "true" ]]; then
    info "Deleting existing Kind cluster '${CLUSTER_NAME}'"
    kind delete cluster --name "${CLUSTER_NAME}"
  else
    info "Reusing existing Kind cluster '${CLUSTER_NAME}' (set FORCE_RECREATE=true to recreate)"
  fi
fi
if ! kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
  info "Creating Kind cluster '${CLUSTER_NAME}' (1 control-plane + 2 workers, CDI enabled)"
  kind create cluster --name "${CLUSTER_NAME}" \
    --image "${KIND_NODE_IMAGE}" \
    --config="${REPO_ROOT}/${DEMO_DIR}/kind.yaml"
fi

# Worker node names == docker container names (default kind naming).
# Populated with a while-read loop rather than mapfile: mapfile is a bash 4.0
# builtin and macOS ships bash 3.2, where it aborts the demo outright with
# "mapfile: command not found" before anything has been demonstrated.
WORKERS=()
while IFS= read -r worker_node; do
  [ -n "${worker_node}" ] && WORKERS+=("${worker_node}")
done < <(kind get nodes --name "${CLUSTER_NAME}" | grep -v control-plane | sort)
[[ "${#WORKERS[@]}" -ge 1 ]] || fail "no worker nodes found"
info "GPU workers: ${WORKERS[*]}"

# --- Node "syslog" for the syslog health monitor ------------------------------
# The monitor opens the journal DIRECTORY under a /var/log hostPath and admits
# only kernel-transport entries, neither of which a stock Kind node offers: it
# keeps a volatile journal in /run/log/journal and ships ReadKMsg=no, so the
# Xid the node agent puts on /dev/kmsg is dropped. Both restarts
# are needed — journald cannot reload, and it does not create /var/log/journal
# itself; journal-flush is what creates it and moves the journal there.
#
# Exactly one node, because the kernel ring buffer is not namespaced: every Kind
# node on this host shares the machine's, so an Xid injected on any node reaches
# all of them. Enabling ingestion everywhere would have each node's monitor
# report the same fault and NVSentinel quarantine the whole cluster.
SYSLOG_NODE="${WORKERS[0]}"
info "Enabling persistent kernel-log journaling on ${SYSLOG_NODE}"
docker exec "${SYSLOG_NODE}" bash -c '
set -e
mkdir -p /etc/systemd/journald.conf.d
cat > /etc/systemd/journald.conf.d/99-node-syslog.conf <<EOF
[Journal]
Storage=persistent
ReadKMsg=yes
EOF
systemctl restart systemd-journald
systemctl restart systemd-journal-flush
'

# --- Label GPU workers ---------------------------------------------------------
# The nvml-mock node daemon installs the NVIDIA container runtime and registers
# the nvidia handler on each node it runs on, so the workers need nothing else.
for node in "${WORKERS[@]}"; do
  info "Labeling ${node} with ${GPU_NODE_LABEL}"
  kubectl_ctx label node "${node}" "${GPU_NODE_LABEL}" --overwrite
done

# --- Build + load the nvml-mock image -----------------------------------------
info "Building nvml-mock image: ${IMAGE_NAME}"
docker build -t "${IMAGE_NAME}" -f "${REPO_ROOT}/deployments/nvml-mock/Dockerfile" "${REPO_ROOT}"
info "Loading image into Kind"
kind load docker-image "${IMAGE_NAME}" --name "${CLUSTER_NAME}"

# --- Install nvml-mock (pinned to the GPU workers) ----------------------------
# mokka-values.yaml selects NVSentinel's NIC health monitor and metadata
# collector for Mokka's merged /sys, where they find the profile's simulated
# NICs (see "Fail a NIC" in the README).
# nodeAgent.kernelLog is what this demo turns on: the chart ships it off, since
# it makes the node-agent container privileged, and without it an injected Xid
# reaches NVML alone -- invisible to NVSentinel's syslog monitor, which is the
# half of NVSentinel this demo exists to show.
info "Installing nvml-mock (profile=${GPU_PROFILE}) on the GPU workers"
helm upgrade --install nvml-mock "${REPO_ROOT}/${CHART_PATH}" \
  --kube-context "${KUBE_CONTEXT}" \
  --namespace "${NAMESPACE}" --create-namespace \
  --set "image.repository=${IMAGE_REPOSITORY}" \
  --set-string "image.tag=${IMAGE_TAG}" \
  --set "gpu.profile=${GPU_PROFILE}" \
  --set gpu.dynamicMetrics.enabled=true \
  --set-string "nodeSelector.nvml-mock-gpu=true" \
  --set nodeAgent.kernelLog.enabled=true \
  -f "${REPO_ROOT}/${DEMO_DIR}/mokka-values.yaml" \
  --wait --timeout 180s
# Helm 3's --wait lets up to a quarter of the node pods, rounded up, stay
# unready (the chart's maxUnavailable), so wait for every node before the GPU
# Operator lands on them.
kubectl_ctx -n "${NAMESPACE}" rollout status daemonset/nvml-mock --timeout=180s

# --- Install the NVIDIA GPU Operator with standalone DCGM ---------------------
# gpu-operator-values.yaml disables the real driver/toolkit (the mock provides
# them) and, unlike the repo e2e, ENABLES the standalone DCGM (nv-hostengine)
# DaemonSet + Service on :5555 that NVSentinel's GPU Health Monitor polls.
info "Adding NVIDIA Helm repo + installing GPU Operator ${GPU_OPERATOR_VERSION}"
helm repo add nvidia https://helm.ngc.nvidia.com/nvidia >/dev/null 2>&1 || true
helm repo update nvidia >/dev/null 2>&1 || helm repo update >/dev/null 2>&1
helm upgrade --install gpu-operator nvidia/gpu-operator \
  --kube-context "${KUBE_CONTEXT}" \
  --namespace "${GPU_OPERATOR_NAMESPACE}" --create-namespace \
  --version "${GPU_OPERATOR_VERSION}" \
  -f "${REPO_ROOT}/${DEMO_DIR}/gpu-operator-values.yaml" \
  --wait --timeout 8m

info "Waiting for a GPU worker to advertise nvidia.com/gpu"
for _ in $(seq 1 60); do
  alloc=$(kubectl_ctx get node "${WORKERS[0]}" -o 'jsonpath={.status.allocatable.nvidia\.com/gpu}' 2>/dev/null || true)
  [[ -n "${alloc}" && "${alloc}" != "0" ]] && { info "${WORKERS[0]} advertises nvidia.com/gpu=${alloc}"; break; }
  sleep 5
done

# --- Install cert-manager (NVSentinel + MongoDB TLS dependency) ---------------
if ! kubectl_ctx get ns cert-manager >/dev/null 2>&1; then
  info "Installing cert-manager ${CERT_MANAGER_VERSION}"
  kubectl_ctx apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
fi
info "Waiting for cert-manager to be ready"
# Generous timeout: on a busy host (e.g. several Kind clusters at once) the GPU
# workers can be CPU-saturated during GPU Operator bring-up, slowing the
# cert-manager image pulls.
kubectl_ctx -n cert-manager wait --for=condition=Available deploy --all --timeout=600s

# --- Install NVSentinel --------------------------------------------------------
# NOTE: install WITHOUT --wait. Bringing up the datastore is a multi-step dance
# (Percona operator -> PerconaServerMongoDB CR -> cert-manager certs -> the
# collection-setup Job), and the DB-consuming pods stay unready until it
# finishes. --wait would just block Helm for the whole sequence and time out.
#
# Without --wait, Helm 4 also does not wait for the CRDs it installs from the
# chart's crds/ directories to be served, and the install can fail with
# 'no matches for kind "PerconaServerMongoDB"'. So apply the Percona CRDs first
# and wait for them; Helm then finds them present. Server-side, because they
# are too large for the annotation client-side apply writes.
NVSENTINEL_CHART_DIR="$(mktemp -d)"
helm pull "${NVSENTINEL_CHART}" --version "${NVSENTINEL_VERSION}" \
  --untar --untardir "${NVSENTINEL_CHART_DIR}"
PSMDB_CRDS="${NVSENTINEL_CHART_DIR}/nvsentinel/charts/mongodb-store/charts/psmdb-operator/crds"
[[ -d "${PSMDB_CRDS}" ]] || fail "NVSentinel ${NVSENTINEL_VERSION} has no psmdb-operator CRDs where this script expects them"
info "Applying the Percona CRDs from NVSentinel ${NVSENTINEL_VERSION}"
kubectl_ctx apply --server-side --force-conflicts -f "${PSMDB_CRDS}"
kubectl_ctx wait --for=condition=Established -f "${PSMDB_CRDS}" --timeout=120s

nic_monitor_note=""
[[ "${NIC_HEALTH_MONITOR}" == true ]] && nic_monitor_note=", NIC health monitor"
info "Installing NVSentinel ${NVSENTINEL_VERSION} (Percona MongoDB store, DCGM health monitor${nic_monitor_note})"
helm upgrade --install nvsentinel "${NVSENTINEL_CHART_DIR}/nvsentinel" \
  --kube-context "${KUBE_CONTEXT}" \
  --namespace "${NVSENTINEL_NAMESPACE}" --create-namespace \
  -f "${REPO_ROOT}/${DEMO_DIR}/nvsentinel-values.yaml" \
  --set "global.nicHealthMonitor.enabled=${NIC_HEALTH_MONITOR}" \
  --timeout 5m

info "Waiting for the MongoDB collection-setup Job"
kubectl_ctx -n "${NVSENTINEL_NAMESPACE}" wait --for=condition=complete \
  job -l app.kubernetes.io/name=create-mongodb-database --timeout=900s || \
  warn "collection-setup job not complete yet; connectors will retry"


# Covers the Percona pods too — they live in the same namespace, and the
# operator + replica-set bring-up is the slowest part of the install.
info "Waiting for NVSentinel pods to become Ready"
for _ in $(seq 1 120); do
  not_ready=$(kubectl_ctx -n "${NVSENTINEL_NAMESPACE}" get pods \
    --field-selector=status.phase!=Succeeded \
    -o 'jsonpath={range .items[*]}{.metadata.name}{" "}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null \
    | grep -vE ' True$' || true)
  [[ -z "${not_ready}" ]] && { info "all NVSentinel pods Ready"; break; }
  sleep 5
done
observe kubectl_ctx -n "${NVSENTINEL_NAMESPACE}" get pods -o wide

# --- Sample GPU workload (something for the drainer to evict) -----------------
info "Deploying sample GPU workload"
kubectl_ctx apply -f "${REPO_ROOT}/${DEMO_DIR}/sample-workload.yaml"
if ! kubectl_ctx -n "${WORKLOAD_NAMESPACE}" rollout status deploy/gpu-sample-workload --timeout=180s; then
  observe kubectl_ctx -n "${WORKLOAD_NAMESPACE}" get pods -l app=gpu-sample-workload -o wide
  report_workers
  fail "the sample workload is not Ready, so the drain would have nothing to move"
fi
WORKLOAD_NODE=$(kubectl_ctx -n "${WORKLOAD_NAMESPACE}" get pod -l app=gpu-sample-workload \
  -o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true)
info "Sample workload scheduled on: ${WORKLOAD_NODE:-<pending>}"

# ==============================================================================
# PHASE 1 — HEAT the GPU and observe DETECTION + REMEDIATION (cordon + drain)
# ==============================================================================
# Target the mock on the same worker the sample workload landed on (so the drain
# is observable), else the first GPU worker.
TARGET_NODE="${WORKLOAD_NODE:-${WORKERS[0]}}"
MOCK_POD=$(kubectl_ctx -n "${NAMESPACE}" get pod -l app.kubernetes.io/name=nvml-mock \
  --field-selector "spec.nodeName=${TARGET_NODE}" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
[[ -n "${MOCK_POD}" ]] || { TARGET_NODE="${WORKERS[0]}"; MOCK_POD=$(kubectl_ctx -n "${NAMESPACE}" get pod -l app.kubernetes.io/name=nvml-mock --field-selector "spec.nodeName=${TARGET_NODE}" -o jsonpath='{.items[0].metadata.name}'); }

# Every GPU worker must be schedulable before the fault goes in. A worker that
# NVSentinel has already cordoned failed some other check, and the cordon check
# below would pass without the heat having caused it.
for node in "${WORKERS[@]}"; do
  is_cordoned "${node}" || continue
  report_workers
  fail "${node} was cordoned before any GPU was heated; its failing checks are listed above"
done

info "PHASE 1: heating GPU ${TARGET_GPU} to ${HOT_TEMP_C}C on node ${TARGET_NODE} (pod ${MOCK_POD})"
kubectl_ctx -n "${NAMESPACE}" exec "${MOCK_POD}" -- \
  nvml-mock-ctl temp --gpu "${TARGET_GPU}" "${HOT_TEMP_C}"
gpu_hot=true

info "Waiting for NVSentinel to cordon ${TARGET_NODE} (detect -> quarantine)"
cordoned=false
for _ in $(seq 1 60); do
  if is_cordoned "${TARGET_NODE}"; then
    cordoned=true; break
  fi
  sleep 5
done
echo "--- node status ---";           observe kubectl_ctx get nodes
echo "--- thermal-margin condition ---";  observe bash -c "kubectl --context ${KUBE_CONTEXT} get node ${TARGET_NODE} -o json | jq -r '.status.conditions[] | select(.type|test(\"Gpu\")) | \"\(.type)=\(.status): \(.message)\"' | grep -iE 'ThermalMargin|slowdown|margin' | head"
echo "--- fault-quarantine cordon ---"; observe bash -c "kubectl --context ${KUBE_CONTEXT} -n ${NVSENTINEL_NAMESPACE} logs -l app.kubernetes.io/instance=nvsentinel --tail=200 --prefix 2>/dev/null | grep -iE 'Cordoning node|Quarantined' | tail -5"
[[ "${cordoned}" == "true" ]] || fail "${TARGET_NODE} was not cordoned within 5 minutes; inspect the fault-quarantine logs"
info "DETECTED + REMEDIATED: ${TARGET_NODE} is cordoned by NVSentinel"

info "Waiting for the drained workload to reschedule off ${TARGET_NODE}"
rescheduled=false
for _ in $(seq 1 48); do
  wl_node=$(kubectl_ctx -n "${WORKLOAD_NAMESPACE}" get pod -l app=gpu-sample-workload \
    -o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true)
  if [[ -n "${wl_node}" && "${wl_node}" != "${TARGET_NODE}" ]]; then
    info "DRAINED: sample workload rescheduled onto healthy worker ${wl_node}"
    rescheduled=true; break
  fi
  sleep 5
done
observe kubectl_ctx -n "${WORKLOAD_NAMESPACE}" get pods -l app=gpu-sample-workload -o wide
if [[ "${rescheduled}" != "true" ]]; then
  report_workers
  fail "the sample workload did not reschedule off ${TARGET_NODE} within 4 minutes; if the other worker is cordoned, its failing checks are listed above, otherwise check the node-drainer logs"
fi

# ==============================================================================
# PHASE 2 — COOL the GPU and observe AUTO-RECOVERY (uncordon)
# ==============================================================================
# Clearing the pinned temperature returns the GPU to its normal (cool) reading,
# so the T.Limit margin re-opens above the slowdown offset. Unlike a latched
# XID/ECC fault, DCGM field 153 is a live gauge: the next Health Monitor poll
# sees the healthy margin and fault-quarantine uncordons the node — NO DCGM
# restart needed. That live self-clearing behavior is the whole point of driving
# the demo through the thermal-margin check.
info "PHASE 2: cooling GPU ${TARGET_GPU} back down on ${TARGET_NODE} (clear temp override)"
kubectl_ctx -n "${NAMESPACE}" exec "${MOCK_POD}" -- nvml-mock-ctl reset --gpu "${TARGET_GPU}"
gpu_hot=false

info "Waiting for NVSentinel to uncordon ${TARGET_NODE} (cooldown -> recovery)"
recovered=false
for _ in $(seq 1 60); do
  if ! is_cordoned "${TARGET_NODE}"; then
    recovered=true; break
  fi
  sleep 5
done
observe kubectl_ctx get nodes
if [[ "${recovered}" != "true" ]]; then
  report_workers
  fail "${TARGET_NODE} is still cordoned 5 minutes after cooling; the checks that have not cleared are listed above"
fi
info "RECOVERED: ${TARGET_NODE} is uncordoned (Ready) again"

# --- Summary ------------------------------------------------------------------
cat <<EOF

==> NVSentinel thermal-margin detect + remediate + auto-recover demo complete.

  Cluster            : ${CLUSTER_NAME} (1 control-plane + ${#WORKERS[@]} workers)
  Overheated node    : ${TARGET_NODE} (GPU ${TARGET_GPU} pinned to ${HOT_TEMP_C}C)
  MongoDB            : NVSentinel's Percona store (single-member rs0, cert-manager TLS)

  What was shown:
    1. DETECT     : the metadata-collector published GPU ${TARGET_GPU}'s slowdown
                    T.Limit offset (NVML field 194) to gpu_metadata.json; heating
                    the GPU drove DCGM field 153 negative, so GpuThermalMarginWatch
                    fired GPU_TEMP_HW_SLOWDOWN_VIOLATION.
    2. REMEDIATE  : fault-quarantine cordoned ${TARGET_NODE}; node-drainer drained
                    it; the sample GPU workload rescheduled to the healthy worker.
    3. RECOVER    : clearing the temperature re-opened the margin; the next Health
                    Monitor poll saw it healthy and fault-quarantine UNCORDONED
                    ${TARGET_NODE} — no DCGM restart needed.

  Inspect further:
    kubectl --context ${KUBE_CONTEXT} -n ${NVSENTINEL_NAMESPACE} get pods
    kubectl --context ${KUBE_CONTEXT} get nodes
    kubectl --context ${KUBE_CONTEXT} -n ${NVSENTINEL_NAMESPACE} logs -l app.kubernetes.io/instance=nvsentinel --prefix | grep -iE 'cordon'

  Re-run the fault manually:
    MOCK=\$(kubectl --context ${KUBE_CONTEXT} -n ${NAMESPACE} get pod -l app.kubernetes.io/name=nvml-mock --field-selector spec.nodeName=${TARGET_NODE} -o jsonpath='{.items[0].metadata.name}')
    kubectl --context ${KUBE_CONTEXT} -n ${NAMESPACE} exec \$MOCK -- nvml-mock-ctl temp --gpu ${TARGET_GPU} ${HOT_TEMP_C}   # heat -> cordon
    kubectl --context ${KUBE_CONTEXT} -n ${NAMESPACE} exec \$MOCK -- nvml-mock-ctl reset --gpu ${TARGET_GPU}               # cool -> auto-uncordon

  Cleanup:
    kind delete cluster --name ${CLUSTER_NAME}
EOF
