# nvml-mock Helm Chart

Mock NVIDIA driver infrastructure for Kubernetes testing. Installs a DaemonSet
that presents simulated GPUs to the NVIDIA device plugin, the DRA driver, the
GPU Operator and `nvidia-smi`, so GPU software can be exercised on nodes with
no physical NVIDIA hardware.

**Full documentation: <https://nvidia.github.io/k8s-test-infra/helm-chart/>**

That guide covers the per-consumer walkthroughs (device plugin, DRA driver, GPU
Operator, multi-node heterogeneous fleet), the complete values reference,
topology and IMEX simulation, failure injection, and troubleshooting. This file
is a summary so that `helm show readme` stays useful.

## Install

```bash
helm install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
  --namespace mokka --create-namespace
```

Use a dedicated namespace: the NRI plugin never injects pods in the release
namespace.

## GPU profiles

Set `gpu.profile` to one of the profiles shipped in `profiles/`:

| Profile | GPU Name | VRAM | Architecture |
|---------|----------|------|--------------|
| `a100` | A100-SXM4-40GB | 40 GiB | Ampere |
| `h100` | H100 80GB HBM3 | 80 GiB | Hopper |
| `b200` | B200 | 180 GiB | Blackwell |
| `gb200` | GB200 | 186 GiB | Blackwell |
| `gb300` (default) | GB300 NVL | 278 GiB | Blackwell Ultra |
| `l40s` | L40S | 48 GiB | Ada Lovelace |
| `t4` | Tesla T4 | 16 GiB | Turing |
| `vrnvl72` | Vera Rubin NVL72 | 280 GiB | Rubin |

`vrnvl72` is one Vera Rubin compute tray. Its driver has no marketing name for
the board yet, so the GPU name reads `NVIDIA Graphics Device`, as it does on the
real tray.

```bash
helm install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
  --namespace mokka --create-namespace \
  --set gpu.profile=h100 \
  --set gpu.count=8
```

## Values

`values.yaml` is annotated and is the authoritative list. The top-level groups:

| Key | Purpose |
|-----|---------|
| `gpu` | Profile, device count, per-device overrides |
| `image` | Repository, tag, pull policy |
| `featureGates` | Feature gates for the node agent, NRI plugin and control plane |
| `nodeSelector`, `tolerations` | Standard scheduling; `nodeAgent.resources` sets limits |
| `nodeAgent.kernelLog` | Announce injected Xids on the node's `/dev/kmsg` (off by default) |
| `nodeAgent.rdmaModules` | Load `ib_core`, `ib_uverbs` and `ib_umad` on a node without RDMA hardware, for the simulated RDMA classes in selected containers (on by default; never unloaded) |
| `nodeAgent.containerRuntime` | Set up the node's container runtime: install the NVIDIA container runtime and make it containerd's default `nvidia` handler (on by default; reverted when the node pod stops) |
| `nodeLabels` | Labels applied to nodes running the mock |
| `allocationWatcher` | Tracks device-plugin allocations for utilization simulation |
| `nri` | NRI injection into GPU workloads, on by default |
| `topology` | Multi-node and multi-GPU interconnect layout |
| `infiniband` | Mock IB devices and counters |
| `imex`, `fabricmanager` | IMEX and fabric-manager simulation |
| `integrations` | fake-gpu-operator interoperation |
| `controlPlane` | Mokka control-plane service |

Values are validated against `values.schema.json` at install and upgrade time,
so a mistyped key fails fast rather than deploying a broken DaemonSet.

## Support matrix

- Kubernetes >= 1.28.0
- containerd with NRI enabled, which `nodeAgent.containerRuntime` turns on.
  Without it, containerd 2.0 and later have NRI on; on containerd 1.7, enable
  it or set `nri.enabled=false`
- `controlPlane.enabled` requires Kubernetes >= 1.30.0 for its
  `ValidatingAdmissionPolicy`. Label the nodes that should run the DaemonSet
  with `mokka.nvidia.com/sgpu-node=true` in addition to any `nodeSelector` labels.
- `nodeAgent.containerRuntime` (on by default) requires containerd 1.7 or later,
  restarted through systemd unless `restartMode: none`, and writable
  `/usr/bin`, `/usr/local` and `/etc` on the node. Nodes without containerd,
  such as CRI-O, k3s and rke2 nodes, are left alone; disable it on Bottlerocket
  and read-only `/usr` hosts
- Chart version: see `Chart.yaml`

Before disabling the control plane or uninstalling its release, follow the
[controller decommission procedure](../../../../docs/control-plane.md#disable-or-uninstall-safely).
The controller must remove its finalizers and Node projection metadata while
its Deployment and RBAC still exist; retained CRDs cannot perform this cleanup.

## Links

- [Documentation site](https://nvidia.github.io/k8s-test-infra/)
- [Quick start](https://nvidia.github.io/k8s-test-infra/quickstart/)
- [Configuration reference](https://nvidia.github.io/k8s-test-infra/configuration/)
- [Troubleshooting](https://nvidia.github.io/k8s-test-infra/troubleshooting/)
- [Source](https://github.com/NVIDIA/k8s-test-infra)
