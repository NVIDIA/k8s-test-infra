# nvml-mock E2E Consumer Version Matrix

Tested component versions for the mock GPU E2E test suite.

## Tested Versions

"Status" means exactly what CI does, not what the suite is capable of. Every
Helm chart CI installs is pinned: the GPU Operator
(`local/gpu-operator/gpu_operator.tiltfile`), Node Feature Discovery
(`nfdVersion` in `scenario_nfd_test.go`), the Network Operator
(`networkOperatorVersion` in `scenario_network_operator_test.go`), dranet
(`dranetVersion` in `scenario_gpu_nic_claim_test.go`) and the DRA driver (`local/dra/dra.tiltfile`). The
Operator's operands carry no pin of their own; their versions are that chart's
defaults.

The GPU Operator is pinned at **v26.7.3**. v26.7.1 and v26.7.2 do not run on
Mokka; [the GPU Operator guide](../../docs/guides/gpu-operator.md#step-3--install-the-gpu-operator)
explains why.

| Component | Version | Chart / Image | Status |
|---|---|---|---|
| NVIDIA Device Plugin (standalone) | v0.18.2 | `nvcr.io/nvidia/k8s-device-plugin:v0.18.2` | **Pinned** + runs in CI (`e2e-nri` ×6 profiles, `e2e-multi-node`) |
| NVIDIA Device Plugin (GPU Operator operand) | v0.20.2 | from the `gpu-operator` v26.7.3 chart | Pinned by the chart; runs in CI |
| DRA Driver (GPU) | 0.5.0 | `nvidia/dra-driver-nvidia-gpu` (Helm) | **Pinned** + runs in CI (`e2e-dra`, `e2e-compute-domain`, `e2e-gpu-nic`) |
| dranet | v1.5.0 | `oci://registry.k8s.io/networking/charts/dranet` (Helm), `registry.k8s.io/networking/dranet:v1.5.0`; chart unchanged, values in `tests/e2e/go/assets/dranet-values.yaml` | **Pinned** + runs in CI (`e2e-gpu-nic`, gb300 and vrnvl72) |
| Node Feature Discovery | v0.19.0 | `oci://registry.k8s.io/nfd/charts/node-feature-discovery` (Helm) | **Pinned** + runs in CI |
| GPU Operator | v26.7.3 | `nvidia/gpu-operator` (Helm) | **Pinned** + runs in CI |
| NVIDIA Network Operator | 26.10.0 | `nvidia/network-operator` (Helm), chart defaults | **Pinned** + runs in CI (`e2e-network-operator`, gb300 and vrnvl72) |
| Node Feature Discovery (Network Operator's) | `network-operator-v26.10.0` | `nvcr.io/nvidia/mellanox/node-feature-discovery`, from the `network-operator` 26.10.0 chart | Pinned by the chart; runs in CI |
| SR-IOV Network Device Plugin (Network Operator operand) | `network-operator-v26.10.0` | `nvcr.io/nvidia/mellanox/sriov-network-device-plugin`, pinned in the scenario's NicClusterPolicy | **Pinned**; runs in CI |
| DCGM | 3.3.9 | `nvcr.io/nvidia/cloud-native/dcgm:3.3.9-1-ubuntu22.04` | Last version a manual container spike resolved; not run |
| DCGM Exporter (standalone) | 3.3.9-3.6.1 | `nvcr.io/nvidia/k8s/dcgm-exporter:3.3.9-3.6.1-ubuntu22.04` | Last version a manual container spike resolved; not run |
| DCGM Exporter (GPU Operator operand) | 4.7.0-4.9.0-distroless | from the `gpu-operator` v26.7.3 chart | Pinned by the chart; runs in CI |
| rdma-core `rdma_topo` | v66.0 | `kernel-boot/rdma_topo` at its commit, checked by SHA-256 and built into the e2e tools image | **Pinned** in `deployments/nvml-mock/Dockerfile` (`e2e-tools` stage) + runs in CI (`e2e (gb300)`, `e2e (vrnvl72)`) |
| Topograph (NIC topology addon) | v1.3.0; lldpd 1.0.18 | image `nvcr.io/nvidia/topograph/topograph:v1.3.0` by digest; chart 1.3.0 from `https://helm.ngc.nvidia.com/nvidia/topograph`, checked by SHA-256 | **Pinned** in `tests/e2e/topograph.lock.json` + runs in CI (`e2e-topograph`) |
| NVSentinel (NIC health monitor) | v1.36.0; prometheus-node-exporter chart 4.60.0; cert-manager v1.19.1 | charts `oci://ghcr.io/nvidia/nvsentinel`, `oci://ghcr.io/prometheus-community/charts/prometheus-node-exporter` and `oci://quay.io/jetstack/charts/cert-manager`, each by digest | **Pinned** in `tests/e2e/nvsentinel.lock.json` + runs in CI (`e2e-nvsentinel`, `gb300` and `vrnvl72`, on NIC changes and nightly) |

GPU Feature Discovery (GFD) is tested only as the GPU Operator's operand. A
standalone GFD scenario duplicated that coverage without running in CI, and
was removed after
[#1083](https://github.com/NVIDIA/k8s-test-infra/pull/1083).

## Component Coverage

### Tested in CI
- **Device Plugin** (standalone DaemonSet, `device-plugin-mock.yaml`): the pinned upstream `k8s-device-plugin:v0.18.2` discovers mock GPUs via NVML and registers the `nvidia.com/gpu` resource. Applied by `deployDevicePlugin`, which has two callers: `scenario_nri_test.go` (`e2e-nri`, 6 profiles) and `scenario_multi_node_test.go` (`e2e-multi-node`, in `BeforeAll`). Both run on every pipeline. The `e2e-nri` legs additionally assert MEP-0002 composition: a requesting pod sees exactly its allocated GPU, two pods on one node stay isolated, and the suppression rule is mutation-checked.
- **DRA Driver** (Helm chart): discovers mock GPUs via NVML, publishes ResourceSlices, and schedules a pod with a ResourceClaim (`e2e-dra`, 6 profiles)
- **rdma_topo** (`scenario_rdma_topo_test.go`): rdma-core's script, run in a pod from the e2e tools image, lists each GB300 NIC with its Data Direct function and GPU from the node's merged `/sys` (`e2e (gb300)`), and each vrnvl72 NUMA node with its GPUs and ConnectX-9 NICs (`e2e (vrnvl72)`)
- **Node Feature Discovery** (Helm chart): derives the PCI vendor label from the feature file nvml-mock writes, not nvml-mock itself (`e2e-nfd`)
- **NVIDIA Network Operator** (Helm chart, defaults): its NFD worker, selected for the merged `/sys` with `nri.hostSys.podSelectors`, finds the simulated NIC functions in its PCI scan, and the chart's NodeFeatureRule labels the node `pci-15b3.present`. A NicClusterPolicy with the SR-IOV device plugin and no driver container runs the plugin on that node and not on the `a100` node without NICs, and dropping the node's NIC slots removes it (`e2e-network-operator`, gb300 and vrnvl72). The plugin advertises no device: [placement only](../../docs/guides/nfd.md#place-the-operators-components-on-nic-nodes)
- **dranet** (Helm chart, own namespace, with the merged `/sys` through its `podLabels` and a `/sys` hostPath): one ResourceClaim takes a GPU from the GPU DRA driver and a simulated NIC from dranet on the same NUMA node; the pod gets the NIC's RDMA device files and, on Ethernet, its port, which comes back to the node when the pod goes. The same claim on `pcieRoot` stays pending (`e2e-gpu-nic`, gb300 and vrnvl72 on InfiniBand and Ethernet; vrnvl72's InfiniBand leg selects the ConnectX-9's `ib-xdr-4plane`)
- **GPU Operator** (Helm chart + values overlay): its own device plugin, GFD, dcgm-exporter and validator operands (`e2e-gpu-operator`, 6 profiles) — see the overlay section below
- **vGPU** (`scenario_vgpu_test.go`): the stock `nvidia-smi` reads a vGPU host's types and running instances, and a licensed vGPU guest (`e2e-vgpu`, a100). The job installs the GPU Operator, whose GFD operand labels the guest node `nvidia.com/vgpu.*` from the PCI capability.

### Values Overlay Only (GPU Operator)
The GPU Operator is tested via a values overlay (`gpu-operator-values.yaml`) that:
- Disables driver, toolkit, standalone DCGM host engine, MIG manager (require real kernel modules)
- Enables device plugin, GFD, dcgm-exporter, and validator with mock driver root

### DCGM / DCGM Exporter
dcgm-exporter runs with its embedded nv-hostengine against the mock NVML:
- **DEV telemetry** (`DCGM_FI_DEV_*`): temperature, power, clocks, utilization,
  memory, ECC, remapped rows, energy, Xid — via the standard NVML getters and
  `nvmlDeviceGetFieldValues`.
- **Time-varying telemetry**: CI installs nvml-mock with dynamic metrics
  enabled on every profile, so `DCGM_FI_DEV_BOARD_POWER_WATTS` changes over time; the
  validator asserts the variation across two scrapes.
- **Profiling** (`DCGM_FI_PROF_*`): served by the mock GPM implementation
  (`pkg/gpu/mocknvml/engine/gpm.go`) on Hopper+ profiles (h100, b200, gb200,
  gb300). Pre-Hopper profiles report GPM unsupported — real DCGM would use the
  driver-internal perfworks path there, which cannot be mocked.
- **Failure injection** (`DCGM_FI_DEV_XID_ERROR`): CI injects an Xid via the
  nvml-mock failure-injection knobs and asserts dcgm-exporter surfaces the code
  (Go `gpu-operator` scenario, `xid` label). Health watches (`dcgmi health`) for
  PCIe/ECC/NVLink/thermal/power were confirmed by hand against a standalone DCGM
  container, but nothing exercises them now.
- Validated in CI by the Go `gpu-operator` scenario (`dcgm`/`xid` labels,
  `tests/e2e/go/assertions/dcgm.go`), which scrapes the GPU Operator's
  dcgm-exporter operand.

### Not Supported
- **dcgmi diag levels 2-4**: the NVVS plugins execute real CUDA workloads
  (memtest, targeted stress), which need a real driver and GPU
- **MIG Manager**: requires real driver for MIG partition operations
- **Container Toolkit operand**: disabled (`toolkit.enabled=false`); the
  Mokka node daemon installs the toolkit's runtime and registers the
  `nvidia` handler instead
- **Node Status Exporter**: untested with the mock (kept disabled in the overlay)

## Kind Cluster Requirements
- Kubernetes 1.31+ (for DRA: `DynamicResourceAllocation` feature gate)
- containerd 1.7+ managed by systemd; the Mokka node daemon turns CDI on,
  registers the `nvidia` runtime handler, and turns NRI on for the NRI
  scenario and the DRA and GPU Operator NRI specs
- Standard Kind cluster for device plugin / GFD tests

## Updating Versions
When updating component versions:
1. Update the image tag in the relevant manifest under `tests/e2e/`
2. Test locally with `kind` before updating CI
3. Update this matrix document
