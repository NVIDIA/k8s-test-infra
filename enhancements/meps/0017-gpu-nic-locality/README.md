# MEP-0017: GPU-to-NIC Locality on Simulated Nodes

Author: [Oleg Leizerov](https://github.com/olegleyz)

Status: draft. Scope: milestone M1 of the network simulation
([MEP-0014](../0014-network-simulation/README.md),
[MEP-0016](../0016-nic-declaration/README.md)). This document records the
decisions M1 makes; the architecture stays in MEP-0014 and the NIC declaration
in MEP-0016.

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
  - [Rendering the NIC tree](#rendering-the-nic-tree)
  - [Ethernet ports and LLDP](#ethernet-ports-and-lldp)
  - [Delivery to node daemons](#delivery-to-node-daemons)
  - [Enablement and health](#enablement-and-health)
  - [Testing and CI](#testing-and-ci)
  - [The agent image](#the-agent-image)
  - [Host NICs in NIC slots](#host-nics-in-nic-slots)
  - [Test plan](#test-plan)
- [Open Questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Appendix A: Validation](#appendix-a-validation)
<!-- /toc -->

## Summary

M1 makes a simulated node show its declared NICs to software that runs on the
node itself, not only to pods that opt in. The consumer it targets is
Topograph's GPU-to-NIC mapping
([dsx-ai-factory/topograph#676](https://github.com/dsx-ai-factory/topograph/pull/676)),
run unchanged on a Kind node with the `gb300` profile and its NICs on
Ethernet. It must publish each scale-out NIC (a NIC on the compute fabric
between nodes) with its nearest GPU and the switch the NIC is cabled to. On
`gb300` that pairing is crosswise, as on the real tray: slot `nic0` pairs with
GPU 1, `nic1` with GPU 0, and so on. M1 also covers the Vera Rubin profile,
`vrnvl72`, whose GPUs pair with the NICs on their NUMA node.

To get there, the node agent takes its resolved NIC state (`State.NICs`, built
from the profile's NIC slots as MEP-0016 declares them) and renders each NIC's
PCI functions, its Data Direct functions (NIC functions placed under a GPU's
PCIe switch), its VPD (vital product data, whose `V3` key ties a NIC to its
Data Direct function), its RDMA devices and its network interfaces. It also
creates a real link per Ethernet port, answers LLDP on each link, and serves
the result to selected node daemons that read the host's `/sys` and `/proc`.

Each decision below lists the options it weighed, with the chosen one in
bold. [Appendix A](#appendix-a-validation) records what the prototypes
measured.

## Motivation

Topograph's mapping publishes, per node, which GPUs are nearest each NIC, so
the SR-IOV DRA driver can allocate a GPU together with its NIC. The Topograph
team wants to test it before the hardware is available. Without M1, a Mokka
node gives it nothing: NICs are not in the node's PCI tree, the node has no NIC
interfaces, RDMA devices sit in a tree of their own, no LLDP neighbor exists,
and a static Go reader can't see the GPU UUIDs in `/proc/driver/nvidia`.

### Goals

- Unmodified Topograph, pinned to a commit of
  [dsx-ai-factory/topograph#676](https://github.com/dsx-ai-factory/topograph/pull/676),
  publishes a correct mapping on a Kind `gb300` node in Ethernet configuration
  ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)). This check
  stays off `main` until that PR merges upstream
  ([D25](#d25-topograph-on-main)).
- `rdma_topo topology` reads the same rendered tree and gives the same pairs
  ([#995](https://github.com/NVIDIA/k8s-test-infra/issues/995)).
- On `gb300` and `vrnvl72`, CI holds every GPU and NIC cell of
  `nvidia-smi topo -m` to the capture. On `vrnvl72` it also checks
  `rdma_topo topology`'s NUMA groups and each NIC's RDMA device, netdev and
  LLDP neighbor ([D28](#d28-what-ci-checks-on-vrnvl72)).
- By default GPU-only users see no change: their addresses, links and processes stay as
  they are. One output changes: in `nvidia-smi topo -m`, `b200` and `l40s`
  GPU pairs on different NUMA nodes read `SYS`, as their profiles declare,
  instead of `PIX` ([D20](#d20-gpu-only-nodes)).
- Every surface that degrades says so: a `/readyz` component and a Warning
  Event, never only a log line.
- No links, network namespaces or processes are left on a node after a
  restart, a SIGKILL or an uninstall. Mokka's files under `/var/lib/nvml-mock`
  and `/run/nvml-mock` stay after an uninstall, as for every other simulator;
  these include the simulated `/sys` layer
  ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)) and `lldpd`'s
  generated config. The `ib_core`, `ib_uverbs` and `ib_umad` kernel modules the agent may
  load also stay loaded ([D16](#d16-loading-the-rdma-core-modules)).
- No failure in the NIC surfaces blocks GPUs or fails a container (fail open).

### Non-Goals

- InfiniBand neighbors and IPoIB interfaces (M3). LLDP is Ethernet only.
- NFD, the Network Operator, the RDMA device plugin and dranet (M2, M3).
- Switch names from a generated fabric (M5,
  [#1448](https://github.com/NVIDIA/k8s-test-infra/issues/1448)); M1 uses
  stand-ins.
- One RDMA device per NIC chip on Ethernet, as after a switch to multiport
  eswitch ([#1355](https://github.com/NVIDIA/k8s-test-infra/issues/1355)). M1
  renders one per PF, so Mokka shows all four PFs of a chip where Topograph on
  such a real cluster maps PFs 1–3 to `none`.
- The rendered-level check against captures
  ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)) and the
  `diff` undo of the domain move: M2.
- Driver reactions such as SR-IOV VFs on `sriov_numvfs` (MEP-0011,
  [PR #1223](https://github.com/NVIDIA/k8s-test-infra/pull/1223)).
- Control-plane mode; M1 is file mode.
- Each pod's own `/sys/class/net` (M3,
  [#1444](https://github.com/NVIDIA/k8s-test-infra/issues/1444)).
- `rdma_topo check`, which needs ACS capabilities and IOMMU groups (M2,
  [#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432)); M1 runs
  `rdma_topo topology` ([D24](#d24-rdma_topo-in-m1)).

## Proposal

The node agent turns `State.NICs` into four things:

1. **A NIC sysfs tree**, rendered by one renderer next to the GPUs: root
   ports, the NIC's PCIe switch ports, network PFs, Data Direct functions in
   the GPUs' PCI domains, binary VPD with the `V3` key that pairs them, RDMA
   device directories on their PFs, netdev `device` links and class links.
2. **One tap per Ethernet port** in the node's network namespace, named
   after the declared netdev, whose file descriptor the agent holds.
3. **LLDP frames** that the agent writes to each tap's descriptor, so the node's own
   `lldpd` (1.0.18, shipped in the agent image) lists one neighbor per port.
4. **Delivery** of the merged `/sys` and of `/proc/driver` to selected
   containers through the NRI plugin.

All of it is on by default for every profile with NIC slots; one beta feature
gate, `NodeNetworkSurfaces`, turns it off
([D18](#d18-how-the-network-surfaces-are-enabled)). On a host that already
uses one of the profile's PCI domains, as Docker Desktop and most Linux hosts
use `0000`, the node moves that domain to a free one
([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)).

### User Stories

#### Story 1: Topograph's GPU-to-NIC mapping before the hardware

The Topograph team installs its chart, unchanged, on a Kind cluster running
Mokka with the `gb300` profile in Ethernet configuration. The broker publishes
a `NodeNICTopology` per node. Each scale-out NIC lists the GPU whose Data
Direct function shares its VPD `V3` key, across PCI domains as on the real
tray, and its stand-in switch. Taking a port down drops that NIC at the next
refresh.

#### Story 2: the network DRA team develops against realistic mappings

The SR-IOV DRA driver team builds allocation logic on the published mappings.
M1 doesn't test this; it becomes testable with the generated fabric (M5).

#### Story 3: a GPU-only user upgrades Mokka

A user who runs only GPU workloads upgrades. Their profile declares no NIC
slots, so no links or `lldpd` appear on the node, their NFD labels and
node_exporter metrics are unchanged, and their GPUs keep their PCI addresses
([D20](#d20-gpu-only-nodes)).

### Notes/Constraints/Caveats

- **Topograph gaps** that Mokka doesn't work around: Ethernet PFs without an
  RDMA device map to `none` on clusters whose software bonds the ports;
  `class/net/bonding_masters` fails every refresh
  ([D23](#d23-classnetbonding_masters)); an `lldpd`/`lldpcli` version mismatch
  reads as no neighbors ([D9](#d9-the-nodes-lldpd)); one unreadable VPD fails
  the node; the broker needs Pod Security `privileged`, not `baseline`;
  `nodeDataBroker.podLabels` isn't rendered
  ([D13](#d13-which-containers-get-the-simulated-surfaces)).

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Mokka creates links and runs `lldpd` on real hosts | Only on profiles with NIC slots; a beta feature gate turns it off ([D18](#d18-how-the-network-surfaces-are-enabled)); links carry an alias and Mokka touches no other link; `lldpd` listens only on simulated ports |
| A mock PCI address hides a host device | Domain move ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)) |
| Rendering NICs breaks GPU consumers | GPU-only nodes don't change ([D20](#d20-gpu-only-nodes)); the legacy path keeps its code and CI job ([D2](#d2-legacy-infiniband-block)) |
| A consumer's `lldpcli` differs from Mokka's `lldpd` | Pinned release and a stated contract ([D9](#d9-the-nodes-lldpd)) |
| Topograph's API changes while its PR is open | Nothing from Topograph's GPU-to-NIC PR lands on `main` until it merges ([D25](#d25-topograph-on-main)); a lock file pins the commit and API names ([D26](#d26-pinning-topograph)) |
| A delivery failure blocks a container | The hook always exits 0; overlays are emitted only after a probe ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)) |
| Overlayfs leaves changes to a mounted lower layer undefined, and Mokka edits its layer while consumers have it mounted | Files change in place with a single write, never by rename ([D3](#d3-runtime-values-across-a-re-render), [D14](#d14-merging-simulated-entries-into-a-hostpath-sys)); a consumer recovers on restart ([D11](#d11-link-lifecycle-across-agent-restarts)) |
| A simulated port's entry under its PF (`<PF>/net/<if>`), which `class/net/<if>` leads to, is static: `operstate` stays `up` and `carrier` `1` after a carrier loss, `statistics` read 0 | Stated in [D14](#d14-merging-simulated-entries-into-a-hostpath-sys) and [D15](#d15-simulated-rdma-devices-in-sysclass); netlink and `devices/virtual/net/<if>` show the live tap |

## Design Details

### Decision summary

| # | Decision | Choice |
|---|---|---|
| | **Rendering the NIC tree** | |
| D1 | Who renders the NIC sysfs tree | One renderer from `State.NICs`; `ib` keeps the daemon and runtime values |
| D2 | Legacy `infiniband` block | One source per node; the gate is the only switch between the new path and the unchanged legacy code |
| D3 | Runtime values across a re-render | Seed, then merge against a saved record of device identity |
| D4 | Front-end NICs (e.g. BlueField-3/4) | Rendered as devices, no LLDP neighbor |
| D5 | PCI addresses on a host that uses the same domain | Captured addresses; on nodes with the network surfaces, move each declared domain the host uses to the lowest free one |
| | **Ethernet ports and LLDP** | |
| D6 | Ethernet port mechanism | A tap per port, held by the agent |
| D7 | Who owns the node's network objects | A node-agent simulator, `netdev` |
| D8 | Who sends the switch side of LLDP | The node agent, through each tap's descriptor |
| D9 | The node's `lldpd` | 1.0.18 in the agent image, Mokka-owned socket |
| D10 | Stand-in switch names | A per-port peer field in `State.NICs`; one leaf per plane, shared by all nodes |
| D11 | Link lifecycle across agent restarts | Ports die with the agent and come back when it starts |
| D12 | Ports re-created between reconciles | `netdev` tells the agent; `sys-overlay` relinks without a reconcile and reports unlinked ports |
| | **Delivery to node daemons** | |
| D13 | Which containers get the simulated surfaces | Opt-in: node daemons with a hostPath `/sys` and a label or selector |
| D14 | Merging simulated entries into a hostPath `/sys` | Overlay the PCI tree; bind each of the node's own entries back; one overlay per port |
| D15 | Simulated RDMA devices in `/sys/class` | Merge `class/infiniband`, `class/infiniband_verbs` and `class/infiniband_mad`; simulated wins a clash, reported; merge `class/net` so each port links into its PF; where the node lacks a class, overlay `/sys/class` and bind the node's classes back |
| D16 | Loading the RDMA core modules | The agent loads `ib_core`, `ib_uverbs` and `ib_umad` where missing; a chart value turns it off |
| D17 | GPU procfs for static Go readers | MEP-0005's hardened hook, narrowed to `/proc/driver` and selected containers |
| | **Enablement and health** | |
| D18 | How the network surfaces are enabled | On for every profile with NIC slots; the beta gate `NodeNetworkSurfaces` turns them off |
| D19 | One rule for which nodes get the surfaces | Decided with D18: `State.NetworkSurfaces`, set once by the first enricher |
| D20 | GPU-only nodes | Unchanged by default. PCI discovery is optional |
| D21 | Health reporting | Six `/readyz` components, always listed; off reads `off: <why>` |
| D22 | One health board | Decided with D21: one required `Options.Board`, no fallbacks |
| | **Testing and CI** | |
| D23 | `class/net/bonding_masters` | Topograph fixes it; the e2e reports it clearly |
| D24 | `rdma_topo` in M1 | In Non-Goals: `topology` in M1; `check` in M2 |
| D25 | Topograph on `main` | Nothing from Topograph's GPU-to-NIC PR on `main` until it merges; `rdma_topo` checks the rendered tree on `main` |
| D26 | Pinning Topograph | A lock file with commit and API names; pairs from a fixed table |
| D27 | Expected NIC addresses in the e2e | A fixed slot-to-address table; only the recorded domain moves applied |
| D28 | What CI checks on `vrnvl72` | `nvidia-smi topo -m` against the capture, `rdma_topo topology` NUMA groups, and each NIC's RDMA device, netdev and LLDP neighbor |
| | **The agent image** | |
| D29 | rdma-core in the agent image | rdma-core 55.0 built from source on bookworm |
| | **RDMA device files** | |
| D30 | RDMA device files | Real character devices on major 120 in the agent's directory; bound over a selected container's `/dev/infiniband` |
| | **Host NICs in NIC slots** (amendment) | |
| D31 | How a node's own NICs fill NIC slots | An explicit list, `nics.hostNICs`: slot to PCI device; Mokka checks each binding and fails open per slot |
| D32 | What a bound slot renders | Host-owned surfaces: the host NIC stays as the host shows it; the slot keeps only its GPU side, whose Data Direct functions take the host NIC's `V3`; unlisted slots render nothing on a node that binds any |
| D33 | A bound NIC's NUMA node | The slot's declared `numaNode`, as `numa_node` in Mokka's `/sys` view only; `pcieRoot` stays the host's |
| D34 | A bound NIC whose `V3` is missing or shared | The slot's simulated `V3`, in its Data Direct functions and, as the host's VPD with only `V3` replaced, in the NIC's `vpd` in Mokka's `/sys` view; unique host `V3`s stay |

### Rendering the NIC tree

#### D1. Who renders the NIC sysfs tree

In Linux, `/sys/class/infiniband/mlx5_0` is a link to
`<PF>/infiniband/mlx5_0`: one tree, one probe order. Mokka's simulators run,
prune and re-render on their own, and the legacy `ib` simulator writes a
standalone tree.

| Option | Pros | Cons |
|---|---|---|
| **One renderer for the whole static tree; `ib` keeps the daemon, shims, device-class files and runtime values** | One list of devices, so PCI and class views can't drift; renders RDMA devices for RoCE nodes too | `ib` works on a shared root; needs a runtime-value contract ([D3](#d3-runtime-values-across-a-re-render)) |
| `pcibus` renders the PCI side, `ib` the class side | Smaller change to each simulator | Two writers of one tree, whose device lists drift apart |
| `ib` writes into the PCI tree; `pcibus` prunes around it | Keeps `ib`'s code | Ordering between simulators becomes a contract; pruning has to know `ib`'s entries |

On the new path ([D2](#d2-legacy-infiniband-block)), `pcisysfs` renders PCI
functions and VPD, `nicsysfs` plans RDMA devices, netdevs and class links and
owns the runtime-value contract, and `pcibus` stages the whole tree. `ib`
keeps `class/infiniband_mad`, the LID sweep, the `mock-ib` daemon, shims and
tools, and touches the renderer's files only through `nicsysfs.WriteRuntime`.

#### D2. Legacy `infiniband` block

The legacy block and `State.NICs` agree on nothing but names on `gb300`; with
both rendered, Topograph's mapping aborts and one name points at two NICs.

| Option | Pros | Cons |
|---|---|---|
| **One source per node: a node with NIC slots and the gate on ([D18](#d18-how-the-network-surfaces-are-enabled)) takes its RDMA devices only from `State.NICs`; every other node runs the legacy `ib` code unchanged** | No mixed node; profiles without captures are unchanged; turning the gate off puts `gb300` and `vrnvl72` back on the legacy path; a node whose declaration fails open has no NICs instead of flipping back | InfiniBand port content comes from the state; the shims' root differs by node |
| Map legacy HCAs onto state PFs device by device | Smaller first step | In `eth-multiplane` it puts four InfiniBand devices on four Ethernet PFs of one ASIC and drops the other declared devices |
| A temporary shape derived from the state | Old code keeps working | Rejected by MEP-0016: one model and link layer per node |

The gate is the only switch, not a separate chart value: off means Mokka
before M1 on every node, `gb300` included. An enricher sets
`State.RDMASource` once per reconcile, `nic-slots` or `legacy`, and `pcibus`
and `ib` branch on that field alone. On the new path the profile's
`infiniband` block is ignored, with a log line. Profiles with InfiniBand but
no NIC slots (`a100`, `b200`, `gb200`, `h100`) stay on `legacy` whatever the
gate says. The legacy code, its output directory (`<root>/ib`) and its tests
stay as they are until the path is retired
([#1429](https://github.com/NVIDIA/k8s-test-infra/issues/1429),
[#1269](https://github.com/NVIDIA/k8s-test-infra/issues/1269)); the NRI plugin
reads the node's `rdma-source` file to point each container's shims at the
right tree. A never-failing `rdma-source` component in `/readyz`, a log line at
start and an `RDMASourceSelected` Event say which path runs.

#### D3. Runtime values across a re-render

A runtime value is one that a daemon or command sets after boot: a LID and a
GID, later port state and counters (M4, M6).

| Option | Pros | Cons |
|---|---|---|
| **Seed runtime files with boot values; on each render, merge against a saved record of the device's identity: a runtime value stays while the device is the same and resets when it changes** | Survives a config change, an agent restart and an unrelated NIC change; resets when a port changes link layer under the same name | A record to keep outside `sys/` |
| The renderer skips files that exist | Simplest | Keeps stale values, such as an InfiniBand LID on a port that turned RoCE under the same name |
| `ib` re-applies its values after every render | No record | A window after each render in which consumers read boot values; every runtime writer must hook every render |

Writers change only existing runtime files, in place with a single write,
after every simulator has staged: running consumers see the tree through an
overlay ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)), and a
rename would leave them on the old file. The record lives outside `sys/`, so a
restart keeps values.

#### D4. Front-end NICs

Front-end NICs, e.g. `gb300`'s BlueField-3 and `vrnvl72`'s BlueField-4, are
real devices on the tray, but MEP-0014 scopes the front-end network out.

| Option | Pros | Cons |
|---|---|---|
| **Render the devices; no LLDP neighbor, fabric or faults in M1** | The node shows the NICs it really has (MEP-0016); Topograph drops them, so the mapping covers scale-out NICs only; one rule for every profile | A real node would have a neighbor on them |
| Render them with a neighbor | Faithful | Topograph publishes them, with their NUMA-node GPUs; the expected mapping must model a network M1 doesn't cover |
| Don't render them | Simplest output | The node misreports its hardware; InfiniBand counts differ from captures |

#### D5. PCI addresses on a host that uses the same domain

PCI addresses come from firmware and hardware: identical nodes show the same
ones, and the `gb300` captures match NVIDIA's GPUDirect guide. Docker Desktop
and most Linux hosts use domain 0000, which is also a `gb300` NIC domain. In an
overlay the mock entry wins on the same address, hiding a host device.

| Option | Pros | Cons |
|---|---|---|
| **Keep the captured addresses; if the host uses a declared domain at all, move that whole domain to a free one, the same way on every surface, and report it** ([#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470)) | Configs copied from real nodes keep working; relations (hierarchy, pairing) are unchanged; host devices stay visible | Interface names derived from the address change with it; every surface must apply the same mapping |
| Always use synthetic domains | No clash logic | Breaks configs and expectations copied from real nodes |
| Hide the host's functions | Captured addresses everywhere | Contradicts "real devices first" ([#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450)); breaks host consumers |
| Move single clashing devices | Smallest change | Breaks the hierarchy and the domains GPUs share with Data Direct functions |

How the move works:

| Choice | Chosen | Why not the others |
|---|---|---|
| Where | **A `pcidomain` enricher, first in the agent's chain, rewrites every address, the derived interface names and their references, and mock NVML's engine config.** No simulator changes | The control plane can't see the host's `/sys`; translating at render time needs about eight writers to agree |
| Trigger | **The host uses the domain at all** | With a clash-only rule, two `pci0000:00` roots merge in an overlay, and DRA gives a host NIC and a simulated NIC the same `pcieRoot` |
| When | **On nodes with [network surfaces](#d19-one-rule-for-which-nodes-get-the-surfaces) or configured [PCI discovery](#d13-which-containers-get-the-simulated-surfaces)** | Both views merge host and simulated roots. Enabling NRI alone leaves GPU-only addresses unchanged. |

The new domain is the lowest four-hex-digit one that the host doesn't use,
the profile doesn't declare, and that keeps every derived interface name
within 15 characters (an offset or hash doesn't: `enP4096p3s0f0np0` is 16).
On Docker Desktop and x86 hosts, `gb300`'s `0000` becomes `0001`. The choice
is kept across restarts in `pci-domains.yaml` and made again only when the
declaration changes: a running node is never renumbered, so a host device added
later is seen after the agent restarts. With no free domain, `pci-domains`
degrades ([D21](#d21-health-reporting)) and the rest is rendered. A host
Mellanox NIC in a declared domain is only a note: after the move it sits in
another domain, pairing goes only through declared switch ports and the VPD
`V3` key, and degrading would flag healthy nodes on every host with a
ConnectX card. The e2e applies the recorded moves to its fixed address tables
([D27](#d27-expected-nic-addresses-in-the-e2e)).

### Ethernet ports and LLDP

#### D6. Ethernet port mechanism

Topograph enumerates `class/net`, and drops any NIC without an LLDP neighbor.
dranet publishes the node's links as devices, and its default filter drops
every link of type `veth`, to hide pods' interfaces.

| Option | Pros | Cons |
|---|---|---|
| **A tap per port, with the declared name, MAC and Mokka's alias; the agent holds its file descriptor for the port's life** | Delivers frames, so LLDP works; real carrier and netlink events, and a carrier change is a cable pull; netlink reports type `tuntap`, which dranet's default filter keeps; the kernel deletes the tap when the descriptor closes, in whichever namespace it is | Mokka creates kernel objects; Multus macvlan or ipvlan on them could reach other pods on the node; the agent reads what each port transmits |
| A veth pair per port, the far end in an agent-held namespace | Delivers frames; real carrier and netlink events | dranet's default filter drops every port, so a GPU-and-NIC claim on Ethernet needs users to change dranet's configuration |
| A `dummy` link per port | Simple; real netlink link | Doesn't deliver frames: no LLDP |
| Files only, no kernel link | No kernel objects | Netlink consumers (the RDMA plugin's `LinkByName`, dranet) find nothing |

The descriptor is the tap's far end: what the agent writes to it the port
receives, and what the port transmits the agent reads from it and drops, so
nothing piles up in the tap's queue. A read that finds the tap deleted, as
when the namespace it was moved into goes, tells the agent to create the port
again. A tap moved into another namespace keeps its name, MAC and alias but
arrives down, and the kernel refuses frames to it until it is set up there;
the agent takes that as the port's state, not a fault. A new tap's
operational state reads `unknown`, and dranet publishes it as
`dra.net/state`, so the agent turns the carrier off and on once after
creating it, which makes it `up` and keeps it `up` across moves. The agent
recognises its ports by the alias, by the type, and by the descriptors it
holds: a link with the alias that it doesn't hold, such as a veth left by an
agent from before taps, is replaced.

#### D7. Who owns the node's network objects

The taps, the LLDP frames, `lldpd` and the live-ports
file are the first network objects and the first third-party daemon Mokka
creates.

| Option | Pros | Cons |
|---|---|---|
| **A new simulator, `netdev`, owns the taps, the frame sender, `lldpd` and the live-ports file** | One owner for objects with a lifecycle (create, delete, link down for faults in M4, move into a pod in M3); fits the agent's `Simulator` and `Daemon` interfaces; `pcibus` stays a file renderer | One more simulator; it and `pcibus` must take interface names from the same `State.NICs` |
| `pcibus` | No new simulator | One simulator both renders files and owns live kernel objects and a daemon |
| `ib` | Already runs a daemon | `ib` is InfiniBand-specific; Ethernet ports aren't RDMA devices |

`netdev` works over netlink and supervises `lldpd` as a `Daemon`; its `netdev`
component reports the ports it couldn't create, and its `lldp` component
reports ready when every scale-out port has a neighbor
([D21](#d21-health-reporting)). `pcibus` renders the netdevs' entries in
Mokka's own tree, with their `device` and class links; `netdev` owns the live
interfaces that `ip link` and netlink show. The live-ports file
(`network/ports` under the agent's host path) lists each port whose tap
is in the node's network namespace, with its function and peer; it is the contract with the NRI plugin and
changes in place with a single write.

#### D8. Who sends the switch side of LLDP

| Option | Pros | Cons |
|---|---|---|
| **The node agent writes the switch's frames to each tap's descriptor, every 30 s, TTL 120, and at once when a port comes up in the node's namespace** | One `lldpd` per node and no new component; names are data, so they follow a fabric revision without restarts | Mokka builds the frames, so their fidelity rests on a comparison with a real or emulated switch; the agent owns teardown |
| One `lldpd` per stand-in switch in its own namespace | Frames from a real implementation; teardown by construction | A daemon per switch on every node, scale tests included; renaming means restarting |
| A fake `lldpd` socket | No links needed | The socket speaks `lldpd`'s internal format, which changes between releases |
| Emulated switches (containerlab and similar) | Real switch software | Heavy; cross-node wiring; belongs with the data path |
| A Topograph switch source without LLDP | No Mokka work | Skips the path real clusters use |

A tap's far end is its descriptor, not a link, so a node's own `lldpd` can't
send on it, and SIGKILL, a crash or an uninstall leave no links, because the
kernel deletes each tap when its descriptor closes. A port in a pod hears its
switch at the next announcement after the pod sets it up.

#### D9. The node's `lldpd`

`lldpcli` 1.0.18 against `lldpd` 1.0.23 returns an empty list with exit 0, and
against 1.0.16 (Debian bookworm) fails to decode; Topograph reads both as "no
neighbors".

| Option | Pros | Cons |
|---|---|---|
| **`lldpd` 1.0.18 in the agent image, with a Mokka-owned socket** | Matches Topograph's `lldpcli` (Ubuntu 24.04); no new image; non-root readers use `supplementalGroups` | Mokka builds and pins a package; the release becomes a documented contract |
| A separate `lldpd` image on Ubuntu 24.04 | Distro package | A second image and DaemonSet |
| bookworm's packaged 1.0.16 | No build | Silently incompatible with Topograph |
| The distro default socket `/run/lldpd.socket` or `/run/lldpd/` | Topograph's default | Clashes with a node's own `lldpd`; `/run/lldpd/` is Debian's chroot; mounting the parent exposes runtime sockets |

Mokka builds 1.0.18 from Debian trixie's source package on the agent's
`bookworm-slim` base, without SNMP or XML. The socket is
`/run/nvml-mock/lldpd/lldpd.socket`, mode 0660 with a configurable group, and
`-I` limits `lldpd` to Mokka's links. A node that already runs its own `lldpd`
keeps it; it also sees the stand-in neighbors.

The `lldp` component is ready only when Mokka's `lldpd` lists a named neighbor
on every scale-out port, because Topograph waits a full refresh interval (10
minutes by default) after a partial read. Front-end ports have no neighbor
([D4](#d4-front-end-nics)) and don't count. A not-ready LLDP check never fails
the agent or blocks GPUs.

#### D10. Stand-in switch names

| Option | Pros | Cons |
|---|---|---|
| **A per-port peer field (switch name and switch port) in `State.NICs`, filled by a stand-in: one leaf per plane, the same names on every node** | Looks like one rack on shared leaves, closest to a real rack; the generated fabric fills the same field with no change to `netdev` | Not a real fabric: every node claims the same switch port numbers. Unique ports per node need a node index that file mode doesn't have |
| Names unique per node | Never wrong about sharing | Every node looks like it has private switches |
| Peers computed inside `netdev` | No new state field | The fabric has to change `netdev`; the live-ports file and the e2e can't read the peer from the state |

The stand-in names the leaf `leaf-plane<K>`, with K from the port's physical
port name `pK`, and the switch port `swp<slot+1>`; front-end ports get no
peer. The generated fabric (M5) fills the field with MEP-0015's rail and
plane names.

#### D11. Link lifecycle across agent restarts

A consumer's per-port overlay ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys))
is bound to the kernel's directory for that tap, so it only survives while
the tap does.

| Option | Pros | Cons |
|---|---|---|
| **Ports die with the agent: the kernel deletes each tap when the agent's descriptor closes, and the agent re-creates them on start. A clean stop sends TTL 0; `lldpd` and the frame sender restart with the agent** | No links or processes are ever left behind, SIGKILL included; no RBAC change; no restart-vs-uninstall logic | A running consumer loses all its `device` links when the agent restarts or is upgraded, until the consumer restarts; a consumer created while the agent is down isn't served |
| Ports persist: persistent taps tagged with Mokka's alias; on start the agent adopts what matches | Same interface indexes and `device` links across restarts | The agent must tell a restart from an uninstall by reading its own DaemonSet on SIGTERM, which needs RBAC `get daemonsets`; after a SIGKILL during an uninstall, links stay until the next install |

The simpler lifecycle fits short-lived test clusters, and its cost is made
visible:
- selected node daemons must be restarted after an agent restart or upgrade,
  and the user docs say so;
- the NRI plugin lists the running selected containers whose ports were
  re-created after they started, and the agent raises a `SysOverlayStalePorts`
  Warning Event naming them;
- two node pods on one node would replace each other's ports, so the chart
  refuses `updateStrategy.rollingUpdate.maxSurge` on nodes with NIC slots
  while the gate is on.

After a SIGKILL, a stale `lldpd` socket costs Topograph one failed refresh; it
keeps its previous record and succeeds on the next one.

#### D12. Ports re-created between reconciles

`netdev` re-creates a lost port and rewrites the live-ports file outside any
reconcile, while `sys-overlay` links ports only during Apply.

| Option | Pros | Cons |
|---|---|---|
| **`netdev` tells the agent after it changes the live-ports file, and the agent has `sys-overlay` link the ports again, between reconciles and without the staging lock. `sys-overlay` also reports a listed but unlinked port as `ok: false` and retries** | No new watcher; NRI keeps deciding while the port moves; the degraded state is visible | A second trigger beside the agent's requeue |
| `netdev` requeues the agent, so `sys-overlay` links the port on the next reconcile | Uses the agent's existing trigger | A whole restage under the staging lock per port change. A DRA driver moves a port for every claim, while the claiming pod's containers are created, and NRI leaves them unmodified once the restage outlasts its wait |
| `sys-overlay` watches the ports file | Reacts at once | A second trigger path and a watcher to test |
| Only report it degraded | Least code | Needs a restart to recover |

This covers pods created after the port came back; running consumers still
need a restart ([D11](#d11-link-lifecycle-across-agent-restarts)).

### Delivery to node daemons

#### D13. Which containers get the simulated surfaces

| Option | Pros | Cons |
|---|---|---|
| **Opt in: a container that mounts the node's `/sys` via hostPath AND carries `nvml-mock.nvidia.com/host-sys: "true"` or matches a selector in `nri.hostSys.podSelectors`** | GPU-only users see no change; one rule for sysfs and procfs; the selector covers charts that can't add labels (Topograph doesn't render `podLabels`; the e2e selects `app.kubernetes.io/name: node-data-broker`) | Users must opt each consumer in |
| Any container with a hostPath `/sys` | Like a real node: no opt-in | NFD labels every NIC-declaring node `pci-15b3.present` for GPU-only users |
| Every container (MEP-0005 draft) | Matches a real node for kernel state | A hook on every container creation; doesn't cover hostPath `/sys` |

**PCI discovery amendment.** A separate list, `nri.hostSys.pciDiscovery.podSelectors`,
selects eligible containers in a pod for discovery through their own `/sys`.
It requires neither a hostPath nor NIC slots. The existing hostPath rule
takes precedence when both apply. The new rule uses only the shared layer's
`devices` and `bus/pci/devices` views. It leaves explicit mounts intact and
adds no driver bindings, network classes or procfs hook. Only selectors
enable this rule. Its boot marker is independent of the network marker so
restaging PCI discovery cannot interrupt node daemon startup.

The selectors are empty by default, and the label set to `"false"` keeps a pod
out even when a selector matches it. `kube-system` and Mokka's own pods are
always excluded, as in MEP-0005. The agent reads the real host `/sys`, for
example to pick a free PCI domain
([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)), so it must not
get the merged view.

A selector can't be empty or made only of `NotIn` and `DoesNotExist` terms: it
needs a `matchLabels` entry or an `In` or `Exists` expression. The chart's
schema refuses one that doesn't. One set outside the chart is dropped with a
Warn log, while the other selectors and the label still apply, and the NRI
plugin's `/readyz` names it in a `host-sys-pod-selectors` component that never
fails the probe.

#### D14. Merging simulated entries into a hostPath `/sys`

A tap's kernel entry is `devices/virtual/net/<if>` with no `device` link, and
the node's own entries must stay live.

| Option | Pros | Cons |
|---|---|---|
| **"Ports" mode: overlay Mokka's layer on the PCI tree, bind each of the node's own top-level entries back, and add one small overlay per simulated port for its `device` link** | Host devices stay on the kernel's sysfs and never go stale; NFD keeps all host labels; no agent refresh loop | 3 to 6 mounts, plus one per node entry of `/sys/devices` (8 on Docker Desktop, 14 on a CI runner, 33 on a GB300 node, 37 on a Vera Rubin node, over 100 on an x86 server with Intel uncore PMUs) and one per port, per consumer; a port re-created after the consumer started has no `device` link until it restarts ([D11](#d11-link-lifecycle-across-agent-restarts)); a port's entry under its PF, where `class/net/<if>` leads, is static, so its `operstate` reads `up` after a carrier loss; a node link under `class/net` deleted and re-created under the same name reads `Stale file handle` until the consumer restarts ([D15](#d15-simulated-rdma-devices-in-sysclass)) |
| One overlay over all of `/sys/devices` | Two mounts | A host netdev deleted and re-created under the same name returns `Stale file handle` |
| Replace `class/net` with an agent-kept link directory | Follows new ports live | Loses regular files such as `bonding_masters`; needs a netlink watcher |
| Per-entry bind mounts for the simulated tree too, with no overlay | Works without overlayfs | Many more mounts, even on a small VM; a refresh loop; new ports unseen until restaged |
| Overmount the node's own `/sys` | No NRI work | Changes every pod on the node; a static copy misses new links |

Mokka's layer is overlaid on `devices`, `bus/pci/devices` and
`bus/pci/drivers`, with one entry per simulated port, on
`class/infiniband` and `class/infiniband_verbs` where the node has them, and
on `class/net` where the node has simulated ports
([D15](#d15-simulated-rdma-devices-in-sysclass)). Every top-level entry of
the node's `/sys/devices` that the layer does not have, `virtual` included, is
bound back over the `devices` overlay, so only the simulated root complexes
sit behind it. The binds are recursive, so the NUMA tree mounted at
`devices/system/node` shows through `system` and matches the one `bus/node`
links to. A consumer
reaches a simulated RDMA device through its PF,
`bus/pci/devices/<bdf>/infiniband/<name>`, which is the path Topograph and
`rdma_topo` read, or by name in `class/infiniband`.

The agent emits overlays only after probing that the kernel accepts sysfs as
an overlay lower layer, and treats an interface as a simulated port only while
its tap exists and carries `netdev`'s alias. It changes layer files in place,
not by rename, keeps the layer when it stops and updates it in place on the
next start, because an overlay over sysfs keeps serving the old content of a
lower entry that was deleted and re-created. It empties the layer only when
the node stops serving it (gate off, or no NIC slots); an uninstall leaves it
([Goals](#goals)).

#### D15. Simulated RDMA devices in `/sys/class`

Without class overlays, a selected pod sees the host's RDMA devices in
`class/infiniband` and `class/infiniband_verbs` (a real `mlx5_0` on a host with
a ConnectX card), or none, and reaches the simulated ones only by PCI path.

| Option | Pros | Cons |
|---|---|---|
| **Merge `class/infiniband`, `class/infiniband_verbs` and `class/infiniband_mad` into the pod's view; the simulated entry wins a name clash, which is reported** | A pod sees the same RDMA devices as a direct reader of the rendered tree; tools that start from `class/infiniband` work | Up to three more overlays; the renderer must write the class links |
| Keep `/sys/class` the node's; document the PCI path | No work | Pods see the host's RDMA devices, or none, under the class names |
| Number simulated devices after the host's | No clash | Stops matching the capture |

A clash is a note, not a degradation: `sys-overlay` stays `ok: true` with the clashing names in
its reason, plus a `SysOverlayRDMANameClash` Warning Event. The pod is meant to
see the simulated node, the host device stays reachable by its PCI path, and
GitHub's hosted runners and Azure VMs carry a real `mlx5_0` and `uverbs0`.
`class/infiniband_mad` is merged the same way, as `ib` renders it: a DRA
driver such as dranet finds a device's `umadN` (and `issmN`, on an InfiniBand
port without planes) there
([D30](#d30-rdma-device-files)).

`class/net` is merged too. The kernel links a tap's `class/net/<if>` into
`devices/virtual/net/<if>`, and dranet ties an interface to its PCI device
through that link's target, one level, without reading `device`, so it
would publish each simulated port as a virtual device with no PCI address,
`pcieRoot` or NUMA node. In Mokka's layer each
simulated port's entry is a link into its PF's `net/<if>` in the simulated
tree, as on a physical NIC, with the node's own links below. The overlay sits
on the `class/net` directory, not on each port, and the links lead through
the `devices` overlay. A port keeps its link while it is not on the node, in
a pod or with the agent down: an overlay keeps what it looked up, so a link
added once the port is back would lose to the kernel's for a consumer that
looked the port up as it returned, as dranet does on the netlink event. Such
a port stays listed, with its static files, while netlink doesn't have it.
The node's own links stay listed live, but one a pod looked up and the node
then deleted reads `stale file handle` there, even after a link of the same
name returns, until the pod restarts.

An overlay needs the class directory to exist on the node, and sysfs refuses
`mkdir`, so the agent loads the modules that create it
([D16](#d16-loading-the-rdma-core-modules)). Where the directory is still
missing, as on Docker Desktop, whose kernel has no RDMA support, `/sys/class`
is the only mount point:

| Option | Pros | Cons |
|---|---|---|
| **Overlay the layer's `class` over `/sys/class` and bind each of the node's own classes back over it, as for `devices` ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)); the layer also carries the class files of a class the node lacks, such as `infiniband_verbs/abi_version`** | dranet finds the classes on any host, and so does libibverbs where the kernel has no RDMA netlink to list devices by, as on Docker Desktop; only the missing classes sit behind the overlay, so no node entry goes stale | One bind per class of the node without an overlay of its own (36 besides `net` on Docker Desktop), only on such a node |
| Overlay `/sys/class` without the binds | Two mounts | Every node class behind the overlay: a link deleted and re-created reads `Stale file handle` |
| No class overlay; pods reach the devices by their PCI path | No mounts | dranet and libibverbs find no RDMA class, so no device files and no verbs devices |

`sys-overlay` reads `ok: true` with a note that names the missing classes
and why.

#### D16. Loading the RDMA core modules

`/sys/class/infiniband`, `/sys/class/infiniband_verbs` and
`/sys/class/infiniband_mad` exist only once the kernel has loaded `ib_core`,
`ib_uverbs` and `ib_umad`. GitHub's hosted runners have them
(Azure attaches a Mellanox VF); most Linux hosts without RDMA hardware don't.
The modules need no hardware.

| Option | Pros | Cons |
|---|---|---|
| **The node agent loads `ib_core`, `ib_uverbs` and `ib_umad` where the kernel lacks the class directories, and never unloads them; a chart value turns it off** | Full class view on any stock Linux host with no setup; the same result on CI and dev hosts | Mokka changes the host kernel's state, and the modules stay after uninstall (documented): other software may use them, and an idle module costs nothing |
| Document a manual `modprobe` | Mokka never touches the kernel | Every user must know and run it; most won't, and fidelity silently drops |

The agent loads them before it reports ready, on a node with the network
surfaces and simulated RDMA devices. It is already privileged; the chart
mounts the node's `/lib/modules` into it read-only. The chart value
`nodeAgent.rdmaModules.load` (default `true`) turns loading off; it applies
only where the NRI plugin serves a merged `/sys`. If loading fails (no RDMA in
the kernel, as on Docker Desktop, or modules blocked), the agent fails open:
selected containers get the class through the overlay of `/sys/class`
([D15](#d15-simulated-rdma-devices-in-sysclass)), and `sys-overlay`'s note
says which class is missing and why.

#### D17. GPU procfs for static Go readers

runc refuses spec mounts inside `/proc`, and `LD_PRELOAD` doesn't reach a
static Go binary.

| Option | Pros | Cons |
|---|---|---|
| **MEP-0005's hardened `createContainer` hook, mounting `/proc/driver` only, for containers selected by [D13](#d13-which-containers-get-the-simulated-surfaces)** | Reuses the design MEP-0005 proposes ([PR #916](https://github.com/NVIDIA/k8s-test-infra/pull/916)), with its threat model; small blast radius; MEP-0005 can later widen the same hook to every container | Narrower than MEP-0005's "every container"; a pod that needs only GPU UUIDs must still mount `/sys` (no M1 consumer does); verified on runc only |
| A plain hook | Simpler | Follows symlinks in the image; hides the host's own `/proc/driver` entries |
| A `cdi.k8s.io` pod annotation | Declarative, per pod | Doesn't inject a hook |
| MEP-0005 node-wide | Matches a real node | A hook on every container; its main motivation is gone since GPU Operator v26.7.3 reads `/sys/module/nvidia/initstate` |

The hook resolves paths inside the container (`openat2` with
`RESOLVE_IN_ROOT`, mounts through `/proc/self/fd`), binds `/proc/driver`
read-only with the host's own entries mirrored, and exits 0 on every path,
because a non-zero exit fails the container. Its wait for the agent's files
has its own deadline, shorter than the OCI timeout. A pod created while the
NRI plugin is down stays unserved until it restarts, as with every NRI
adjustment.

### Enablement and health

#### D18. How the network surfaces are enabled

| Option | Pros | Cons |
|---|---|---|
| **On for every profile with NIC slots; one beta gate, `NodeNetworkSurfaces`, on by default, turns all of it off** | The Topograph team needs no configuration; GPU-only profiles get no links or daemons; one kill switch, as `IMEXDownload` has | Domains move on hosts that use them ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)); one more gate to graduate |
| An alpha gate, off by default | Nothing new runs unless asked | The Topograph team must know to turn it on; no measured cost justifies it ([Appendix A](#lldp-over-veth)) |
| A chart value per profile | Fine-grained | Several switches for one behaviour; not how Mokka stages features |

"All of it" is the NIC tree, taps, `lldpd`, hostPath delivery, the procfs
hook and their domain move. PCI discovery can also require the same move
independently of this gate. One field decides which nodes get the network surfaces
([D19](#d19-one-rule-for-which-nodes-get-the-surfaces)), and GPU-only nodes
don't change ([D20](#d20-gpu-only-nodes)).

#### D19. One rule for which nodes get the surfaces

Decided with D18: the first enricher (`pcidomain`) sets
`State.NetworkSurfaces` once, true when the gate is on and NICs are declared
or kept, and every part reads that field and nothing else. Parts that read the
gate themselves, or keep their own rule, drift: "NICs declared", "declares NIC
slots" and "has NICs" disagree on a rejected declaration. A rejected
declaration with nothing kept leaves the surfaces on but empty, and the `nics`
component says why.

#### D20. GPU-only nodes

A GPU-only node keeps the captured addresses by default. With NRI enabled,
a nonempty PCI discovery selector list activates [D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)
on nodes with PCI topology before a matching pod starts. This choice is
node-wide because mock NVML and every sysfs view must agree. It creates
no network devices. Removing the selectors restores the default on the next
rollout. Restart consumers after either change to refresh their mounts and
any cached device addresses.

On a node with the
surfaces, every rendered PCI function, GPUs included, gets the kernel files
its consumers need (`config`, `modalias`, `uevent`, `subsystem`); GPU
functions get a `driver` link, since Topograph keeps only GPUs bound to
`nvidia`; `vpd` is owned by root with mode 0600, as the kernel has it. These
files, and the chart's network sysfs mount, follow
[D19](#d19-one-rule-for-which-nodes-get-the-surfaces)'s rule, so a GPU-only
node is the same with the gate on or off (an agent test,
`TestGPUOnlyNodeIsTheSameWithTheGateOnOrOff`, checks it). Giving them to
GPU-only profiles too would add files GPU-only users see; that is its own
change.

One change does reach GPU-only profiles, outside this rule: `nvidia-smi topo
-m` now reads each GPU pair's level from the profile
([#1433](https://github.com/NVIDIA/k8s-test-infra/issues/1433)), so on `b200`
and `l40s` GPU pairs on different NUMA nodes read `SYS` instead of `PIX`. `SYS`
is what the profiles declare and what a real cross-NUMA pair shows; the
release notes call it out.

#### D21. Health reporting

Every surface that can degrade reports it the same way, so fail-open never
means silent: a never-failing `/readyz` component and a Warning Event, besides
the log line.

| Component | Degrades when |
|---|---|
| `pci-domains` | No free domain ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)), with a Warning `PCIDomainClash` Event. Each move is recorded in `State.PCIDomains` and `pci-domains.yaml` and announced once by a Normal `PCIDomainRemapped` Event. A visible host Mellanox NIC is only a note, with a `HostNICVisible` Warning Event |
| `rdma-source` | Never; it reports `legacy` or `nic-slots` ([D2](#d2-legacy-infiniband-block)) |
| `netdev` | A declared port couldn't be created ([D6](#d6-ethernet-port-mechanism)) |
| `lldp` | `lldpd` isn't running, or a scale-out port has no named neighbor ([D9](#d9-the-nodes-lldpd)) |
| `sys-overlay` | The kernel refuses sysfs as an overlay lower layer, the layer couldn't be fully written, or a listed port has no `device` link yet ([D12](#d12-ports-re-created-between-reconciles)). A class-name clash is only a note ([D15](#d15-simulated-rdma-devices-in-sysclass)) |
| `procfs-hook` | The hook isn't installed, or timed out on a container ([D17](#d17-gpu-procfs-for-static-go-readers)) |

| Option | Pros | Cons |
|---|---|---|
| **All six are listed whether the surfaces are on or off: up is `ok: true`, degraded is `ok: false` with a `reason`, off is `ok: true` with reason `off: <why>`** | "Off" can't be confused with "not wired"; `rdma-source` stays the signal for which path runs, which matters most when the gate is off | GPU-only nodes list components they don't use |
| Components are absent when off | Smaller `/readyz` on GPU-only nodes | A missing component means either "off" or "broken wiring"; the legacy-path signal disappears exactly when that path runs |

The components appear after the first reconcile; a degraded one never fails
the overall probe, which still returns 200; `rdma-source` is never off.
`/readyz` also lists every simulator, such as `pcibus`, and the `nics`
component when the NIC declaration needs a note. The NRI plugin's own
`/readyz` adds `host-sys-pod-selectors` for a selector it had to drop
([D13](#d13-which-containers-get-the-simulated-surfaces)). All parts report on
one board ([D22](#d22-one-health-board)).

#### D22. One health board

Decided with D21: the agent builds one board, with `Set` and `Merge` and no
`Remove`, and gives it to each part as a required `Options.Board` that fails
construction on nil. With no private fallback, a dropped wiring line fails a
test, which lists the `/readyz` components after the first reconcile, instead
of silently removing a component from `/readyz`.

### Testing and CI

#### D23. `class/net/bonding_masters`

With the bonding module loaded, `bonding_masters` is a regular file, and
Topograph's enumeration fails every refresh with `ENOTDIR`.

| Option | Pros | Cons |
|---|---|---|
| **Raise it with Topograph; the e2e checks for the file first and fails with a clear message** | Fixes it for real clusters too; Mokka stays faithful | Kind nodes on Docker Desktop have the file, so local runs there fail until Topograph fixes it; GitHub-hosted runners don't load bonding |
| Hide `bonding_masters` from selected consumers | The e2e passes anywhere | Hides a real host file; masks a real bug |
| Unload the module in CI | The e2e passes | A CI workaround that hides the bug |

#### D24. `rdma_topo` in M1

Decided in [Non-Goals](#non-goals): `rdma_topo topology` runs in M1
([#995](https://github.com/NVIDIA/k8s-test-infra/issues/995)), on what M1
renders; `rdma_topo check` needs ACS capabilities and IOMMU groups, so it moves
to M2 with config space
([#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432)) instead of
pulling that work into M1. The e2e pins `rdma_topo` in the e2e tools image
(the `e2e-tools` stage of `deployments/nvml-mock/Dockerfile`).

#### D25. Topograph on `main`

Topograph's GPU-to-NIC mapping is an open PR
([dsx-ai-factory/topograph#676](https://github.com/dsx-ai-factory/topograph/pull/676))
that has renamed its API twice ([D26](#d26-pinning-topograph)).

| Option | Pros | Cons |
|---|---|---|
| **Nothing from Topograph's GPU-to-NIC PR (lock file, harness, CI job, docs) lands on `main` until it merges upstream, ideally in a release** | `main` depends only on released or merged upstream code; no churn from upstream renames | Topograph's acceptance isn't in `main`'s CI until its PR merges |
| Land the pinned e2e on `main` | CI proves the headline use case | An unmerged upstream PR in `main`'s CI; red jobs while it changes |

On `main`, `rdma_topo` checks the pairs in the rendered tree, and the NRI
`host-sys` specs check its delivery to node daemons ([Test plan](#test-plan)).
The Topograph e2e
([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)) runs on a
local Kind cluster and in a parked PR
([#1483](https://github.com/NVIDIA/k8s-test-infra/pull/1483)), and doesn't
gate M1.

#### D26. Pinning Topograph

Topograph's PR renamed its API twice (`NodeGPUNICRailMapping` →
`NodeGPUNICMapping` → `NodeNICTopology`).

| Option | Pros | Cons |
|---|---|---|
| **A lock file, `tests/e2e/topograph.lock.json`, with the commit and API names; expected pairs from a fixed table taken from the capture** | A rename is a one-file bump; the domain move doesn't break the table; the pairing is checked against hardware, not against Mokka's own input | Manual bumps while the PR is open; the table is per profile |
| Track the PR head | Always current | Breaks CI on every upstream push |
| Vendor Topograph | Offline builds | Large; stale |

The lock file lives in the parked PR and also pins the archive checksum and
the `lldpd` release. The pairing table comes from the GB300
capture, by NIC slot and GPU index (`nic0`→GPU 1, `nic1`→GPU 0, `nic2`→GPU 3,
`nic3`→GPU 2), so a wrong declaration fails the test. It lives on `main`
(`tests/e2e/go/gb300/tables.go`), where the `rdma_topo` e2e uses it.

#### D27. Expected NIC addresses in the e2e

| Option | Pros | Cons |
|---|---|---|
| **A fixed slot-to-PF address table from the capture, with only the domain moves the agent recorded applied** | A declaration that puts a NIC at another slot's address fails the test; the domain move still works | Another table per profile |
| Join by the agent's own resolver | No table | Swapping two NICs' addresses in the profile keeps the e2e green |

The table holds each slot's bus, device, function and declared domain. The
test applies the moves in `pci-domains.yaml` and joins Topograph's and
`rdma_topo`'s output by address. Switch names come from the stand-in rule as
literals.

#### D28. What CI checks on `vrnvl72`

On a tray where no NIC shares a PCIe switch with a GPU and there are no Data
Direct functions (e.g. `vrnvl72`), a GPU's nearest NICs are the NICs on its
NUMA node, not one NIC per GPU.

| Option | Pros | Cons |
|---|---|---|
| **Three checks: `nvidia-smi topo -m` against the capture, `rdma_topo topology` NUMA groups, and each NIC's RDMA device, netdev and LLDP neighbor** | Checks the tray's real locality against the capture; uses only released tools on `main` | Topograph's view of `vrnvl72` isn't on `main` until its PR merges |
| A fixed GPU-to-NIC pairing table, as for `gb300` | Same harness as `gb300` | The tray has no one-NIC-per-GPU pairing to check |
| Topograph's mapping on `main` | Checks the headline consumer | An unmerged upstream PR in `main`'s CI |

Every GPU and NIC cell, the legends and NUMA Affinity of `nvidia-smi topo -m`
are held to the captured `smi-topo-m.txt`, on `gb300` too
([#1433](https://github.com/NVIDIA/k8s-test-infra/issues/1433));
`rdma_topo topology` must report one NUMA group per NUMA node, each with 2
GPUs and 4 ConnectX-9
([#1541](https://github.com/NVIDIA/k8s-test-infra/issues/1541)); and each NIC
function's RDMA device, netdev and LLDP neighbor are pinned
([#1542](https://github.com/NVIDIA/k8s-test-infra/issues/1542)). Topograph's
view stays in the parked e2e ([D25](#d25-topograph-on-main)).

### The agent image

#### D29. rdma-core in the agent image

rdma-core 44 (Debian bookworm) predates ConnectX-9, which rdma-core first
lists in v54.0, so `ibv_devinfo` on a `vrnvl72` node would list only the
BlueField-4 devices. Tools that read `/sys` directly, such as Topograph and
`rdma_topo`, aren't affected.

| Option | Pros | Cons |
|---|---|---|
| **Build rdma-core 55.0 from source on bookworm, pinned, replacing the Debian packages** | Lists all 12 HCAs on the node and in bookworm and Ubuntu 22.04 pods; `gb300`'s `iblinkinfo`, `ibnetdiscover` and `sminfo` keep working; the image gets smaller | A new build stage; the mlx5 provider must be bundled with the injected tools, or pods list 0 HCAs |
| Build the latest release (66.0) the same way | Newest code; the e2e already pins `rdma_topo` v66.0 | From 56.0 on, libibmad sends SMPs only through a port with its subnet manager enabled, which on a multi-plane InfiniBand NIC is an SMI plane device Mokka doesn't render yet ([#1553](https://github.com/NVIDIA/k8s-test-infra/issues/1553)), so `gb300`'s SMP tools fail |
| Move the image to a Debian trixie base (rdma-core 56.1) | No build stage | The injected tools then need glibc 2.38 and fail in bookworm and Ubuntu 22.04 pods; the SMP tools fail as with 66.0; the image grows |

The build replaces the injected InfiniBand tools on every InfiniBand profile,
not only on `vrnvl72`, and a build check fails when any bundled object needs a
glibc newer than 2.35. Dropping Debian's `rdma-core` also drops udev's
hardware database, so `lspci` in the node pod prints some Mellanox names as
`Device [15b3:xxxx]`; IDs, addresses and drivers are unchanged.

### RDMA device files

#### D30. RDMA device files

A DRA driver such as dranet hands a pod that requests an RDMA device the
device's `/dev/infiniband/uverbsN`, `umadN`, `issmN` (an InfiniBand port
without planes only) and `rdma_cm`: it finds
their names through `class/infiniband_verbs` and `class/infiniband_mad`,
stats each file under its hostPath `/dev/infiniband`, and passes the major
and minor to the runtime, which accepts only character devices. A node with
its own RDMA device, such as a GitHub runner's Mellanox VF, has `uverbs0` at
231:192, and a simulated class entry wins a name clash in the merged `/sys`
([D15](#d15-simulated-rdma-devices-in-sysclass)).

| Option | Pros | Cons |
|---|---|---|
| **The agent makes them in its own `/var/lib/nvml-mock/dev/infiniband`, on major 120 (Linux's local and experimental range) with the kernel's minors, and the NRI plugin binds that directory over a selected container's hostPath `/dev/infiniband`** | A pod never gets a node device: no real RDMA device has the number, and the node's files are hidden in the driver's view; the node's `/dev` is untouched | `dev` numbers differ from a real node's 231 (counted as by design in the conformance causes); a container created before an agent restart keeps an empty directory; the RDMA shared device plugin, whose host paths the runtime resolves on the node, isn't served |
| The kernel's numbers, in the node's `/dev/infiniband` | Matches the capture; serves device plugins too | On a node with its own RDMA device, the name and number are taken: a pod that requests a simulated device gets the real one |
| Major 231 with minors the node doesn't use, from `/sys/dev/char` | Matches the capture's major | A device the node adds later can take the minor |

The agent makes them only where `/proc/devices` lists no character driver on
major 120, and fails open: the `ib` component of `/readyz` says why a node
has none. The files go with the rest of the class tree, when the agent stops
or the node stops simulating RDMA devices.

A privileged container, as dranet runs, also has each of the node's own
`/dev/infiniband` files in its spec, which the runtime creates after the
mounts; a name the bind lacks fails the container in the read-only bind, and
containerd/nri v0.12.5 ignores a plugin's removal of a device the runtime
added.

| Option | Pros | Cons |
|---|---|---|
| **The plugin asks the agent, over the pod's loopback, for a placeholder under each such name (120:129, no class entry), then binds** | The container sees the simulated files on any host, and none of the node's | A placeholder stays until the agent stops; a new listener in the node pod |
| No bind for such a container | Nothing new | dranet reads the simulated `/sys` and the node's files: no files for a simulated device, or a real one where a name matches |
| Remove the device from the spec in containerd/nri | No placeholders | Needs an upstream change and a containerd release |

Where the agent makes no placeholder, the container falls back to the node's
own `/sys` and files, with a warning: dranet also finds a device's name
through the simulated function's `infiniband` directory, so the simulated
devices beside the node's files would resolve to the node's.

### Host NICs in NIC slots

This amendment covers nodes that have ConnectX NICs of their own: a lab
machine, a cloud VM with a Mellanox VF, or a VM with emulated NICs. Before it,
such a node could only run the profile's simulated NICs beside its own, and
the domain move ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain))
took the host's domain away from the profile. With it, the user names, per
NIC slot, the host NIC that backs it, and Mokka renders only what the hardware
lacks around it: the GPUs, their PCIe tree and, on profiles that declare them,
the Data Direct functions that pair each NIC with its GPU.

#### D31. How a node's own NICs fill NIC slots

| Option | Pros | Cons |
|---|---|---|
| **An explicit list, `nics.hostNICs: [{slot, address}]`, one PCI device (`DDDD:BB:DD`, every function) per slot** | Deterministic; an error names the slot; the values document the intent; a node without it renders as before | The user must know the host's addresses |
| Detect: fill the slots with the host's Mellanox network devices in PCI order ([#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450)) | No input | Changes silently when the PCI order or the NIC count changes; a wrong order pairs NICs with the wrong GPUs and looks right |
| Values only: override `nics.slots` with the host's addresses and `V3` values | No Mokka change | The host's `V3`s copied by hand; the domain still moves; GPU containers see no NIC |

The `hostnic` enricher runs first in the agent's chain, before `pcidomain`. It
checks each binding: the slot exists, no other slot takes the device, and the
device is a Mellanox network controller (vendor `15b3`, class `02xx`). A
binding that fails leaves its slot empty and the others bound, and is reported
on the `host-nics` `/readyz` component, which never fails the probe, and as a
`HostNICBindingInvalid` Warning Event per slot and reason. A host NIC whose
VPD `V3` is missing or shared pairs by its slot's
([D34](#d34-a-bound-nic-whose-v3-is-missing-or-shared)).
Detection stays with #1450, on top of this code.

#### D32. What a bound slot renders

A host NIC is a host-owned surface: Mokka never renders, moves or writes
anything of it.

- The slot's network device is not rendered: no PCI functions, RDMA devices,
  netdevs, or switch and root ports only it used. The host's device, driver,
  netdevs, RDMA devices and LLDP stay as they are.
- The rest of the slot renders as declared. A Data Direct function takes the
  host NIC's VPD `V3`, so a consumer that pairs by `V3` pairs the host NIC
  with the slot's GPU, crosswise on `gb300` as on the real tray. On
  `vrnvl72` each ConnectX-9 slot is one network function with no Data Direct
  device, so a bound slot renders nothing: the host NIC carries the slot's
  NUMA node ([D33](#d33-a-bound-nics-numa-node)) and nothing pairs by `V3`.
- Declared domains only the dropped devices used no longer count for the move
  ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)), so on
  `gb300` the host keeps `0000`.
- The rendered PCI tree links the bound functions and their
  `class/infiniband` entries to the node's own root complex, so a GPU
  container served the tree finds them beside the GPUs. The tree replaces
  `/sys/devices` there, so the link points at
  `/run/nvml-mock/host-sys/devices`, where such a container gets the node's
  own `/sys/devices`, read-only. The renderer never writes or removes
  anything below such a link. The merged `/sys` and the PCI discovery view
  hold no copy of them: they show the node's own entries
  ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)), with the
  slot's NUMA node ([D33](#d33-a-bound-nics-numa-node)).

| Option for slots no binding names | Pros | Cons |
|---|---|---|
| **Rendered as nothing on a node that binds any** | No RDMA name, verbs minor or `/dev/infiniband` clash with the host's to solve | A host with fewer NICs than the profile shows fewer NICs |
| Rendered as declared next to the host's | Covers a partly equipped host | Needs simulated names and minors around the host's, and a bind of `/dev/infiniband` that doesn't hide the host's files ([D30](#d30-rdma-device-files)) |

Mixed nodes stay with
[#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450).

#### D33. A bound NIC's NUMA node

A VM with one NUMA node reports `numa_node = -1` for its NICs. DRA drivers
then publish no `resource.kubernetes.io/numaNode` for them, so a claim that
aligns a GPU and a NIC with `matchAttribute` on it never allocates, while
Mokka's GPUs carry the NUMA nodes their profile declares.

| Option | Pros | Cons |
|---|---|---|
| **Show the slot's declared `numaNode` as each bound function's `numa_node` in Mokka's `/sys` view: the agent stages one file per function beside the sysfs layer, and the NRI plugin binds it read-only over that file in the merged `/sys` and the PCI discovery view** | Reaches dranet, Topograph and the GPU DRA driver through the delivery they already use; the slot decides the value, no new setting; the kernel is untouched; the files stay under the node's hostPath after an uninstall until the next install's staging prunes them, and nothing binds them while the plugin is gone | Only selected containers see it; it applies when a container is created, so a consumer restarts after a change; a slot on a NUMA node the host lacks shows a node with no CPUs |
| Place the GPUs on the NIC's NUMA node (`-1`) or PCI root | No NIC-side change | A GPU without a NUMA node loses the attribute too; a shared root needs the domain move reversed, and no real tray has a GPU on its NIC's root |
| Write the kernel's `numa_node` (root can, for an online node or `-1`) | Every reader sees it | Changes and taints the host kernel, outlives an uninstall, and can't name a node the host lacks |

`pcieRoot` stays the host's: on the captured trays no GPU shares a PCI root
with a NIC's network function, so a claim on it stays pending, as on the
hardware. A function the plugin can't find, or without a `numa_node` file (a
kernel without `CONFIG_NUMA`), keeps the kernel's value, with a log line.

#### D34. A bound NIC whose `V3` is missing or shared

Consumers pair a NIC with its GPU by matching the NIC's VPD `V3` with a Data
Direct function's ([D32](#d32-what-a-bound-slot-renders)). Some hosts give
every NIC the same `V3`, for example emulated ConnectX NICs whose VPD is one
fixed image, and offer no way to set it per NIC. Every Data Direct function
then matches every bound NIC, and a consumer can't tell the pairs apart. A
NIC no binding names counts too: the merged `/sys` shows it with the same
`V3`, so a bound NIC that shares its `V3` only with it pairs both with one
GPU.

| Option | Pros | Cons |
|---|---|---|
| **The slot's simulated `V3` (the slot-path value a simulated NIC there has), in the Data Direct functions and in the NIC's `vpd` in Mokka's `/sys` view, for each bound NIC whose `V3` is missing or shared with another Mellanox network device of the host, bound or not** | No input; deterministic per node and slot; NICs with unique `V3`s untouched; the host's file is untouched; reuses D33's per-function files | Only selected containers see it, from their next start; the NIC shows a `V3` its firmware doesn't hold |
| An explicit `v3:` per binding in `nics.hostNICs` | The user picks the value | A chart value to keep compatible for a case Mokka can detect; the user must invent unique values and Mokka must still check them; still needs the `vpd` overlay to reach consumers |
| Keep the host's `V3` and report the ambiguity | No change | Pairing by `V3` stays broken on these hosts |
| Pair Data Direct functions by binding order only | No `vpd` change | Consumers pair by `V3`, not by Mokka's order |

The overlay `vpd` is the host's own bytes with only the `V3` value replaced
(or added before `RV` when the host has none), the resource lengths fixed and
the `RV` checksum recomputed, so the part number, serial number and other
keywords stay the host's. The node agent stages it per function beside
`numa_node` (D33), and the NRI plugin binds it the same way: the two files
are one mechanism with a record per function that lists the files to bind.
The node agent compares each bound NIC's `V3` with every Mellanox network
device the host lists (vendor `15b3`, class `02xx`); the functions of one
device count once. It fails open: if it can't list them, it compares the
bound NICs with each other; a NIC without a `vpd` file keeps no `V3` and
pairs with no GPU, and a slot that declares no `V3` keeps the host's, both
reported. Only slots that keep a Data Direct function pair by `V3`:
elsewhere, as on `vrnvl72`, a missing or shared `V3` is left as it is and
not reported.
`/readyz` `host-nics` and the `HostNICBound` Event name the slots that pair
by Mokka's `V3`.

### Test plan

- Unit tests per renderer package against rendered trees, including the
  crosswise `V3` pairing and every profile with NIC slots.
- Agent tests: on a GPU-only profile, the node is the same with the gate on or
  off ([D20](#d20-gpu-only-nodes)).
- Linux unit tests: ports and `lldpd` go away when the agent's descriptors and
  process do, SIGKILL included
  ([D11](#d11-link-lifecycle-across-agent-restarts)). That an uninstall leaves
  no links, namespaces or processes rests on the prototypes
  ([Appendix A](#lldp-over-veth), [taps](#ethernet-ports-as-taps)).
- The `rdma_topo` e2e on `gb300` (gate on, x86 GitHub-hosted runner whose
  host uses domain 0000): once `pcibus`, `pci-domains` and `rdma-source` are
  up, it runs `rdma_topo` on a copy of the node's rendered tree and checks
  pairs and NIC addresses against fixed tables, with any recorded move
  applied ([D26](#d26-pinning-topograph),
  [D27](#d27-expected-nic-addresses-in-the-e2e)). The `vrnvl72` checks
  ([D28](#d28-what-ci-checks-on-vrnvl72)) run alongside.
- The NRI e2e's `host-sys` specs, on the same kind of runner: selected node
  daemons see the merged `/sys` and `/proc/driver`, and other pods don't.
- The InfiniBand e2e on profiles with NIC slots and the gate on: sorted
  `ibstat -l` equals the sorted device names in `State.NICs` (6 on `gb300` by
  default: four ConnectX-8 on InfiniBand and one BlueField-3's two RoCE ports;
  18 in `eth-multiplane`), ACTIVE ports equal declared ports, and netdevs are
  the declared ones.
- The legacy path ([D2](#d2-legacy-infiniband-block)): the InfiniBand e2e and
  `ib` unit tests, unmodified, on profiles without NIC slots, and a `gb300`
  e2e leg with the gate off.
- The host NIC e2e on `gb300` and `vrnvl72` (`make e2e-host-nics`): fake
  ConnectX NICs (synthetic IDs, `numa_node` -1) laid over a Kind worker's
  `/sys` and bound to the slots, four two-function NICs on `gb300` and eight
  single-function ConnectX-9 NICs on `vrnvl72`. Every slot binds, no domain
  moves and nothing renders in `0000`; the unbound frontend slot and the
  bound slots' network devices render nothing; in the merged `/sys`, on
  `gb300`, each host port pairs with its slot's GPU by `V3`; the RDMA classes
  are the node's own, and each function shows its slot's NUMA node; dranet
  publishes it and a GPU + NIC claim on `numaNode` allocates; a binding to a
  missing device is reported and the others stay bound. With NICs that share
  one `V3`, on `gb300` each GPU pairs with exactly one NIC through its slot's
  `V3` and the node's own `vpd` files keep the shared one; on `vrnvl72` they
  bind as they are, with nothing reported
  ([D31](#d31-how-a-nodes-own-nics-fill-nic-slots)–[D34](#d34-a-bound-nic-whose-v3-is-missing-or-shared)).
- Off `main` ([D25](#d25-topograph-on-main)): the Topograph e2e checks every
  health component, then runs unmodified Topograph on Kind and checks pairs,
  NIC addresses and switch names against the fixed tables, a port flap, and
  front-end NICs absent. Topograph's `pkg/pcitopo` and mapping code also run
  against a rendered tree in Go tests at the pinned commit.

## Open Questions

Each of these waits on work outside M1.

### Topograph's `bonding_masters` fix

Local runs on Docker Desktop fail until Topograph handles a regular file in
`class/net` ([D23](#d23-classnetbonding_masters)).

### Persistent ports

Moving from ports that die with the agent to persistent ones
([D11](#d11-link-lifecycle-across-agent-restarts)) would change only the
agent's port code: make the taps persistent (`TUNSETPERSIST`), adopt them by
name and alias, and add the DaemonSet check and its RBAC. The live-ports file, the delivery and the frame sender
stay as they are.

### rdma-core 56 or later

Moving past rdma-core 55.0 ([D29](#d29-rdma-core-in-the-agent-image)) waits
for the SMI plane devices of
[#1553](https://github.com/NVIDIA/k8s-test-infra/issues/1553).

### One RDMA device per chip on Ethernet

Merging a chip's PFs into one RDMA device ([Non-Goals](#non-goals)) waits for
Mokka to answer the switch to multiport eswitch
([#1355](https://github.com/NVIDIA/k8s-test-infra/issues/1355)).

## Drawbacks

- Mokka creates kernel objects, runs a daemon and may load kernel modules
  ([D16](#d16-loading-the-rdma-core-modules)) on the node, which widens what
  an install can affect.
- Mokka builds LLDP frames itself, so their fidelity rests on a comparison
  with a real or emulated switch.
- The delivery rule needs each consumer opted in, unlike a real node.
- Running node daemons lose their port links when the agent restarts
  ([D11](#d11-link-lifecycle-across-agent-restarts)).

## Alternatives

Each decision lists its alternatives. Approaches rejected for M1 as a whole:

- **Ask Topograph for a test-only switch source**: skips the LLDP path real
  clusters use, so the test proves less.
- **Wait for the generated fabric (M5)**: the Topograph team wants to test
  now, and the node surfaces are needed either way.

## Appendix A: Validation

Eight throwaway prototypes tested the chosen options; their code is not
published. Unless noted, they ran on temporary Kind clusters (Kind v0.31.0,
node image v1.35.0, containerd 2.2.0, runc 1.2.9) on Docker Desktop, arm64,
kernel 6.12.65, with unmodified Topograph from
[dsx-ai-factory/topograph#676](https://github.com/dsx-ai-factory/topograph/pull/676)
at commit `c42edfd` and the `gb300` profile in `eth-multiplane` (16 scale-out
ports, 2 BlueField-3 front-end ports). Identifiers were synthetic.

### LLDP over veth

Backs [D6](#d6-ethernet-port-mechanism), [D8](#d8-who-sends-the-switch-side-of-lldp),
[D9](#d9-the-nodes-lldpd), [D10](#d10-stand-in-switch-names) and
[D18](#d18-how-the-network-surfaces-are-enabled).

- One `lldpd` 1.0.18 limited by `-I` to the veths gave a named neighbor on 18
  of 18 ports; a non-root reader shaped like Topograph's broker, with the
  socket's group in `supplementalGroups`, kept all 18 NICs with their switch
  names.
- The agent's `AF_PACKET` sender took 2 `lldpd` processes against 17 for one
  `lldpd` per switch; both used about 0.5 millicores idle and about 15 MB.
- Far ends in a namespace held only by the sender left no links after
  SIGTERM, SIGKILL or `kubectl delete ds`; far ends in the node's namespace
  left 36 links after a SIGKILL.
- Neighbors appeared within 1 s of the veths, dropped at once on a far-end
  link down, and expired after the 120 s TTL when frames stopped.
- `lldpcli` and `lldpd` 1.0.18 and 1.0.19 interoperate; 1.0.16 and 1.0.23 work
  with neither.

### Ethernet ports as taps

Backs [D6](#d6-ethernet-port-mechanism), [D8](#d8-who-sends-the-switch-side-of-lldp)
and [D11](#d11-link-lifecycle-across-agent-restarts). Run on kernel 6.12 with
`lldpd` 1.0.18 and `vishvananda/netlink` 1.3.1, dranet 1.5.0's version.

- A tap took the declared name, MAC and alias; netlink reported type `tuntap`,
  which dranet's default filter keeps; `lldpd` listed the switch from frames
  written to the descriptor.
- A new tap read operstate `unknown`; a carrier off and on made it `up` about
  a second later, and it stayed `up` across namespace moves.
- A move into another namespace took the tap down and kept its name, index,
  MAC and alias; writes failed with `EIO` until it was set up there, then
  arrived there.
- Closing the descriptor deleted the tap, also from another namespace and
  after a SIGKILL; `lldpd` dropped the port within a second.
- Four taps cost four descriptors and 0.03 % of a core in the prototype,
  which checked each tap every 5 s; the agent checks every second.

### NIC PCI tree, Data Direct and VPD

Backs [D1](#d1-who-renders-the-nic-sysfs-tree), [D2](#d2-legacy-infiniband-block),
[D4](#d4-front-end-nics) and [D24](#d24-rdma_topo-in-m1).

- Topograph's `pkg/pcitopo` and `pkg/addons/nictopology` put all 16
  ConnectX-8 interfaces in `data-direct` mode with the crosswise GPU, in both
  `eth-multiplane` and the InfiniBand default; `rdma_topo topology` gave the
  same four pairs.
- With the legacy block and `State.NICs` both rendered, Topograph's mapping
  aborted.
- Against a GB300 RoCE capture, every PCI identity, PCIe switch, GPU placement
  and Data Direct relation matched (683 checks).

### One renderer and runtime values

Backs [D1](#d1-who-renders-the-nic-sysfs-tree) and [D3](#d3-runtime-values-across-a-re-render).

- `ibstat`, `ibstatus`, `ibv_devinfo -l`, `ibv_devices`, `sminfo` and `ibping`
  ran on the single renderer's tree; the shims needed no change.
- Legacy profiles (`h100`, `gb200`) rendered byte-identical trees.
- A runtime LID, GID and counter survived a config change and an agent
  restart, and reset when the device's identity changed; skipping existing
  files kept an InfiniBand LID on a port that had turned RoCE.

### PCI domain remap

Backs [D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain).

- On Docker Desktop, domain `0000` moved to `0001`; no simulator changed, and
  Topograph, `rdma_topo`, mock NVML bus IDs and the DRA library's `pcieRoot`
  gave the declared pairs and roots.
- With the move undone, the comparison with the RoCE capture was
  byte-identical to a run without a move.
- Host and mock sharing a domain merged two `pci0000:00` roots in an overlay,
  and DRA gave a host NIC and a simulated NIC the same `pcieRoot`.

### Merged `/sys` and GPU procfs

Backs [D13](#d13-which-containers-get-the-simulated-surfaces),
[D14](#d14-merging-simulated-entries-into-a-hostpath-sys) and
[D17](#d17-gpu-procfs-for-static-go-readers).

- In "ports" mode, before `class/net` was merged, a pod's
  `/sys/class/net/<port>` kept the kernel's live attributes and gained a
  `device` link into the simulated tree, with a few mounts plus one per port
  against 2 + 21 bind mounts per entry.
- NFD kept all 53 host labels and added `pci-15b3.present` and
  `rdma.capable`; serving every hostPath `/sys` changed labels on GPU-only
  nodes.
- A non-root static Go reader got 0 of 4 GPU UUIDs from
  `/proc/driver/nvidia`, and 4 of 4 with the `createContainer` hook.

### Topograph harness

Backs [D23](#d23-classnetbonding_masters) and [D26](#d26-pinning-topograph).

- Topograph's chart, installed unchanged, published a correct
  `NodeNICTopology` for each chip's PF0, crosswise pairing and switch names
  included.
- Any unparseable PCI link, unreadable Mellanox VPD or regular file in
  `class/net` failed the whole refresh; the broker needs Pod Security
  `privileged`.

### Node integration and lifecycle

Backs [D7](#d7-who-owns-the-nodes-network-objects),
[D11](#d11-link-lifecycle-across-agent-restarts),
[D13](#d13-which-containers-get-the-simulated-surfaces) and
[D17](#d17-gpu-procfs-for-static-go-readers).

- With the LLDP, sysfs and procfs prototypes in one agent, Topograph published
  16 `data-direct` NICs with the crosswise pairs and `leaf-plane0` to
  `leaf-plane3`; a far-end link down dropped that NIC at the next refresh.
- With ports that die with the agent, neighbors and GPU UUIDs came back within
  seconds of a restart, but a running consumer lost all 18 `device` links
  until it restarted. Persistent ports kept them, at the cost of reading the
  agent's own DaemonSet on SIGTERM.
- The hardened hook kept the host's `/proc/driver/rtc`, mounted read-only, and
  let the container start when it hit its 2 s deadline; a hook that exits 1
  failed the container.
