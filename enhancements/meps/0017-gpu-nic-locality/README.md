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
  - [Test plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Appendix A: Validation](#appendix-a-validation)
<!-- /toc -->

## Summary

M1 makes a simulated node show its declared NICs to software that runs on the
node itself, not only to pods that opt in. The consumer it targets is
Topograph's GPU-to-NIC mapping
([NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676)), run
unchanged on a Kind node with the `gb300` profile and its NICs on Ethernet: it
must publish each scale-out NIC with its nearest GPU, including the crosswise
pairing of that tray, and the switch the NIC is cabled to. M1 also covers the
Vera Rubin profile, `vrnvl72`, whose GPUs pair with the NICs on their NUMA
node.

To get there, Mokka renders the NICs' PCI functions, Data Direct functions,
VPD, RDMA devices and network interfaces from the resolved NIC state
(`State.NICs`), creates a real link per Ethernet port, answers LLDP on each
link, and serves the result to selected node daemons that read the host's
`/sys` and `/proc`.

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
  [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676),
  publishes a correct mapping on a Kind `gb300` node in Ethernet configuration
  ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)). This check
  stays off `main` until that PR merges upstream
  ([D25](#d25-topograph-on-main)).
- `rdma_topo topology` reads the same tree and gives the same pairs
  ([#995](https://github.com/NVIDIA/k8s-test-infra/issues/995)).
- On `gb300` and `vrnvl72`, CI holds every GPU and NIC cell of
  `nvidia-smi topo -m` to the capture. On `vrnvl72` it also checks
  `rdma_topo topology`'s NUMA groups and each NIC's RDMA device, netdev and
  LLDP neighbor ([D28](#d28-what-ci-checks-on-vrnvl72)).
- GPU-only users see no change: their addresses, links and processes stay as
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
  generated config. The `ib_core` and `ib_uverbs` kernel modules the agent may
  load also stay loaded ([D16](#d16-loading-the-rdma-core-modules)).
- No failure in the NIC surfaces blocks GPUs or fails a container (fail open).

### Non-Goals

- InfiniBand neighbors and IPoIB interfaces (M3). LLDP is Ethernet only.
- NFD, the Network Operator, the RDMA device plugin and dranet (M2, M3).
- Switch names from a generated fabric (M5,
  [#1448](https://github.com/NVIDIA/k8s-test-infra/issues/1448)); M1 uses
  stand-ins.
- One RDMA device per NIC chip on Ethernet. M1 renders the driver's default,
  one RDMA device per PF. Real Ethernet clusters merge a chip's PFs into one
  RDMA device when cluster software switches the NIC to a multiport eswitch;
  Mokka answering that operation is
  [#1355](https://github.com/NVIDIA/k8s-test-infra/issues/1355) P2. Topograph
  then maps PFs 1–3 of each chip to `none` on a real cluster, while Mokka shows
  all four.
- The rendered-level check against captures
  ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)) and the
  `diff` undo of the domain move: M2.
- Driver reactions such as SR-IOV VFs on `sriov_numvfs` (MEP-0011,
  [PR #1223](https://github.com/NVIDIA/k8s-test-infra/pull/1223)).
- Control-plane mode; M1 is file mode.
- Each pod's own `/sys/class/net` (M3,
  [#1444](https://github.com/NVIDIA/k8s-test-infra/issues/1444)).
- `rdma_topo check`, which needs ACS capabilities and IOMMU groups (M2,
  [#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432)).

## Proposal

The node agent turns `State.NICs` into four things:

1. **A NIC sysfs tree**, rendered by one renderer next to the GPUs: root
   ports, the NIC's PCIe switch ports, network PFs, Data Direct functions in
   the GPUs' PCI domains, binary VPD with the `V3` key that pairs them, RDMA
   device directories on their PFs, netdev `device` links and class links.
2. **One veth per Ethernet port** in the node's network namespace, named
   after the declared netdev, with its far end in a namespace the agent holds.
3. **LLDP frames** that the agent writes on each far end, so the node's own
   `lldpd` (1.0.18, shipped in the agent image) lists one neighbor per port.
4. **Delivery** of the merged `/sys` and of `/proc/driver` to selected
   containers through the NRI plugin.

### User Stories

#### Story 1: Topograph's GPU-to-NIC mapping before the hardware

The Topograph team installs its chart, unchanged, on a Kind cluster running
Mokka with the `gb300` profile in Ethernet configuration. The broker publishes
a `NodeNICTopology` per node. Each scale-out NIC lists the GPU whose Data
Direct function shares its VPD `V3` key, across PCI domains as on the real
tray, and its stand-in switch. Taking a port down drops that NIC at the next
refresh.

#### Story 2: the network DRA team develops against realistic mappings (not tested in M1)

The SR-IOV DRA driver team reads the published mappings from simulated nodes
to build allocation logic for pairings that PCIe locality alone gets wrong.
M1 has no acceptance test for this, and stand-in switch names can't support
allocation across nodes; it becomes testable with the generated fabric (M5).

#### Story 3: a GPU-only user upgrades Mokka

A user who runs only GPU workloads upgrades. Their profile declares no NIC
slots, so no links or `lldpd` appear on the node, their NFD labels and
node_exporter metrics are unchanged, and their GPUs keep their PCI addresses
([D20](#d20-gpu-only-nodes)).

### Notes/Constraints/Caveats

- **Kernel files the consumers need**: on a node with NIC slots, every
  rendered PCI function, GPUs included, has `config` and `modalias`; GPU
  functions get a `driver` link in their own directory, since Topograph keeps
  only GPUs bound to `nvidia`; `vpd` is owned by root with mode 0600, as the
  kernel has it.
- **InfiniBand e2e counts on the new path** (profiles with NIC slots, gate
  on): sorted `ibstat -l` equals the sorted device names in `State.NICs` (6 on
  `gb300` by default: four ConnectX-8 on InfiniBand, two BlueField-3 on RoCE;
  18 in `eth-multiplane`), ACTIVE ports equal declared ports, and expected
  netdevs are the declared ones. The InfiniBand e2e for profiles without slots
  is unchanged.
- **Topograph gaps** that Mokka doesn't work around: Ethernet PFs without an
  RDMA device map to `none` on clusters whose software bonds the ports;
  `class/net/bonding_masters` fails every refresh
  ([D23](#d23-classnetbonding_masters)); an `lldpd`/`lldpcli` version mismatch
  returns an empty list with exit 0; one unreadable VPD fails the node; the
  broker needs Pod Security `privileged`, not `baseline`;
  `nodeDataBroker.podLabels` isn't rendered.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Mokka creates links and runs `lldpd` on real hosts | Only on profiles with NIC slots; a beta feature gate turns it off ([D18](#d18-how-the-network-surfaces-are-enabled)); links carry an alias and Mokka touches no other link; `lldpd` listens only on simulated ports |
| A mock PCI address hides a host device | Domain move ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)) |
| Rendering NICs breaks GPU consumers | GPU-only nodes don't change ([D20](#d20-gpu-only-nodes)); the legacy path keeps its code and CI job ([D2](#d2-legacy-infiniband-block)) |
| A consumer's `lldpcli` differs from Mokka's `lldpd` | Pinned release and a stated contract ([D9](#d9-the-nodes-lldpd)) |
| Topograph's API changes while its PR is open | Nothing from Topograph lands on `main` until it merges ([D25](#d25-topograph-on-main)); a lock file pins the commit and API names ([D26](#d26-pinning-topograph)) |
| A delivery failure blocks a container | The hook always exits 0; overlays are emitted only after a probe ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys)) |

## Design Details

### Decision summary

| # | Decision | Choice |
|---|---|---|
| | **Rendering the NIC tree** | |
| D1 | Who renders the NIC sysfs tree | One renderer from `State.NICs`; `ib` keeps the daemon and runtime values |
| D2 | Legacy `infiniband` block | One source per node: NIC slots with the gate on take the new path; every other node runs the legacy `ib` code unchanged |
| D3 | Runtime values across a re-render | Seed, then merge against a saved record of device identity |
| D4 | Front-end NICs | Rendered as devices, no LLDP neighbor |
| D5 | PCI addresses on a host that uses the same domain | Captured addresses; on nodes with NIC slots, move each declared domain the host uses to the lowest free one |
| | **Ethernet ports and LLDP** | |
| D6 | Ethernet port mechanism | A veth pair per port |
| D7 | Who owns the node's network objects | A node-agent simulator, `netdev` |
| D8 | Who sends the switch side of LLDP | The node agent, over `AF_PACKET` |
| D9 | The node's `lldpd` | 1.0.18 in the agent image, Mokka-owned socket |
| D10 | Stand-in switch names | A per-port peer field in `State.NICs`; one leaf per plane, shared by all nodes |
| D11 | Link lifecycle across agent restarts | Ports die with the agent and come back when it starts |
| D12 | Ports re-created between reconciles | `netdev` requeues; `sys-overlay` reports unlinked ports |
| | **Delivery to node daemons** | |
| D13 | Which containers get the simulated surfaces | hostPath `/sys` AND (Mokka label OR values selector) |
| D14 | Merging simulated entries into a hostPath `/sys` | "Ports" mode overlays |
| D15 | Simulated RDMA devices in `/sys/class` | Merge `class/infiniband` and `class/infiniband_verbs`; simulated wins a clash, reported |
| D16 | Loading the RDMA core modules | The agent loads `ib_core` and `ib_uverbs` where missing; a chart value turns it off |
| D17 | GPU procfs for static Go readers | MEP-0005's hardened hook, narrowed to `/proc/driver` and selected containers |
| | **Enablement and health** | |
| D18 | How the network surfaces are enabled | On for every profile with NIC slots; the beta gate `NodeNetworkSurfaces` turns them off |
| D19 | One rule for which nodes get the surfaces | `State.NetworkSurfaces`, set once by the first enricher |
| D20 | GPU-only nodes | Nothing changes |
| D21 | Health reporting | Six `/readyz` components, always listed; off reads `off: <why>` |
| D22 | One health board | One board, a required `Options.Board`, no fallbacks |
| | **Testing and CI** | |
| D23 | `class/net/bonding_masters` | Topograph fixes it; the e2e reports it clearly |
| D24 | `rdma_topo` in M1 | `topology` in M1; `check` in M2 |
| D25 | Topograph on `main` | Nothing from Topograph on `main` until its PR merges; `rdma_topo` proves the pairing on `main` |
| D26 | Pinning Topograph | A lock file with commit and API names; pairs from a fixed table |
| D27 | Expected NIC addresses in the e2e | A fixed slot-to-address table; only the recorded domain moves applied |
| D28 | What CI checks on `vrnvl72` | `nvidia-smi topo -m` against the capture, `rdma_topo topology` NUMA groups, and each NIC's RDMA device, netdev and LLDP neighbor |
| | **The agent image** | |
| D29 | rdma-core in the agent image | rdma-core 55.0 built from source on bookworm |

### Rendering the NIC tree

#### D1. Who renders the NIC sysfs tree

In Linux, `/sys/class/infiniband/mlx5_0` is a link to
`<PF>/infiniband/mlx5_0`: one tree, one probe order. Mokka's simulators run,
prune and re-render on their own, and the legacy `ib` simulator writes a
standalone tree.

| Option | Pros | Cons |
|---|---|---|
| **One renderer for the whole static tree; `ib` keeps the daemon, shims, device-class files and runtime values** | One list of devices, so PCI and class views can't drift; renders RDMA devices for RoCE nodes too | `ib` works on a shared root; needs a runtime-value contract ([D3](#d3-runtime-values-across-a-re-render)) |
| `pcibus` renders the PCI side, `ib` the class side | Smaller change to each simulator | Two writers of one tree: the same drift the prototype found between the legacy block and `State.NICs` |
| `ib` writes into the PCI tree; `pcibus` prunes around it | Keeps `ib`'s code | Ordering between simulators becomes a contract; pruning has to know `ib`'s entries |

Code layout on the new path ([D2](#d2-legacy-infiniband-block)):

| Package | Owns |
|---|---|
| `pcisysfs` | PCI functions and VPD |
| `nicsysfs` | One plan for RDMA devices, netdevs and class links, their boot attributes, and the runtime-value contract |
| `pcibus` | The one simulator that stages the whole tree |
| `ib` | `class/infiniband_mad`, the LID sweep, the `mock-ib` daemon, shims and tools |

There, `ib` touches the renderer's files only through `nicsysfs.WriteRuntime`,
works on the shared root, and derives the port GUID from GID 0 instead of a
`port_guid` file (which the kernel doesn't have); the shims read the shared
root unchanged. The `MOCK_IB` tier decides whether RDMA devices are shown, on
both paths; the path decides where they come from.

#### D2. Legacy `infiniband` block

The legacy block and `State.NICs` agree on nothing but names on `gb300`; with
both rendered, Topograph's mapping aborts and one name points at two NICs.

| Option | Pros | Cons |
|---|---|---|
| **One source per node: a node whose profile declares NIC slots, with the gate on ([D18](#d18-how-the-network-surfaces-are-enabled)), renders RDMA devices only from `State.NICs`; every other node runs the legacy `ib` code unchanged** | No mixed node; profiles without captures are unchanged; turning the gate off puts `gb300` and `vrnvl72` back on the legacy path; a node whose declaration fails open has no NICs instead of flipping back | InfiniBand port content comes from the state; the shims' root differs by node |
| Map legacy HCAs onto state PFs device by device | Smaller first step | In `eth-multiplane` it puts four InfiniBand devices on four Ethernet PFs of one ASIC and drops 14 declared devices |
| A temporary shape derived from the state | Old code keeps working | Rejected by MEP-0016: one model and link layer per node |

An enricher sets `State.RDMASource` once per reconcile: `nic-slots` when the
profile declares NIC slots and the gate is on, `legacy` otherwise. `pcibus`
and `ib` branch on that field alone. On the new path the profile's
`infiniband` block is ignored, and the agent logs that. Profiles with
InfiniBand but no NIC slots (`a100`, `b200`, `gb200`, `h100`) stay on
`legacy` whatever the gate says.

Keeping the legacy path working until it is retired
([#1429](https://github.com/NVIDIA/k8s-test-infra/issues/1429),
[#1269](https://github.com/NVIDIA/k8s-test-infra/issues/1269)):

- **Legacy code stays as is.** The new path is new code (`nicsysfs`, and a
  branch in `ib` taken only on new-path nodes); the legacy functions, their
  output directory (`<root>/ib`) and their tests don't change.
- **The gate is the switch**, not a separate chart value: off means Mokka
  before M1 on every node, `gb300` included.
- **The shims' root is chosen per node.** The agent records the path and the
  root in `State`; the NRI plugin sets `MOCK_IB_ROOT` from it for each
  container, so legacy nodes keep `<root>/ib`.
- **Signal:** a never-failing `rdma-source` component in `/readyz` (`legacy`
  or `nic-slots`), a log line at start and an `RDMASourceSelected` Event when
  it changes. CI keeps the InfiniBand e2e and `ib` unit tests, unmodified, on
  the legacy path.

#### D3. Runtime values across a re-render

A runtime value is one that a daemon or command sets after boot: a LID and a
GID, later port state and counters (M4, M6).

| Option | Pros | Cons |
|---|---|---|
| **The renderer seeds runtime files with boot values, and on each render merges them against a saved record of the device's identity and boot value: a value set at runtime stays while the device is the same, and resets when it changes** | Survives a config change, an agent restart and an unrelated NIC change; resets when a port changes link layer under the same name | A record to keep outside `sys/` |
| The renderer skips files that exist | Simplest | Kept an InfiniBand LID on a port that turned RoCE under the same name |
| `ib` re-applies its values after every render | No record | A window after each render in which consumers read boot values; every runtime writer must hook every render |

The contract:
- one table of runtime files (LID, GIDs; counters and port state come in M4
  and M6);
- writers write only existing files, in place with a single write, after
  every simulator has staged: the files sit under the tree that
  [D14](#d14-merging-simulated-entries-into-a-hostpath-sys) overlays into
  running consumers, and a rename would leave them on the old file;
- the record lives outside `sys/`, so a restart keeps values;
- runtime files leave with their device;
- each class directory has one owner per pass, since simulators stage
  concurrently.

#### D4. Front-end NICs

`gb300`'s BlueField-3 and `vrnvl72`'s BlueField-4 front-end NICs are real
devices on the tray, but MEP-0014 scopes the front-end network out.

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
| **Keep the captured addresses; if the host uses a declared domain, move that whole domain to a free one, the same way on every surface, and report it** ([#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470)) | Configs copied from real nodes keep working; relations (hierarchy, pairing) are unchanged; host devices stay visible | Interface names derived from the address change with it; every surface must apply the same mapping |
| Always use synthetic domains | No clash logic | Breaks configs and expectations copied from real nodes |
| Hide the host's functions | Captured addresses everywhere | Contradicts "real devices first" ([#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450)); breaks host consumers |
| Move single clashing devices | Smallest change | Breaks the hierarchy and the domains GPUs share with Data Direct functions |

How the move works:

| Choice | Chosen | Why not the others |
|---|---|---|
| Where | **A `pcidomain` enricher, first in the agent's chain, rewrites every address, the derived interface names and their references, and mock NVML's engine config.** No simulator changes | The control plane can't see the host's `/sys`; translating at render time needs about eight writers to agree |
| Free domain | **The lowest four-hex-digit domain the host doesn't use and the profile doesn't declare, that keeps every derived interface name within 15 characters**, kept across restarts in `pci-domains.yaml`. On Docker Desktop and x86 hosts, `0000` becomes `0001` | Offsets and hashes break names (`enP4096p3s0f0np0` is 16 characters) |
| Trigger | **The host uses the domain at all** | With a clash-only rule, two `pci0000:00` roots merge in an overlay, and DRA gives a host NIC and a simulated NIC the same `pcieRoot` |
| When | **Only on nodes with the network surfaces ([D19](#d19-one-rule-for-which-nodes-get-the-surfaces))**, where the merged `/sys` would otherwise mix host and mock entries in one domain | GPU-only nodes get no merged view, so their bus IDs, board IDs and DRA attributes keep the captured addresses |
| Reporting | **`State.PCIDomains`, a never-failing `pci-domains` component in `/readyz`, a Normal `PCIDomainRemapped` and Warning `PCIDomainClash` Events once per change, and `pci-domains.yaml`** | A log line alone hides the move |

Domains are chosen at start and when the declaration changes; an unchanged
resync doesn't rescan, so a host device added later is seen after the agent
restarts. A running node is never renumbered. With no free domain, the node
warns, `pci-domains` reads `ok: false` with the reason, and the rest is
rendered.

A host Mellanox NIC in a declared domain is only a note: `pci-domains` stays
`ok: true`, and a `HostNICVisible` Warning Event fires. Nothing joins a host
NIC to the simulated devices: after the move they sit in different domains,
and pairing goes only through declared switch ports and the VPD `V3` key.
Degrading on a host NIC would flag healthy nodes on every host with a
ConnectX card.

Tests and comparisons follow the move: the e2e applies the moves recorded in
`pci-domains.yaml` to fixed address tables
([D27](#d27-expected-nic-addresses-in-the-e2e)). Undoing the move for a
comparison with captures belongs with that comparison
([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359), M2):
`collect --mock` records `pci-domains.yaml`, and `diff nic` applies the
inverse map.

### Ethernet ports and LLDP

#### D6. Ethernet port mechanism

Topograph enumerates `class/net`, and drops any NIC without an LLDP neighbor.

| Option | Pros | Cons |
|---|---|---|
| **A veth pair per port; the node end carries the declared name and MAC, the far end sits in an agent-held namespace** | Delivers frames, so LLDP works; real carrier and netlink events; a far-end link down is a cable pull | Mokka creates kernel objects; Multus macvlan or ipvlan on them could reach other pods on the node |
| A `dummy` link per port | Simple; real netlink link | Doesn't deliver frames: no LLDP |
| Files only, no kernel link | No kernel objects | Netlink consumers (the RDMA plugin's `LinkByName`, dranet) find nothing |

#### D7. Who owns the node's network objects

The veths, the far-end namespace, the LLDP frames, `lldpd` and the live-ports
file are the first network objects and the first third-party daemon Mokka
creates.

| Option | Pros | Cons |
|---|---|---|
| **A new simulator, `netdev`: creates and deletes the veths and the far-end namespace over netlink, runs the frame sender and supervises `lldpd` as a `Daemon`, writes the live-ports file, and reports ready when every scale-out port has a neighbor** | One owner for objects with a lifecycle (create, delete, link down for faults in M4, move into a pod in M3); fits the agent's `Simulator` and `Daemon` interfaces; `pcibus` stays a file renderer | One more simulator; it and `pcibus` must take interface names from the same `State.NICs` |
| `pcibus` | No new simulator | One simulator both renders files and owns live kernel objects and a daemon |
| `ib` | Already runs a daemon | `ib` is InfiniBand-specific; Ethernet ports aren't RDMA devices |

`pcibus` renders the netdevs' entries in Mokka's own tree, with their
`device` and class links ([D1](#d1-who-renders-the-nic-sysfs-tree)); `netdev`
owns the live interfaces that `ip link` and netlink show.

The live-ports file, `network/ports` under the agent's host path, is the
contract between `netdev` and the NRI plugin: one line per port whose veth
exists, `<ifname> <mac> <function> <switch> <switch-port>`, with `-` for a
port without a neighbor. A line is added only after the veth exists and
removed before it is deleted, and the file is changed in place with a single
write. One shared Go type holds the format.

#### D8. Who sends the switch side of LLDP

| Option | Pros | Cons |
|---|---|---|
| **The node agent writes the switch's frames on each far end over `AF_PACKET`, every 30 s, TTL 120** | One `lldpd` per node and no new component; names are data, so they follow a fabric revision without restarts; 2 `lldpd` processes per node instead of 12 | Mokka builds the frames, so their fidelity rests on a comparison with a real or emulated switch; the agent owns teardown |
| One `lldpd` per stand-in switch in its own namespace | Frames from a real implementation; teardown by construction | A daemon per switch on every node, scale tests included; renaming means restarting |
| A fake `lldpd` socket | No links needed | The socket speaks `lldpd`'s internal format, which changes between releases |
| Emulated switches (containerlab and similar) | Real switch software | Heavy; cross-node wiring; belongs with the data path |
| A Topograph switch source without LLDP | No Mokka work | Skips the path real clusters use |

The far ends live in one namespace that the agent holds only by a file
descriptor. A node's own `lldpd` can't see them, and SIGKILL, a crash or an
uninstall leave no links, because the kernel removes them with the namespace.
Far ends in the node's own namespace fail next to a node's own `lldpd`: it
sends on them, Mokka's socket lists the node as a second neighbor, and
Topograph rejects every port.

#### D9. The node's `lldpd`

`lldpcli` 1.0.18 against `lldpd` 1.0.23 returns an empty list with exit 0, and
against 1.0.16 (Debian bookworm) fails to decode; Topograph reads both as "no
neighbors".

| Option | Pros | Cons |
|---|---|---|
| **`lldpd` 1.0.18, built from Debian trixie's source package on the agent's `bookworm-slim` base (about 2.2 MB with `libevent` and `libbsd`, no SNMP or XML), in the agent image; socket at `/run/nvml-mock/lldpd/lldpd.socket` with a configurable group and mode 0660; `-I` lists only Mokka's links** | Matches Topograph's `lldpcli` (Ubuntu 24.04); no new image; non-root readers use `supplementalGroups` | Mokka builds and pins a package; the release becomes a documented contract |
| A separate `lldpd` image on Ubuntu 24.04 | Distro package | A second image and DaemonSet |
| bookworm's packaged 1.0.16 | No build | Silently incompatible with Topograph |
| The distro default socket `/run/lldpd.socket` or `/run/lldpd/` | Topograph's default | Clashes with a node's own `lldpd`; `/run/lldpd/` is Debian's chroot; mounting the parent exposes runtime sockets |

A node that already runs its own `lldpd` keeps it: it also sees the stand-in
neighbors, and Mokka's `lldpd` is unaffected.

The agent reports LLDP ready only when Mokka's `lldpd` lists a named neighbor
on every scale-out port. Topograph waits a full refresh interval (10 minutes
by default) after a partial read, so a half-ready node is costly. Front-end
ports have no neighbor ([D4](#d4-front-end-nics)) and don't count. A not-ready
LLDP check never fails the agent or blocks GPUs.

#### D10. Stand-in switch names

| Option | Pros | Cons |
|---|---|---|
| **Each port's peer (switch name and switch port) is a field of the port in `State.NICs`, which `netdev` reads. A stand-in fills it: one leaf per plane, the same names on every node (`leaf-plane<K>`, K from the port's physical port name `pK`), switch port `swp<slot+1>`; front-end ports get no peer** | Looks like one rack on shared leaves, closest to a real rack; the generated fabric (M5, [#1448](https://github.com/NVIDIA/k8s-test-infra/issues/1448), with MEP-0015's rail and plane names) fills the same field with no change to `netdev` | Not a real fabric: every node claims the same switch port numbers. Unique ports per node need a node index that file mode doesn't have |
| Names unique per node | Never wrong about sharing | Every node looks like it has private switches |
| Peers computed inside `netdev` | No new state field | The fabric has to change `netdev`; the live-ports file and the e2e can't read the peer from the state |

#### D11. Link lifecycle across agent restarts

A consumer's per-port overlay ([D14](#d14-merging-simulated-entries-into-a-hostpath-sys))
is bound to the kernel's directory for that veth, so it only survives while
the veth does.

| Option | Pros | Cons |
|---|---|---|
| **Ports die with the agent: the kernel removes them with the agent-held namespace, and the agent re-creates them on start. A clean stop sends TTL 0; `lldpd` and the frame sender restart with the agent** | No links or processes are ever left behind, SIGKILL included; no RBAC change; no restart-vs-uninstall logic | A running consumer loses all its `device` links when the agent restarts or is upgraded, until the consumer restarts; a consumer created while the agent is down isn't served |
| Ports persist: far ends in a pinned namespace, node ends tagged with Mokka's alias; on start the agent adopts what matches | Same interface indexes and `device` links across restarts | The agent must tell a restart from an uninstall by reading its own DaemonSet on SIGTERM, which needs RBAC `get daemonsets`; after a SIGKILL during an uninstall, links stay until the next install |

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

Moving to persistence later changes only the agent's port code (pin the
namespace, adopt by alias, the DaemonSet check and its RBAC); the live-ports
file, the delivery and the frame sender stay as they are. After a SIGKILL, a
stale `lldpd` socket costs Topograph one failed refresh; it keeps its previous
record and succeeds on the next one.

#### D12. Ports re-created between reconciles

`netdev` re-creates a lost port and rewrites the live-ports file outside any
reconcile, while `sys-overlay` links ports only during Apply.

| Option | Pros | Cons |
|---|---|---|
| **`netdev` requeues the agent after it changes the live-ports file, so `sys-overlay` links the port on the next reconcile. `sys-overlay` also reports a listed but unlinked port as `ok: false` and retries** | Uses the agent's existing trigger; no new watcher; the degraded state is visible | A whole reconcile per port change, which is rare |
| `sys-overlay` watches the ports file | Reacts at once | A second trigger path and a watcher to test |
| Only report it degraded | Least code | Needs a restart to recover |

This covers pods created after the port came back; running consumers still
need a restart ([D11](#d11-link-lifecycle-across-agent-restarts)).

### Delivery to node daemons

#### D13. Which containers get the simulated surfaces

| Option | Pros | Cons |
|---|---|---|
| **A container that mounts the node's `/sys` via hostPath AND carries `nvml-mock.nvidia.com/host-sys: "true"` or matches a pod-label selector in chart values, `nri.hostSys.podSelectors` (empty by default). The label set to `"false"` keeps a pod out even when a selector matches it** | GPU-only users see no change; one rule for sysfs and procfs; the selector covers charts that can't add labels (Topograph doesn't render `podLabels`; the e2e selects `app.kubernetes.io/name: node-data-broker`) | Users must opt each consumer in |
| Any container with a hostPath `/sys` | Like a real node: no opt-in | NFD labels every NIC-declaring node `pci-15b3.present` for GPU-only users |
| Every container (MEP-0005 draft) | Matches a real node for kernel state | A hook on every container creation; doesn't cover hostPath `/sys` |

`kube-system` and Mokka's own pods are always excluded, as in MEP-0005
([PR #916](https://github.com/NVIDIA/k8s-test-infra/pull/916)). The agent reads
the real host `/sys`, for example to pick a free PCI domain
([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)), so it must not
get the merged view.

A selector must be bounded: it needs a `matchLabels` entry or an `In` or
`Exists` expression, so it can't select nearly every pod that mounts `/sys`.
The chart's schema refuses an unbounded or malformed selector. One set outside
the chart is dropped with a Warn log, the other selectors and the label still
apply, and the NRI plugin's `/readyz` names it in a `host-sys-pod-selectors`
component that never fails the probe.

#### D14. Merging simulated entries into a hostPath `/sys`

A veth's kernel entry is `devices/virtual/net/<if>` with no `device` link, and
the node's own entries must stay live.

| Option | Pros | Cons |
|---|---|---|
| **"Ports" mode: overlay Mokka's layer over `devices`, `bus/pci/devices` and `bus/pci/drivers`, bind the kernel's `devices/virtual` back, and add one small overlay per simulated port for its `device` link** | Host netdevs stay on the kernel's sysfs and never go stale; NFD keeps all host labels, node_exporter is unchanged; no agent refresh loop | 4 to 7 mounts plus one per port per consumer; a port re-created after the consumer started has no `device` link until it restarts ([D11](#d11-link-lifecycle-across-agent-restarts)) |
| One overlay over all of `/sys/devices` | Two mounts | A host netdev deleted and re-created under the same name returns `Stale file handle` |
| Replace `class/net` with an agent-kept link directory | Follows new ports live | Loses regular files such as `bonding_masters`; needs a netlink watcher |
| Per-entry bind mounts | Works without overlayfs | 2 + 21 mounts on a small VM; a refresh loop; new ports unseen until restaged |
| Overmount the node's own `/sys` | No NRI work | Changes every pod on the node; a static copy misses new links |

The merged `/sys` covers the PCI tree, the agent's driver directories, one
entry per simulated port, and `class/infiniband` and `class/infiniband_verbs`
where the node has them ([D15](#d15-simulated-rdma-devices-in-sysclass)).
Besides `devices/virtual`, the kernel's `devices/system/node` is bound back
where the node has one, so the NUMA tree a daemon reads matches the one
`bus/node` links to. `class/net` stays the kernel's: simulated ports are real
interfaces there. A consumer reaches a simulated RDMA device through its PF,
`bus/pci/devices/<bdf>/infiniband/<name>`, which is the path Topograph and
`rdma_topo` read, or by name in `class/infiniband`.

Agent rules:
- Probe that the kernel accepts sysfs as an overlay lower layer before
  emitting any overlay.
- List a port only while its veth exists, and treat an interface as a
  simulated port only if it carries `netdev`'s alias.
- Change layer files in place, not by rename.
- Keep the layer when the agent stops, and bring it up to date in place on the
  next start: an overlay over sysfs keeps serving the old content of a lower
  entry that was deleted and re-created.
- Empty the layer, keeping its top-level directories, only when the node stops
  serving it: the gate is off, or the profile has no NIC slots.
- `helm uninstall` leaves the layer in `/var/lib/nvml-mock`, like the agent's
  other files there.

#### D15. Simulated RDMA devices in `/sys/class`

Without class overlays, a selected pod sees the host's RDMA devices in
`class/infiniband` and `class/infiniband_verbs` (a real `mlx5_0` on a host with
a ConnectX card), or none, and reaches the simulated ones only by PCI path.

| Option | Pros | Cons |
|---|---|---|
| **Merge `class/infiniband` and `class/infiniband_verbs`: the renderer writes their links into the rendered tree, `sys-overlay` copies them, and the NRI plugin adds two overlays with the simulated layer on top. On a name clash the simulated entry wins; `sys-overlay` stays `ok: true` with the clashing names in its reason, plus a `SysOverlayRDMANameClash` Warning Event** | A pod sees the same RDMA devices as a direct reader of the rendered tree; tools that start from `class/infiniband` work | Two more overlays; the renderer must write the class links |
| Keep `/sys/class` the node's; document the PCI path | No work | Pods see the host's RDMA devices, or none, under the class names |
| Number simulated devices after the host's | No clash | Stops matching the capture |

A clash is a note, not a degradation: the pod is meant to see the simulated
node, the host device stays reachable by its PCI path, and GitHub's hosted
runners and Azure VMs carry a real `mlx5_0` and `uverbs0`.

`nicsysfs` renders `<PF>/infiniband_verbs/uverbsN` (`ibdev`, `abi_version`,
`dev` and the device link) with its class link and owns the whole
`class/infiniband_verbs`, because `pcibus` and `ib` stage in parallel and each
prunes what it doesn't own. `class/infiniband_mad` stays with `ib` and is not
merged into pods.

An overlay needs the class directory to exist on the node, and sysfs refuses
`mkdir`. The agent loads the modules that create it
([D16](#d16-loading-the-rdma-core-modules)). Where the directory is still
missing, the NRI plugin adds no overlay, and `sys-overlay` reads `ok: true`
with a note that pods reach the simulated RDMA devices by their PCI path.

#### D16. Loading the RDMA core modules

`/sys/class/infiniband` and `/sys/class/infiniband_verbs` exist only once the
kernel has loaded `ib_core` and `ib_uverbs`. GitHub's hosted runners have them
(Azure attaches a Mellanox VF); most Linux hosts without RDMA hardware don't.
The modules need no hardware.

| Option | Pros | Cons |
|---|---|---|
| **The node agent loads `ib_core` and `ib_uverbs` before it reports ready, on a node with the network surfaces and simulated RDMA devices whose kernel lacks the class directories. The agent is already privileged; the chart mounts the node's `/lib/modules` into it read-only. The chart value `nodeAgent.rdmaModules.load` (default `true`) turns it off; it applies only where the NRI plugin serves a merged `/sys`. The agent never unloads them. If loading fails (no RDMA in the kernel, as on Docker Desktop, or modules blocked), it fails open: `sys-overlay`'s note says which class is missing and why** | Full class view on any stock Linux host with no setup; the same result on CI and dev hosts | Mokka changes the host kernel's state, and the modules stay after uninstall (documented): other software may use them, and an idle module costs nothing |
| Document a manual `modprobe` | Mokka never touches the kernel | Every user must know and run it; most won't, and fidelity silently drops |

#### D17. GPU procfs for static Go readers

runc refuses spec mounts inside `/proc`, and `LD_PRELOAD` doesn't reach a
static Go binary. A `cdi.k8s.io` pod annotation doesn't inject a hook either.

| Option | Pros | Cons |
|---|---|---|
| **MEP-0005's hardened `createContainer` hook (`openat2` with `RESOLVE_IN_ROOT`, mount through `/proc/self/fd`, timeout, mirrored host entries, always exit 0), mounting `/proc/driver` only, for containers selected by [D13](#d13-which-containers-get-the-simulated-surfaces)** | Reuses a reviewed design with a threat model; small blast radius; MEP-0005 can later widen the same hook to every container | Narrower than MEP-0005's "every container"; a pod that needs only GPU UUIDs must still mount `/sys` (no M1 consumer does); verified on runc only |
| A plain hook | Simpler | Follows symlinks in the image; hides the host's own `/proc/driver` entries |
| MEP-0005 node-wide | Matches a real node | A hook on every container; its main motivation is gone since GPU Operator v26.7.3 reads `/sys/module/nvidia/initstate` |

Hook rules:
- Bind the parent `/proc/driver` and remount it read-only.
- Wait for the staged tree when the agent is re-creating its `nvidia/` files,
  under the hook's own deadline, which is shorter than the OCI timeout. Don't
  wait when a container is selected only for sysfs.
- Exit 0 on every path: a non-zero exit fails the container. Install the hook
  binary atomically and remove it only after the NRI plugin stops.
- A pod created while the NRI plugin is down stays unserved until it
  restarts, as with every NRI adjustment.

### Enablement and health

#### D18. How the network surfaces are enabled

| Option | Pros | Cons |
|---|---|---|
| **On for every profile with NIC slots: the NIC tree, veths, `lldpd`, hostPath delivery, the procfs hook and the domain move. One beta gate, `NodeNetworkSurfaces`, on by default, turns all of it off** | The Topograph team needs no configuration; GPU-only profiles get no links or daemons; one kill switch, as `IMEXDownload` has | Domains move on hosts that use them ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)); one more gate to graduate |
| An alpha gate, off by default | Nothing new runs unless asked | The Topograph team must know to turn it on; no measured cost justifies it (about 15 MB and 0.5 millicores per node) |
| A chart value per profile | Fine-grained | Several switches for one behaviour; not how Mokka stages features |

#### D19. One rule for which nodes get the surfaces

| Option | Pros | Cons |
|---|---|---|
| **One field, `State.NetworkSurfaces`, set once by the first enricher (`pcidomain`): the gate is on and NICs are declared or kept. Every part reads that field and nothing else. A rejected declaration with nothing kept leaves the surfaces on but empty, and the `nics` component says why** | One place to change; every component agrees on every node; the gate is read once | — |
| A shared `State` method each part calls with the gate | No new field | Each part still reads the gate on its own, so they can drift |
| Each part keeps its own rule | No shared field | "NICs declared", "declares NIC slots" and "has NICs" disagree on a rejected declaration |

#### D20. GPU-only nodes

| Option | Pros | Cons |
|---|---|---|
| **Nothing changes on a GPU-only node: the extra kernel files (`modalias`, `uevent`, `subsystem`, and `driver` on GPUs) and the chart's network sysfs mount follow [D19](#d19-one-rule-for-which-nodes-get-the-surfaces)'s rule. Wider kernel-file fidelity for GPU-only profiles is its own change** | Matches the Goals; gate on and gate off are identical on GPU-only nodes, which the e2e asserts | GPU-only nodes wait for those kernel files |
| Kernel files on every node | GPUs look more real everywhere | GPU-only users see a change (44 new files on `h100`) |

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
| `pci-domains` | No free domain ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)). A visible host Mellanox NIC is only a note |
| `rdma-source` | Never; it reports `legacy` or `nic-slots` ([D2](#d2-legacy-infiniband-block)) |
| `netdev` | A declared port couldn't be created ([D6](#d6-ethernet-port-mechanism)) |
| `lldp` | `lldpd` isn't running, or a scale-out port has no named neighbor ([D9](#d9-the-nodes-lldpd)) |
| `sys-overlay` | The kernel refuses sysfs as an overlay lower layer, or a listed port has no `device` link yet ([D12](#d12-ports-re-created-between-reconciles)). A class-name clash is only a note ([D15](#d15-simulated-rdma-devices-in-sysclass)) |
| `procfs-hook` | The hook isn't installed, or timed out on a container ([D17](#d17-gpu-procfs-for-static-go-readers)) |

| Option | Pros | Cons |
|---|---|---|
| **All six are listed after the first reconcile, whether the surfaces are on or off. Up is `ok: true`; degraded is `ok: false` with a `reason`, and the overall probe still returns 200; off is `ok: true` with reason `off: <why>`. `rdma-source` is never off** | "Off" can't be confused with "not wired"; `rdma-source` stays the signal for which path runs, which matters most when the gate is off | GPU-only nodes list components they don't use |
| Components are absent when off | Smaller `/readyz` on GPU-only nodes | A missing component means either "off" or "broken wiring"; the legacy-path signal disappears exactly when that path runs |

`/readyz` also lists every simulator, such as `pcibus`, and the `nics`
component when the NIC declaration needs a note. The `rdma_topo` e2e checks
that `pcibus`, `pci-domains` and `rdma-source` are up before it reads the
tree; the Topograph e2e checks every component. The NRI plugin's own `/readyz`
adds `host-sys-pod-selectors` for a selector it had to drop
([D13](#d13-which-containers-get-the-simulated-surfaces)).

#### D22. One health board

| Option | Pros | Cons |
|---|---|---|
| **One board, with `Set` and `Merge` and no `Remove`. The agent builds it; each part gets it as a required `Options.Board` and fails construction on nil, with no private fallback. Tests list the `/readyz` components after the first reconcile** | A wiring mistake fails a test instead of hiding a component | — |
| An optional board with a private fallback | Parts are easier to construct in unit tests | A dropped wiring line passes every test, and the component silently leaves `/readyz` |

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

| Option | Pros | Cons |
|---|---|---|
| **`rdma_topo topology` in M1 ([#995](https://github.com/NVIDIA/k8s-test-infra/issues/995)); `rdma_topo check` with config space ([#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432), M2)** | Uses what M1 renders | [#995](https://github.com/NVIDIA/k8s-test-infra/issues/995) closed on half its scope |
| Both in M1 | One issue | `check` needs ACS capabilities and IOMMU groups, which pulls config-space work into M1 |

The e2e pins `rdma_topo` in `tests/e2e/rdma-topo.lock.json`.

#### D25. Topograph on `main`

Topograph's GPU-to-NIC mapping is an open PR
([NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676)) that has
renamed its API twice.

| Option | Pros | Cons |
|---|---|---|
| **Nothing from Topograph lands on `main` (lock file, harness, CI job, docs) until its PR merges upstream, ideally in a release. `main` proves the pairing with `rdma_topo` and Mokka's own checks. The Topograph e2e ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)) runs on a local Kind cluster and in a parked PR ([#1483](https://github.com/NVIDIA/k8s-test-infra/pull/1483)), and doesn't gate M1** | `main` depends only on released or merged upstream code; no churn from upstream renames | Topograph's acceptance isn't in `main`'s CI until its PR merges |
| Land the pinned e2e on `main` | CI proves the headline use case | An unmerged upstream PR in `main`'s CI; red jobs while it changes |

#### D26. Pinning Topograph

Topograph's PR renamed its API twice (`NodeGPUNICRailMapping` →
`NodeGPUNICMapping` → `NodeNICTopology`).

| Option | Pros | Cons |
|---|---|---|
| **`tests/e2e/topograph.lock.json`, in the parked PR: repo, PR, full commit, archive checksum, and an `api` block (group, version, resource, kind, values key, plugin label, `lldpd` release). The expected GPU-to-NIC pairs come from a fixed table taken from the GB300 capture, by NIC slot and GPU index (`nic0`→GPU 1, `nic1`→GPU 0, `nic2`→GPU 3, `nic3`→GPU 2), so a wrong declaration fails the test** | A rename is a one-file bump; the domain move doesn't break the table; the pairing is checked against hardware, not against Mokka's own input | Manual bumps while the PR is open; the table is per profile |
| Track the PR head | Always current | Breaks CI on every upstream push |
| Vendor Topograph | Offline builds | Large; stale |

The pairing table lives on `main` (`tests/e2e/go/gb300/tables.go`), where the
`rdma_topo` e2e uses it.

#### D27. Expected NIC addresses in the e2e

| Option | Pros | Cons |
|---|---|---|
| **A fixed slot-to-PF address table from the capture (bus, device, function and declared domain). The test applies only the domain moves the agent recorded in `pci-domains.yaml` and joins Topograph's and `rdma_topo`'s output by address. Switch names come from the stand-in rule as literals** | A declaration that puts a NIC at another slot's address fails the test; the domain move still works | Another table per profile |
| Join by the agent's own resolver | No table | Swapping two NICs' addresses in the profile keeps the e2e green |

#### D28. What CI checks on `vrnvl72`

On the Vera Rubin tray no NIC shares a PCIe switch with a GPU and there are no
Data Direct functions, so a GPU's nearest NICs are the NICs on its NUMA node,
not one NIC per GPU.

| Option | Pros | Cons |
|---|---|---|
| **Three checks: every GPU and NIC cell, the legends and NUMA Affinity of `nvidia-smi topo -m` held to the captured `smi-topo-m.txt`, on `gb300` too ([#1433](https://github.com/NVIDIA/k8s-test-infra/issues/1433)); `rdma_topo topology` reporting one NUMA group per NUMA node, each with 2 GPUs and 4 ConnectX-9 ([#1541](https://github.com/NVIDIA/k8s-test-infra/issues/1541)); and each NIC function's RDMA device, netdev and LLDP neighbor ([#1542](https://github.com/NVIDIA/k8s-test-infra/issues/1542)). Topograph's view stays in the parked e2e ([D25](#d25-topograph-on-main))** | Checks the tray's real locality against the capture; uses only released tools on `main` | Topograph's view of `vrnvl72` isn't on `main` until its PR merges |
| A fixed GPU-to-NIC pairing table, as for `gb300` | Same harness as `gb300` | The tray has no one-NIC-per-GPU pairing to check |
| Topograph's mapping on `main` | Checks the headline consumer | An unmerged upstream PR in `main`'s CI |

### The agent image

#### D29. rdma-core in the agent image

rdma-core 44 (Debian bookworm) predates ConnectX-9, which rdma-core first
lists in v54.0, so `ibv_devinfo` on a `vrnvl72` node would list only the
BlueField-4 devices. Tools that read `/sys` directly, such as Topograph and
`rdma_topo`, aren't affected. Details are on
[#1437](https://github.com/NVIDIA/k8s-test-infra/issues/1437).

| Option | Pros | Cons |
|---|---|---|
| **Build rdma-core 55.0 from source on bookworm, pinned, replacing the Debian packages** | Lists all 12 HCAs on the node and in bookworm and Ubuntu 22.04 pods; `gb300`'s `iblinkinfo`, `ibnetdiscover` and `sminfo` keep working; the image gets smaller | A new build stage; the mlx5 provider must be bundled with the injected tools, or pods list 0 HCAs |
| Build the latest release (66.0) the same way | Newest code; the e2e already pins `rdma_topo` v66.0 | From 56.0 on, libibmad sends SMPs only through a port with its subnet manager enabled, which on a multi-plane InfiniBand NIC is an SMI plane device Mokka doesn't render yet ([#1553](https://github.com/NVIDIA/k8s-test-infra/issues/1553)), so `gb300`'s SMP tools fail |
| Move the image to a Debian trixie base (rdma-core 56.1) | No build stage | The injected tools then need glibc 2.38 and fail in bookworm and Ubuntu 22.04 pods; the SMP tools fail as with 66.0; the image grows |

The build replaces the injected InfiniBand tools on every InfiniBand profile,
not only on `vrnvl72`. The mlx5 provider is bundled with them
([#558](https://github.com/NVIDIA/k8s-test-infra/issues/558)), and the NRI
plugin sets `RDMAV_DRIVERS=mlx5` in containers that select InfiniBand, as a
default a pod's own value overrides. A build check fails when any bundled
object needs a glibc newer than 2.35. Dropping Debian's `rdma-core` also drops
its `udev` dependency and with it udev's hardware database, so `lspci` in the
node pod prints some Mellanox names as `Device [15b3:xxxx]`; IDs, addresses and
drivers are unchanged. Moving to rdma-core 56 or later waits for
[#1553](https://github.com/NVIDIA/k8s-test-infra/issues/1553).

### Test plan

- Unit tests per renderer package against rendered trees, including the
  crosswise `V3` pairing and every profile with NIC slots.
- The `rdma_topo` e2e on `gb300` (pairs and NIC addresses against fixed
  tables, [D26](#d26-pinning-topograph), [D27](#d27-expected-nic-addresses-in-the-e2e))
  and the `vrnvl72` checks ([D28](#d28-what-ci-checks-on-vrnvl72)). The
  `gb300` run has the gate on and runs on an x86 GitHub-hosted runner, whose
  host uses domain 0000, so it joins the pairs after a real domain move.
- The NRI e2e's `host-sys` specs, on the same kind of runner: selected node
  daemons see the merged `/sys` and `/proc/driver`, and other pods don't.
- On a GPU-only profile, gate on and gate off look the same
  ([D20](#d20-gpu-only-nodes)).
- The InfiniBand e2e and `ib` unit tests, unmodified, on the legacy path
  ([D2](#d2-legacy-infiniband-block)).
- Lifecycle: restart and uninstall leave no links, namespaces or processes.
- Off `main` until Topograph's PR merges ([D25](#d25-topograph-on-main)): the
  Topograph e2e checks every health component, then runs unmodified Topograph
  on Kind and checks pairs, NIC addresses and switch names against the fixed
  tables, a port flap, and front-end NICs absent. Topograph's `pkg/pcitopo`
  and mapping code also run against a rendered tree in Go tests at the pinned
  commit.
- The rendered-level check against the GB300 captures, with the domain move
  undone: M2 ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)).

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

Seven throwaway prototypes tested the chosen options; their code is not
published. Unless noted, they ran on temporary Kind clusters (Kind v0.31.0,
node image v1.35.0, containerd 2.2.0, runc 1.2.9) on Docker Desktop, arm64,
kernel 6.12.65, with unmodified Topograph from
[NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) at commit
`c42edfd` and the `gb300` profile in `eth-multiplane` (16 scale-out ports, 2
BlueField-3 front-end ports). Identifiers were synthetic.

### LLDP over veth

Backs [D6](#d6-ethernet-port-mechanism), [D8](#d8-who-sends-the-switch-side-of-lldp),
[D9](#d9-the-nodes-lldpd) and [D10](#d10-stand-in-switch-names).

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

- In "ports" mode, a pod's `/sys/class/net/<port>` kept the kernel's live
  attributes and gained a `device` link into the simulated tree, with a few
  mounts plus one per port against 2 + 21 bind mounts per entry.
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
