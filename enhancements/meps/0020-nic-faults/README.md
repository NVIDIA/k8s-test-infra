# MEP-0020: NIC Faults on Simulated Nodes

Author: [Oleg Leizerov](https://github.com/olegleyz)

Status: draft. Scope: milestone M3 of the network simulation
([MEP-0014](../0014-network-simulation/README.md)), "a NIC fails, the node
heals". It builds on the NIC tree of
[MEP-0017](../0017-gpu-nic-locality/README.md) and records the decisions M3
makes; the architecture stays in MEP-0014.

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Decision summary](#decision-summary)
  - [The fault model](#the-fault-model)
  - [Applying a fault](#applying-a-fault)
  - [Faults across restarts and uninstall](#faults-across-restarts-and-uninstall)
  - [Delivery to node daemons](#delivery-to-node-daemons)
  - [Testing and CI](#testing-and-ci)
  - [NVSentinel's signals](#nvsentinels-signals)
  - [Changes to earlier MEPs](#changes-to-earlier-meps)
  - [Test plan](#test-plan)
- [Open Questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Appendix A: Validation](#appendix-a-validation)
<!-- /toc -->

## Summary

M3 lets a team that detects and repairs NIC failures on Kubernetes fail one
NIC port, counter or interface on a running Kind cluster and watch its stack
react as it would on a tray with multi-node NVLink, such as `gb300` or
`vrnvl72`. The monitor sees the fault, the node is cordoned and drained, the
workload moves, and the node comes back when the fault clears. The team
installs its software unchanged, from released charts, with the shipped
configuration. NVSentinel's NIC health monitor is the first consumer
([#923](https://github.com/NVIDIA/k8s-test-infra/issues/923)).

A fault is a line in a document on the node, written by
`nvml-mock-ctl nic`. The node agent applies it every second to every surface
the kernel would change: RDMA port `state` and `phys_state`, counters, the
interface's `operstate`, `carrier` and `carrier_changes`, the Ethernet port's
link, and the RDMA character-device entries. A fault holds across agent
restarts and upgrades, and an uninstall drops it.

```mermaid
flowchart LR
    ctl["nvml-mock-ctl nic"] --> doc["state/nic-faults.yaml"]
    doc --> loader["Loader snapshot"]
    loader --> files["Run-time file writer"]
    loader --> taps["Tap simulator"]
    loader --> chardev["Class binds"]
    files --> sys["Merged /sys"]
    taps --> sys
    chardev --> sys
    sys --> mon["NIC monitor,<br/>node_exporter"]
    mon --> q["Quarantine:<br/>cordon"]
    q --> drain["Drainer"]
```

Each decision below lists the options it weighed, with the chosen one in
bold. [Appendix A](#appendix-a-validation) records what the prototypes
measured.

## Motivation

NVSentinel tests its NIC monitor against a fake NIC tree that busybox pods
write, with the monitor reconfigured to read it. Its character-device check
has no end-to-end test. Cordon and drain on a NIC fault have never run outside
real hardware, where a fault means pulling a cable or shutting a switch port,
which nobody does in CI. The bugs live in the wiring between monitor,
quarantine, drainer and scheduler, not in the silicon. M2 lets Kubernetes
find and allocate NICs; M3 lets it lose one.

### Goals

On Kind nodes with `gb300` and `vrnvl72`, in CI:

1. Taking one port down raises NVSentinel's fatal NIC event and
   node_exporter's port-down, both with their shipped configuration.
2. NVSentinel cordons and drains the node, and the workload runs on another
   node.
3. Clearing the fault clears the event, and NVSentinel uncordons the node.
4. A fatal counter (such as `link_downed`) cordons the node. A rising
   non-fatal counter (such as `port_rcv_errors`) raises a warning only.
5. Restarting or upgrading Mokka while a fault is active doesn't clear it,
   and no consumer sees the faulted port come back, even for a moment.

### Non-Goals

- A NIC falling off the bus, and new firmware when it comes back
  ([#1459](https://github.com/NVIDIA/k8s-test-infra/issues/1459)).
- `mlx5_core` kernel-log lines for NVSentinel's syslog monitor (M4).
- A fault CRD ([#533](https://github.com/NVIDIA/k8s-test-infra/issues/533)).
  M3 faults are set per node, through `nvml-mock-ctl`.
- IPoIB interfaces as kernel links
  ([#1441](https://github.com/NVIDIA/k8s-test-infra/issues/1441)).
- NVSentinel's fault-remediation, which reboots or replaces the node. M3
  stops at cordon and drain.
- SR-IOV VFs, RDMA traffic, switch-side faults, and per-node `boot_id`.
- Library responses: the mock verbs server keeps answering `ACTIVE`
  ([Open Questions](#open-questions)).

## Proposal

### User Stories

#### Story 1: NVSentinel drops its fake NIC tree

NVSentinel installs its released chart on a Kind cluster with Mokka, opts its
NIC monitor, metadata collector and node_exporter into Mokka's merged `/sys`
through Mokka's pod selector, and runs each NIC check end to end:

```console
$ nvml-mock-ctl nic port --device mlx5_0 --port 1 --state down
$ kubectl wait --for=jsonpath='{.spec.unschedulable}'=true node/worker
node/worker condition met
$ nvml-mock-ctl nic clear
$ # the uncordon follows within about 2 s
$ kubectl get node worker -o jsonpath='{.spec.unschedulable}'

```

#### Story 2: a platform team tests remediation on upgrade

A team runs a workload, fails a port, upgrades Mokka while the node is
cordoned, and checks that nothing reports a recovery that didn't happen.

#### Story 3: an alerting team tests counter rules

A team grows `port_rcv_errors` faster than 10 a second and checks that its
node_exporter alert fires and that no cordon follows; then it sets
`link_downed` and checks the cordon.

### Notes/Constraints/Caveats

- Mokka plays the hardware and the driver, not the consumer. A fault changes
  what the kernel would show. NVSentinel sets its own node conditions and
  cordons; Mokka never does.
- Consumers see the faults only through Mokka's merged `/sys` (MEP-0017 D13,
  D14), so they must be opted in through Mokka's pod selector.
- NVSentinel's monitor raises a fault only on a port it has seen healthy,
  unless the port's card has fewer active ports than its peer cards. A test
  waits for the monitor's first poll before it injects.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| A fault doesn't apply, and a test reads that as "the consumer missed it" | Every fault is checked against the rendered tree before it is written; faults the agent can't apply are listed in `nvml-mock-ctl nic status` and in `/readyz` ([D11](#d11-the-nic-commands)) |
| A reader sees a half-written value and raises a false event | Fixed-size writes ([D5](#d5-reads-never-see-a-half-written-value)) |
| A newer fault document meets an older agent after a rollback | The document is versioned; an older agent refuses it by name and `nic clear` works without parsing it ([D1](#d1-where-a-fault-lives)) |
| The NVSentinel stack makes CI slow or flaky | It runs nightly and on PRs that touch NIC code, one job per profile ([D15](#d15-when-the-nvsentinel-e2e-runs)) |

## Design Details

### Decision summary

| # | Decision | Choice |
|---|---|---|
| | **The fault model** | |
| D1 | Where a fault lives | Its own versioned document, `state/nic-faults.yaml`, written by `nvml-mock-ctl nic` |
| D2 | Fault kinds and the files each owns | Port, interface, counter and character-device faults, each changing every surface the kernel would |
| D3 | What a re-render does to a faulted file | Port and interface state become run-time files; clearing restores the rendered value |
| D4 | What clearing a counter fault means | `--clear` stops growth, `--reset` sets 0; `nic clear` resets |
| | **Applying a fault** | |
| D5 | Reads never see a half-written value | State and counter files keep a fixed size |
| D6 | One fault source in the agent | One loader publishes a snapshot; tap, overlay and file writers follow it |
| | **Faults across restarts and uninstall** | |
| D7 | How long a fault lives | Across restarts and upgrades; an uninstall drops it |
| D8 | How the agent tells an uninstall from a restart | The DaemonSet's UID, kept in `state/install-id` |
| D9 | Ethernet ports across an agent restart | A faulted port is created down |
| | **Delivery to node daemons** | |
| D10 | A container that asks the runtime for GPUs and gets the merged `/sys` | A copy of the GPU CDI spec without the PCI `/sys` mounts |
| D11 | The NIC commands | Same contract as the GPU commands: lock, validation, exit codes |
| D12 | Removing a NIC's character-device entries | Bind the RDMA classes the node lacks; remove and recreate entries in place |
| | **Testing and CI** | |
| D13 | Which NVSentinel the e2e installs | The released chart, pinned in a lock file |
| D14 | Who creates the `nvidia` RuntimeClass and `nvidia.com/gpu.present` | The guide and the e2e |
| D15 | When the NVSentinel e2e runs | Nightly and on PRs that touch NIC code |

### The fault model

#### D1. Where a fault lives

| Option | Pros | Cons |
|---|---|---|
| **A separate document on the node, `state/nic-faults.yaml`, written by `nvml-mock-ctl nic`** | Survives an agent restart, since the agent keeps `state/`; its own versioned schema; no change to the GPU override path; the fault CRD can write it later | A second node-local fault channel next to the GPU override document |
| A `nics:` block in the runtime override document | One document for every node-local fault | The agent wipes that document on start, so faults heal on restart; the strict parser in `nvml-mock-ctl` makes an older ctl fail on a newer document; ties NIC faults to the GPU engine's reload |
| A Kubernetes resource now (#533) | Declarative, visible with `kubectl` | Needs the control plane, which a plain Kind install doesn't run; far larger than M3 |

The document is keyed by RDMA device and port, or by interface name. Version
1 holds `ports` and `netdevs`, version 2 adds `counters`, and version 3 adds
`missingCharDevices`; a later kind of fault adds a list and a version.
`nvml-mock-ctl` writes the lowest version that holds the document's faults,
so the example below, with all four lists, is version 3. An agent or
`nvml-mock-ctl`
that meets a newer version refuses it by name, keeps the faults it last read
and reports why; `nvml-mock-ctl nic clear` removes the document without
parsing it, so a rollback never leaves a fault nobody can clear.

```yaml
version: 3
ports:
  - device: mlx5_0
    port: 1
    state: down
counters:
  - device: mlx5_1
    port: 1
    name: port_rcv_errors
    value: 0
    ratePerSecond: 20
    since: "2026-12-01T10:00:00Z"
netdevs:
  - name: enP1p3s0np0
    operstate: down
missingCharDevices:
  - device: mlx5_2
```

#### D2. Fault kinds and the files each owns

A fault changes every file and link that shows the port within the same
second, the same way on both profiles, and holds until it is cleared.

| Fault | Command | What changes |
|---|---|---|
| Port down | `nic port --device <dev> --port <n> --state down` | RDMA `state` (`1: DOWN`) and `phys_state` (`3: Disabled`); the interface's `operstate`, `carrier`, `carrier_changes`; the Ethernet port's link |
| Interface down | `nic netdev --name <if> --operstate down` | `operstate`, `carrier`, `carrier_changes` and the link; on a port whose link layer is Ethernet, also RDMA `state` (`1: DOWN`) and `phys_state` (`3: Disabled`) |
| Counter | `nic counter (--device <dev> --port <n> \| --netdev <if>) --name <c> (--value v \| --add n \| --rate r \| --clear \| --reset)` | One file in the port's `counters/` or `hw_counters/`, or the interface's `carrier_changes` or a file in its `statistics/` |
| Character devices missing | `nic chardev --device <dev> [--clear]` | The device's `umad` entries and any `issm` entries in `class/infiniband_mad`, and its `uverbs` entry in `class/infiniband_verbs` |

On mlx5 RoCE ports the kernel derives the RDMA port state from the
interface's link, so an interface that goes down takes its RDMA port down
too. Interface down does the same on Ethernet ports, and NVSentinel's
Ethernet state check, which reads only `state`, sees it.

`--rate` and the document's `ratePerSecond` take a fraction, so a rule per
minute or per hour can be crossed: `0.1` is 6 a minute. A growing counter
counts from `since`, the time `nvml-mock-ctl` set its value, so an agent
restart never adds the growth twice.

A counter never shows a value its kernel file can't hold. Port counters the
kernel reads at a fixed width (`link_downed` is 8 bits, `symbol_error` 16)
stop at their maximum, as the hardware's do, and `--value` above it exits 2.

The counter's folder comes from the renderer's own list, so a counter added
to a profile later needs no change here
([#1438](https://github.com/NVIDIA/k8s-test-infra/issues/1438)).

#### D3. What a re-render does to a faulted file

| Option | Pros | Cons |
|---|---|---|
| **Port `state`, `phys_state` and the interface's `operstate` and `carrier` become run-time files, like counters: a re-render keeps the live value unless the device changed. Clearing restores the value the renderer seeded** | A re-render never heals a fault; one mechanism for every run-time file (MEP-0017 D3); clearing is right for any profile | Four more file patterns in the run-time list |
| The renderer always writes boot values; the fault loop re-applies within a second | No renderer change | Up to a second of false recovery after every re-render |
| The fault loop writes only the served layer | Mokka's tree stays the boot state | The next layer sync overwrites the fault; two sources of truth |

#### D4. What clearing a counter fault means

| Option | Pros | Cons |
|---|---|---|
| **`--clear` stops growth and keeps the value; `--reset` sets it to 0, as a driver reload would; `nic clear` (all faults) resets** | Counters only go up, as on real hardware; a test can stop a fault or end it, and NVSentinel's recovery is reachable | Two verbs to learn |
| Clear sets the counter to 0 | One verb | A test can't model "the errors stopped but the count stays", the common real case |
| Clear only stops growth | Counters never go down | A fatal counter stays latched until a reboot Kind can't do, so a test can't end |

### Applying a fault

#### D5. Reads never see a half-written value

Run-time files are changed in place, because consumers see them through an
overlay that would keep serving a replaced file (MEP-0017 D3).

| Option | Pros | Cons |
|---|---|---|
| **State and counter files keep a fixed size of 32 bytes: the value and its newline, padded with spaces, written in one call and never truncated** | No torn read measured; the change lives in the writer only; works for containers already running | `cat` shows trailing spaces; only numeric and state files can be padded |
| Write a new file and rename it over the old one | Never torn | Readers through the overlay never see the new value |
| Rename, with the files served through bind mounts instead of the overlay | Never torn, exact contents | One bind per device and interface; containers started before the change stay stale until restarted |
| Truncate first, then write | Simplest | Most reads during a change see an empty file |

Only the state and counter files a fault can change are padded. LIDs, GIDs
and names keep their exact size, because rdma-core compares them as strings.
NVSentinel, node_exporter and rdma-core's numeric reads trim the padding. On
the first render after an upgrade, an unpadded state or counter file is
rewritten at its fixed size before any fault touches it. Comparisons with the
seeded boot value ignore the padding, so a padded file that holds its boot
value counts as unchanged.

#### D6. One fault source in the agent

The tap simulator, the `/sys` overlay and the run-time file writer all need
the faults.

| Option | Pros | Cons |
|---|---|---|
| **One loader reads and checks the document, publishes a snapshot and signals each change; the others follow it, as they follow live ports (MEP-0017 D12)** | One parser, one version check, one place to merge a second source such as the fault CRD | A small interface in the agent |
| Each reads the file itself | No new interface | Three parsers that can disagree; each would need the CRD merge later |

The loader reports faults it can't apply (an unknown device or port, the
network surfaces off) as a reason on its `/readyz` component.

### Faults across restarts and uninstall

#### D7. How long a fault lives

| Option | Pros | Cons |
|---|---|---|
| **Across agent restarts and upgrades; an uninstall drops it** | No recovery that didn't happen; a reinstall starts healthy | Needs [D8](#d8-how-the-agent-tells-an-uninstall-from-a-restart) |
| Wiped on every agent start, as GPU overrides are today | Simplest | A restart shows a recovery that never happened |
| Kept until cleared, even across uninstall | No lifecycle code | A reinstall on the same node comes up faulted |

A node reboot keeps the faults, as a pulled cable would stay pulled. GPU
overrides keep their lifecycle until
[#1167](https://github.com/NVIDIA/k8s-test-infra/issues/1167) decides it for
every simulator.

A downgrade to a released chart (0.10 or older) heals the port: the older
renderer writes `state` and `phys_state` from the boot values.
`state/nic-faults.yaml` and `state/install-id` stay on the node. A rollback
keeps the DaemonSet's UID, so upgrading again brings the old faults back. A
test that rolls back runs `nvml-mock-ctl nic clear` first.

#### D8. How the agent tells an uninstall from a restart

The fault document and the kept run-time values both live in the node's state
folder, which an uninstall leaves. The agent writes an install ID to
`state/install-id`. On start, an agent of another install drops the
install-owned state before it renders anything; state with no marker, from an
older agent, is kept and claimed.

| Option | Pros | Cons |
|---|---|---|
| **The DaemonSet's UID, read from the agent's own pod** | Same across restart, upgrade and rollback; new after an uninstall; works with Helm, `helm template`, Argo CD and kustomize; no new value | The agent may `get` pods in its namespace; one API call at start; re-creating the DaemonSet by hand counts as a new install |
| An ID in a chart ConfigMap, kept with Helm `lookup` | No RBAC, no API call | `lookup` is empty in `helm template` and Argo CD, so each render makes a new ID and GitOps users lose faults on the next restart |
| Clean up on SIGTERM when the DaemonSet is gone | Cleans at uninstall | During `helm uninstall` the ServiceAccount and Role are gone before the pod gets SIGTERM |
| A Helm pre-delete hook | Runs at uninstall | Can't reach every node; misses non-Helm installs |

Install-owned state is one explicit list in the agent (the fault document and
the kept run-time values), documented in a new section on the state folder in
[`docs/components/node-daemon.md`](../../../docs/components/node-daemon.md);
a new state owner adds itself there. If the agent can't read its pod, it
logs why, starts at once and keeps the faults.

#### D9. Ethernet ports across an agent restart

Ethernet ports are taps that die with the agent (MEP-0017 D11).

| Option | Pros | Cons |
|---|---|---|
| **The tap simulator reads the fault snapshot when it creates a tap, and creates a faulted port down** | No up event for a faulted port; healthy ports unchanged; nothing left on the node after SIGKILL | Every port still disappears for a moment during a restart (#1167) |
| Persistent taps that outlive the agent | No moment without ports | Every healthy port loses its carrier during a restart; taps outlive an uninstall |

### Delivery to node daemons

#### D10. A container that asks the runtime for GPUs and gets the merged `/sys`

NVSentinel's metadata collector runs with the `nvidia` RuntimeClass, its CUDA
base image sets `NVIDIA_VISIBLE_DEVICES=all`, and it mounts the node's `/sys`
read-only. The runtime applies Mokka's `nvidia.com/gpu` CDI spec, whose
rendered PCI mounts at `/sys/devices` and `/sys/bus/pci/devices` replace the
merged `/sys`, and the container fails to start
([#1634](https://github.com/NVIDIA/k8s-test-infra/issues/1634)).

| Option | Pros | Cons |
|---|---|---|
| **The agent writes a copy of the GPU spec without the PCI `/sys` mounts, kind `nvml-mock.nvidia.com/host-sys-gpu`; for a container that gets the merged `/sys` at `/sys`, the NRI plugin renames the names in `NVIDIA_VISIBLE_DEVICES` to that kind** | The runtime still delivers the GPUs; covers `all`, lists and UUIDs; built by the same function, so it can't drift; without the copy the container starts with the node's `/sys` | One more CDI spec; the container sees the renamed value; the plugin looks for the copy in `nri.cdiSpecDir`, but the agent writes it to `/var/run/cdi`, so with another directory the container keeps the node's `/sys` |
| The NRI plugin delivers the GPUs itself and sets the variable to `void` | Plugin-only | GPUs arrive another way than on other GPU containers; a list of GPUs loses the merged `/sys` |
| Drop the `/sys` mounts from `nvidia.com/gpu` | No clash | Breaks Go consumers that read the rendered PCI tree |

The copy is written whoever owns the container toolkit, the GPU Operator
included, and a toolkit in CDI mode resolves the renamed value. Setups not
yet tried are listed in [Open Questions](#open-questions).

#### D11. The NIC commands

`nvml-mock-ctl nic` follows the GPU commands' contract: an exclusive lock and
an atomic write of the document, names checked against the rendered tree
before writing, exit code 2 for a usage error, and an `ok:` line. `nic
status` prints the faults in force and the ones the agent couldn't apply.

#### D12. Removing a NIC's character-device entries

| Option | Pros | Cons |
|---|---|---|
| **Serve each RDMA class the node lacks through a bind mount of Mokka's layer, and remove and recreate the device's entries in place** | A lookup by name fails during the fault, as on a real node; entries come back on clear, so NVSentinel releases its latch | One more bind per class for every selected container; a container created before the upgrade that adds the binds keeps the overlay, so a fault never clears for it until it restarts (MEP-0017's rule: restart selected node daemons after an upgrade) |
| Remove and recreate through the overlay | Fault-only change | An entry looked up while gone comes back listed but unreadable, so NVSentinel never recovers |
| Remove the `/dev/infiniband` files | Already a bind | NVSentinel doesn't read `/dev`; the check wouldn't fire |

On a node whose kernel has the class, the class stays merged through the
overlay and the fault is not offered there ([Open Questions](#open-questions)).
On `vrnvl72`, whose ports are all Ethernet, NVSentinel's check skips the
devices, but the fault removes and restores the entries the same way.

### Testing and CI

#### D13. Which NVSentinel the e2e installs

**The released chart, pinned in a lock file** next to
`tests/e2e/topograph.lock.json`, with the guide's values; a new release needs
a bump. NVSentinel's main branch would catch changes earlier but breaks on
their unreleased work.

#### D14. Who creates the `nvidia` RuntimeClass and `nvidia.com/gpu.present`

**The guide and the e2e**, as a cluster without the GPU Operator would. A
Mokka chart value would clash with the GPU Operator's own RuntimeClass, and
Mokka doesn't create what an operator owns.

#### D15. When the NVSentinel e2e runs

| Option | Pros | Cons |
|---|---|---|
| **Nightly, and on PRs that touch NIC code; one job per profile; the detection and the cordon tests share one install** | NIC changes are proven before merge; other PRs don't pay about 5 minutes | A change elsewhere that breaks a fault shows a night later |
| Every PR | Catches everything | Minutes and a third-party stack's flakes on every PR |
| Nightly only | Cheapest | NIC PRs merge without proof |

NVSentinel chart values both tests and the guide use: the NIC monitor on
(`global.nicHealthMonitor.enabled: true`; it is off by default),
fault-quarantine's circuit breaker off (one cordon trips it on a small
cluster), node-drainer `Immediate` for the test namespace, fault-remediation
off (on Kind it deletes the node's container), and one MongoDB replica.
node_exporter is installed from its own chart. Mokka's pod selector matches
`app.kubernetes.io/name` on `nic-health-monitor`, `nvidia-metadata-collector`
and `prometheus-node-exporter`; the collector's container is named
`metadata-collector`, so the label, not the container name, is the key.

### NVSentinel's signals

Read from NVSentinel v1.36.0: the NIC monitor's chart defaults
(`charts/nic-health-monitor/values.yaml`) and the checks behind them. A
delta rule compares each poll with the one before; counters are polled every
second. A velocity rule judges the rate once its whole window (a second, a
minute or an hour) has passed.

| NVSentinel signal | Rule | Mokka fault |
|---|---|---|
| InfiniBand port: `state` `DOWN` or `phys_state` `Disabled` is fatal; `INIT`, `ARMED` and `Polling` are not | State | Port down |
| Ethernet port: `state` `DOWN` is fatal; `operstate` only adds text to the message | State | Port down; interface down ([D2](#d2-fault-kinds-and-the-files-each-owns)) |
| Card check: a card with fewer active ports than its peer cards is fatal | State | Port down; interface down on Ethernet |
| `link_downed`, `excessive_buffer_overrun_errors`, `local_link_integrity_errors`, `rnr_nak_retry_err` (fatal) | Delta, any rise | Counter `--add 1`, or `--value` above the current one |
| `symbol_error` (warning) | Velocity, over 10 a second | Counter `--rate` above 10 |
| `symbol_error_fatal`: the same `symbol_error` file (fatal) | Velocity, over 120 an hour | Counter `--rate` above 0.034, held for an hour |
| `link_error_recovery` (warning) | Velocity, over 5 a minute | Counter `--rate` above 0.084 |
| `port_rcv_errors` (warning) | Velocity, over 10 a second | Counter `--rate` above 10 |
| `port_xmit_discards` (warning) | Velocity, over 100 a second | Counter `--rate` above 100 |
| `local_ack_timeout_err` (warning) | Velocity, over 1 a second | Counter `--rate` above 1 |
| `roce_slow_restart` (warning) | Velocity, over 10 a second | Counter `--rate` above 10 |
| `carrier_changes` (warning) | Delta, more than 2 in one poll | Counter `--add 3`, or `--rate` 3 or more |
| `umad` and `uverbs` entries (`InfiniBandCharDeviceCheck`); `issm` only with `charDeviceCheck.issm: always` | State | Character devices missing |
| `NICPollStallCheck`: a poll still running after 10 s; store-only by default | Host | Not a fault; works as is |
| Default route from `/proc/1/net/route`, which marks a NIC as management | Startup | Not a fault; works as is |
| Reboot baselines (`boot_id`) | Startup | Not in M3; the node's own `boot_id` is read as is |
| A NIC that disappears | State | Not in M3 (#1459) |
| `mlx5_core` kernel-log lines | Syslog monitor | Not in M3 (M4) |

The chart allows more counters, such as `rx_missed_errors`, but leaves them
out of its defaults, so they are not listed.

NVSentinel classifies an Ethernet NIC as storage when it sits on a GPU's NUMA
node, reads `NODE` to its GPUs and doesn't carry the default route. On both
trays every NIC reads `NODE`, as the captures show, so their Ethernet NICs
are storage NICs, and a card-check event names them "(storage)". A port-down
still raises a fatal event and cordons.

### Changes to earlier MEPs

- **MEP-0014, 4.3.4.** NIC faults use their own node-local document
  ([D1](#d1-where-a-fault-lives)), not the runtime override document, and
  survive agent restarts and upgrades ([D7](#d7-how-long-a-fault-lives)).
  Library responses (the mock verbs server) are not part of M3
  ([Open Questions](#open-questions)).
- **MEP-0017, D3.** Port state and the interface's `operstate` and `carrier`
  become run-time files, and faults write port state and counters, in M3
  rather than M4 and M6 ([D3](#d3-what-a-re-render-does-to-a-faulted-file)).
- **MEP-0017, D11.** Ports still die with the agent, but a faulted port is
  created down ([D9](#d9-ethernet-ports-across-an-agent-restart)). The agent
  now tells a restart from an uninstall, through its DaemonSet's UID, which
  adds `get pods` in the release namespace
  ([D8](#d8-how-the-agent-tells-an-uninstall-from-a-restart)).
- **MEP-0017, D15.** On a node without the RDMA classes, each class the node
  lacks is also bound from Mokka's layer over the `/sys/class` overlay, so an
  entry removed by a fault and recreated on clear reads again
  ([D12](#d12-removing-a-nics-character-device-entries)).

### Test plan

- Unit tests: the document (versions, strict parsing), the commands
  (validation, lock, exit codes), the loader, the file writer (fixed size,
  restore from the seed), tap creation with a fault, the install marker, the
  spec copy and the name rewrite.
- e2e on `gb300` and `vrnvl72`
  ([#1460](https://github.com/NVIDIA/k8s-test-infra/issues/1460),
  [#1561](https://github.com/NVIDIA/k8s-test-infra/issues/1561)): each fault
  raises and clears NVSentinel's check with its shipped configuration; port
  down cordons, drains and reschedules; clear uncordons; an agent restart and
  a Helm upgrade with the fault active show no recovery, raise nothing for
  the healthy ports, and a clear afterwards uncordons without restarting
  NVSentinel; uninstall and install leave no fault.

## Open Questions

- **Nodes whose kernel has the RDMA classes.** Binding a class there would
  hide the node's own entries. Character-device faults stay off on such nodes
  until a later design merges both.
- **Library responses.** The mock verbs server answers `ACTIVE` whatever the
  port's state, so libibverbs consumers don't see a port fault.
- **Ports moved into a pod.** A tap that dranet moved into a pod is skipped
  by the fault applier.
- **The moment without ports.** Every tap disappears for about one to four
  seconds on an agent restart. #1167 decides whether that is acceptable.
  NVSentinel reads port state and counters from Mokka's layer, which stays in
  place meanwhile; whether any consumer reports the gap on healthy ports is
  not yet measured, and the restart e2e checks it.
- **After a restart with a fault active.** Running consumers keep reading the
  fault from Mokka's layer, but MEP-0017 D11 and D14 note that some links
  they looked up go stale until they restart. A clear after the restart must
  still uncordon without restarting NVSentinel; the e2e checks it.
- **Container toolkits and device-plugin strategies not yet tried with
  [D10](#d10-a-container-that-asks-the-runtime-for-gpus-and-gets-the-merged-sys).**
  A toolkit operand that the GPU Operator installs and runs, a toolkit in
  `legacy` mode, and device plugins with the `cdi-cri` or `cdi-annotations`
  strategy, which pass CDI names instead of `NVIDIA_VISIBLE_DEVICES` (only
  the GPU Operator's device plugin with `cdi-cri` has run). If a toolkit
  rejects the renamed value, the plugin should fail open and skip the rename.

## Drawbacks

- NIC faults live longer than GPU overrides until #1167 aligns them.
- The agent may read every pod in its release namespace, which it needs to
  read its own; in a shared namespace that is wider than its own pod.
- Padded files show trailing spaces to a reader that doesn't trim.

## Alternatives

Each decision lists its alternatives. Approaches rejected for M3 as a whole:

- **Wait for the fault CRD (#533)**: NVSentinel needs node-local faults now,
  and the document is the CRD's target later.
- **Patch consumers to read a fake tree**: what NVSentinel does today; it
  tests a configuration no user runs.

## Appendix A: Validation

Throwaway prototypes tested the chosen options on temporary Kind clusters
(Kind v0.31.0, node image v1.35.0, containerd 2.2.0) on Docker Desktop,
arm64, with NVSentinel v1.36.0 from its released chart. Identifiers were
synthetic.

### End to end

Backs [D1](#d1-where-a-fault-lives), [D2](#d2-fault-kinds-and-the-files-each-owns),
[D3](#d3-what-a-re-render-does-to-a-faulted-file) and
[D15](#d15-when-the-nvsentinel-e2e-runs).

- Three nodes with Mokka, NVSentinel, node_exporter and a workload used about
  2.7 GiB in 38 pods; a cold run from cluster create to uncordon took 293 s.
- Port down: cordon in under 1.7 s and the workload rescheduled in under
  2.7 s, on `gb300` and `vrnvl72`. Clear: uncordon in under 2 s.
- Counters on `gb300`: a fatal counter cordoned; a rate on `symbol_error`
  raised a warning only. The run ended within the first hour, before the
  shipped 120-an-hour rule on the same counter could judge it.
- A pod delete and a Helm upgrade kept the faults; NVSentinel reported no
  recovery.

### Fixed-size writes

Backs [D5](#d5-reads-never-see-a-half-written-value). A reader in a pod with
the merged `/sys` read in a tight loop while the value changed.

- Write then truncate: 8 to 11% of reads torn at full speed.
- Truncate first: about 70% torn, almost all empty.
- Rename through the overlay: never torn, and never a new value.
- Fixed size: 0 torn in 14.4M reads; with the agent toggling port faults,
  0 in 16.7M reads on `gb300` and 0 in 7.8M on `vrnvl72`.

### Restart and uninstall

Backs [D8](#d8-how-the-agent-tells-an-uninstall-from-a-restart) and
[D9](#d9-ethernet-ports-across-an-agent-restart), on `vrnvl72`, timelines from
`ip -ts monitor link`.

- Before: the faulted tap was up for 7.0 s after a pod delete. After: no up
  event across a pod delete or a Helm upgrade; ports were gone for 0.9 to
  1.7 s.
- Persistent taps, tested in the kernel: every healthy tap lost its carrier
  for the whole restart.
- DaemonSet UID: pod delete, upgrade and rollback kept the fault; uninstall
  and install dropped it. The kept run-time values had to go with the
  document, or the port came back down with no fault to clear.
- Helm `lookup`: `helm template` gave a new ID on every render.
- During `helm uninstall`, the ServiceAccount, Role and DaemonSet were gone
  before the pod got SIGTERM.

### GPUs and the merged `/sys`

Backs [D10](#d10-a-container-that-asks-the-runtime-for-gpus-and-gets-the-merged-sys),
on `gb300`. The runtime's `config.json`, captured on the node, showed the
spec's `/sys/devices` bind replacing the overlay. With the spec copy,
containers asking for all GPUs, a list or a UUID started with the merged
`/sys` and exactly those GPUs. NVSentinel's metadata collector ran with its
chart defaults, and its `nic_topology` matched the captured
`nvidia-smi topo -m`.

### Character devices

Backs [D12](#d12-removing-a-nics-character-device-entries), on `gb300`.

- Through the overlay, an entry looked up while gone came back listed but
  unreadable; NVSentinel still reported it missing after 3 minutes.
- With the bind, NVSentinel cordoned 5 s after the fault, reported `umad`
  and `uverbs` present again after the clear, and uncordoned about 1 s later.
