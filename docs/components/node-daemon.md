# Node Daemon

The component that makes a node look like it has GPUs. One instance runs on
every targeted node as the DaemonSet's main container, and everything a
consumer later reads — driver files, device nodes, the PCI tree, CDI specs,
InfiniBand devices — was put there by this process.

It is a level-triggered reconciler, not a one-shot installer: it compiles a
desired state from the GPU profile and converges the node onto it, repeating
that whenever the profile changes.

!!! note "It still ships as `node-agent`"
    The container, its binary and the `nodeAgent` chart values block are all
    named `node-agent` for now, so that is what `kubectl` and `values.yaml`
    show. The rename to *daemon* is in progress.

For where it sits in the wider system, see the
[architecture overview](../architecture.md).

## Simulators

The daemon owns no simulation logic itself. Each surface is a **simulator**, and
the daemon's job is to run them in the right order and supervise the ones that
outlive a reconcile.

| Simulator | Stages                                                                                                                                                   |
|---|----------------------------------------------------------------------------------------------------------------------------------------------------------|
| `gpudriver` | Character devices, the mock NVML library, [`nvidia-smi`](#which-nvidia-smi-a-node-runs), procfs entries, the engine config, and a bind mount of the driver tree at `/run/nvidia/driver`, the path GPU Operator expects |
| `numa` | A [NUMA filesystem tree](#numa-simulation) for kubelet and topology reporters, plus kubelet configuration |
| `pcibus` | A fake `/sys/bus/pci/devices` tree, the `libmockfs.so` shim, and the NFD feature file that lets Node Feature Discovery label the node. With the `NodeNetworkSurfaces` [feature gate](../feature-gates.md) on, on a profile with NIC slots, every function carries `modalias`, `uevent` and its `driver` link (GPUs bind to `nvidia`), and the tree also holds each NIC function the NIC declaration resolves, with its IDs, class, NUMA node and driver. Each function sits below the root port and PCIe switch ports the declaration places it under, and a GPU that shares a NIC's switch sits below that switch too, so `lspci -t` and a consumer walking up from a NIC find the GPU it serves. The tree holds the NIC's Data Direct functions (`15b3:2100`) in the GPUs' domains, and each function that declares VPD gets a binary `vpd` file, readable only by root (mode 0600), whose `V3` keyword pairs a NIC with its Data Direct function. Only a profile that declares Data Direct functions, such as `gb300`, pairs a NIC with a GPU. On a profile whose NICs share no switch with a GPU and that declares no Data Direct functions, such as `vrnvl72`, locality is per NUMA node instead: a GPU's nearest NICs are all the NICs on its NUMA node, and none is paired with it. A NIC's `bus/pci/devices/<bdf>` link targets its function at `sys/devices/<root complex>/<ports>/<bdf>`. A GPU-only profile renders the same with the gate on or off |
| `cri` | Two CDI specs that containerd uses to inject mock GPUs into workload containers, a third that names the empty `none` device for containers that ask for no GPU, and the [container runtime setup](#container-runtime-setup) that registers the `nvidia` handler. While IMEX is staged, the GPU spec also mounts `nvidia-imex` and `nvidia-imex-ctl`, as the NVIDIA Container Toolkit does on a real GB200 or GB300 node, with `nvidia-imex.real` beside Mokka's `nvidia-imex` shim |
| `imex` | On every profile: a `/proc/devices` overlay and the capability file the DRA compute-domain plugin reads. On multi-node NVLink profiles also the IMEX `channel0` character device, plus `nvidia-imex` and `nvidia-imex-ctl` from a pinned archive: delivered by the chart's `imex.binaries.image`, or downloaded from NVIDIA into a node cache while the `IMEXDownload` [feature gate](../feature-gates.md) is on. A node without the archive stays ready and stages no IMEX, as a real node without the IMEX package |
| `nvlink` | The ComputeDomain topology document, which gives the node its NVLink fabric identity. Staged in the overlay for NRI-injected containers and beside the driver tree's `config.yaml`, where the mock library finds it in a process that mounts only the driver root, such as the DRA driver's kubelet plugin |
| `fabricmanager` | A stand-in for `nv-fabricmanager`, which on a real NVSwitch platform must register GPUs before they are usable                                           |
| `ib` | The RDMA device classes (`/sys/class/infiniband`, `infiniband_mad`, `infiniband_verbs`, `/dev/infiniband`), the IB shims and CLI tools, and the `mock-ib` daemon serving UMAD and verbs. On a node whose RDMA devices come from its NIC slots, the devices sit on their NICs' PCI functions; see [RDMA devices on their NICs](#rdma-devices-on-their-nics) |
| `kernellog` | Announces injected Xids on the node's kernel log, the way a driver's printk does                                                                         |
| `netdev` | On a profile with NIC slots, a [network interface per Ethernet port](#network-ports) in the node's network namespace, the live-ports file that lists them, and an `lldpd` that lists each scale-out port's [LLDP neighbor](#lldp-neighbors) |
| `nic-faults` | The [NIC faults](#nic-faults) that `nvml-mock-ctl nic` sets: a port's RDMA state, its interface's link and its tap, and port and interface counters, in the rendered tree and the merged `/sys`; it reports the missing character device faults `sys-overlay` can't apply |
| `sys-overlay` | Keeps a shared PCI tree for [PCI discovery](nri-plugin.md#pci-discovery). With NIC slots and the `NodeNetworkSurfaces` [feature gate](../feature-gates.md) enabled, `Apply` adds the network entries for [selected node daemons](nri-plugin.md#the-merged-sys) |
| `procfs-hook` | On profiles with NIC slots, with the `NodeNetworkSurfaces` [feature gate](../feature-gates.md) on: the [procfs hook](mokka-procfs-hook.md) binary the NRI plugin injects into [selected node daemons](nri-plugin.md#node-daemons-that-read-the-node), and copies of the node's own `/proc/driver` entries beside the simulated `nvidia/` |

### Which nvidia-smi a node runs

A real node's `nvidia-smi` comes with its driver, and a binary from another
branch misreads a driver's answers: NVML numbered some field values
differently, and from 615 it addresses 36 NVLinks per GPU where 580 addressed
18. The image therefore ships one `nvidia-smi` per driver branch, 580.65.06
and 615.71.09, and `gpudriver` stages one by the profile's
`system.driver_version` (or the chart's `driverVersion`):

- Within the driver's branch, the newest binary not newer than the driver, or
  the branch's oldest when every one is newer: a binary of another branch can
  address a different number of NVLinks.
- A driver with no binary of its own branch gets the newest of an older
  branch, never a newer one: NVML serves callers built for older drivers only.

Running `nvidia-smi` in the node daemon's pod runs that same staged copy.

| Profile driver | `nvidia-smi` |
|---|---|
| 615 and later | 615.71.09 |
| 580 to 614 | 580.65.06 |
| before 580 | 580.65.06, the oldest bundled |

One pairing is still off: a driver from 580.95 to 614 numbers the clock-event
counter fields the newer way, which the 580.65.06 binary cannot read, so it
shows them as `N/A`. No shipped profile uses such a driver.

Both binaries come from NVIDIA's CUDA repositories, pinned in
`deployments/nvml-mock/Dockerfile`: 580 from the Ubuntu 22.04 repository's
`nvidia-utils-580`, and 615 from the Debian 12 repository's
`nvidia-driver-cuda`, checked against a pinned checksum per architecture.
`make nvidia-smi-smoke` runs each of them against the mock NVML without a
cluster.

### Network ports

On a node whose profile declares NIC slots, `netdev` turns each Ethernet port
in the node's resolved NIC state into a real network interface, so `ip link`
and netlink consumers find it with its declared name and MAC. Each port is a
tap in the node's network namespace, with the alias
`nvml-mock: simulated Ethernet port` and operstate `up`, whose file descriptor
the daemon holds where the switch would be. A tap rather than a veth, because
dranet's default filter drops every veth, to hide pods' interfaces; it keeps
taps, which netlink reports as type `tuntap` and `ip -d link` as
`tun type tap`. `netdev` never touches a link without the alias: a real link
with a port's name stays as it is, and that port is reported as not created.
A veth with the alias, left by a daemon from before taps, is replaced.

The ports live as long as the daemon's process. A crash, a `SIGKILL` or an
uninstall leaves no links on the node, because the kernel deletes a tap when
the daemon's descriptor closes, and the daemon creates the ports again
when it starts, with new interface indexes. A port a [NIC fault](#nic-faults)
holds down is created down, so its link never shows up across a restart or an
upgrade; the others come up. A port that something else deletes
comes back at once, and one that couldn't be created is tried again every 30
seconds. A port moved into a pod's network namespace, as dranet does, stays
there and is not created again; one that comes back is down, as the kernel
leaves a moved link, until something sets it up. A daemon restart, such as an
upgrade, a crash or a rollout restart, takes a moved port out of its pod for
good: the tap goes with the old daemon's descriptor, and the new daemon
creates the port again in the node's namespace. So does deleting the pod's
namespace, as the kernel deletes the tap with it
([#1167](https://github.com/NVIDIA/k8s-test-infra/issues/1167) tracks restart
behavior). Two daemons on a node would replace each other's ports, so the chart refuses a rollout with `maxSurge` on a profile
with NIC slots while the feature gate is on.

`netdev` lists the ports in the node's network namespace in `network/ports`
under the daemon's host path, `/var/lib/nvml-mock`, one line per port:

```text
# ifname mac function switch switch-port
enp3s0f0np0 02:6e:1f:3a:9c:10 0000:03:00.0 leaf-plane0 swp1
enP22p1s0f0np0 02:4d:88:05:b2:7e 0016:01:00.0 - -
```

`function` is the PCI address of the NIC function the port is on, and `switch`
and `switch-port` the switch port it is cabled to, `-` for none. Until a
generated fabric cables the node, a stand-in gives each port of a NIC that
serves GPUs a leaf per plane, the same on every node: `leaf-plane<K>` for the
port's physical port `pK`, at switch port `swp<n>`, where `n` is its slot's
place among the node's NIC slots. Front-end NICs, which serve no GPU, get no
switch. The file never lists a port whose interface doesn't exist; Go readers
use `internal/liveports`, whose package documentation says how to read it.
When a port moves into a pod or comes back, `netdev` rewrites the file and
`sys-overlay` links the ports it now lists, without a reconcile. A reconcile
would restage the whole tree under the staging lock, and the NRI plugin
leaves the containers it decides on meanwhile unmodified, such as those of
the pod that claimed the port.

The daemon makes the taps through the host's `/dev/net/tun`; on a node
without it, every port is reported as not created. A port that can't be
created never fails the daemon: the `netdev` component of
`/readyz` turns `ok: false` and names it, and a `NetworkPortNotCreated`
Warning Event on the daemon's pod says why. While the file can't be written,
no port is deleted and the file stays as it was, and the component says so
too. The
`NodeNetworkSurfaces` [feature gate](../feature-gates.md) turns all of it off.

### LLDP neighbors

Each port with a switch, a scale-out port, hears that switch over LLDP, as a
cabled port would: the daemon writes the switch's frames to the port's tap
every 30 seconds and when the port comes up in the node's namespace, and a shutdown frame when it stops cleanly, so listeners drop
the neighbor at once. A frame names the switch as system name and the switch
port as port ID and description, with the system description
`Mokka stand-in switch`. A port moved into a pod keeps hearing its switch,
from the next frame after the pod sets it up. The daemon reads and drops what
the port transmits, such as the node's `lldpd` frames.
Front-end ports get no frames.

On a node with a scale-out port, `netdev` also runs one `lldpd` in the node's
network namespace, limited to the scale-out ports, so a node daemon can ask it
which switch each port is on:

```shell
lldpcli -u /run/nvml-mock/lldpd/lldpd.socket show neighbors
```

The socket lives in a directory of Mokka's own, so it never meets a node's own
`lldpd` at `/run/lldpd.socket`; a node that runs its own keeps it, and that one
hears the stand-in switches too. Keep `configure system interface description`
off in a node's own `lldpd`: it rewrites the alias `netdev` recognises its
ports by, and `netdev` then takes them for foreign links and reports them as
not created. The chart mounts the host's
`/run/nvml-mock/lldpd` into the daemon at the same path. The socket and its
lock file belong to root, with mode 0660 and the group
`nodeAgent.lldp.socketGroup` (root by default), so a
non-root reader adds that group to its `supplementalGroups`. While `lldpd`
starts, the directory is root-only, so `lldpcli` from another user fails
until `lldpd` is up. Anyone who can use
the socket can also reconfigure this `lldpd`. When the scale-out ports in the
node's network namespace change, as when a DRA driver moves one into a pod and
back, `netdev` sets the running `lldpd`'s interface pattern to the new list
(`configure system interface pattern`), so the ports that stay keep their
neighbors throughout. `lldpd` stops with the daemon,
and `netdev` starts it again when it exits, when it leaves three reads of
its neighbors in a row unanswered, or when it refuses a new pattern.

The daemon's image ships `lldpd` 1.0.18, built from Debian trixie's source
package without SNMP or XML. Its `lldpcli` protocol is part of Mokka's
contract: a reader needs an `lldpcli` that speaks 1.0.18's. `lldpcli` 1.0.18
against an `lldpd` 1.0.23 prints an empty neighbor list and exits 0, and
against 1.0.16, Debian bookworm's, it fails to decode. Ubuntu 24.04 ships
1.0.18; use the daemon's own, `/usr/sbin/lldpcli` in its image, when in doubt.

The `lldp` component of `/readyz` is `ok` once `lldpd` lists a neighbor from
its switch on every scale-out port in the node's network namespace, and on
nodes without one, such as the default `gb300`, whose only Ethernet ports are
front-end ones; a port that couldn't be created is the `netdev` component's to
report. Until then it says what is missing: `lldpd` not running, or the ports
without a neighbor. It never fails the probe, and a degradation that lasts a
minute is recorded as an `LLDPNeighborsMissing` Warning Event on the daemon's
pod, with `LLDPNeighborsReady` on recovery.

## The reconcile lifecycle

The state source builds the desired state from the profile; it never reads the
node. Enrichers then add facts read from this node, and each simulator
implements its staging, publication, and daemon interfaces.

| Interface | Implemented by | Purpose |
|---|---|---|
| `Enricher` | the PCI domain enricher, first; then the NUMA topology enricher, registered only with NUMA simulation enabled | `Enrich` reads the node and never changes it. It writes the state fields it owns; the PCI domain enricher also rewrites every address and name derived from one, so it runs before anything reads them |
| `StagePreparer` | `numa` | `PrepareStage` restores a changed host setup before any simulator stages files, under the staging lock |
| `Simulator` | all simulators | `Stage` writes artifacts that are not yet externally visible. Idempotent, re-runs on every state change |
| `StageFinalizer` | `sys-overlay` | `FinishStage` prepares the PCI view after all simulators stage successfully, before the agent unlocks the tree for NRI |
| `Applier` | `numa`, `gpudriver`, `pcibus`, `cri`, `sys-overlay` | `Apply` publishes artifacts that something *outside* the node acts on — containerd, NFD, the GPU Operator validator |
| `Daemon` | `fabricmanager`, `ib`, `kernellog`, `netdev`, `procfs-hook` | `Run` supervises a long-lived process; `Reload` delivers later state to it without a restart |

Each state update runs through enrichment, host preparation, and three waves:

```mermaid
flowchart LR
    source[Source builds desired state] --> valid{{Build succeeded?}}
    valid -->|no| invalid[Report source error<br/>keep the last valid state]
    valid -->|yes| enrich[Enrich<br/>in order, once per state]
    enrich --> enriched{{All enriched?}}
    enriched -->|no| retry[Keep the last enriched state<br/>retry with backoff]
    enriched -->|yes| prepare[PrepareStage<br/>in order, under the staging lock]
    prepare --> prepared{{Prepared?}}
    prepared -->|no| fail
    prepared -->|yes| stage[Stage<br/>all simulators, in parallel]
    stage --> barrier{{All staged?}}
    barrier -->|no| fail[Report failing simulators<br/>no daemon starts, no Apply]
    barrier -->|yes| finish[FinishStage<br/>then release staging lock]
    finish --> daemons[Supervise<br/>start once, or Reload]
    daemons --> apply[Apply<br/>appliers, in parallel]
```

Enrichers run in a fixed order on a copy of the source's state, so a later
enricher can use an earlier one's result. They run once for each new state; a
requeue restages the enriched state without reading the node again. If an
enricher fails, the agent drops the new state, like a source error: the node
keeps the last fully enriched state, and the agent retries the enrichment with
a delay that starts at 5 seconds and doubles up to 5 minutes. Before the first
success, nothing is staged. Simulators share enriched fields, so none of them
ever sees a state with some of those fields missing.

### PCI domains the host already uses

A profile declares the PCI addresses of the hardware it was captured from, and
most hosts use domain `0000` too. In a merged `/sys`, a simulated function could
hide a host function at the same address. Even distinct functions could
appear under the same PCIe root. The PCI domain enricher runs before the
simulators and moves each declared domain the host uses to a free one when
either of these conditions holds.

- NRI is enabled, `nri.hostSys.pciDiscovery.podSelectors` is nonempty and the
  node has PCI topology. This applies even before a pod matches. NVML and
  sysfs must agree on addresses across the entire node.
- The profile declares NIC slots and the
  `NodeNetworkSurfaces` [feature gate](../feature-gates.md) is on.

Bus, device and function numbers stay. The free domain is the lowest
four-hex-digit domain that neither the host nor the profile uses and that
keeps every interface name derived from an address within 15 characters, so
on `gb300`, on Docker Desktop and most hosts, `0000` renders as `0001`. The
domains the profile uses include the engine config's, such as NVLink switch
addresses.

The enricher rewrites the whole state, so every surface shows the same
addresses: the PCI tree, mock NVML's PCI info and PCIe topology, the root
complexes DRA reads as `pcieRoot`, and the NIC interface names derived from an
address (`enp3s0f0np0` becomes `enP1p3s0f0np0`). The node agent's own
container reads the rewritten profile too, so `nvidia-smi` and `nvml-mock-ctl`
run there show the moved addresses. A GPU without a declared `board_id`
reports the board ID mock NVML derives from its address, so a moved GPU's
board ID moves with it. GPU-only nodes keep their declared addresses by
default. When discovery is enabled, use the addresses reported by NVML on each node
instead of hard-coding the profile's PCI domain.

`pcibus` records the moves in `/var/lib/nvml-mock/pci-domains.yaml`, with the
declared domains they were chosen for, and a restarted agent keeps them while
the host still avoids the domain it moved to; one that can't read the host's
`/sys` keeps them all and moves nothing else. A node whose profile declares
another set of domains ignores the record and chooses as a fresh node on that
host would, so the choice depends on the host and the profile only. A record
that can't be read is ignored with a warning.
A running agent never renumbers its node, not even when it rejects a new NIC
declaration. When a new state shows that the host now uses a domain the node
renders, it keeps it and reports the clash. A profile that declares no root
complex hangs its devices off `pci0000:00`, and that root moves with them; it
then counts as a declared root complex on NUMA node 0, so its functions show
that node's `local_cpulist` where a flat tree shows none. No shipped profile
with NIC slots is flat. The
agent reports what it did under the `pci-domains` component of `/readyz`,
which is `off` with the reason on a node the move doesn't apply to, and never
fails the probe. It also records Events on its pod once per change:

| Event | Type | When |
|---|---|---|
| `PCIDomainRemapped` | Normal | A declared domain renders as another |
| `PCIDomainClash` | Warning | The node renders a domain the host uses: no free domain fits, the host took it while the node ran, or the host's `/sys` can't be read. The component is degraded. A clash about the same domain is not reported again when only the host's function count changes |
| `HostNICVisible` | Warning | A host Mellanox NIC sits in a declared domain, so a consumer of a merged `/sys` sees it beside the simulated NICs. After the move it sits in a domain apart from them and pairs with none, so the component stays OK and notes it with its address |

With NUMA simulation enabled, the NUMA topology enricher reads the node's real
CPUs and RAM and resolves one layout in `State.NodeShape.NUMA`. The NUMA
simulator renders it, and `pcibus` and `gpudriver` publish each GPU's local CPUs
from the same zones, so kubelet, the driver files, and NVML agree.

The shared layout contains the zones' CPU IDs and memory capacities, plus a
sorted list of active GPU PCI addresses and their NUMA nodes. GPU locality comes
from the same reconciled PCI roots that the PCI simulator renders. Inactive
devices and NVSwitches do not enter the GPU list; unknown locality stays unknown.

If that layout or its kubelet policies change, `numa.PrepareStage` validates the
new kubelet configuration and restores the original node setup before any
simulator stages the replacement. This can interrupt existing workloads. The
usual Stage and Apply waves then install the new layout. An unchanged layout
keeps its mounts and allocations. A failed restore blocks staging and schedules
a retry; recovery files remain available. Enrichment itself never changes the
host.

The split between `Stage` and `Apply` is the important part. Staging is private:
files exist but nothing outside the node is looking at them yet. Publishing is
what makes them real to containerd, NFD and the operator. Separating the two
means a node is never half-visible — either every surface staged and then all of
them publish, or nothing publishes at all.

The two waves handle failure differently, on purpose:

- **Stage collects every error.** A single reconcile reports all the simulators
  that failed, not just the first, so one pass tells you everything that is
  wrong.
- **Apply fails fast.** Appliers depend on each other — the CDI spec references
  character devices `gpudriver` must have staged — so continuing past the first
  failure would publish something incoherent.

**Daemons start exactly once**, on the first successful barrier. A daemon owns a
socket or a port, so a second instance would contend for it rather than converge
with it. Later state reaches a running daemon through `Reload`, which is why a
profile edit does not need a pod restart.

## NUMA simulation

The optional NUMA simulator exposes the GPU profile's zones to kubelet and
NodeResourceTopology (NRT) reporters. It uses the same resolved layout as PCI
and NVML, so consumers agree on resource placement.

Enabling NUMA simulation configures kubelet for NUMA-aware admission and the
selected CPU and memory allocation policies. NRI maps simulated memory
bindings onto the real node. This tests allocation decisions, not physical
memory locality.

The [kubelet helper](mokka-kubelet-helper.md) lets kubelet start after a node
reboot, before the DaemonSet reapplies simulation.

For configuration, requirements, restart behavior, and removal, see
[NUMA filesystem simulation](../helm-chart.md#numa-filesystem-simulation).

### RDMA devices on their NICs

On a node whose profile declares NIC slots, with the `NodeNetworkSurfaces`
[feature gate](../feature-gates.md) on, the node's RDMA devices come from the
NIC declaration instead of the profile's `infiniband` block. The RDMA source
enricher decides this for each state, and every simulator reads the result. A
node keeps its NIC slots as its source when it rejects a new declaration, as
it keeps the last one it rendered. Every other node, including any node with
the gate off, renders the `infiniband` block under `/var/lib/nvml-mock/ib` as
before.

On the NIC slots, `pcibus` renders each RDMA device, its ports and its network
interfaces below the NIC's PCI function in `/var/lib/nvml-mock/sys`, the tree
that also holds the GPUs, so a consumer walking from a device finds its NIC
and the GPUs near it, as the `pcibus` row of [Simulators](#simulators) describes. A port's `device` link targets the function at
`bus/pci/devices/<bdf>`, and the interface names are the ones the declaration
resolves. Each RDMA device also gets its verbs device, `uverbsN` in
`infiniband_verbs/` on the same function, and `sys/class/infiniband` and
`sys/class/infiniband_verbs` hold links to them, as the kernel lays them out.
`ib` renders the other device classes beside them, the `infiniband_mad` class and
the `umad` and `issm` files only where `software.rdma.umad` loads `ib_umad`,
with `umadMode`, and the device files in `/var/lib/nvml-mock/dev/infiniband`
(see [RDMA device files](#rdma-device-files)), starts `mock-ib` on these devices and gives each InfiniBand port its LID and the subnet manager's
before the daemon starts or restarts. Each RDMA device's `node_desc` is `<node> <device>`, as `rdma-ndd` sets it,
where `ib_umad` loads, and empty where it doesn't, as the captures show. If
`pcibus` can't place a device, `ib` leaves it out too and says so under the
`ib` component of `/readyz`, which stays ready. The NRI plugin points a container's
`MOCK_IB_ROOT` at the overlay mount on such a node. The legacy root,
`/var/lib/nvml-mock/ib`, keeps only links into the overlay root, so tools that
read it, like those in the agent's own container, see the same devices. A
container keeps the `MOCK_IB_ROOT` it started with: one started while the node
was on its NIC slots finds no RDMA devices once the profile drops them, until
it restarts, since the overlay root then holds no RDMA classes, as on a node
that never had slots.

### NIC faults

`nvml-mock-ctl nic` writes the node's NIC faults to
`/var/lib/nvml-mock/state/nic-faults.yaml` (see
[the command reference](../nvml-mock-ctl.md#nic-faults)). The `nic-faults`
simulator reads the document twice a second and shows each fault where the
kernel would:

| Fault | What changes |
|---|---|
| Port down | The RDMA port's `state` (`1: DOWN`) and `phys_state` (`3: Disabled`); its interface's `operstate` (`down`), `carrier` (`0`) and `carrier_changes` (one more); an Ethernet port's tap goes down, so `ip link` and netlink consumers see the link go |
| Interface down | The interface's `operstate`, `carrier` and `carrier_changes`, and its tap. On an Ethernet (RoCE) port the RDMA port's `state` and `phys_state` go down too, as mlx5 shows them while the interface is down; an InfiniBand port stays as it is while its IPoIB interface is down |
| Counter | One counter of a port, in its `counters/` or `hw_counters/` folder, or of an interface: `carrier_changes` or one in `statistics/` |
| Missing character devices | The device's `umadN`, `issmN` and `uverbsN` entries leave the merged `/sys/class/infiniband_mad` and `infiniband_verbs`; the rendered tree keeps them |

The simulator owns these files: every port and interface no fault holds shows
the value the renderer seeded, so clearing a fault restores it. It writes the
rendered tree and the copy the [merged `/sys`](nri-plugin.md#the-merged-sys)
serves, in place, so a node daemon already running sees the change within a
second. A port the subnet manager or a driver would bring back is not
simulated: a faulted port stays down until the fault clears.

A counter fault records the counter's value, its rate and the time it was
set, so the simulator computes the count from the clock: it rewrites growing
counters every half second, and an agent restart neither restarts the count
nor jumps it back. A counter goes back to its seeded value, 0, only when its
fault is removed, as on a driver reload; the simulator records the counters
it holds in `/var/lib/nvml-mock/state/nic-counters-held.json`, so a fault
removed while the agent was down still resets its counter. While a counter
fault holds an interface's `carrier_changes`, a link change adds nothing, so
the count never goes down. The folder a counter's file is in comes from the
renderer's own counter lists, and so does its maximum: a port counter the
kernel reads at a fixed width (`link_downed` 8 bits, `symbol_error` 16) stops
there, as the hardware's does.

A missing character device fault changes no file. `sys-overlay`, which keeps
the merged `/sys` layer, follows the same fault document: in each RDMA class
the node's kernel lacks, it leaves the device's entries out of the layer, also
when the tree is rendered again, and builds each one aside and moves it back
in, whole, once the fault clears. The NRI plugin binds those classes from the
layer, so the change shows in running containers, by name as well. A class
the kernel has is overlaid with the node's own entries, where a removed entry
would stay readable, so the entries stay there and `nic-faults` reports the
fault as not applied.

The document lives in the agent's state folder, and the files are run-time
values, so a fault holds across an agent restart and an upgrade; GPU
overrides don't. `netdev` reads the faults whenever it creates a tap and
creates a faulted Ethernet port's tap down, so netlink consumers see no up
event for it. Until it has read a fault document, for example when the one on
the node can't be parsed at start, it creates every tap up; after that, a bad
edit keeps the faults last read. The document is versioned, and each kind of fault a release adds raises
the version: version 1 holds port and interface faults, version 2 adds
counter faults, version 3 missing character devices, and `nvml-mock-ctl` writes the lowest version that holds the
faults in force. An agent that finds a version newer than it reads keeps the
faults it last read and says why under the `nic-faults`
component of `/readyz`, as it does for a fault naming a port or interface the
node doesn't have, a tap it couldn't set, or a fault on a node that shows no
network surfaces. None of these fails the probe.

#### Install-owned state

A fault outlives the agent but not the install. The agent can't tell an
uninstall from a restart, since both reach it as `SIGTERM`, so it records
which install the node's state belongs to: at start it reads its own pod and
keeps the UID of the pod's controller, the chart's DaemonSet, in
`/var/lib/nvml-mock/state/install-id`. A restart, an upgrade and a rollback
keep that UID; an uninstall ends it. An agent of another install removes the
install-owned state before it renders anything, so a reinstall starts with
healthy NICs:

| File in `/var/lib/nvml-mock/state` | Why it goes |
|---|---|
| `nic-faults.yaml` | The NIC faults in force |
| `nicsysfs-kept.json` | The run-time values the renderer gives back, such as a faulted port's `state`; left alone, a port would come back down with no fault to clear |

The list lives in one place, `install.Owned` in the agent; new run-time state
that outlives the agent joins it. Boot values, such as
`nicsysfs-seeds.json`, stay. State without a marker, from an agent before
install IDs, is kept and claimed, so upgrading to this agent keeps a fault.
Reading the pod needs `get pods` in the release namespace, which the chart's
Role grants. Without it, or without a reachable API, the agent logs why,
starts at once, or after 15 seconds of an unreachable API, and keeps the
state. Re-creating the DaemonSet by hand counts as a new install.
The new agent writes the marker before it removes the files, and an agent
writes kept run-time values only while the marker names its own install, so
an old pod still stopping after `helm uninstall` can't bring them back under
an install that started at once; it logs that it skipped them.

Not covered: the mock verbs server still reports every port active, so
libibverbs consumers such as `ibv_devinfo` don't see a port fault, and a tap
moved into a pod, as dranet moves one, is left to its owner. During a
restart every Ethernet port is gone for a moment, faulted or not
([#1167](https://github.com/NVIDIA/k8s-test-infra/issues/1167)).

### RDMA device files

On the NIC slots, `ib` makes each RDMA device's files in
`/var/lib/nvml-mock/dev/infiniband` as real character devices: `uverbsN` per
device, `umadN` per port and `issmN` per InfiniBand port without planes
where `ib_umad` loads, and `rdma_cm`. A port's `issmN` takes its `umadN`'s N,
as in the kernel. A port with planes has none: its planes hold the
subnet-management interface, as the GB300 InfiniBand capture shows (assumed
for later NICs until captured). A DRA driver such as dranet, served the merged `/sys`,
finds them through `/sys/class/infiniband_verbs` and `infiniband_mad` and
hands a pod that requests the device their numbers (see
[the NRI plugin](nri-plugin.md#rdma-device-files)).

The kernel numbers these files on major 231 (`uverbsN` 231:192+N, `umadN`
231:N, `issmN` 231:64+N) and `rdma_cm` on the misc major 10. A node with its
own RDMA device, such as a cloud VM's Mellanox VF, uses those numbers, so a
simulated file with one of them would open the node's device. Mokka's files
take major 120 instead, the first of the range Linux reserves for local and
experimental use, which no in-tree driver registers and the kernel never
hands out dynamically, with the kernel's minors (`uverbsN` 120:192+N,
`umadN` 120:N, `issmN` 120:64+N) and `rdma_cm` at 120:128. The `dev` file of
each `uverbsN`, `umadN` and `issmN` class entry names the same number, which
libibverbs checks the file against. Opening one fails with `ENXIO`, as no
driver owns the number.

| Node | Device files |
|---|---|
| Its kernel lists a character driver on major 120 in `/proc/devices` | None; the `ib` component of `/readyz` says why, without failing it |
| The agent cannot make them (no `CAP_MKNOD`) | Those it could not make are left out, and `/readyz` says which |
| Otherwise | All of them, `uverbsN` and `rdma_cm` with mode 0666, `umadN` and `issmN` with `umadMode` |

Where a privileged container would get one of the node's own files under a
name the simulation lacks, the NRI plugin asks the agent for a placeholder of
that name (see [the NRI plugin](nri-plugin.md#rdma-device-files)). The agent
serves those requests on `127.0.0.1:9094` (`--rdma-placeholders-addr`), from
the pod's loopback only, and makes each placeholder in the same directory on
120:129 with mode 0600: a number no simulated file uses, which opens no device.
It keeps them on every render and makes none where it stages no device files.

The files live as long as the rest of the class tree: the agent removes them
when it stops, when the node stops simulating RDMA devices, or with the
NodeNetworkSurfaces gate off, and makes them again when it starts. An agent
killed without stopping leaves them until it starts again; they open no
device. The node's own `/dev` is never touched.

Values that software writes at runtime, such as a LID, a GID, a counter, a
port's `state` and `phys_state`, or an interface's `operstate` and `carrier`,
survive a re-render and an agent restart. The renderer records the values it
seeded in `/var/lib/nvml-mock/state/nicsysfs-seeds.json` and keeps any file
whose value differs from its seed while the device or interface keeps its
identity, and a port's values while that port keeps its own. When the agent stops, or a
render removes the device or interface, it saves those values to
`/var/lib/nvml-mock/state/nicsysfs-kept.json`, and the next render that places
it gives them back. Writers change a file in place, with one write that never leaves it
empty, so a reader never sees it missing. Port states, links, counters and
interface statistics are 32-byte files, the value and its newline padded with
spaces, so each change is one write of the same size and a reader never sees
part of two values; readers that parse the value, such as rdma-core,
node_exporter and NVSentinel, trim the padding. An entry that moves to another PCI
function starts again from its boot values, as a device the kernel
re-enumerates does. A port that kept its LID keeps it, and the sweep gives the
other ports LIDs no port holds. Both files stay in `/var/lib/nvml-mock/state`
when the node leaves its NIC slots or the gate turns off, so the values come
back when it returns to them; a new install drops the kept values (see
[install-owned state](#install-owned-state)).

With the InfiniBand mock tier off (`infiniband.mockTier: off`), the node shows
no RDMA devices from its NIC slots, as it shows none from the `infiniband`
block. Its NIC functions and Ethernet netdevs still render; the IPoIB
netdevs, which the InfiniBand driver makes, go with the RDMA devices. Their
runtime values stay saved, after a crash too, so they come back when the tier
is on again.

The agent reports the source under the `rdma-source` component of `/readyz`,
`nic-slots` or `legacy`, with the gate on or off, and it never fails the probe.
It also logs the source and records a Normal Event, `RDMASourceSelected`, on
its pod when the source or its reason changes, the first time included. On the
NIC slots, the Event says when the profile's `infiniband` block is ignored, and
on a node that shows no RDMA devices it says why. A node is on its NIC slots
exactly when it shows its network surfaces: the gate is on and the profile
declares NIC slots, or the agent kept the NICs last resolved. A declaration the
agent rejects, with nothing kept, leaves the node on its NIC slots with no
NICs, and the `nics` component says why. The agent records the source for the
NRI plugin in `/var/lib/nvml-mock/rdma-source`, which its teardown removes; a
node on the legacy path has none, since a missing one reads as `legacy`.

`nvidia-smi topo -m` lists each RDMA device as a NIC once its `device` link
resolves, and mock NVML answers each GPU-NIC and NIC-NIC cell from where the
two PCI functions sit in the tree `nvidia-smi` reads: `SYS` across NUMA nodes,
`NODE` between root complexes of one NUMA node, `PHB` between root ports of one
root complex, `PIX` behind one bridge or PCIe switch, such as the two functions
of a dual-port NIC, and `PXB` behind more. A cell between two GPUs comes from
the profile: `NV#` where NVLink joins them, otherwise the level
`nvmlDeviceGetTopologyCommonAncestor` reports for the pair. On `gb300` and
`vrnvl72` the matrix and NIC legend match the captured trays', except the CPU
Affinity column, which lists the node's own CPUs, and GPU NUMA ID. That column
is a known gap, tracked under
[#1186](https://github.com/NVIDIA/k8s-test-infra/issues/1186): the trays'
driver answers `nvmlDeviceGetNumaNodeId` with `NOT_SUPPORTED`, so they print
`N/A`, while mock NVML answers the GPU's NUMA node.

## Health

Both probes are served on port 9091 and answer different questions:

| Probe | Passes when | Reports |
|---|---|---|
| `/healthz` | the last `Stage` wave completed without error | the simulators that failed. Recovers on the next successful staging |
| `/readyz` | every simulator reports itself ready | which simulator is not serving. Fail-open surfaces report under their own component without failing the probe, since the node still serves its GPUs: `nics` says why the profile's NIC declaration was ignored, if it was, `pcibus` why the NIC functions don't render beside the GPUs, if they don't, `ib` which RDMA devices it leaves out because `pcibus` couldn't place them, `rdma-source` where the RDMA devices come from, `pci-domains` what the node did about declared PCI domains the host uses, `pci-discovery` whether the shared PCI tree is ready for selected containers, `procfs-hook` whether selected node daemons get `/proc/driver`, `sys-overlay` whether they get the merged `/sys`, and `nic-faults` which [NIC faults](#nic-faults) it couldn't apply. Each sets a component on the agent's `health.Board`, as does `netdev`: `ok: true` while the surface is whole, `ok: false` with a reason while it is degraded, and `ok: true` with a reason starting `off:` on a node without it, such as `off: the profile declares no NIC slots` |

Neither consults the state source. Liveness reflects what staging did, not
whether new state can be fetched — so an unreachable source leaves the node
serving what it already staged instead of triggering a fleet-wide restart.

## Where the desired state comes from

A **state source** feeds the daemon. Today one implementation ships: a file
source that watches the profile and the topology document, emitting an update
whenever either changes.

It watches the containing *directories* rather than the files, through
filesystem events. A ConfigMap update and an editor's save both replace the
file's inode — the kubelet by renaming the atomic `..data` symlink — so a watch
on the file itself would hold the one just replaced. A path reached through a
symlink is watched at both ends, so an edit behind `/etc/mokka/config.yaml`
arrives too.

`--resync-interval` re-reads both documents regardless of events, covering a
node whose kernel reports none: a profile on NFS, or a host at its inotify
watch limit.

A control-plane source is stubbed for [MEP-0001](../../enhancements/meps/0001-mokka-control-plane/README.md),
which would let a cluster-wide component drive node state instead of a
ConfigMap. It is not implemented; the file source is the only path in use.

## Container runtime setup

The `cri` simulator also prepares the node's container runtime for those specs,
as [MEP-0006](https://github.com/NVIDIA/k8s-test-infra/tree/main/enhancements/meps/0006-automatic-cdi-setup)
describes. It is on by default (`nodeAgent.containerRuntime.enabled`), and
containerd is the only runtime it sets up so far.

The simulator installs the NVIDIA Container Toolkit release that ships in the
image. That release's own `nvidia-ctk` then registers the toolkit's runtime with
containerd as the `nvidia` handler, in CDI mode, and makes it the default
handler:

```text
nvidia-ctk runtime configure --runtime=containerd --config-source=file \
  --config=/etc/containerd/config.toml \
  --drop-in-config=/etc/containerd/conf.d/50-mokka.toml \
  --nvidia-runtime-name=nvidia \
  --nvidia-runtime-path=/usr/bin/nvidia-container-runtime \
  --nvidia-set-as-default \
  --cdi.enabled
```

With the [NRI plugin](nri-plugin.md) on, its default, the simulator then turns
NRI on in the same file, at the plugin's socket (`nri.socketPath`): containerd
1.7 ships with NRI off, and `nvidia-ctk` has no setting for it. containerd
before 2.1 takes a plugin's whole table from an imported file, so while the
file is in place NRI's other settings are containerd's defaults.

| Path on the node | Content |
|---|---|
| `/usr/local/nvml-mock/toolkit/` | `nvidia-container-runtime`, `nvidia-ctk` and `nvidia-cdi-hook` from the toolkit release in the image, and the runtime's `config.toml` |
| `/usr/bin/nvidia-container-runtime`, `nvidia-ctk`, `nvidia-cdi-hook` | links into the toolkit directory, where a package install puts the binaries |
| `/etc/nvidia-container-runtime/config.toml` | a link to the runtime's configuration: CDI mode, default kind `nvidia.com/gpu` |
| `/etc/containerd/conf.d/50-mokka.toml` | Mokka's config file, which `nvidia-ctk` writes: the `nvidia` handler as the default, and `enable_cdi = true`. With the NRI plugin on, NRI's table follows |
| `imports` in `/etc/containerd/config.toml` | the `conf.d/*.toml` glob, which `nvidia-ctk` adds when no entry covers it. `nvidia-ctk` rewrites the file on every run, so comments in it are lost |

containerd's config dir, where Mokka's config file goes, is
`nodeAgent.containerRuntime.containerd.configDir`, `/etc/containerd/conf.d`
unless set.

Every container on the node then runs under the NVIDIA runtime. A container
whose `NVIDIA_VISIBLE_DEVICES` names GPUs, as the device plugin sets it, gets
the mock driver for those GPUs. One without the variable, or with `void`, runs
as it would under `runc`. One with `none` gets no mock driver either, only the
empty variable `NVCT_EMPTY_DEVICE` from the `none` device. Pods that name
`runtimeClassName: nvidia`, as the GPU Operator's own pods do, get the same
handler. The revert removes the default with Mokka's config file, so the node
goes back to its own default handler.

The toolkit's classic setup and the EKS accelerated AMI configure a node the
same way. The GPU Operator with CDI on keeps `runc` as the default instead and
serves workloads through containerd's own CDI support, which works on a Mokka
node too.

**When containerd restarts.** Apply restarts containerd through the host's
systemd when Mokka's config file changed, and once when a node pod starts. For
this the node pod runs in the host's PID namespace, because systemctl refuses
to talk to a systemd it cannot see. If containerd does not come back, the node
pod is not ready and its log has the error; `journalctl -u containerd` on the
node says why. No new container starts on that node until containerd runs
again: remove Mokka's config file by hand, as below, to bring it back without
the handler. With `restartMode: none` the file is written, the node pod stays
ready, and its log says a restart is pending; the pod then keeps its own PID
namespace.

**Nodes it leaves alone.** A node with no `containerd` on the host's `PATH`
runs another runtime, such as CRI-O, or the containerd that k3s and rke2 embed:
the simulator installs nothing and logs a warning. A toolkit file at one of the
package paths that the simulator did not link means another installer prepared
the node: it installs nothing and leaves containerd alone. In both cases the
node pod stays ready, and its log says why.

**When the node pod stops.** Revoke deletes Mokka's config file and queues a
containerd restart, which systemd finishes after the pod is gone.
`helm uninstall` thus leaves no Mokka handler in containerd, and a rollout
restarts containerd twice on each node: once as the old pod stops, once as the
new one sets up. The chart refuses a rollout with `maxSurge` while the setup is
on, because the old pod's revert would remove the new pod's setup. The binaries
stay, because containers created through the handler call the runtime for
`exec`, `kill` and `delete`.

**GPU Operator.** Install it with `toolkit.enabled=false`. The operator's
toolkit cannot run on a node without the NVIDIA kernel module, and this
simulator does its job.

**Requirements.** containerd 1.7 or later, systemd or `restartMode: none`, and
writable `/usr/bin`, `/usr/local` and `/etc` on the node. Where containerd runs
but the node cannot be set up, such as Bottlerocket or a read-only `/usr`, set
`nodeAgent.containerRuntime.enabled=false`.

**Removing it by hand.** A node pod that was killed before it ran Revoke leaves
the setup behind. On the node:

```bash
rm -f /etc/containerd/conf.d/50-mokka.toml
systemctl restart containerd
# Once no container runs under the nvidia handler any more:
rm -f /usr/bin/nvidia-container-runtime /usr/bin/nvidia-ctk /usr/bin/nvidia-cdi-hook \
  /etc/nvidia-container-runtime/config.toml
rm -rf /usr/local/nvml-mock
```

Revoke leaves the `conf.d/*.toml` entry `nvidia-ctk` added to `imports` in
place, and with the directory empty it loads nothing; remove it from
`config.toml` if you prefer.

## Shutdown

Teardown is the inverse of a reconcile, and runs even when the daemon is exiting
because something failed:

1. **Revoke** on every applier — stop publishing, so nothing outside the node
   keeps acting on artifacts that are about to disappear.
2. **Discard** on every simulator — remove the staged artifacts.

Both waves run concurrently and best-effort: a failure in one simulator's
teardown does not prevent the others from cleaning up. The `cri` simulator's
Revoke also reverts the [container runtime setup](#container-runtime-setup). The teardown context
outlives cancellation of the daemon's own context, so a deleted pod still gets
the chance to leave the node as it found it.

## Related

| To read about | See |
|---|---|
| How the whole system fits together | [Architecture](../architecture.md) |
| The libraries and shims the daemon stages | [Libraries and Shims](libraries-and-shims.md) |
| Every profile knob the daemon compiles | [Configuration](../configuration.md) |
| Changing simulated state without a redeploy | [Runtime Control](../nvml-mock-ctl.md) |
