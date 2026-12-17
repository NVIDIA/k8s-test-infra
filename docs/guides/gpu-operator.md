# NVIDIA GPU Operator

Run the real GPU Operator against Mokka: the device plugin, GPU Feature
Discovery, DCGM and the validator all come up and behave as they would on a node
with hardware.

## Why it needs an overlay

The GPU Operator's job is to install and manage a driver. Mokka has already
provided one, so the operator has to be told to stop at the parts that consume
a driver rather than install one — and pointed at where Mokka staged it.

That is what the values below do. Installing the operator with its defaults
against a Mokka node fails: the driver DaemonSet tries to build a kernel module
that cannot exist.

## Prerequisites

- [Docker](https://docs.docker.com/get-started/get-docker/) and
  [Kind](https://kind.sigs.k8s.io/)
- [Helm 3.8 or newer](https://helm.sh/docs/intro/install/)
- [kubectl](https://kubernetes.io/docs/reference/kubectl/)

Takes about 15 minutes, most of it pulling operator images.

## Step 1 — Create a cluster

```bash
kind create cluster --name mokka-operator
```

The operator resolves GPUs through the Container Device Interface (CDI), and its own
pods run under the `nvidia` runtime handler. Mokka's node daemon sets both up in
containerd when it starts in Step 2, so the cluster needs nothing more.

## Step 2 — Install Mokka

```bash
helm install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
  --namespace mokka --create-namespace \
  --wait --timeout 120s
kubectl -n mokka rollout status ds/nvml-mock --timeout=120s
```

## Step 3 — Install the GPU Operator

```bash
cat > gpu-operator-values.yaml <<'EOF'
driver:
  enabled: false
toolkit:
  enabled: false
dcgm:
  enabled: false
mig:
  strategy: none
migManager:
  enabled: false
nodeStatusExporter:
  enabled: false

cdi:
  enabled: true
  default: true

devicePlugin:
  enabled: true
  config:
    name: ""

gfd:
  enabled: true
  env:
    - name: GFD_MACHINE_TYPE_FILE
      value: "/etc/nvml-mock/machine-type"

dcgmExporter:
  enabled: true
  env:
    - name: DCGM_EXPORTER_COLLECT_INTERVAL
      value: "5000"

validator:
  driver:
    env:
      - name: DISABLE_DEV_CHAR_SYMLINK_CREATION
        value: "true"
  toolkit:
    env:
      - name: NVIDIA_VISIBLE_DEVICES
        value: "all"
  cuda:
    env:
      - name: WITH_WORKLOAD
        value: "false"
EOF

helm repo add nvidia https://helm.ngc.nvidia.com/nvidia && helm repo update

helm install gpu-operator nvidia/gpu-operator \
  --namespace gpu-operator --create-namespace \
  --version v26.7.3 \
  -f gpu-operator-values.yaml \
  --wait --timeout 600s
```

The version is deliberate. GPU Operator `v26.7.3` is the release CI validates
for this workflow. Later releases can add hardware checks or change the chart
schema, so validate them against Mokka before updating the pin.

Avoid `v26.7.1` and `v26.7.2`. They hold every operand in its
`toolkit-validation` init container until `/proc/modules` lists `nvidia`, which
Mokka cannot serve to those containers, so GFD, the device plugin and
`dcgm-exporter` never start. From `v26.7.3` the check reads
`/sys/module/nvidia/initstate` instead. Mokka serves that file through its CDI
spec, and the operator copies `validator.toolkit.env` into each operand's
`toolkit-validation` container. Keep `NVIDIA_VISIBLE_DEVICES=all` there: without
it, the image's `void` default leaves the container without the mount and the
operands wait forever.

!!! warning "Use a values file, not `--set`"

    Every operand takes its driver root through a nested `env` list, and that
    shape does not survive the command line: chained `--set gfd.env[0].name=…`
    flags drop values silently, `--set validator.cuda.env[0].value="false"`
    is typed as a bool against a string field, and an unquoted `env[0]` is
    glob-expanded by zsh before Helm sees it. A values file is the only form of
    this configuration that works.

## Step 4 — Verify

```bash
kubectl -n gpu-operator wait --for=condition=ready pod --all --timeout=300s

kubectl get node "$NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}'
# 4 — the gb300 default profile has four devices

kubectl get node "$NODE" -o json \
  | jq '.metadata.labels | with_entries(select(.key | startswith("nvidia.com")))'
```

The validator pod reaching `Completed` is the meaningful signal: it probes the
driver root, exercises CDI injection, and checks the node advertises GPUs.

## What each value is doing

| Value | Why |
|---|---|
| `driver.enabled: false` | Mokka is the driver. The real DaemonSet would try to build a kernel module |
| `toolkit.enabled: false` | Mokka's node daemon installs the NVIDIA container runtime and registers the `nvidia` handler the operator's pods use. The operator's toolkit could not run here anyway: it needs the NVIDIA kernel module |
| `cdi.enabled` / `cdi.default` | The runtime reads `/var/run/cdi/nvidia.yaml`, which Mokka generates. This is what replaces the toolkit operand |
| `dcgm.enabled: false` | The separate nv-hostengine DaemonSet is redundant: `dcgm-exporter` embeds the host engine in-process |
| `dcgmExporter.enabled: true` | Kept on deliberately — it reads the mock through libdcgm, which is part of what this proves |
| `GFD_MACHINE_TYPE_FILE` | GFD's default reads `/sys/class/dmi/id/product_name`, which says `kind` here and is absent on hosts with no DMI. Mokka writes a file of its own |
| `mig.strategy: none` | The install above does not partition the board, so there are no slices to advertise and whole GPUs are the right view. MIG itself is simulated: [MIG partitioning](mig/README.md) carves a board and serves the slices through the device plugin in `migStrategy=single` |
| `validator.cuda.WITH_WORKLOAD: false` | The CUDA validation step launches a kernel, and [CUDA is not simulated](../faq.md#can-i-run-cuda-workloads-against-mokka) |
| `DISABLE_DEV_CHAR_SYMLINK_CREATION` | The `/dev/char` symlink step runs `modprobe nvidia`, which cannot work in a Kind container. Mokka already staged those nodes |

## Three labels that look wrong and are not

Inspecting the node labels after a run turns up three that seem to contradict
the overlay. None of them breaks anything.

- `nvidia.com/gpu.deploy.driver=true` and
  `nvidia.com/gpu.deploy.container-toolkit=true` are the operator's own
  scheduling hints, written by GFD for operands it manages. They mean "this
  node is eligible for that operand", not "that operand is here". With
  `driver.enabled=false` and `toolkit.enabled=false` the DaemonSets are never
  created, so the labels have nothing to select. Confirm with
  `kubectl -n gpu-operator get ds`, which lists neither.
- `nvidia.com/mig.capable=true` looks like it contradicts `mig.strategy: none`,
  and does not. The board really is MIG-capable and the mock really partitions
  it; this install simply does not carve it, which is why the strategy stays
  `none`. Carving it is the [MIG partitioning](mig/README.md) guide.

## Troubleshooting

**The validator crash-loops.** It is a statically linked Go binary with no
shell, so a missing file in the staged driver root looks like a crash rather
than an error. Check what is actually there:

```bash
docker exec mokka-operator-control-plane ls -la /run/nvidia/driver/usr/lib64/libnvidia-ml.so*
```

**The device plugin reports 0 GPUs.** Almost always `driver.enabled` or
`toolkit.enabled` left at their defaults — the operator is managing a driver
that does not exist. Confirm with `helm get values gpu-operator`.

**GFD labels the node `kind`.** `GFD_MACHINE_TYPE_FILE` is missing from the
overlay.

**A GPU pod lists `Mock NVIDIA A100-SXM4-40GB` instead of the node's profile.**
The device plugin's CDI spec gives the pod the nvml-mock library but not the
profile, so the library falls back to its built-in default unless the
[NRI plugin](../components/nri-plugin.md) injects the pod. The chart runs that
plugin by default from 0.5.0. Upgrade an older release as
[Set Up NRI Injection](nri-injection.md#install-mokka) describes. The
`--reset-then-reuse-values` flag that keeps your overrides needs Helm 3.14 or
newer. Chart 0.5.0 also raised the driver version most profiles model, and the
driver library file names carry that version. The running device plugin still
holds a CDI spec that names the old files, so GPU pods then fail to start with
`failed to fulfil mount request` until it restarts and writes a new one. GFD
and dcgm-exporter keep the old library loaded until they restart, so
dcgm-exporter keeps reporting the old driver version. Restart every DaemonSet
in the namespace:

```bash
kubectl -n gpu-operator rollout restart ds
kubectl -n gpu-operator rollout status ds/nvidia-device-plugin-daemonset --timeout=5m
```

Then delete the GPU pod and create it again: the NRI plugin edits containers
only when they are created.

More symptoms in [Troubleshooting](../troubleshooting.md).

## Running it from a checkout

The steps above are the whole scenario and never need the repository. If you
have it cloned, `run.sh` performs the same install and then asserts the result:

```bash
cd docs/guides/with-gpu-operator && ./run.sh
```

It installs Mokka, checks that `nvidia-smi -L` works inside a mock pod,
installs the operator with the same overlay from
[`gpu-operator-values.yaml`](with-gpu-operator/gpu-operator-values.yaml), then
asserts two things that can only hold if the real operands read the mock: some
node lists `nvidia.com/gpu` as allocatable, and some node carries a
`nvidia.com/gpu.product` label. Both scan every node, because the operands do
not tolerate the control-plane `NoSchedule` taint.

| Variable | Default | Effect |
|---|---|---|
| `GPU_PROFILE` | `gb300` | Any profile under the chart's `profiles/` directory |
| `NAMESPACE` | `mokka-operator` | Namespace for the Mokka release |
| `OPERATOR_NAMESPACE` | `gpu-operator` | Namespace for the GPU Operator release |
| `GPU_OPERATOR_VERSION` | `v26.7.3` | GPU Operator chart version to install |
| `NVML_MOCK_IMAGE` | `ghcr.io/nvidia/nvml-mock:latest` | Published image to install |
| `BUILD_LOCAL` | `false` | Build the image from source and side-load it with `kind load` |
| `HELM_TIMEOUT` | `15m` | Wait budget for each Helm install |
| `DEMO_ASSUME_YES` | `false` | Skip the confirmation prompt and the co-location refusals |

!!! warning "One Mokka release per cluster at a time"

    The chart's hostPath mounts are fixed and release-independent
    (`/var/lib/nvml-mock`, `/var/run/cdi`, `/run/nvidia`, and the NFD features
    directory), and it tolerates every taint, so two Mokka releases land on
    every node and write the same per-node state whatever they are called —
    including the shared config that any real GPU workload on those nodes then
    reads. `run.sh` refuses with exit `4` if another Mokka release is already
    installed anywhere on the cluster.

## Clean up

```bash
kind delete cluster --name mokka-operator
```

## Related

| To read about | See |
|---|---|
| Every chart value | [Installation](../helm-chart.md) |
| Changing GPU state while the operator watches | [Runtime Control](../nvml-mock-ctl.md) |
| Driving this from CI | [Use in CI/CD](ci-cd.md) |
| The full health loop on top of this stack | [NVSentinel](nv-sentinel/README.md) |
