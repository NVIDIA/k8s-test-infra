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

The plugin checks GPU allocations, pod annotations, and the rules for
[node daemons](#node-daemons-that-read-the-node) and [PCI discovery](#pci-discovery).
A PCI discovery selector lets a container read PCI topology without
allocating GPUs or adding device files.

| Container | Receives |
|---|---|
| Holds a GPU allocation from the device plugin or the NVIDIA DRA driver | The overlay with mock NVML active. The allocated GPUs stay exactly as the scheduler assigned them |
| Pod annotated `nvml-mock.nvidia.com/devices: "true"`, no allocation | The overlay with mock NVML active, and every mock GPU on the node |
| Pod annotated `nvml-mock.nvidia.com/infiniband: "true"` | The overlay with the mock InfiniBand tools active |
| Pod annotated `nvml-mock.nvidia.com/imex-channels: "true"` | The mock IMEX channel nodes, and nothing else |
| Mounts the node's `/sys` through a `hostPath` and is labeled `nvml-mock.nvidia.com/host-sys: "true"` or matches `nri.hostSys.podSelectors`, on a node whose profile declares NIC slots | The simulated PCI tree merged into that `/sys`, and the simulated GPUs under `/proc/driver/nvidia`, and nothing else. See [Node daemons that read the node](#node-daemons-that-read-the-node) |
| Matches a [PCI discovery selector](#pci-discovery) and has no conflicting mounts | PCI links and their targets merged into the container’s own `/sys` |
| The DRA driver's `compute-domain-daemon` container, in a pod labeled `resource.nvidia.com/computeDomain` | `nvidia-imex.real`, only while staged, and nothing else |
| Anything else | Nothing |

A container that matches several rows gets each of their surfaces, except
the ComputeDomain daemon, which gets only its own row. The full node daemon view
takes precedence when both sysfs rules match.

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

## PCI discovery

Set `nri.hostSys.pciDiscovery.podSelectors` to give eligible containers in
matching pods a merged PCI view in their own `/sys`. An omitted or empty list
selects nothing. The [DRA guide](../guides/dra.md#step-2--install-mokka)
shows how to select the NVIDIA kubelet plugin without changing its chart.

Each selector follows the [node daemon selector rules](#node-daemons-that-read-the-node).
Any match selects the whole pod, including sidecars. The `host-sys` label
alone cannot enable discovery. Its value `"false"` still excludes the pod.
The full node daemon view takes precedence when both rules apply.
NRI leaves explicit mounts at `/sys` or over the affected paths alone,
including the bidirectional mount used for passthrough.

Selected containers and [node daemons](#the-merged-sys) share the PCI tree in
`/var/lib/nvml-mock/sys-layer`. With discovery configured, the agent writes
`pci-ready` after it has copied the PCI roots and lookup links and verified
overlay support on this boot. The separate `ready` marker controls network
mounts. Disabling network simulation preserves PCI discovery. If the PCI
marker is missing or stale at container creation, the container keeps its
original view. See [troubleshooting missing PCI attributes](../helm-chart.md#pcie-root-complex-dra-driver).

Two read-only overlays merge `/sys/bus/pci/devices` and `/sys/devices`.
Each host device directory outside the simulated roots is bound back live,
including `system`. The agent [remaps PCI domains the host uses](node-daemon.md#pci-domains-the-host-already-uses)
on GPU-only and NIC profiles alike. If a clash remains, the roots merge and
a simulated entry can hide a host entry at the same path. PCI discovery adds no
`/sys/bus/pci/drivers` overlay, network class mounts, device files or procfs
hook. It does not simulate binding or unbinding devices.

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
    cd -->|no| hostsys{hostPath /sys and<br/>host-sys label or selector?}
    hostsys -->|no full view| discovery{PCI discovery selector<br/>and no conflicting mounts?}
    discovery -->|yes| pci[PCI tree, when staged]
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
  and `imex-channels` annotations, and qualifies for neither
  [the node daemon view](#node-daemons-that-read-the-node) nor [PCI discovery](#pci-discovery);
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
container. With `NodeNetworkSurfaces` enabled and NIC slots in the profile,
the plugin merges the simulated devices into the mounted host tree when
both conditions hold.

- the container mounts the node's `/sys` through a `hostPath`, at any path;
- and its pod carries the label `nvml-mock.nvidia.com/host-sys: "true"`, or
  matches one of the label selectors in `nri.hostSys.podSelectors`.

A pod labelled `nvml-mock.nvidia.com/host-sys: "false"` is never selected,
even when a selector matches it, so one DaemonSet can stay out of a broad
selector and keep everything else.

A pod that mounts only part of `/sys`, such as `/sys/class/net`, is not
selected. Pods in `kube-system`, in the other excluded namespaces, and
Mokka's own pods are never selected: Mokka's pods read the node's real `/sys`
on purpose.

The selectors are for charts that cannot add a label to their pods. Each is a
Kubernetes label selector; a pod is selected when it matches any of them:

```yaml
nri:
  hostSys:
    podSelectors:
      - matchLabels:
          app.kubernetes.io/name: node-inventory
```

The list is empty by default. Each selector needs a `matchLabels` entry or an
`In` or `Exists` expression: one that is empty, or made only of `NotIn` and
`DoesNotExist` terms, would select nearly every pod that mounts the node's
`/sys`, so the chart refuses it, as it does keys and values that break
Kubernetes' label rules. A selector the plugin can't use is ignored, and named
in the `host-sys-pod-selectors` component of its `/readyz`, which never fails
the probe. On a GPU-only node this rule has no effect. Use
[PCI discovery](#pci-discovery) for a consumer that reads its own `/sys`.

A selected container gets the simulated GPUs at `/proc/driver/nvidia`, beside
the node's own `/proc/driver` entries, so a static Go binary that reads
`/proc/driver/nvidia/gpus/*/information` finds them. runc refuses a spec mount
inside `/proc`, so the plugin adds an OCI `createContainer` hook,
[`mokka-procfs-hook`](mokka-procfs-hook.md), and the hook makes the mount in
the container before it starts. The mount is read-only.

The node agent installs the hook only on a node whose profile declares NIC
slots, with the `NodeNetworkSurfaces` [feature gate](../feature-gates.md) on.
On GPU-only profiles, the plugin skips the procfs hook even when PCI
discovery is enabled.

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

A selected container also finds the simulated PCI tree in the `/sys` it
mounts: the simulated root complexes and their functions beside the host's own
devices under `devices`, their lookup links under `bus/pci/devices`, and the
driver directories their `driver` links point to under `bus/pci/drivers`, the
simulated RDMA devices under `class/infiniband` and `class/infiniband_verbs`,
their ports' `umadN` (and `issmN`, on InfiniBand ports without planes) under
`class/infiniband_mad`,
and, under `class/net`, each simulated port linked into its NIC function. The
host's own entries are still the kernel's; see the limitations below for the
ones the overlay can leave stale.

The plugin adds these read-only mounts at each path where the container mounts
the node's `/sys`, unless that mount is shared with the node
(`mountPropagation: Bidirectional`), because a mount made under it would cover
the node's own `/sys`. Such a container keeps the node's `/sys` and still gets
`/proc/driver`.

A selected container can also ask the NVIDIA runtime for GPUs with
`NVIDIA_VISIBLE_DEVICES`, as NVSentinel's metadata collector does. Mokka's
`nvidia.com/gpu` CDI spec mounts the rendered PCI tree at `/sys/devices`,
`/sys/bus/pci/devices` and `/sys/bus/pci/drivers`, which would replace a merged
`/sys` mounted at `/sys`. So for such a container the plugin renames the
requested GPUs to the same names in `nvml-mock.nvidia.com/host-sys-gpu`, a
copy of that spec without the rendered PCI tree; `/sys/module` still comes
from it, as on any GPU container. The container then sees the rewritten value
in `NVIDIA_VISIBLE_DEVICES`. A container that mounts the node's `/sys`
elsewhere, such as at `/host/sys`, has no clash and keeps its value.
If the node agent has not written that spec, the container keeps the node's
`/sys` and the plugin logs a warning.

| Mount | At | Shows |
|---|---|---|
| Overlay | `devices` | The simulated root complexes beside the node's own |
| Bind, one per entry of the node's `/sys/devices` | `devices/<entry>`, such as `devices/virtual`, `devices/system` and the host's own root complexes | The node's own, live: devices it removes and creates again, such as network interfaces, SR-IOV functions, rebound drivers or hot-plugged CPUs, read as on the node. `devices/system` carries the NUMA tree the node agent mounts with `nodeAgent.numa.enabled`, so the links under `bus/node/devices` resolve |
| Overlay | `bus/pci/devices` | The simulated PCI functions beside the node's own |
| Overlay | `bus/pci/drivers` | Each driver's directory with the simulated functions bound to it beside the node's own |
| Overlay, one per simulated port | `devices/virtual/net/<port>` | The kernel's entry for the port plus a `device` link to its NIC function |
| Overlay, where the node's kernel has one | `class/infiniband` | The simulated RDMA devices beside the node's own. A simulated device named like one of the node's, such as `mlx5_0` on a node with its own ConnectX, takes its place |
| Overlay, where the node's kernel has one | `class/infiniband_verbs` | The simulated verbs devices (`uverbsN`) beside the node's own, the same way; `abi_version` stays the kernel's |
| Overlay, where the node's kernel has one | `class/infiniband_mad` | The simulated ports' `umadN` and, on InfiniBand ports without planes, `issmN` beside the node's own, the same way, each with the `dev` file of its [device file](#rdma-device-files); `abi_version` stays the kernel's |
| Overlay, where the node's kernel lacks an RDMA class the simulated devices need | `class` | The simulated RDMA classes the node lacks, with their class files such as `infiniband_verbs/abi_version`, beside the node's own classes |
| Bind, one per class of the node, with the `class` overlay only | `class/<class>`, such as `class/net` and `class/block` | The node's own classes, live, so none of their entries goes stale behind the `class` overlay. A class that gets an overlay of its own, such as `class/net` where the node has simulated ports, gets no bind: the runtime takes one mount per destination |
| Bind, one per RDMA class the node's kernel lacks, with the `class` overlay only | `class/infiniband`, `class/infiniband_verbs`, `class/infiniband_mad` | Mokka's class directory, live: an entry the node agent removes, as a [missing character device fault](../nvml-mock-ctl.md#missing-character-devices) does, is gone by name too, and one it puts back reads at once |
| Overlay, where the node has simulated ports | `class/net` | Each simulated port as a link into its NIC function, `../../devices/<root complex>/…/<function>/net/<port>`, as on a physical NIC, in place of the kernel's link into `devices/virtual/net`. Files read through it are the simulated netdev's static ones, such as `address`, `phys_port_name` and an `operstate` of `up`, with no `ifindex`; netlink and `devices/virtual/net/<port>` show the live link. The node's own links, `bonding_masters` and links created after the container started show through below |

Only the simulated root complexes stay behind the `devices` overlay. A host
entry named like one of them, which the node agent avoids by moving the
simulated PCI domain, stays merged with it. The number of mounts per hostPath
`/sys` is 1 for `devices`, one per entry of the node's `/sys/devices`, one per
live simulated port, 2 for `bus/pci`, 1 for `class/net` where the node has
simulated ports, and up to 3 for the RDMA classes, or, on a node that lacks
one of them, 1 for `class` plus one per other class of the node (36 besides
`net` on Docker Desktop) and one per RDMA class it lacks. The
node's entries include its PCI root complexes, each perf PMU, and `platform`,
`system` and `virtual`, plus others such as ACPI's `LNXSYSTM:00` and `pnp0` on
servers: 8 on Docker Desktop (`breakpoint`, `kprobe`,
`platform`, `software`, `system`, `tracepoint`, `uprobe`, `virtual`), 14 on
a GitHub-hosted runner, a VM with no PCI root complexes in the list, 33 on a
GB300 node (12 root complexes) and 37 on a Vera Rubin node (21). An x86
server with Intel uncore PMUs, one entry per `uncore_*` unit, can pass 100.
The binds are recursive, private and read-only, and live only in the
selected container's mount namespace: the node doesn't see them, only
containers the selectors pick pay for them, and the count stays far under
the kernel's `fs.mount-max`. The plugin reads the list when it creates the
container.

Each class overlay needs the node's class directory as its mount point, which
exists only once the kernel has loaded `ib_core` (`ib_uverbs` for
`infiniband_verbs`, `ib_umad` for `infiniband_mad`), and sysfs takes no new
directories. A Linux node without RDMA hardware, such as a cloud VM, has
none of them, so the node agent loads the modules before it reports ready, from the node's `/lib/modules`, which the
chart mounts read-only into its container. It never unloads them: they stay
loaded after Mokka is uninstalled. Set `nodeAgent.rdmaModules.load=false` to
leave the node's modules alone. A container created before the modules were
loaded, such as one started before that value was turned back on, gets the
class overlays only once it restarts.

Where the modules cannot be loaded, such as on Docker Desktop, or with that
value off, `/sys/class` itself is the only mount point. The plugin stacks
Mokka's class directory over it, so the classes the node lacks appear, and
binds each of the node's own classes back over that overlay, as for
`devices`, so they stay live. The node agent then also puts the class files
of each class the node lacks into the layer, such as
`infiniband_verbs/abi_version`, without which libibverbs lists no device;
where the node has the class, they stay the kernel's.

Each RDMA class the node lacks is then bound from Mokka's layer above the
`class` overlay, rather than shown through it. An overlay keeps the entries
it looked up: an entry removed from the layer would still read by name, and
one created again would stay listed but unreadable to a container that looked
it up while it was gone. The bind serves the layer's entries as they are, so
the node agent can remove and restore a device's `umadN`, `issmN` and
`uverbsN` entries while containers run. A class the node has stays overlaid
beside the node's own entries, so the agent applies no missing character
device fault there.

#### RDMA device files

A selected container that also mounts the node's `/dev/infiniband` through a
hostPath, as dranet does, gets the node agent's
[RDMA device files](node-daemon.md#rdma-device-files) there instead: a
read-only bind of `/var/lib/nvml-mock/dev/infiniband`, on a node whose RDMA
devices come from its NIC slots. A DRA driver finds a device's files through
the merged `/sys/class`, stats them under `/dev/infiniband`, and hands the
pod their numbers; the runtime then creates the pod's own device nodes, so
the node needs none. The pod gets exactly the requested device's `uverbsN`,
`umadN` and, on an InfiniBand port without planes, `issmN`, and `rdma_cm`. A
pod that claims `mlx5_1` through dranet v1.5.0 on the `gb300` profile, whose
multi-plane ports have no `issmN`:

```console
$ kubectl exec rdma-claim -- ls -l /dev/infiniband
total 0
crw-rw-rw-    1 root     root      120, 128 Dec  9 09:12 rdma_cm
crw-rw-rw-    1 root     root      120,   1 Dec  9 09:12 umad1
crw-rw-rw-    1 root     root      120, 193 Dec  9 09:12 uverbs1
```

The container sees the simulated files only, not the node's own. A simulated
class entry wins a name clash in the merged `/sys`, so on a node with its own
RDMA device, such as a cloud VM whose own NIC is `mlx5_0` with `uverbs0`, the
node's `/dev/infiniband/uverbs0` would otherwise be handed to a pod that
requested the simulated `mlx5_0`. The bind needs the merged `/sys`, and
skips a mount shared with the node.

On a node that simulates RDMA devices, a container that would keep any of
the node's RDMA device files gets no merged `/sys` and reads the node's own,
as without Mokka, and the plugin logs a warning with the reason. That covers
each case below where the bind is skipped, a hostPath of the node's whole
`/dev` at `/dev`, a hostPath of one of the node's device files inside a
`/dev/infiniband`, and a privileged container whose spec lists the node's
files outside a hostPath `/dev/infiniband`. dranet finds a device's name through the simulated function's `infiniband`
directory as well as the RDMA classes, so a merged `/sys` beside the node's
files would pair a simulated `mlx5_0` with the node's own `uverbs0`.

A privileged container, as dranet runs, has each of the node's own files
under `/dev/infiniband` in its spec, and the runtime creates them after the
mounts. A file the bind already has is left as it is. A file it lacks, such
as a real `umad0` where the profile renders no MAD class, can't be made in
the read-only bind and would fail the container. NRI can't remove it from the
spec either: containerd/nri v0.12.5 drops a plugin's removal of a device the
runtime put there itself. So the plugin asks the node agent, over the pod's
loopback, for a placeholder under each such name, and binds once they're
there. A placeholder is a character device at 120:129, a number no simulated
file uses and no `/sys` class entry names; opening it gives `ENXIO`, or
`EACCES` on a `nodev` mount. The runtime finds the name taken and leaves the
placeholder, so the container still sees the simulated files only. From the
e2e on `vrnvl72`, in a privileged pod on a node with its own `umad63`
(231:63), which the profile doesn't render:

```console
$ kubectl exec nri-merged-sys-privileged-node -- sh -c \
    'cd /dev/infiniband && for f in *; do echo "$f $(stat -c %Hr:%Lr "$f")"; done'
rdma_cm 120:128
umad63 120:129
uverbs0 120:192
uverbs1 120:193
uverbs10 120:202
uverbs11 120:203
uverbs2 120:194
uverbs3 120:195
uverbs4 120:196
uverbs5 120:197
uverbs6 120:198
uverbs7 120:199
uverbs8 120:200
uverbs9 120:201
```

The placeholders stay in the agent's directory, and so in every container it
is bound into, until the agent stops or the node stops simulating RDMA
devices. Where the agent makes none, the container keeps the node's `/sys`
and files, as above, and the warning names the files and why: a node whose
kernel uses major 120 and so stages no device files, an agent that can't
make device nodes or hasn't rendered them yet, a name that isn't a single
file name (such as one in a subdirectory), more than 256 placeholders on the
node, or an agent that doesn't answer within 500 ms.

The per-port mounts follow the live ports the node agent lists. The plugin
adds a port's mount only while the port's interface exists on the node,
because the runtime fails a container whose mount point is missing, and still
carries the alias `nvml-mock: simulated Ethernet port` that the agent gives
it, so a link that took the port's name while the agent was down keeps its own
kernel entry. That is why the chart mounts the node's
`/sys/devices/virtual/net` read-only into the plugin's container on nodes that
serve the merged `/sys`: the `NodeNetworkSurfaces` gate is on and the profile,
or `nics.slots`, declares NIC slots. A GPU-only node gets neither that mount
nor `--node-sysfs-path`.

dranet ties an interface to its PCI device through the target of
`/sys/class/net/<if>`, so a dranet given the merged `/sys` publishes each
simulated port on its NIC function, with the interface name, MAC, `pcieRoot`
and NUMA node on one device. The `class/net` overlay sits on the class
directory, not on each port, and holds a link for every simulated port of the
node, even one that is not on the node: a port a DRA driver moved into a pod,
or the ports of a node agent that is restarting. An overlay keeps what it
looked up, so a link added only once the port is back would come too late for
a consumer that looks the port up as it returns, as dranet does on the netlink
event, and it would keep the kernel's link into `devices/virtual/net`. Each
link leads through the `devices` overlay, never through the port's own mount.
A link on the node that holds a simulated port's name and isn't Mokka's keeps
its place: the node agent gives that port no link, and a container the plugin
creates while such a link and the port's saved link are both there keeps the
node's `class/net`.

Until the agent has checked, in the node's current boot, that the kernel
accepts sysfs as an overlay lower layer, and has written the simulated tree
whole, the plugin adds none of these mounts and the container reads the
node's own `/sys`. The agent's ready marker names the boot, so after a reboot
selected containers read the node's own `/sys` until the agent checks again. The agent keeps the
simulated entries in `/var/lib/nvml-mock/sys-layer` and changes them only in
place, because a running container's overlay keeps the old content of an
entry that was replaced.

The `sys-overlay` component of `/readyz` reports the network view for node
daemons. It can report `off` while [PCI discovery](#pci-discovery)
is active. The separate `pci-discovery` component reports PCI preparation failures.
Neither component fails the readiness probe.

| Component | Means |
|---|---|
| `ok: true`, no reason | The node serves the merged `/sys` to selected containers |
| `ok: true`, reason `off: …` | The node serves none, because its profile declares no NIC slots or the gate is off |
| `ok: true`, reason `off: the node has no /sys/bus/pci/devices` (or `drivers`) | The node serves none, because its `/sys` has no PCI bus, as in some microVMs, so the `bus/pci` overlays would have no mount point |
| `ok: true`, reason `the node's kernel has no /sys/class/infiniband … (…)` | The named classes have no mount point of their own, so selected containers get them through the overlay of `/sys/class`. The parentheses say why the agent did not load the module: `loading RDMA modules is off`, or modprobe's error. The agent tries each module once per start |
| `ok: true`, reason `selected containers see simulated RDMA devices in place of the node's own …` | The node has RDMA devices with the same names as simulated ones, such as a cloud VM whose own NIC is `mlx5_0`. Selected containers see the simulated ones there, which is what they are selected for, and the node's own through their PCI functions. A Warning Event `SysOverlayRDMANameClash` names them when they change |
| `ok: false`, reason `no device link for …` | The named ports are listed as live but have no `device` link, each with why: its interface is not on the node yet, the interface with its name is not Mokka's, or the rendered tree lacks its NIC function. A Warning Event `SysOverlayPortUnlinked` names them, and the agent tries again at growing intervals; a port netdev re-creates is linked once its interface is back |
| `ok: false`, reason `incomplete: …` | The node serves the merged `/sys` without some entries, such as a lookup link it failed to write. A Warning Event `SysOverlayIncomplete` says which, and the agent tries again at growing intervals |
| `ok: false`, any other reason | The node cannot serve the merged `/sys`, for example because the kernel does not accept sysfs as an overlay lower layer or the simulated tree could not be copied, so selected containers get the node's own `/sys`. A Warning Event `SysOverlayUnavailable` on the agent's pod says why, and the agent tries again at growing intervals |

Limitations:

- A container gets the merged `/sys` only if the node serves it when the
  container is created. One created while the node's profile declares no NIC
  slots keeps the node's own `/sys` after the node gets NIC slots, until it
  restarts. The same holds the other way: a container whose pod the
  selectors no longer pick keeps the merged `/sys` until it restarts. An NFD
  worker selected this way labels the node from what it saw when it started,
  so restart it after changing the selectors either way; see
  [NIC nodes for the NVIDIA Network Operator](../guides/nfd.md#nic-nodes-for-the-nvidia-network-operator).
- A port created after a container started has no `device` link under
  `devices/virtual/net` in that container until the container restarts; its
  `class/net` link, into its NIC function, is there from the start.
  Re-creating a port has the same effect: the container keeps the old
  interface, without its `device` link.
  Every node agent restart or chart upgrade re-creates all the ports, so
  restart the selected node daemons afterwards. The plugin notices: it
  records each port's interface index on the containers it serves, and a
  Warning Event `SysOverlayStalePorts` on the node agent's pod names, as
  `namespace/pod/container`, those that need a restart. Find it with
  `kubectl get events -n <release namespace>`. `/readyz` stays as it is.
- A port that leaves the node's network namespace, as when a DRA driver moves
  it into a pod, loses its `devices/virtual/net` overlay in every container
  the plugin serves: the kernel drops that mount once a lookup finds the port
  gone. When the port is back, those containers see it without its `device`
  link until they restart, and `SysOverlayStalePorts` names them. Its
  `class/net` link, into its NIC function, stays.
- The node's own network links sit under the `class/net` overlay. Links the
  node creates after a container started show up in it, but a link the
  container looked up, that the node then deleted, reads `stale file handle`
  there, even once a link of the same name is created again, until the
  container restarts. This hits a node link that is deleted and re-created
  under the same name while a selected daemon runs, such as a CNI-managed or
  SR-IOV netdev. Simulated ports are not affected: their links come from
  Mokka's layer.
- A simulated port that is not on the node, because a DRA driver moved it
  into a pod or the node agent is down, is still listed in `class/net`, with
  its static files, while netlink doesn't have it.
- The host's lookup links and drivers sit under the `bus/pci/devices`,
  `bus/pci/drivers` and RDMA class overlays. A file that stays in place reads
  its live value, but an entry deleted and created again while the container
  runs, such as the `bus/pci/devices` link of an SR-IOV VF re-created through
  `sriov_numvfs`, or an RDMA device whose driver is reloaded, can read
  `stale file handle` or old content until the container restarts. The
  devices themselves, under the node's `devices` entries, are bound back and
  stay live. An entry the node adds after the container was created, and one
  named like a simulated root complex, stays behind the `devices` overlay.
- The node agent moves a simulated PCI domain the host also uses to a free
  one; see
  [PCI domains the host already uses](node-daemon.md#pci-domains-the-host-already-uses).
  Where it could not, `pci-domains` on `/readyz` reports it, and a simulated
  device at an address a host device also uses shows once in the merged view,
  with both sets of entries: the simulated file or link where both have one,
  such as its `driver` link and `config`, and the host's for the rest.
- The merged entries are read-only even where the container mounts `/sys`
  read-write, so writes under `devices`, `bus/pci/devices`,
  `bus/pci/drivers` and `class/net`, such as to `sriov_numvfs`,
  `power/control`, a driver's `bind` or `bonding_masters`, fail with `EROFS`.
  Keep daemons that write there unselected.
  The read-only options cover the binds themselves, not mounts the node has
  under the entries they bind, such as a `tmpfs`: those keep the node's own
  options, even where the container's `/sys` mount sets `recursiveReadOnly`.
- The RDMA device files are bound as a directory, so a file the agent makes
  later shows in a running container. The agent removes the directory when it
  stops and makes it again when it starts, so a container created before an
  agent restart sees an empty `/dev/infiniband` until it restarts. A pod that
  requests an RDMA device meanwhile gets no device files.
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

One pod label, or a match on `nri.hostSys.podSelectors`, selects a node daemon:

| Label | Effect |
|---|---|
| `nvml-mock.nvidia.com/host-sys: "true"`, or labels that match `nri.hostSys.podSelectors` | With a `hostPath` mount of the node's `/sys`, on a node whose profile declares NIC slots: receive the simulated PCI tree in that `/sys` and the simulated GPUs at `/proc/driver/nvidia`. See [Node daemons that read the node](#node-daemons-that-read-the-node) |

For a consumer that reads its own `/sys`, configure
[`nri.hostSys.pciDiscovery.podSelectors`](#pci-discovery) separately.

## Failing open

Every step degrades rather than blocks.

Before each adjustment, the plugin checks the node agent in its pod. It takes
the shared side of a staging lock, which the agent holds exclusively while it
stages or tears down the driver tree, and asks the agent's `/stagedz` endpoint
whether the tree is staged. `/stagedz` follows the agent's Stage wave only, so
a failed Apply, such as a failed write of the NFD feature file, does not close
it. In `cdi` mode, Stage also withdraws the plugin's CDI spec until Apply
republishes it, so a container created in between gets raw device nodes from
the new tree rather than a spec naming nodes a smaller profile removed.

A container created while the agent holds the lock waits for it, up to one
second and never past half of what is left of containerd's
`plugin_request_timeout`. When dranet moves a port into a pod, just as that
pod's containers are created, the agent holds the lock while it rewrites the
live-ports file, and without the wait that pod could be the one left
unmocked. A Stage wave, after a profile change, holds it longer: about a
quarter of a second for gb300 in Kind, and seconds on a node short of CPU.
containerd's NRI handles one request at a
time per node, so while a container waits, every other container created on
the node waits behind it. The wait also applies during the agent's first stage
and its teardown, where each such container waits the whole second. Containers
the plugin selects only for the host `/sys` view never wait. `/readyz` never
waits. While the agent is
restarting or not yet staged, or a wave outlasts the wait, the plugin leaves
the container unmodified, logs a warning naming its namespace, pod and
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
