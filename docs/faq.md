# FAQ

## What is not simulated yet?

Reading a surface that Mokka does not stage gives the same answer as a machine
with no GPU, so a consumer gated on one of these will refuse to start rather
than fail in an interesting way:

| Surface | Consumer that reads it |
|---|---|
| PCIe config space — `/sys/bus/pci/devices/<BDF>/config`, `/proc/bus/pci/devices` | `lspci -vv`, low-level probes |
| fabricmanager telemetry socket, `nvswitch-audit` | DCGM-Exporter fabric-manager collector, operator diagnostics |
| NVLink link-state change events, RDMA netlink events | tools reacting to link degradation |

## Can I run CUDA workloads against Mokka?

No, by design: Mokka reports GPU state and does not do GPU work.
[Simulation, not emulation](architecture.md#simulation-not-emulation) explains
where that line sits, including what the mock `libcuda.so` answers.

## Do I need a real GPU, or a GPU driver?

No. Mokka runs on ordinary CPU nodes. There is no kernel module and no data
path — that is the point.

## Is this safe for production?

No, and it is not meant to be. Mokka is a test double for CI and test clusters.
It reports GPUs that do not exist, which is useful for testing scheduling and
failure handling and actively harmful anywhere real work is expected to land.

Do not install it on a cluster with real NVIDIA GPUs either. The node daemon
makes its own `nvidia` runtime handler containerd's default and restarts
containerd, and the NRI plugin injects the mock driver into containers that
hold a GPU allocation, so workloads on a real GPU node would see the mock
instead of the hardware. See
[Container runtime setup](components/node-daemon.md#container-runtime-setup)
and [Recognising a GPU allocation](components/nri-plugin.md#recognising-a-gpu-allocation).
Run Mokka on a separate test cluster.

## Which GPU models can I simulate?

Eight profiles ship with the chart: `a100`, `b200`, `gb200`, `gb300`, `h100`,
`l40s`, `t4` and `vrnvl72`. `gb300` is the default. Switch with
`--set gpu.profile=<name>`.

See [Configuration](configuration.md) for what each profile defines.

## Can one cluster have different GPU models on different nodes?

Yes. Each release targets a node set, so a cluster can present A100 and T4
workers at the same time. This is exercised in CI as a heterogeneous fleet. See
[different GPU models on different nodes](guides/device-plugin.md#different-gpu-models-on-different-nodes).

## Does `nvidia-smi` actually work?

Yes — the real binary, unmodified. It loads Mokka's `libnvidia-ml.so` instead of
the vendor one and reports whatever the profile describes.

## Why does `nvidia-smi` always report 0 MiB used?

Because the profile says so, and nothing moves it. Mokka runs no kernels, so no
workload consumes device memory, and the profile's `memory.used_bytes` — `0` in
every shipped profile — is the used memory `nvidia-smi` and other
`nvmlDeviceGetMemoryInfo_v2` consumers read no matter what is scheduled.
`nvmlDeviceGetMemoryInfo` (v1) has no reserved field, so as on a real GPU it
reports `memory.reserved_bytes` plus `memory.used_bytes` as used.

Set `allocationWatcher.enabled=true` to make used and free memory track
Kubernetes GPU allocation instead: a sidecar polls the kubelet pod-resources API
and moves the numbers as claims come and go. The values are still synthetic —
they report that a claim *exists*, not what a workload touched — which is enough
to exercise a consumer that reads memory pressure. See
[allocation-aware memory](configuration.md#allocation-aware--opt-in).

## Which kernel modules does `lsmod` show?

`nvidia`, `nvidia_uvm`, `nvidia_modeset`, `gdrdrv` and `nvidia_fs`, plus
`nvidia_peermem` and `mlx5_core` where the node shows RDMA devices: InfiniBand
is enabled, or its NIC slots render any device, RoCE included.
`/sys/module/nvidia/refcnt` exists too, and the node's own modules stay visible
beside the simulated ones.

That covers the modules the GPU Operator validator greps for. The mirror is
refreshed by a state reconcile, so it can lag a module load or unload on the
node. See [the Helm chart reference](helm-chart.md) for how the surface reaches
a container.

## Do selected node daemons see the simulated RDMA devices under `/sys/class/infiniband`?

On a Linux host, yes. With the `NodeNetworkSurfaces` gate on and a profile
with NIC slots, a node daemon that mounts the node's `/sys` and carries the
`nvml-mock.nvidia.com/host-sys` label, or matches `nri.hostSys.podSelectors`,
finds them under `class/infiniband` and
`class/infiniband_verbs`. On a host without RDMA hardware, the node agent
loads `ib_core`, `ib_uverbs` and `ib_umad` for this and leaves them loaded;
`nodeAgent.rdmaModules.load=false` turns that off. Docker Desktop cannot load
them, so there the NRI plugin stacks the simulated classes over the pod's
`/sys/class` as a whole and binds the node's own classes back. See
[the merged `/sys`](components/nri-plugin.md#the-merged-sys). A daemon that
would keep any of the node's own RDMA device files reads the node's `/sys`
instead (see [RDMA device files](components/nri-plugin.md#rdma-device-files)).

Restart those node daemons after a node agent restart or a chart upgrade,
which re-create the simulated network ports: until then they see the ports
without their PCI functions. A Warning Event `SysOverlayStalePorts` in the
release namespace names the containers that need it.

## My pod requests a GPU but has no `nvidia-smi`. Why?

Two mechanisms put the mock driver into a container that holds GPUs, and both
are on by default. The node daemon makes the `nvidia` runtime handler
containerd's default, which mounts `nvidia-smi` and `libnvidia-ml.so` into any
container whose `NVIDIA_VISIBLE_DEVICES` names GPUs, as the device plugin sets
for the GPUs it allocates. The [NRI plugin](components/nri-plugin.md) injects
the mock driver into a container that holds a GPU allocation.

A pod without `nvidia-smi` ran where neither reached it: the container runtime
setup [failed](troubleshooting.md#pods-get-no-mock-driver-or-the-node-pod-is-not-ready)
or is off (`nodeAgent.containerRuntime.enabled=false`), and the NRI plugin is
off (`nri.enabled=false`) or containerd on the node has NRI disabled; see
[Troubleshooting](troubleshooting.md#the-node-pod-is-notready-and-nvml-mock-nri-crash-loops).

Otherwise, mount the driver root yourself the way
[`local/gpu-validator.k8s.yaml`](https://github.com/NVIDIA/k8s-test-infra/blob/main/local/gpu-validator.k8s.yaml)
does: a hostPath at `/run/nvidia/driver` plus a matching `LD_LIBRARY_PATH`.

## Can I use MIG?

Yes, on the MIG-capable profiles — `a100`, `h100`, `b200`, `gb200`, `gb300`
and `vrnvl72`. `nvidia-smi -mig` and `nvidia-smi mig -cgi/-cci/-dgi/-dci` work
against the mock as they do against a driver, and a node can boot already
partitioned, in which case the device plugin advertises one resource per slice
under `migStrategy=single`.

One boundary: a repartition made at runtime moves the NVML view only. What a
node can *allocate* is the layout it booted with, because the driver capability
surface is staged when the pod starts.

See the [MIG partitioning guide](guides/mig/README.md).

## Can I simulate a broken GPU?

Yes. Failure is a configuration state rather than a special code path, so every
surface reports it consistently: `nvidia-smi`, DCGM and the device plugin agree,
as they would on real hardware. ECC errors, a lost GPU and a fallen-off-the-bus
GPU are all injectable.

See the [failure injection guide](guides/failure-injection/README.md).
