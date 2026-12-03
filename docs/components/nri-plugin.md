# NRI Plugin

The component that puts mock GPUs inside a container the pod author never
changed.

The [node daemon](node-daemon.md) stages a GPU tree on the host, but a container
sees only what its runtime gives it. Without help, a workload would need
Mokka-specific pod spec changes — a `hostPath` mount, some `MOCK_*`
environment. The NRI plugin removes that step: it registers with containerd's
Node Resource Interface and edits containers as they are created, so a workload
that was allocated GPUs the usual way comes up with the mock driver, unchanged.

!!! note "What NRI is"
    The **Node Resource Interface** is a framework for plugging extensions into
    OCI-compatible container runtimes. A plugin registers with the runtime, is
    notified as containers are created, and may make limited adjustments to a
    container's OCI spec — mounts, devices, environment — before it starts.

    It sits *below* the Container Runtime Interface, so it is a runtime feature
    rather than a Kubernetes API: there is no NRI object in the Kubernetes API
    and nothing on kubernetes.io describing it. containerd 1.7 or later is
    required. See the
    [NRI project](https://github.com/containerd/nri) and
    [containerd's NRI documentation](https://github.com/containerd/containerd/blob/main/docs/NRI.md).

For where it sits in the wider system, see the
[architecture overview](../architecture.md).

## Which containers are injected

The plugin injects only containers that were given GPUs or explicitly asked for
a mock surface. Everything else on the node is left exactly as authored, just as
a real GPU node gives nothing to a pod that requested no GPU.

It makes four independent selections — GPU, InfiniBand, IMEX and
[node daemons](#node-daemons-that-read-the-node) — and adds only the surfaces
that were selected. None of them brings another along.

| Container | Receives |
|---|---|
| Holds a GPU allocation from the device plugin or the NVIDIA DRA driver | The overlay with mock NVML active. The allocated GPUs stay exactly as the scheduler assigned them |
| Pod annotated `nvml-mock.nvidia.com/devices: "true"`, no allocation | The overlay with mock NVML active, and every mock GPU on the node |
| Pod annotated `nvml-mock.nvidia.com/infiniband: "true"` | The overlay with the mock InfiniBand tools active |
| Pod annotated `nvml-mock.nvidia.com/imex-channels: "true"` | The mock IMEX channel nodes, and nothing else |
| Mounts the node's `/sys` through a `hostPath` and is labeled `nvml-mock.nvidia.com/host-sys: "true"`, on a node whose profile declares NIC slots | The simulated PCI tree merged into that `/sys`, and the simulated GPUs under `/proc/driver/nvidia`, and nothing else. See [Node daemons that read the node](#node-daemons-that-read-the-node) |
| The DRA driver's `compute-domain-daemon` container, in a pod labeled `resource.nvidia.com/computeDomain` | `nvidia-imex.real`, only while staged, and nothing else |
| Anything else | Nothing |

A container that matches several rows gets each of their surfaces, except the
ComputeDomain daemon, which gets only its own row.

The DRA driver delivers the daemon's driver footprint through its own CDI
edits, `nvidia-imex` included, so the plugin adds only what a mock node needs
on top: the real IMEX daemon that Mokka's `nvidia-imex` shim runs from beside
itself. Without staged IMEX the daemon fails as it does on a real node without the
IMEX package; the plugin never refuses the container.

The **overlay** is the mock driver tree mounted at `/opt/nvml-mock`, plus the
`PATH`, `LD_LIBRARY_PATH` and `LD_PRELOAD` shims that point at it. The GPU and
InfiniBand selections share it, because the InfiniBand tools and shims are
staged beside the mock driver. The environment turns on only what was selected:

| Selected | Environment |
|---|---|
| GPU | `MOCK_NVML_CONFIG`, `MOCK_PCI_ROOT`, `GFD_MACHINE_TYPE_FILE` and, when staged, the ComputeDomain topology |
| GPU, not InfiniBand | `MOCK_IB=off`, so the preloaded InfiniBand shims do nothing |
| InfiniBand | `MOCK_IB=full`, `MOCK_IB_ROOT` and `MOCK_IB_PING_SOCKET` |
| InfiniBand, not GPU | `MOCK_NVML_VISIBLE_DEVICES=none`, so the staged `nvidia-smi` reports no GPUs |

When the container already sets one of these variables, its own value wins,
except against `MOCK_IB=off` and `MOCK_NVML_VISIBLE_DEVICES=none`: the
annotations decide what a container gets, not an environment baked into its
image.

A process that loses `MOCK_NVML_CONFIG`, such as a Slurm job, which inherits
the environment of whoever ran `srun`, still loads the node's profile from the
overlay mount; see [how the library finds its configuration](../configuration.md#environment-variables).
The shims' variables have no such fallback, so `libmockfs.so` is not loaded in
that process.

The `devices` annotation is the management path: it gives a pod the whole node,
such as a monitoring agent, without scheduler accounting. Like the other
annotations, it applies to every container in the pod.

!!! note "Privileged pods and `NVIDIA_VISIBLE_DEVICES`"
    On a real GPU node, a privileged container that requested no GPU sees every
    GPU, and so does a container that sets `NVIDIA_VISIBLE_DEVICES=all` when the
    NVIDIA container runtime handles it. The plugin injects neither: inherited
    device nodes do not identify an allocation, and the plugin cannot tell which
    runtime runs a container. Where the node runs the NVIDIA container runtime,
    that runtime still acts on the variable. Otherwise, give such a pod the
    `devices` annotation.

## What happens to a container

Adjustment runs as a fixed sequence, and no step can fail:

```mermaid
flowchart TB
    create[containerd: CreateContainer] --> skip{Opt-out annotation or<br/>excluded namespace?}
    skip -->|yes| asis[Leave exactly as authored]
    skip -->|no| cd{ComputeDomain<br/>daemon?}
    cd -->|yes| daemon[nvidia-imex.real,<br/>when staged]
    cd -->|no| gpu{GPU?}
    cd -->|no| ib{infiniband<br/>annotation?}
    cd -->|no| imex{imex-channels<br/>annotation?}
    cd -->|no| hostsys{hostPath /sys and<br/>host-sys label?}
    gpu -->|allocation| keep[Overlay, mock NVML;<br/>keep the allocated GPUs]
    gpu -->|devices annotation,<br/>no allocation| all[Overlay, mock NVML +<br/>every mock GPU, raw or CDI]
    ib -->|yes| fabric[Overlay, mock InfiniBand]
    imex -->|yes| channels[IMEX channel nodes]
    hostsys -->|yes, on a node<br/>with NIC slots| procfs[Merged /sys +<br/>procfs hook: /proc/driver]
```

When no branch selects anything, the container is left exactly as authored.

### When a container is left alone

Any of these leaves the container exactly as authored:

- the pod carries `nvml-mock.nvidia.com/inject: "false"`;
- its namespace is in the excluded list;
- it holds no GPU allocation, carries none of the `devices`, `infiniband`
  and `imex-channels` annotations, and is not
  [selected as a node daemon](#node-daemons-that-read-the-node);
- it already mounts the overlay at the destination path.

That last check is what makes re-adjustment safe. A container that already has
the overlay has been through here before, so re-running would double-apply.

## Recognising a GPU allocation

The kubelet applies a device plugin's or DRA driver's allocation before the
runtime asks this plugin to adjust the container, so the allocation is visible
in the incoming container spec. Only these count as evidence:

| Evidence | Produced by |
|---|---|
| A numbered `/dev/nvidiaN` character device **and** a cgroup rule allowing exactly that device | device plugin with `--pass-device-specs=true` |
| A CDI device `k8s.device-plugin.nvidia.com/gpu=<id>` | device plugin with the `cdi-cri` device list strategy; `<id>` is the GPU UUID, or its index with `--device-id-strategy=index` |
| A CDI device `k8s.gpu.nvidia.com/claim=<id>` | NVIDIA DRA driver |

The rules are strict so that a container is never mistaken for an allocated
one:

- A privileged container inherits every host device under a wildcard cgroup
  rule. Its `/dev/nvidiaN` nodes were not allocated, so they do not count.
- Control devices such as `/dev/nvidiactl` or `/dev/nvidia-uvm` accompany an
  allocation but do not identify a GPU.
- Other CDI kinds do not count. That includes the device plugin's
  `k8s.device-plugin.nvidia.com/gdrcopy=all` and `…/mofed=all`, which come with
  every allocation, the container toolkit's `nvidia.com/gpu`, and Mokka's own
  `nvml-mock.nvidia.com/gpu=all`.

An allocation always wins over the `devices` annotation: the container keeps
exactly the GPUs it was allocated, and `nvidia-smi` reports that subset, not
the whole node. This is the rule from
[MEP-0002](../../enhancements/meps/0002-device-plugin-nri-composition/README.md):
whatever the scheduler allocated is never widened.

!!! warning "The device plugin must leave evidence of the allocation"
    A device plugin that only sets `NVIDIA_VISIBLE_DEVICES` (the default
    `envvar` strategy) or delivers CDI devices only through pod annotations
    (`cdi-annotations`) leaves no evidence in the container spec. Its pods are
    treated as unallocated and receive nothing. Run the device plugin with
    `--pass-device-specs=true`, as the
    [device plugin guide](../guides/device-plugin.md) does, or with the
    `cdi-cri` strategy, as the GPU Operator does when CDI is enabled.

!!! note "IMEX sits outside this rule"
    IMEX channels are requested by their own annotation and never suppressed.
    The annotation is for containers that claim no channel: a workload of a
    ComputeDomain gets its channel through its DRA claim and needs no
    annotation.

## Selecting InfiniBand

Only the `infiniband` annotation selects InfiniBand. A privileged container
inherits every host `/dev/infiniband/*` node under a wildcard cgroup rule
without asking for RDMA, so device paths are not evidence. The plugin does not
yet recognise an allocation from an RDMA device plugin or DRA driver; that needs
a signal that inherited nodes cannot produce, and none has been validated.

The annotation never adds or removes real `/dev/infiniband/*` nodes. It points
the InfiniBand tools at the mock sysfs tree the node agent renders. On a profile
without InfiniBand that tree holds no HCA: the pod still starts, its tools find
nothing, and the plugin logs a warning.

## Node daemons that read the node

Node daemons such as Topograph, NFD and node_exporter read the node itself:
the node's `/sys` through a `hostPath` volume, and `/proc` from their own
container. The overlay never reaches them, so the selections above cannot
either. On a node whose profile declares NIC slots, the plugin serves them the
simulated node instead, under one rule:

- the container mounts the node's `/sys` through a `hostPath`, at any path;
- and its pod carries the label `nvml-mock.nvidia.com/host-sys: "true"`.

A pod that mounts only part of `/sys`, such as `/sys/class/net`, is not
selected. Pods in `kube-system`, in the other excluded namespaces, and
Mokka's own pods are never selected: Mokka's pods read the node's real `/sys`
on purpose.

GPU-only users opt nothing in, so they see no change.

A selected container gets the simulated GPUs at `/proc/driver/nvidia`, beside
the node's own `/proc/driver` entries, so a static Go binary that reads
`/proc/driver/nvidia/gpus/*/information` finds them. runc refuses a spec mount
inside `/proc`, so the plugin adds an OCI `createContainer` hook,
[`mokka-procfs-hook`](mokka-procfs-hook.md), and the hook makes the mount in
the container before it starts. The mount is read-only.

The node agent installs the hook only on a node whose profile declares NIC
slots, with the `NodeNetworkSurfaces` [feature gate](../feature-gates.md) on.
Elsewhere the plugin finds no hook and adds nothing, so a GPU-only profile
behaves as before.

A container selected only as a node daemon is decided without waiting for the
[staging lock](#failing-open), so a daemon created while the agent restages
the GPUs is still served: the hook waits for them itself. The hook never fails
a container; see [what it does](mokka-procfs-hook.md#what-it-does) for its
limits.

The node agent reports the hook as the `procfs-hook` component of its
`/readyz`, which never fails the probe:

| Component | Means |
|---|---|
| `ok: true`, no reason | The node serves `/proc/driver` to selected containers |
| `ok: true`, reason `off: …` | The node serves none, because its profile declares no NIC slots or the gate is off |
| `ok: false`, reason `hook not installed: …` | The agent could not install the hook, so selected containers get nothing. A Warning Event `ProcfsHookUnavailable` on the agent's pod says why |
| `ok: false`, reason `timed out on container …` | The newest hook run gave up on a container, which started with the node's own `/proc/driver`. Every run that gave up has its own Warning Event `ProcfsHookTimedOut` naming the container |
| `ok: false`, reason `skipped container …` | The newest hook run skipped a container, for example on a kernel without `openat2` or the mount API of Linux 5.12, and it started with the node's own `/proc/driver`. Every run that skipped has its own Warning Event `ProcfsHookSkipped` saying why |

Limitations:

- Only runc is tested. crun and CRI-O run OCI hooks too, but are untested.
- If containerd's NRI `default_validator` sets
  `reject_oci_hook_adjustment = true`, selected containers fail to create; do
  not select node daemons on such nodes. NRI then rejects the whole
  adjustment, in `validateOCIHooks` of
  [`plugins/default-validator/default-validator.go`](https://github.com/containerd/nri/blob/v0.12.5/plugins/default-validator/default-validator.go)
  in the `github.com/containerd/nri` module, v0.12.5.
- The hook needs Linux 5.12 or later; see
  [what it does](mokka-procfs-hook.md#what-it-does).
- A pod created while the NRI plugin is down stays unserved until it is
  restarted, as with every NRI adjustment. With
  `nodeAgent.containerRuntime.enabled=true`, the default, the node agent
  restarts containerd when its pod starts and again when it stops, so a
  rollout restarts containerd twice on each node and the NRI plugin with it;
  see [when containerd restarts](node-daemon.md#container-runtime-setup).
- An uninstall leaves the hook binary under `/var/lib/nvml-mock/procfs-hook`,
  like the agent's other files there: a container the NRI plugin adjusted
  just before it stopped may still run it; see
  [Command](mokka-procfs-hook.md#command). The agent removes the `serving`
  marker beside it only after the plugin stops. With `nri.nativeSidecar=false`
  the two stop in no fixed order, so an uninstall can leave the marker too. A
  reinstall can then inject the old binary from the old marker until the new
  agent's first Stage replaces both. To clean up, if the agent logged "NRI
  plugin still running; keeping the procfs hook served" during the uninstall,
  remove `/var/lib/nvml-mock/procfs-hook/` on that node.

### The merged `/sys`

A selected container also finds the simulated node in the `/sys` it mounts:
the simulated GPUs and NICs beside the host's own devices under `devices` and
`bus/pci/devices`, and a `device` link on each simulated network port, so
`class/net/<port>/device` leads to the port's NIC function as on a real node.
The host's own entries are still the kernel's; see the limitations below for
the ones the overlay can leave stale.

The node agent keeps the simulated entries in a layer under
`/var/lib/nvml-mock/sys-layer`, rendered from its PCI tree, and the plugin
adds these read-only mounts at each path where the container mounts the
node's `/sys`, unless that mount is shared with the node
(`mountPropagation: Bidirectional`), because a mount made under it would
cover the node's own `/sys`. Such a container keeps the node's `/sys` and
still gets `/proc/driver`.

| Mount | At | Shows |
|---|---|---|
| Overlay | `devices` | The layer's root complexes beside the node's own |
| Bind | `devices/virtual` | The node's own, so its network and other virtual devices stay live |
| Overlay, one per simulated port | `devices/virtual/net/<port>` | The kernel's entry for the port plus its `device` link |
| Overlay | `bus/pci/devices` | The layer's PCI functions beside the node's own |

A port appears only while its interface exists on the node. The agent lists
it after the interface is created, and the plugin checks the node's `/sys`
again before it adds the port's mount, because the runtime fails a container
whose mount has nothing under it. For that check, the plugin's container
mounts the node's `/sys` read-only. The `device` link targets the port's NIC
function wherever the rendered tree puts it under `bus/pci/devices`.

A mount the runtime rejects would fail the container, so before the plugin
adds any overlay, the agent mounts the layer over the node's sysfs once in a
namespace of its own, to check that the kernel accepts sysfs as an overlay
lower layer. Until it does, the plugin adds none of these mounts and the
container reads the node's own `/sys`. The agent retries a refused probe after
10 seconds, then at doubling intervals up to every 15 minutes, without
restaging anything else.

An overlay keeps serving the old content of a lower entry that was deleted
and created again, so the agent changes the layer only in place: a file is
rewritten with a single write, never replaced. When the agent stops, it keeps
the layer for the containers that still have it, removing only the ports, and
the next start brings the layer up to date. It empties the layer, keeping its
top-level directories, only when the node stops serving the merged `/sys`:
the gate is turned off, or the profile no longer declares NIC slots.

The node agent reports the merged `/sys` as the `sys-overlay` component of its
`/readyz`, which never fails the probe:

| Component | Means |
|---|---|
| `ok: true`, no reason | The node serves the merged `/sys` to selected containers |
| `ok: true`, reason `off: …` | The node serves none, because its profile declares no NIC slots or the gate is off |
| `ok: false`, reason `no device link for …` | The named ports have no `device` link, because the rendered tree lacks their NIC function. A Warning Event `SysOverlayPortUnlinked` names them |
| `ok: false`, reason `the kernel refuses …` | The kernel does not accept sysfs as an overlay lower layer, so selected containers get the node's own `/sys`. A Warning Event `SysOverlayUnavailable` on the agent's pod says why |

Limitations:

- A port created after a container started is not in that container's
  `/sys` until the container restarts. The agent creates the ports again
  when it restarts, so a running container loses their `device` links until
  it restarts too.
- The host's own PCI devices sit under the `devices` and `bus/pci/devices`
  overlays. A file that stays in place reads its live value, but an entry
  deleted and created again while the container runs, such as an SR-IOV VF
  re-created through `sriov_numvfs` or a device a CNI moves into a pod and
  back, can read `stale file handle` or old content until the container
  restarts.
- Where the host and the profile use the same PCI address, the merged view
  shows one device with both sets of entries: the simulated file or link
  where both have one, the host's for the rest, such as its `driver` and
  `config`.
- The merged entries are read-only even where the container mounts `/sys`
  read-write, so writes under `devices` and `bus/pci/devices`, such as to
  `sriov_numvfs` or `power/control`, fail with `EROFS`. Keep daemons that
  write there unselected.
- `helm uninstall` leaves the layer in `/var/lib/nvml-mock/sys-layer`, like
  the agent's other files there.

## Device injection modes

When the plugin delivers GPUs to a `devices`-annotated pod with no allocation,
`deviceInjectionMode` picks the mechanism. It changes *how*, never *whether*,
and never touches an allocated container.

| Mode            | Delivers                                                                            | Use when                                                                                                                                                     |
|-----------------|-------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `raw` (default) | The mock `/dev/nvidiaN` nodes, staged directly into the adjustment                  | Always works. Required by MEP-0002 to stay reachable, and the only mode that works where CDI is off or absent                                                |
| `cdi`           | A CDI device reference the runtime resolves from the spec the `cri` simulator wrote | containerd 2.1 or later, or 1.7.30 or later. containerd 2.0.x drops a CDI device requested through NRI without an error, so the container starts with no GPU |

An unknown value is rejected rather than coerced. A typo that silently fell back
to `raw` would look identical to a working CDI deployment, and the difference is
only visible in the OCI spec of an already-running pod.

## Annotations

| Annotation | Effect |
|---|---|
| `nvml-mock.nvidia.com/inject: "false"` | Opt out of adjustment entirely |
| `nvml-mock.nvidia.com/devices: "true"` | Without an allocation: receive the overlay and every mock GPU. With an allocation: no effect |
| `nvml-mock.nvidia.com/infiniband: "true"` | Receive the overlay with the mock InfiniBand tools active. Adds no GPUs |
| `nvml-mock.nvidia.com/imex-channels: "true"` | Receive the mock IMEX channels. Adds no overlay and no GPUs |

One pod label selects a node daemon:

| Label | Effect |
|---|---|
| `nvml-mock.nvidia.com/host-sys: "true"` | With a `hostPath` mount of the node's `/sys`, on a node whose profile declares NIC slots: receive the simulated PCI tree in that `/sys` and the simulated GPUs at `/proc/driver/nvidia`. See [Node daemons that read the node](#node-daemons-that-read-the-node) |

## Failing open

Every step degrades rather than blocks.

Before each adjustment, the plugin checks the node agent in its pod. It takes
the shared side of a staging lock, which the agent holds exclusively while it
stages or tears down the driver tree, and asks the agent's `/stagedz` endpoint
whether the tree is staged. `/stagedz` follows the agent's Stage wave only, so
a failed Apply, such as a failed write of the NFD feature file, does not close
it. In `cdi` mode, Stage also withdraws the plugin's CDI spec until Apply
republishes it, so a container created in between gets raw device nodes from
the new tree rather than a spec naming nodes a smaller profile removed. While
the agent is restarting, restaging or not yet staged, the plugin
leaves the container unmodified, logs a warning naming its namespace, pod and
container, and fails `/readyz` with the reason. Containers the plugin skips
anyway, such as those in an excluded namespace, are not reported.

The ComputeDomain daemon skips this check. It gets `nvidia-imex.real` only
while that file is staged, and the agent publishes it last and withdraws it
first. A daemon left unmodified would keep running without `nvidia-imex.real`
until the DRA driver's startup probe restarts it.

The lock file lives in a memory-backed `emptyDir` mounted only into the node
agent and the plugin, so no workload can hold it and stall staging. It covers
the plugin's decision, not the runtime applying it, so a teardown that starts
in between can still race one container. During pod termination the agent
waits at most half of its shutdown timeout for the lock, then tears down
without it.

Once the agent is serving, individual missing device surfaces can still reduce
injection to overlay-only instead of blocking container creation.

The alternative would be worse: a plugin that errors on a missing surface blocks
every container on the node, including the daemon that would have created the
surface.

That choice has a consequence worth knowing about. **A plugin containerd has
unregistered stays alive and silently stops injecting** — nothing crashes, pods
just quietly come up without GPUs. The plugin therefore reports whether
injection is actually happening, rather than merely whether the process is
running.

It also watches for wedged requests. If an in-flight adjustment exceeds the
timeout containerd told the plugin it is applying, the runtime has already
abandoned that request and the container was created without injection. The
threshold is a multiple of the runtime's own timeout, so a single slow request
cannot trigger a restart, but a genuinely stuck plugin gets replaced.

## Mount propagation

The overlay arrives as two bind mounts: the driver tree read-only, and its
`config` directory writable on top of it, because `nvidia-smi --gpu-reset`
writes there. Both are `rprivate`, the propagation a `hostPath` volume without
`mountPropagation` gets.

A container with a `Bidirectional` volume, such as a DRA kubelet plugin, has a
shared root. Without the option, the writable bind was copied onto the node at
`/var/lib/nvml-mock/driver/config`, doubling there with every such container
and staying after the pod was gone. `rslave` would also stop that, but
containerd accepts it only when the node mount holding the overlay is shared or
slave, and otherwise fails container creation. For nodes that already have the
copies, see
[troubleshooting](../troubleshooting.md#mounts-pile-up-on-a-node-with-nri-enabled).

## How the code is split

| Package | Role |
|---|---|
| `internal/nri` | The runtime-coupled half: registers with containerd, translates its container types, reports health |
| `internal/nri/inject` | The decision: what to add to a container. No containerd types cross this boundary, so every rule above is exercisable as a plain table test |

## Related

| To read about | See |
|---|---|
| How the whole system fits together | [Architecture](../architecture.md) |
| What stages the tree this plugin mounts | [Node Daemon](node-daemon.md) |
| Its chart values | [Installation](../helm-chart.md) |
| Checking that it injects | [Set up NRI injection](../guides/nri-injection.md) |
