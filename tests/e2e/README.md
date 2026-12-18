# Mokka End-to-End Tests

These tests prove that real NVIDIA software — `nvidia-smi`, the device plugin,
the DRA driver, the GPU Operator — behaves as though it were running on GPU
hardware when it is actually running against `mokka` on a CPU-only Kind
cluster.

The suite is written in Go with [Ginkgo](https://onsi.github.io/ginkgo/) and
lives under [`go/`](go/). It began as the Go port of the
[failure-injection demo](../../docs/guides/failure-injection/run.sh) and the
standalone install it grew from, and has since grown to cover DRA, the GPU
Operator, multi-node fleets, node-wide NRI injection, and NFD label
provenance.

For which upstream consumer versions are actually exercised, and which are only
written but not run, see the [version matrix](VERSION-MATRIX.md).

## How the suite fits together

Three ideas explain most of the harness.

### The suite attaches to a cluster; it does not create one

`make e2e` does not create a Kind cluster and does not build or load the mock
image. Both must exist first. The suite then:

1. attaches to the cluster named by `E2E_CLUSTER_NAME` through the
   `E2E_KUBE_CONTEXT` kubeconfig context;
2. runs the selected specs for each selected GPU profile;
3. reshapes the mock with `helm upgrade --install` for scenarios that need a
   different GPU shape, setting `image.repository` and `image.tag` to
   `E2E_IMAGE`;
4. writes diagnostics to `E2E_ARTIFACTS` when a spec fails.

Step 3 is why `E2E_IMAGE` must name the image already present on every node. If
it names anything else, `helm upgrade` points the DaemonSet at an image no node
has, and the rollout fails with `ImagePullBackOff` instead of the real problem.

### GPU profiles drive the expectations

A profile is a chart values file describing one GPU model's topology. The
harness reads the profiles named in `E2E_PROFILES` from the chart itself:

```text
deployments/nvml-mock/helm/nvml-mock/profiles/
```

The `profile` package decodes those files and derives the expected GPU count,
NVLink topology, InfiniBand (IB) devices, fabricmanager behaviour and PCI root
complexes. Assertions compare observed output against those derivations rather
than against hardcoded values, so a profile change updates the expectations with
it. The chart profiles are the deployed source of truth.

### Labels select the specs

Every spec carries Ginkgo labels, and every profile name is also a label. Select
work with `--label-filter`. Scenario labels such as `dra` and `multi-node`
select a whole scenario; check labels such as `nvidia-smi`, `nvlink`,
`mockfiles`, `ib`, and `device-plugin` are shared across scenarios. Combine
scenario and check labels with `&&` to select a check within one scenario.
CI uses scenario labels to split the suite into parallel jobs.

**`make e2e` does not run everything.** It applies a default filter written
entirely as exclusions:

```make
E2E_DEFAULT_LABEL_FILTER ?= !dra && !gpu-operator && !multi-node && !nri && !nfd && !network-operator && !gpu-nic && !numa && !mig && !dra-compute-domain && !vgpu && !cc && !kwok && !topograph && !nvsentinel
```

The filter is phrased that way because the standalone scenario has no scenario
label of its own — it is whatever remains once the specialised scenarios are
excluded. So a bare `make e2e` runs the standalone scenario and the
`container-runtime` checks; use the per-scenario targets for the rest.

Setting `E2E_GINKGO_FLAGS` **replaces** that default filter; it does not add to
it. Keep all default scenario exclusions when selecting a standalone subset,
including `!nri`: the NRI scenario also uses `nvidia-smi`. Selecting a label does not
provision the scenario's dependencies. See the [DRA and multi-node
setup](#dra-and-multi-node-setup) before selecting their checks.

`make e2e` passes `--fail-on-empty`, so a filter matching no specs fails
instead of passing. It does not validate label names: `nvidia-smi || nvlnk`
still selects the `nvidia-smi` specs despite the misspelled second term.

Specs also skip themselves when the selected profile cannot support them: no
fabric means no fabric-health checks, no InfiniBand means no `ibping`, fewer
than two GPUs means no isolation check. A consolidated list of skipped specs is
printed at the end of every run, so a skip is never silent.

## KWOK rack binding

This test uses one real kind worker and one virtual KWOK node. Both match the
same placement selector. It checks the node reference in each rack and the node-daemon Pod on the worker.

From the repository root:

```bash
make cluster-create KIND_CLUSTER_NAME=mokka-kwok-e2e KIND_CLUSTER_CONFIG=tests/e2e/kwok/kind.yaml
make e2e-kwok-setup
make e2e-kwok
```

Setup runs `tilt ci -- --kwok` on the selected kind cluster. Tilt builds the
Mokka images and installs KWOK v0.8.0, its fast Stages, and the rack fixture.
For interactive use, run `tilt up --context kind-mokka-kwok-e2e -- --kwok`.
Repeat `make e2e-kwok` to check the running cluster. Remove the test cluster
with `make cluster-delete KIND_CLUSTER_NAME=mokka-kwok-e2e`.

## Getting started

### Prerequisites

- `docker`, `kind`, `kubectl`, `helm`
- A Go toolchain matching the version in `go.mod`

### Provision the cluster and image

The cluster always comes from `make cluster-create`, locally and in CI. It
creates a cluster from the stock Kind node image the Makefile pins and
`local/kind/$(PROFILE).kind.yaml`, where `PROFILE` defaults to `default`. That
yields a cluster named `mokka`, so Kind derives the context `kind-mokka` — which
is what the suite defaults to.

Tilt does the rollout: it installs the chart and, given `--nvmlmock-image`,
pins the DaemonSet to an image you already built.

```bash
make cluster-create

make mokka-image                              # tags it nvml-mock:e2e
kind load docker-image nvml-mock:e2e --name mokka
make e2e-tools-image                          # the rdma_topo specs' tools, built and loaded

tilt up -- --nvmlmock-image=nvml-mock:e2e     # or `tilt ci` for a headless run
```

[`local/kind/default.kind.yaml`](../../local/kind/default.kind.yaml) gives one
control-plane and two workers named `worker-0` and `worker-1` and turns on the
`DynamicResourceAllocation` feature gate. The node image's containerd 2.2 has
CDI and NRI on by default, which the node-wide injection scenario and the NRI
specs of the DRA and GPU Operator scenarios need, and the nvml-mock node daemon
registers the `nvidia` runtime handler itself.

### Run

```bash
# Standalone scenario, default profile (gb200).
make e2e

# One explicit profile.
make e2e E2E_PROFILES=a100

# Several profiles against the same cluster.
make e2e E2E_PROFILES="a100 h100"

# A subset of standalone checks.
make e2e E2E_GINKGO_FLAGS='--label-filter="(nvidia-smi || nvlink) && !dra && !gpu-operator && !multi-node && !nri && !nfd && !network-operator && !gpu-nic && !numa && !mig && !dra-compute-domain && !vgpu && !cc && !kwok"'

# Against an image Tilt deployed under a different ref.
make e2e E2E_IMAGE=ghcr.io/nvidia/nvml-mock:tilt-<digest>
```

`make e2e` targets `./tests/e2e/go` and deliberately not `./tests/e2e/go/...`.
Only the root package drives a real cluster; the subpackages hold ordinary unit
tests that must not be scoped by `E2E_PROFILES`.

## Scenarios

| Scenario | Target | Primary labels | What it proves |
|---|---|---|---|
| Standalone | `make e2e` | `labels`, `fgo`, `mockfiles`, `nvidia-smi`, `nvlink`, `ib`, `pcisysfs`, `ibping`, `ibfabric`, `failure-injection`, `runtime-control` | The mock renders a complete GPU node: driver files, device nodes, `nvidia-smi` inventory, NVLink topology, IB devices, PCI sysfs tree, cross-node `ibping` and fabric discovery, and the four failure modes |
| DRA driver | `make e2e-dra` | `dra` | Dynamic Resource Allocation (DRA) scheduling works end to end: ResourceSlices report the profile's GPU count, and a pod using a `ResourceClaimTemplate` reaches `Running`, which requires `NodePrepareResources` to have succeeded. With the NRI plugin running, as it does by default, `dra-nri` runs two claim pods and checks that NRI injects each and `nvidia-smi` lists exactly its claimed GPU; without NRI it is skipped, or fails when `E2E_EXPECT_NRI` is set |
| GPU Operator | `make e2e-gpu-operator` | `gpu-operator`, `device-plugin`, `dcgm`, `xid`, `pcisysfs`, `runtime-control`, `gpu-operator-nri` | The full operator stack accepts the mock: the validator pod starts, GPU Feature Discovery (GFD) labels appear, allocatable `nvidia.com/gpu` matches the profile, and DCGM telemetry is answered. With the NRI plugin running, as it does by default, `gpu-operator-nri` checks that a pod requesting one GPU is injected and sees exactly one, and that GFD is not injected; without NRI it is skipped, or fails when `E2E_EXPECT_NRI` is set |
| ComputeDomains | `make e2e-compute-domain` | `dra-compute-domain` | The unmodified DRA driver runs ComputeDomains on multi-node NVLink nodes, such as gb200, with IMEX staged by the node agent. On the two-rack cluster (`tests/e2e/kind-compute-domain-racks.yaml`), the two nodes of a rack join one Ready IMEX domain and a node leaves it with its workload; the other rack forms a domain of its own; a `Single` workload gets channel 0 only and an `All` one every channel; a second workload, of the same or another domain, waits for a busy node. Without IMEX on the node, the node agent stays ready, the workload waits in `ContainerCreating` with failed-preparation events, and a GPU claim prepared while IMEX was staged still restarts its container. `E2E_IMEX_BINARIES_IMAGE` provides IMEX from a binaries image |
| Multi-node fleet | `make e2e-multi-node` | `multi-node` | A heterogeneous fleet works: separate A100 and T4 releases on different workers, correct per-node mock files and IB behaviour, and a GPU workload scheduled across them |
| Node-wide NRI injection | `make e2e-nri` | `nri`, `nri-*`, `compute-domain`, `imex-channels` | Node Resource Interface (NRI) injection follows the allocation rules: a pod with no Mokka-specific spec sees exactly its device-plugin allocation, a `devices`-annotated pod with no GPU request sees every GPU, and a pod that asks for neither is left untouched |
| NFD label provenance | `make e2e-nfd` | `nfd`, `nfd-provenance` | Node Feature Discovery (NFD) derives `feature.node.kubernetes.io/pci-10de.present` from the feature file the mock writes — and that the mock does not write the label itself. Pinned to `a100`, because the label is vendor-only and identical across profiles |
| Network Operator on simulated NICs | `make e2e-network-operator` | `network-operator`, `network-operator-nfd`, `network-operator-placement` | The NVIDIA Network Operator, installed from its pinned chart at its defaults, gets its NFD worker selected for the merged `/sys` by the Mokka value `nri.hostSys.podSelectors` alone, and its NodeFeatureRule `nvidia-nics-rules` labels the NIC node `feature.node.kubernetes.io/pci-15b3.present` (skipped where the node's own NIC already gives it, as on some of GitHub's hosted runners). NFD's `pci.device` feature holds the node's own vendor `15b3` NIC functions plus the ones Mokka renders, matched by class and device; no feature file sets the label; NFD owns it; and every `feature.node.kubernetes.io/*` label NFD gave the node from its own `/sys` is kept. Needs two workers: the scenario keeps the profile under test on one and gives the other an `a100` release, the node without NICs. With a NicClusterPolicy that deploys the SR-IOV device plugin and no driver container, the operator labels only the NIC node `mofed.wait=false` and runs the plugin there only; switching the NIC node to a profile without NIC slots removes the labels and the plugin at NFD's next scan, with no NFD restart. The plugin advertises no device, so this proves [placement only](../../docs/guides/nfd.md#place-the-operators-components-on-nic-nodes); skipped where the node's own NIC gives every worker the label. Runs on gb300 and vrnvl72 |
| GPU and nearest NIC in one DRA claim | `make e2e-gpu-nic` | `gpu-nic`, `gpu-nic-ib`, `gpu-nic-eth`, `gpu-nic-numa`, `gpu-nic-pcieroot`, `gpu-nic-release` | One ResourceClaim takes a GPU from the GPU DRA driver and a NIC from dranet, installed by the scenario from its pinned released chart in its own namespace with the merged `/sys`, under `matchAttribute: resource.kubernetes.io/numaNode`. The pod runs with one GPU device node and the claimed NIC's RDMA device files and `rdma_cm` only; on InfiniBand, the node renders the claimed device with link layer `InfiniBand` and its umad files and no issm, as a multi-plane port has none; on Ethernet, dranet moves the port into the pod with its MAC, the node loses it and the node agent's `netdev` reports it away. The GPU request is pinned to a NUMA node other than the first NIC's, so a claim without the constraint would get a NIC elsewhere. The same claim on `resource.kubernetes.io/pcieRoot` stays pending (`cannot allocate all claims`), because no GPU shares a PCIe root with a NIC on the captured trays. When the pod goes, its claim is deleted and on Ethernet the port comes back with the same MAC. The NIC request is limited to the addresses Mokka renders, after its PCI domain moves, so a runner's own NIC is never claimed. Each profile runs its NICs on InfiniBand and then on Ethernet; on vrnvl72 the InfiniBand leg selects the ConnectX-9's `ib-xdr-4plane` with `nics.rdma: {umad: true, ipoib: true}`, and each leg upgrades Mokka from the release's own values, which the scenario puts back at the end. Needs `tilt ci -- --dra`. Runs on gb300 and vrnvl72 |
| NUMA topology, allocation, and recovery | `make e2e-numa` | `numa` | Real NFD reports CPU, memory, and GPUs. Checks allocation, release, cross-zone rejection, live layout updates, Mokka pod replacement, NUMA disable, and Kind worker restart. Uses the A100 fixture |
| Container runtime setup | `make e2e` | `container-runtime` | The node daemon registers the `nvidia` handler with containerd on stock `kindest/node` as the default: a pod with `NVIDIA_VISIBLE_DEVICES=all` sees the node's mock GPUs, with or without `runtimeClassName: nvidia`; a pod with `none`, `void` or no variable runs without the mock driver beside one that sees every GPU; every node has the `none` device's CDI spec; replacing the node pod sets the runtime up again, and a node that loses its node pod loses the handler and that spec |
| MIG | `make e2e-mig` | `mig`, `mig-nvml`, `mig-caps`, `mig-device-plugin`, `mig-allocation`, `mig-runtime` | A MIG-capable board partitioned through `gpu.mig` enumerates its partitions through `nvidia-smi`, stages a capability node for each, and the upstream device plugin in `migStrategy=single` publishes and allocates one `nvidia.com/gpu` per partition; runtime repartitioning through `nvidia-smi mig` is followed. Profiles that cannot partition skip |
| vGPU host and guest | `make e2e-vgpu` | `vgpu`, `vgpu-host`, `vgpu-heterogeneous`, `vgpu-guest` | Pinned to `a100`, and needs the GPU Operator rolled out (`tilt up -- --gpu-operator`). A vGPU host lists its configured instances under `nvidia-smi vgpu`, and `nvidia-smi vgpu -q`, `-u`, `-p` and `-es` report each instance's mdev UUID, guest PCI ID, declared utilization, accounting mode and empty process and session lists; a non-KVM hypervisor set at runtime drops the mdev UUID. In heterogeneous mode `nvidia-smi vgpu -q` reports each instance's placement and `vgpu -c` lists a second type beside the running one. A guest reports a licensed vGPU in `nvidia-smi -q`, and the operator's GFD labels the node `nvidia.com/vgpu.*` from the PCI capability the node agent writes |
| `rdma_topo` topology | `make e2e` (gb300, vrnvl72), `make e2e-rdma-topo` | `rdma-topo` | rdma-core's `rdma_topo topology`, pinned in the e2e tools image, runs in a pod on each node that mounts the node's `/sys` and carries the `nvml-mock.nvidia.com/host-sys` label, as a node daemon would, so it reads the simulated PCI tree merged into that `/sys`. The node's own PCI functions, which the merged `/sys` keeps, are left out of the comparison. On gb300 it lists one pair per scale-out NIC with its Data Direct function and GPU, and none for any other NIC; it runs in either NIC configuration. On vrnvl72, which has no Data Direct function and whose GPUs sit directly on root ports, it reads the tree as NUMA-based and lists one complex per NUMA node with that node's GPUs and ConnectX-9 functions. It groups only ConnectX NIC functions, and v66.0 doesn't classify the BlueField-4 (`15b3:a2df`), so no complex holds a BlueField-4 function; a release that counts it as a ConnectX NIC fails the spec. Its output is joined by PCI address, after the domain moves the node agent records, to tables taken from each tray's capture (`tests/e2e/go/gb300`, `tests/e2e/go/vrnvl72`), not to Mokka's NIC declaration, so a NIC declared at another slot's address or on another NUMA node fails it. It waits on the `pcibus`, `pci-domains` and `rdma-source` components of `/readyz`, and skips on other profiles and with `NodeNetworkSurfaces` off. Needs the e2e tools image on the nodes: `make e2e-tools-image` |
| Topograph GPU-to-NIC mapping | `make e2e-topograph` | `topograph` | The Topograph release pinned in `tests/e2e/topograph.lock.json`, installed unmodified, publishes a correct GPU-to-NIC mapping for gb300 with its ConnectX-8 NICs on Ethernet. The scenario first checks that every NIC surface is up in the node agent's `/readyz`, and that the node agent's `lldpd -v` is the release in the lock, the one Topograph's `lldpcli` speaks (against another, `lldpcli` reports no neighbors and exits 0). Once Topograph is installed, it checks that the broker finds every scale-out NIC function in the node's `/sys` it mounts, so a broker the NRI plugin didn't select for the merged `/sys` fails there. It then joins what Topograph publishes, by PCI address after the domain moves the node agent records, to tables taken from a GB300 tray: each scale-out NIC function's address, slot and switch (`leaf-plane<K>` for function K), and the GPU each slot pairs with. Mokka's NIC declaration isn't consulted, so a NIC declared at another slot's address fails it. It also checks each NIC's interface against the node's live ports, that every scale-out function is a live port, that nothing else is published, and that a port taken down leaves at the next refresh. Needs the setup below |
| NVSentinel NIC health monitor | `make e2e-nvsentinel` (gb300, vrnvl72) | `nvsentinel`, `nvsentinel-nic`, `nvsentinel-port`, `nvsentinel-counter`, `nvsentinel-chardev` | The NVSentinel release pinned in `tests/e2e/nvsentinel.lock.json`, installed from its chart with the [NVSentinel guide](../../docs/guides/nv-sentinel/README.md)'s values and its NIC health monitor at its shipped configuration, raises and clears each NIC fault `nvml-mock-ctl nic` injects on one simulated node. A port down, on the first InfiniBand port and the first Ethernet port the node renders, fails `InfiniBandStateCheck` or `EthernetStateCheck` and cordons the node, and node_exporter shows `node_infiniband_state_id` 1 and, on Ethernet, `node_network_up` 0; `nic clear` clears the condition, uncordons the node and brings both metrics back. `link_downed` `--add 1` fails the port's degradation check and cordons the node until `--reset`; `port_rcv_errors` at 20 a second, and `carrier_changes` `--add 3` on the first Ethernet port's interface, each record a node Event of that check and leave the node schedulable for 20 s, and no further Event comes for 20 s after `--reset`. Removing an InfiniBand device's character devices fails `InfiniBandCharDeviceCheck` and cordons the node until `--clear`; it skips on vrnvl72, whose ports are all Ethernet. Before each fault it waits for the monitor to report the port healthy, since the monitor ignores a fault on a port it never saw healthy. Needs the setup below |
| NVSentinel NIC remediation | `make e2e-nvsentinel` (gb300, vrnvl72) | `nvsentinel`, `nvsentinel-drain`, `nvsentinel-reinstall` | With the same NVSentinel install, a port down on the first Ethernet port the node renders (the first InfiniBand port where it has none) fails the port's state check, cordons the node, and NVSentinel's node drainer, in the Immediate mode the guide's values set, evicts a one-replica workload that then runs on the other simulated node. With the fault active, deleting Mokka's node pod and then `helm upgrade --reuse-values` with a new pod annotation each leave the check failing and the node cordoned on every one-second poll, fail no check for another port, change nothing node_exporter reads for the port's `state` and `operstate` (sampled every 20 ms in its own mount namespace), and show no netlink up event for its link (`ip monitor link` on the node); `nic clear` then clears the check and uncordons the node without restarting NVSentinel. Last, `helm uninstall` and an install with the same values drop the fault: `nic status` reports none, and the check clears and the node is uncordoned without restarting NVSentinel |
| `nvidia-smi topo -m` NIC cells | `make e2e` (gb300, vrnvl72) | `topo-nics` | `nvidia-smi topo -m` in the node agent pod matches the committed `smi-topo-m.txt` of `gb300-ib` and `vr-nvl72`: every GPU and NIC cell, the NIC legend, the legend and NUMA Affinity, with NICs matched by RDMA name. Skips on other profiles and with `NodeNetworkSurfaces` off |

### Topograph setup

The Topograph scenario installs the Topograph release the lock pins: its chart
from Topograph's Helm repository, checked against the lock's SHA-256, and its
image by digest. Run nvml-mock on gb300 with the scenario's values added to the
CI ones:

```bash
cat tests/e2e/ci/nvml-mock.values.yaml tests/e2e/ci/nvml-mock-topograph.values.yaml \
  > local/nvml-mock.values.local.yaml
tilt ci -- --gpu-profile=gb300 --nvmlmock-image=nvml-mock:e2e
make e2e-topograph
```

To move to a newer Topograph, change the tag, image digest, chart version and
checksum, and any renamed API names in the lock together.

### NVSentinel setup

The NVSentinel scenario installs what it needs on a cluster running nvml-mock
on gb300 or vrnvl72: cert-manager, NVSentinel and node_exporter from the
charts the lock pins, each by version and digest; the `nvidia` RuntimeClass
NVSentinel's metadata collector asks for, unless the cluster has one; and
the `nvidia.com/gpu.present` label on the simulated nodes, which GFD would
set. It adds NVSentinel's NIC monitor and metadata collector, and
node_exporter, to the nvml-mock release's `nri.hostSys.podSelectors`,
keeping the selectors the release has. The stack stays installed, so a
re-run starts in seconds. Each run first clears every NIC fault on the
simulated nodes, so a fault a dead run left doesn't keep a node cordoned.
When the release's profile changed since the last run, the scenario
restarts those three node daemons as a reboot after a NIC change would: the
NIC monitor also starts without its state file, which would otherwise keep
failing the NICs the new profile lacks. It then waits for NVSentinel to
uncordon the nodes before it installs anything. Before each fault, the NIC
monitor's metrics must show a poll since the spec began that found the
node's simulated NICs, so a monitor that reads the node's own `/sys` fails
there instead of on a stale healthy condition.
The remediation specs also replace Mokka's node pods twice,
once through a Helm upgrade that adds the `mokka.nvidia.com/e2e-rollout` pod
annotation to the release's values, and uninstall and install the nvml-mock
release with the values it had.

It runs on the profile's default NIC configuration only, and checks that
before it installs anything: on another configuration, such as
`tests/e2e/ci/nvml-mock-topograph.values.yaml`, NVSentinel cordons the
workers with no fault (#1718). Run `helm uninstall nvsentinel -n nvsentinel`
before switching a cluster that has the stack to such a configuration.

```bash
tilt ci -- --gpu-profile=gb300 --nvmlmock-image=nvml-mock:e2e
make e2e-nvsentinel                       # or E2E_PROFILES=vrnvl72
```

To move to a newer NVSentinel, change its version and digest in the lock
together; `helm pull oci://ghcr.io/nvidia/nvsentinel --version <v>` prints
the digest. The guide's `run.sh` pins the same version.

### DRA and multi-node setup

After [creating the cluster and loading the image](#provision-the-cluster-and-image),
use the matching Tilt mode before running a scenario or one of its checks:

```bash
# DRA needs the driver installed, even when selecting only nvidia-smi.
tilt ci -- --dra --gpu-profile=gb200 --nvmlmock-image=nvml-mock:e2e
make e2e E2E_GINKGO_FLAGS='--label-filter="dra && nvidia-smi"'

# Multi-node needs exactly two workers and the A100/T4 releases.
tilt ci -- --multi-gpu-profile --nvmlmock-image=nvml-mock:e2e
make e2e E2E_PROFILES=a100,t4 E2E_GINKGO_FLAGS='--label-filter="multi-node && mockfiles"'
```

The multi-node mode installs `nvml-mock-a100` and `nvml-mock-t4`; a plain
`tilt up` does not. For the full scenarios, use `make e2e-dra` or
`make e2e-multi-node` after the corresponding setup. See the
[local development modes](../../docs/contributing/local-development.md#choosing-what-the-fleet-looks-like) for details.

### Node-wide NRI injection

The scenario installs the profile with `nri.enabled=true` and, for fabric-attached
profiles, a generated two-clique ComputeDomain overlay derived from the
discovered worker names. It then applies the
[`nri-gpu-agent.yaml`](go/assets/nri-gpu-agent.yaml) DaemonSet, which carries
only the `nvml-mock.nvidia.com/devices: "true"` annotation, and asserts that the
pod spec never requests `nvidia.com/gpu`, that `nvidia-smi -L` inside it lists
the profile's GPUs, and — on fabric profiles — that each node reports its
assigned clique and cluster UUID. `nri-dp-plain` asserts the other half: a pod
with neither a GPU request nor an annotation receives nothing.

```bash
make e2e-nri                    # gb200: fabric and ComputeDomain checks included
make e2e-nri E2E_PROFILES=t4    # no fabric; ComputeDomain checks skip
```

This scenario carries the largest label vocabulary in the suite. The `nri-*`
labels select individual behaviours — device-plugin interaction
(`nri-dp-isolation`, `nri-dp-suppression`, `nri-dp-optin`, `nri-dp-plain`,
`nri-dp-scheduling`), Container Device Interface handling (`nri-cdi`,
`nri-cdi-inject`, `nri-cdi-suppression`), failure propagation (`nri-failure`,
`nri-failure-detect`, `nri-failure-inject`, `nri-failure-recover`), and
`nri-imex`, `nri-ib-minimal`, `nri-ib-verbs`, `nri-ib-only`, `nri-alloc-memory`,
`nri-device-plugin`, `nri-inject`.

### GPU Operator and DCGM

With `dcgmExporter` enabled in [`gpu-operator-values.yaml`](gpu-operator-values.yaml),
the scenario also validates DCGM against the mock
([`go/assertions/dcgm.go`](go/assertions/dcgm.go), labels `dcgm` and `xid`). It
scrapes dcgm-exporter through the API-server pod proxy and asserts
`DCGM_FI_DEV_*` telemetry, time-varying power, and `DCGM_FI_PROF_*` GPM metrics
on Hopper and later profiles.

The Xid injection runs **last**, because it leaves the mock in a failed state.

### Reference Kind configs

The scenarios do not create clusters, but the DRA scenario expects a specific
cluster shape. This file records it, and is the config to use when building
that cluster by hand:

- [`kind-dra-config.yaml`](kind-dra-config.yaml)

## Reference

### Environment variables

Read by the suite:

| Variable | Default | Controls |
|---|---|---|
| `E2E_PROFILES` | `gb200` | Profiles to exercise. Comma- or space-separated. Read at package init, so `--label-filter` can narrow the generated specs but never widen them |
| `E2E_IMAGE` | `nvml-mock:e2e` | Ref of the image already on every node. The suite never builds or loads it |
| `E2E_CLUSTER_NAME` | `mokka` | Kind cluster name, used in attach errors and diagnostics |
| `E2E_KUBE_CONTEXT` | `kind-mokka` | Kubeconfig context, passed explicitly to helm and kubectl. Node discovery goes through this, not the cluster name |
| `E2E_ARTIFACTS` | `artifacts/e2e/go` | Where failure diagnostics are written |
| `E2E_EXPECT_NRI` | `false` | Fail, instead of skip, NRI-only specs when the nvml-mock NRI plugin is not running. CI sets it on the DRA and GPU Operator jobs. Truthy: `1`, `true`, `yes`, `on` |
| `E2E_IMEX_DOWNLOAD` | `true` | `false` turns the `IMEXDownload` feature gate off in every nvml-mock install the suite makes, so no node agent downloads IMEX. CI sets it |
| `E2E_NODE_NETWORK_SURFACES` | `true` | `false` turns the `NodeNetworkSurfaces` feature gate off in every nvml-mock install the suite makes. The PCI specs then expect no NIC functions, kernel files or driver links |
| `E2E_TOOLS_IMAGE` | `mokka-e2e-tools:dev` | The e2e tools image (`repo:tag`), already loaded into the cluster: the nvml-mock image's `e2e-tools` target, with the tools a spec runs on a node, such as `rdma_topo`. `make e2e-tools-image` builds and loads it; CI builds it with the nvml-mock image and sets it |
| `E2E_IMEX_BINARIES_IMAGE` | empty | IMEX binaries image (`repo:tag`), already loaded into the cluster, that the ComputeDomain scenario installs the chart with. With it set the node agent never downloads IMEX; empty leaves that to the `IMEXDownload` feature gate. CI builds one from the cached archive and sets it |
| `E2E_REPO_ROOT` | walks up for `go.mod` | Overrides repo-root discovery for chart and profile paths |
| `E2E_HELM_TIMEOUT` | `5m` | `helm upgrade --install --wait` |
| `E2E_READY_TIMEOUT` | `2m` | DaemonSet, pod and label readiness waits |
| `E2E_OPERAND_SETTLE_TIMEOUT` | `5m` | Only the GPU Operator Xid spec, which must outlast a reconcile replacing the operands |
| `E2E_POLL_INTERVAL` | `2s` | `Eventually` poll interval |

An unparseable duration falls back to the default silently.

Read by the Makefile, not the suite:

| Variable | Default | Controls |
|---|---|---|
| `E2E_TIMEOUT` | `90m` | Ginkgo's whole-suite timeout |
| `E2E_GINKGO_FLAGS` | the default label filter | Flags passed to Ginkgo |
| `E2E_DEFAULT_LABEL_FILTER` | see above | The filter `E2E_GINKGO_FLAGS` wraps |

`E2E_PROFILES_DIR` and `E2E_CLUSTER_TIMEOUT` have accessors in
`framework/config` but **no callers** — setting them changes nothing. The
profiles directory is resolved from the repo root instead.

Some timeouts are constants rather than variables: NFD label waits (3m), the
`ibping` retry budget (5 attempts, 10s apart), the `ibfabric` scan retry budget
(3 attempts, 5s apart), the operator validator wait (5m), and the
runtime-override TTL waits (30s).

### Label filter examples

```bash
make e2e E2E_PROFILES=h100 E2E_GINKGO_FLAGS='--label-filter="failure-injection"'
make e2e E2E_GINKGO_FLAGS='--label-filter="(nvidia-smi || nvlink) && !dra && !gpu-operator && !multi-node && !nri && !nfd && !network-operator && !gpu-nic && !numa && !mig && !dra-compute-domain && !vgpu && !cc && !kwok"'
make e2e E2E_GINKGO_FLAGS='--label-filter="gb200 && ibping"'
make e2e E2E_GINKGO_FLAGS='--label-filter="nri && nri-cdi-suppression"'
```

### Where things live

```text
tests/e2e/go/
  scenario_*.go     one scenario each; *_test.go files carry the Ginkgo specs
  framework/        thin wrappers over kind, helm, kubectl, and diagnostics
  assertions/       domain assertions: nvidia-smi, NVLink, IB, PCI sysfs, GFD, DCGM
  profile/          profile parser and the topology expectations derived from it
  ibutil/           InfiniBand output normalisation
  assets/           embedded manifests applied by scenarios
```

## Continuous integration

CI runs the suite through
[`nvml-mock-e2e-go.yaml`](../../.github/workflows/nvml-mock-e2e-go.yaml).

The image is built **once** per run in a dedicated job, exported to a tarball
and uploaded as a run-scoped artifact. Every scenario job depends on that build,
downloads the artifact, loads it with `make image-load`, creates its own Kind
cluster, loads the image onto the nodes, and rolls it out with
`tilt ci -- --nvmlmock-image="$E2E_IMAGE"`. Using an artifact rather than a
registry keeps this working on fork pull requests with no credentials.

The same job builds the e2e tools image, the Dockerfile's `e2e-tools` target,
into a second artifact. The tools a spec runs on a node, such as `rdma_topo`,
come from it, pinned in the Dockerfile, so no spec downloads a tool and the
runner needs none installed. The `e2e (gb300)` and `e2e (vrnvl72)` legs load it
for the `rdma_topo` specs.

The scenario jobs run in parallel: `e2e`, `e2e-kwok`, `e2e-dra`,
`e2e-compute-domain`, `e2e-gpu-operator`, `e2e-multi-node`, `e2e-nri`,
`e2e-nfd`, `e2e-network-operator`, `e2e-gpu-nic`, `e2e-numa`, `e2e-mig`, `e2e-vgpu`,
`e2e-cc`, `e2e-topograph` and, on NIC changes, `e2e-nvsentinel`. Each runs one GPU profile per
matrix entry, with `fail-fast: false` so one profile's failure does not cancel
the others. `e2e-nfd` and `e2e-vgpu` are pinned to `a100`,
`e2e-network-operator` and `e2e-gpu-nic` run `gb300` and `vrnvl72`, and `e2e-mig` runs `h100` and `b200`; `e2e-multi-node` has
no matrix and uses its own fixed A100/T4 topology; `e2e-compute-domain` runs
`gb200` on the two-rack cluster; `e2e-topograph` has no matrix and runs `gb300`
with its NICs on Ethernet.

`e2e-nvsentinel` runs only when the change touches a NIC path: the
`nic-paths` job asks [`hack/nic-paths-changed.sh`](../../hack/nic-paths-changed.sh),
which lists them, against `main`. The job calls
[`nvsentinel-e2e.yaml`](../../.github/workflows/nvsentinel-e2e.yaml), one leg
each for `gb300` and `vrnvl72`; a skipped job counts as passed, so
`ci-pipeline-gate` needs nothing else. The same workflow runs nightly on
`main`, building its own image, so a change elsewhere that breaks a NIC fault
shows the next morning.

No job downloads IMEX from NVIDIA inside its cluster: `E2E_IMEX_DOWNLOAD=false`
turns the `IMEXDownload` gate off in every install. The `prepare-imex` job
downloads the archive pinned in `imex.lock.json` with `make imex-archive` into
the Actions cache, keyed on the lock, so NVIDIA is contacted once per IMEX
version. `e2e-compute-domain`
restores it, builds the binaries image with `make imex-binaries-image`, and loads
it into Kind. The archive never travels as a workflow artifact, which anyone
could download from a public repository.

Pull requests get the full matrix — `a100`, `h100`, `b200`, `gb200`, `gb300`,
`t4`, `vrnvl72`. Manual `workflow_dispatch` defaults to `gb200` alone for a fast
run. The `l40s` profile is supported by the chart and the `profile` package but
appears in no CI matrix, so it is only ever exercised locally.

CI stages [`ci/nvml-mock.values.yaml`](ci/nvml-mock.values.yaml) as Tilt's
local-override values file, which turns on dynamic metrics with a fixed seed, a
100% rolling-update budget, and the `IMEXDownload` gate off.

## Troubleshooting

The suite never deletes the cluster, so a failed run can be inspected directly.

| Symptom | Likely cause | What to do |
|---|---|---|
| Pods stuck in `ImagePullBackOff` after a reshaping spec | `E2E_IMAGE` names an image that is not on the nodes | Set `E2E_IMAGE` to the ref Tilt deployed, or `kind load` the ref you passed |
| Attach fails or times out at startup | Cluster name or context does not match | Confirm `kind get clusters`; the defaults expect `mokka` and `kind-mokka` |
| A scenario is silently absent from the run | The default label filter excludes it | Use the scenario's own target, or override `E2E_GINKGO_FLAGS` |
| GPU Operator waits time out | Operand replacement outlasts the readiness wait | Raise `E2E_OPERAND_SETTLE_TIMEOUT` rather than `E2E_READY_TIMEOUT` |
| Assertions fail right after a DCGM run | Xid injection ran and left the mock failed | Expected; it is ordered last. Reinstall the release before re-running other specs |

Inspect a failed cluster:

```bash
kubectl --context kind-mokka get pods -A
helm --kube-context kind-mokka -n mokka status nvml-mock
```

Diagnostics are collected **per failing spec**, into a per-scenario
subdirectory of `E2E_ARTIFACTS` (`artifacts/e2e/go/<scenario>`): pod and node
state, cluster events, and `nvml-mock` logs — plus the previous container
instance's logs when a restart was observed, which is usually the interesting
one. The DRA scenario adds ResourceSlice and ResourceClaim dumps. Collection is
best-effort and never fails a spec.

In CI these are printed into the job log, not uploaded as an artifact, so read
them from the failed job's output.

Delete the cluster when finished:

```bash
make cluster-delete          # or: kind delete cluster --name mokka
```

## Adding a scenario

Put each scenario in its own `scenario_*.go` file and give its specs labels —
one for the scenario, plus finer labels for individually runnable behaviours.
Add a `make e2e-<scenario>` target if it needs its own cluster shape, and add
its label to `E2E_DEFAULT_LABEL_FILTER` so a bare `make e2e` does not pick it
up.

Keep `framework/` generic. Scenario-specific chart values and assertions belong
in the scenario file or in `assertions/`.

Three constraints are easy to get wrong:

- **Containers are `Ordered`, and `BeforeAll` does real setup.** Running one
  spec with `--focus` only works if its container's `BeforeAll` runs too. Put
  readiness barriers in `BeforeAll`, not in a spec that a filter might exclude.
- **Some specs deliberately leave the cluster dirty.** The GPU Operator Xid spec
  and the standalone failure-injection specs mutate the release and are ordered
  last for that reason. If you add a spec that mutates shared state, order it
  last and restore what you can in `AfterAll`.
- **Pin work to a node.** Runtime overrides are per-node hostPath files, so a
  spec that changes state on one node and reads it from a pod on another will
  pass locally and fail in CI. Use the node-pinned helpers, and select workers
  through `Cluster.Workers` rather than by position — the mock tolerates the
  control-plane taint, so a positional pick can land there.

The `e2e` build tag keeps the cluster-driving suite out of `go test ./...`. The
subpackages are untagged and run in the normal unit-test path:

```bash
# Unit tests: no cluster required.
go test ./tests/e2e/go/framework/... ./tests/e2e/go/assertions/... \
        ./tests/e2e/go/profile ./tests/e2e/go/ibutil

# The pure unit tests inside the e2e-tagged root package.
go test -tags=e2e ./tests/e2e/go \
  -run 'TestDRAResourceClaimManifest|TestValidatorGFDRequiredLabels|TestRackTopologyValues|TestComputeDomainManifests'
```

`profile/` holds a drift guard that checks **all** known profiles regardless of
`E2E_PROFILES`, which is why it must stay outside `make e2e`.

### NUMA topology coverage

The NUMA scenario changes kubelet policies and runs serially in its own CI job.
Use a fresh Kind cluster with at least two physical CPU cores and NRI support.
The existing image build is reused. CI stages
`tests/e2e/go/assets/numa-values.yaml` for Tilt; the scenario uses that same
fixture when it installs the chart itself.

The scenario first disables NUMA and records the restored node files, mount
information, and kubelet checkpoints. It then enables NUMA. This gives the
disable test a baseline read from the node instead of Mokka's staged backup.

After Mokka and the real NVIDIA device plugin are ready, the scenario installs
the pinned NFD chart with `numa-nfd-values.yaml`. Only its topology updater runs;
Mokka injection is disabled for that pod. The updater reads the node's filesystem,
kubelet config, and real PodResources socket, and publishes the NRT objects.
The suite never writes an NRT object or substitutes a kubelet socket.

The checks use the node API's capacity and the fixture's four GPUs per zone as
independent expectations. CPU and memory quantities are compared numerically.
A pod requesting one CPU, 64 MiB, and one GPU must reduce availability in one
zone; deletion must return all three resources to the captured baseline. A second
pod requests five GPUs, which fit on the worker but require both zones. Kubelet
must reject it with `TopologyAffinityError`, and NRT availability must stay
unchanged.

The live update check changes the profile ConfigMap from two zones to one, then
back to two. The GPU IDs and PCI addresses stay the same. No Helm upgrade or
Mokka pod restart is used. The check requires the host NUMA files and applied
layout marker to match each new plan on every worker. It also checks that the
Mokka pod UID and node-agent restart count stay unchanged.

The device plugin and NFD updater are restarted after each layout change because
they cache hardware topology. With one zone, the same five-GPU request must run,
and NFD must report the exact CPU, memory, and GPU allocation through the real
PodResources socket. After the two-zone layout is restored, kubelet must reject
that request again. Cleanup restores the original profile if the check fails.

The GPU placement check swaps the two PCI roots' NUMA assignments and then
restores them. The zone count, CPU lists, memory capacities, GPU UUIDs, and PCI
addresses must stay unchanged, while the applied layout key must change.
After the discovery consumers refresh, PCI files and kubelet's real
`GetAllocatableResources` response must report each GPU in its new zone.
A Guaranteed workload must allocate its GPU, CPU, and memory in that same zone,
checked through the real `List` response and NFD's resource accounting. A small
test-only Go reader is copied into the Kind workers to query their real sockets;
the test does not install a fake socket or publisher.

Three recovery checks follow:

- Replace the Mokka pod while a Guaranteed CPU, memory, and GPU workload runs.
  The workload container, kubelet process, applied marker, allocation checkpoints,
  and NRT availability must stay unchanged. NRT is checked across several updater
  cycles before the workload is deleted.
- Disable NUMA through Helm. The node files, mount information, and checkpoints
  must match the recorded baseline. Recovery markers and the boot service must
  be removed, and kubelet must be healthy. Enable NUMA again and verify the NRTs.
- Restart an actual Kind worker container. A temporary file under `/run` must
  disappear, and the boot cleanup service must run again successfully. Kubelet
  and Mokka must recover, NFD must report two zones again, a one-GPU workload must
  run, and a cross-zone five-GPU request must be rejected.

The restart check covers the Kind node startup path, not a physical host or VM
kernel reboot. It does not require workload allocations to survive node restart.

```bash
make e2e-numa E2E_IMAGE=nvml-mock:e2e
```

The NFD release and test workload are removed after the ordered scenario. The
Mokka release remains installed with NUMA simulation enabled; use a disposable
cluster or explicitly disable NUMA before removing Mokka. Failure diagnostics
include NRTs, reporter and device-plugin logs, kubelet journals, and checkpoints.
Failure diagnostics also include the boot cleanup service journal.
