# MEP-0017: GPU-to-NIC Locality on Simulated Nodes

Author: [Oleg Leizerov](https://github.com/olegleyz)

Status: draft. Scope: milestone M1 of the network simulation
([MEP-0014](../0014-network-simulation/README.md),
[MEP-0016](../0016-nic-declaration/README.md)). This document records only the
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
  - [Enablement and testing](#enablement-and-testing)
  - [Decisions from the integration run](#decisions-from-the-integration-run)
  - [Test plan](#test-plan)
  - [Implementation order](#implementation-order)
- [Open Questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Appendix A: Validation](#appendix-a-validation)
<!-- /toc -->

## Summary

M1 makes a simulated node show its declared NICs to software that runs on the
node itself, not only to pods that opt in. The acceptance test is Topograph's
GPU-to-NIC mapping ([NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676)),
run unchanged on a Kind node with the `gb300` profile and its NICs on Ethernet:
it must publish each scale-out NIC with its nearest GPU, including the
crosswise pairing of that tray, and the switch the NIC is cabled to. Until
[NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges, that run stays off Mokka's `main`; `rdma_topo` and Mokka's own
checks prove the pairing there ([D27](#d27-topograph-code-and-tests-on-main)).

To get there, Mokka renders the NICs' PCI functions, Data Direct functions,
VPD, RDMA devices and network interfaces from the resolved NIC state
(`State.NICs`), creates a real link per Ethernet port, answers LLDP on each
link, and serves the result to selected node daemons that read the host's
`/sys` and `/proc`. Each choice below lists its options with pros and cons and
tags the recommended one. Prototypes ran the recommended options for
D1–D13 and D17 ([Appendix A](#appendix-a-validation)); D14, D15 and D16 are
policy and test-harness choices that weren't prototyped. D19–D26 settle
questions that the tracks had each answered their own way, found when all
M1 changes first ran together on Kind; D27 keeps Topograph off `main` until
its upstream PR merges.

## Motivation

Topograph's mapping publishes, per node, which GPUs are nearest each NIC, so
the SR-IOV DRA driver can allocate a GPU together with its NIC. The Topograph
team wants to test it before the hardware is available. On a Mokka node it
finds nothing today: NICs are not in the node's PCI tree, the node has no NIC
interfaces, RDMA devices sit in a tree of their own, no LLDP neighbor exists,
and a static Go reader can't see the GPU UUIDs in `/proc/driver/nvidia`.

### Goals

- Unmodified Topograph, pinned to a commit of [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676), publishes a correct
  mapping on a Kind `gb300` node in Ethernet configuration
  ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)). Until
  [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges upstream (ideally, is released), this runs off `main`: on a
  local Kind cluster and in a parked PR's CI, with the evidence in the M1 PRs
  ([D27](#d27-topograph-code-and-tests-on-main)).
- `rdma_topo topology` reads the same tree and gives the same pairs
  ([#995](https://github.com/NVIDIA/k8s-test-infra/issues/995)).
- GPU-only users see no change: their addresses, links and processes stay as
  they are.
- Every surface that degrades says so: a `/readyz` component and a Warning
  Event, never only a log line.
- No links, network namespaces or processes are left on a node after a
  restart, a SIGKILL or an uninstall. Mokka's files under `/var/lib/nvml-mock`
  and `/run/nvml-mock` stay after an uninstall, as today; these include the
  simulated `/sys` layer ([D12](#d12-merging-simulated-entries-into-a-hostpath-sys))
  and `lldpd`'s generated config. The `ib_core` and `ib_uverbs` kernel modules
  that the agent may load also stay loaded ([D28](#d28-the-node-agent-loads-the-rdma-core-modules)).
- No failure in the NIC surfaces blocks GPUs or fails a container (fail open).

### Non-Goals

- InfiniBand neighbors and IPoIB interfaces (M3). LLDP is Ethernet only.
- NFD, the Network Operator, the RDMA device plugin and dranet (M2, M3).
- Switch names from a generated fabric (M5, [#1448](https://github.com/NVIDIA/k8s-test-infra/issues/1448)); M1 uses stand-ins.
- One RDMA device per NIC chip on Ethernet. M1 renders the driver's default,
  one RDMA device per PF. Real Ethernet clusters merge a chip's PFs into one
  RDMA device when cluster software switches the NIC to a multiport eswitch;
  Mokka answering that operation is [#1355](https://github.com/NVIDIA/k8s-test-infra/issues/1355) P2. Topograph then maps PFs 1–3 of
  each chip to `none` on a real cluster, while Mokka shows all four.
- The rendered-level check against captures ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)) and the `diff` undo of the domain move: M2.
- Driver reactions such as SR-IOV VFs on `sriov_numvfs` (MEP-0011, [PR #1223](https://github.com/NVIDIA/k8s-test-infra/pull/1223)).
- Control-plane mode; M1 is file mode.
- Each pod's own `/sys/class/net` (M3, [#1444](https://github.com/NVIDIA/k8s-test-infra/issues/1444)).
- `rdma_topo check`, which needs ACS capabilities and IOMMU groups (M2, [#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432)).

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
slots, so no links or `lldpd` appear on the node, and their NFD labels and
node_exporter metrics are unchanged, and their GPUs keep their PCI addresses:
the domain move applies only to nodes with NIC slots ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)).

### Notes/Constraints/Caveats

- **Requirements found by the prototypes**, not decisions: on a node with NIC
  slots ([D25](#d25-what-the-gate-changes-on-a-gpu-only-node)), every rendered PCI
  function, GPUs included, has `config` and `modalias`; GPU functions get a
  `driver` link in their own directory, since Topograph keeps only GPUs bound
  to `nvidia`; `vpd` is owned by root with mode 0600, as the kernel has it.
- **InfiniBand e2e counts change** on the new path (profiles with NIC slots, gate on); today's InfiniBand e2e keeps running, unmodified, on the legacy path: sorted
  `ibstat -l` equals the sorted device names in `State.NICs` (6 on `gb300` by
  default: four ConnectX-8 on InfiniBand, two BlueField-3 on RoCE; 18 in
  `eth-multiplane`), ACTIVE ports equal declared ports, and expected netdevs
  are the declared ones (6, not 0). Profiles without slots are unchanged.
- **[#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434) takes the rendering half of [#1435](https://github.com/NVIDIA/k8s-test-infra/issues/1435)** (identifiers, attributes, GIDs,
  netdevs from the state). [#1435](https://github.com/NVIDIA/k8s-test-infra/issues/1435) keeps uniqueness across 4,608 nodes, GID
  table length and `node_desc`.
- **Topograph gaps found** (to raise with the Topograph team, not worked
  around): Ethernet PFs without an RDMA device map to `none` on clusters whose
  software bonds the ports; `class/net/bonding_masters` fails every refresh; an
  `lldpd`/`lldpcli` version mismatch returns an empty list with exit 0; one
  unreadable VPD fails the node; the broker needs Pod Security `privileged`,
  not `baseline`; `nodeDataBroker.podLabels` isn't rendered.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Mokka creates links and runs `lldpd` on real hosts | Only on profiles with NIC slots; a beta feature gate turns it off ([D15](#d15-how-the-new-behaviour-is-enabled)); links carry an alias and Mokka touches no other link; `lldpd` listens only on simulated ports |
| A mock PCI address hides a host device | Domain remap ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)) |
| Rendering NICs breaks GPU consumers | GPU-only profiles don't take the new path or the domain move; the existing `pcibus` tests and the unmodified legacy-path CI job; the rendered-level check against captures follows in M2 ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)) |
| A consumer's `lldpcli` differs from Mokka's `lldpd` | Pinned release and a stated contract ([D9](#d9-the-nodes-lldpd)) |
| Topograph's API changes while [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) is open | Nothing from Topograph lands on `main` until it merges ([D27](#d27-topograph-code-and-tests-on-main)); in the parked PR, a lock file pins the commit and the API names ([D16](#d16-pinning-topograph-in-the-e2e)) |
| A delivery failure blocks a container | The hook always exits 0; overlays are emitted only after a probe ([D12](#d12-merging-simulated-entries-into-a-hostpath-sys)) |

## Design Details

### Decision summary

| # | Decision | Recommended | Status |
|---|---|---|---|
| D1 | Who renders the NIC sysfs tree | One renderer from `State.NICs`; `ib` keeps runtime values | Decided |
| D2 | Legacy `infiniband` block during the transition | One source per node: NIC slots with the gate on take the new path; everything else runs today's `ib` code unchanged | Decided |
| D3 | Runtime values across a re-render | Seed, then merge against a saved record of device identity | Validated |
| D4 | Front-end NICs | Rendered as devices, no LLDP neighbor | Decided |
| D5 | PCI addresses on a host that uses the same domain | Captured addresses; on a node with NIC slots and the gate on, move every declared domain the host uses to the lowest free one | Decided; details validated |
| D6 | Ethernet port mechanism | veth pairs | Decided |
| D7 | Who sends the switch side of LLDP | The node agent, over `AF_PACKET` | Decided |
| D8 | Link lifecycle across agent restarts | Ports die with the agent and are re-created on start; persistence can be added later | Decided |
| D9 | The node's `lldpd` | 1.0.18 in the agent image, Mokka-owned socket | Proposed |
| D10 | Stand-in switch names | A per-port peer field in `State.NICs`; a stand-in fills it with one leaf per plane, shared by all nodes | Proposed |
| D11 | Which containers get the simulated surfaces | hostPath `/sys` AND (Mokka label OR values selector) | Label part decided; selector proposed |
| D12 | Merging simulated entries into a hostPath `/sys` | "Ports" mode overlays | Proposed |
| D13 | GPU procfs for static Go readers | MEP-0005's hardened hook, narrowed to `/proc/driver` and selected containers | Proposed |
| D14 | `class/net/bonding_masters` | Topograph fixes it; the e2e reports it clearly | Proposed |
| D15 | How the new behaviour is enabled | On for every profile with NIC slots; a beta gate, `NodeNetworkSurfaces`, on by default, turns it off | Decided |
| D16 | Pinning Topograph in the e2e | A lock file with commit and API names; pairs checked against a fixed table from the capture | Proposed |
| D17 | `rdma_topo` in M1 | `topology` in M1; `check` in M2 | Proposed |
| D18 | Who owns the node's network objects | A new node-agent simulator, `netdev` | Decided |
| D19 | `/readyz` components when the surfaces are off | Always listed; off reads `off: <why>`; `rdma-source` always `legacy` or `nic-slots` | Decided |
| D20 | One rule for "this node gets the network surfaces" | `State.NetworkSurfaces`, set once by the first enricher | Decided |
| D21 | One health Board, one way to get it | One copy, required `Options.Board`, no fallbacks, a listing test | Decided |
| D22 | Late ports get their `/sys` link | `netdev` requeues; `sys-overlay` reports unlinked ports | Decided |
| D23 | The e2e's NIC side | A fixed slot→address table; only the recorded domain move applied | Decided |
| D24 | Where the code and this MEP disagreed | Fix the text: the tier decides, no rescan, a host NIC is a note | Decided |
| D25 | What the gate changes on a GPU-only node | Nothing | Decided |
| D26 | Simulated RDMA devices in a pod's `/sys/class` | Merge `class/infiniband` and `class/infiniband_verbs` where the node has them; simulated wins a clash, reported as a note and a Warning Event | Decided |
| D27 | Topograph on `main` | Nothing from Topograph lands on `main` until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges, ideally released; `rdma_topo` is the proof on `main` | Decided |
| D28 | Loading the RDMA modules | The node agent loads `ib_core` and `ib_uverbs` where needed; fails open; a chart value turns it off | Decided |

### Rendering the NIC tree

#### D1. Who renders the NIC sysfs tree

In Linux, `/sys/class/infiniband/mlx5_0` is a link to
`<PF>/infiniband/mlx5_0`: one tree, one probe order. Mokka's simulators run,
prune and re-render on their own, and today `ib` writes a standalone tree.

| Option | Pros | Cons |
|---|---|---|
| **One renderer for the whole static tree; `ib` keeps the daemon, shims, device-class files and runtime values** (recommended) | One list of devices, so PCI and class views can't drift; renders RDMA devices for RoCE nodes too | `ib` is repointed at a shared root; needs a runtime-value contract (D3) |
| `pcibus` renders the PCI side, `ib` the class side | Smaller change to each simulator | Two writers of one tree: the same drift the prototype found between the legacy block and `State.NICs` |
| `ib` writes into the PCI tree; `pcibus` prunes around it | Keeps `ib`'s code | Ordering between simulators becomes a contract; pruning has to know `ib`'s entries |

Code layout (validated):

| Package | Owns |
|---|---|
| `pcisysfs` | PCI functions and VPD |
| `nicsysfs` (new) | One plan for RDMA devices, netdevs and class links, their boot attributes, and the runtime-value contract (D3) |
| `pcibus` | The one simulator that stages the whole tree |
| `ib` | Device-class files (`infiniband_mad`, `infiniband_verbs`), the LID sweep, the `mock-ib` daemon, shims and tools |

This layout applies only to a node on the new path ([D2](#d2-legacy-infiniband-block-during-the-transition)).
There, `ib` touches the renderer's files only through `nicsysfs.WriteRuntime`,
works on the shared root instead of its own, derives the port GUID from GID 0
instead of a `port_guid` file (which the kernel doesn't have), and the shims
read the shared root. The shims need no change. The `MOCK_IB` tier decides
whether RDMA devices are shown, on both paths; the path decides where they come
from ([D24](#d24-where-the-code-and-this-mep-disagreed)). What hostPath `/sys` consumers see is set by
[D12](#d12-merging-simulated-entries-into-a-hostpath-sys). A node on the
legacy path runs today's `ib` code unchanged.

#### D2. Legacy `infiniband` block during the transition

The legacy block and `State.NICs` agree on nothing but names on `gb300`; with
both rendered, Topograph's mapping aborts and one name points at two NICs.

| Option | Pros | Cons |
|---|---|---|
| **One source per node: a node whose profile declares NIC slots, with the gate on ([D15](#d15-how-the-new-behaviour-is-enabled)), renders RDMA devices only from `State.NICs`; every other node runs today's `ib` code unchanged** (recommended) | No mixed node; profiles without captures are unchanged; turning the gate off puts `gb300` and `vrnvl72` back on the legacy path; a node whose declaration fails open has no NICs instead of flipping back | InfiniBand port content must come from the state in the same change; the shims' root differs by node (below) |
| Map legacy HCAs onto state PFs device by device | Smaller first step | In `eth-multiplane` it puts four InfiniBand devices on four Ethernet PFs of one ASIC and drops 14 declared devices |
| A temporary shape derived from the state | Old code keeps working | Rejected by MEP-0016: one model and link layer per node |

How the path is chosen: an enricher sets `State.RDMASource` once per
reconcile, to `nic-slots` when the profile declares NIC slots and the gate is
on (the default), and to `legacy` otherwise. `pcibus` and `ib` branch on that
field alone; the `legacy` branch calls today's code. The `MOCK_IB` tier keeps
its meaning on both paths: it decides whether RDMA devices are shown, along with
the shims and the `mock-ib` daemon; the path decides only where the devices come
from ([D24](#d24-where-the-code-and-this-mep-disagreed)). On the new path the profile's `infiniband` block is
ignored, and the agent logs that. Profiles with IB but no NIC slots (`a100`,
`b200`, `gb200`, `h100`) stay on `legacy` whatever the gate says. Decided
2026-12-02: the gate stays on by default, so `gb300` and `vrnvl72` take the new
path out of the box.

Keeping the legacy path working until it is retired ([#1429](https://github.com/NVIDIA/k8s-test-infra/issues/1429) for `gb300` and
`vrnvl72`, [#1269](https://github.com/NVIDIA/k8s-test-infra/issues/1269) for the other profiles):

| Choice | Options | Recommended |
|---|---|---|
| Legacy code | Change it in place for the shared root (the prototype did: `ib`'s root moved for every node); keep it as is | **Keep it as is.** The new path is new code (`nicsysfs`, and a branch in `ib` taken only on new-path nodes); the legacy functions, their output directory (`<root>/ib`) and their tests don't change |
| The switch | A separate chart value for the RDMA source; the `NodeNetworkSurfaces` gate | **The gate.** Off means Mokka as before M1 on every node, `gb300` included; one switch, not two that can disagree |
| The shims' root | A chart constant (`MOCK_IB_ROOT` today); chosen per node | **Per node.** The agent records the path it chose and the root in `State`; the NRI plugin sets `MOCK_IB_ROOT` from it for each container, so legacy nodes keep `<root>/ib` |
| Signal | Logs only; status, Event and tests | **The agent's `/readyz` gets a never-failing `rdma-source` component (`legacy` or `nic-slots`), the agent logs the path at start and emits an `RDMASourceSelected` Event when it changes. CI keeps today's InfiniBand e2e and `ib` unit tests, unmodified, on the legacy path: profiles without slots, and `gb300` with the gate off. That job passing is the signal the legacy path still works** |

#### D3. Runtime values across a re-render

A runtime value is one that a daemon or command sets after boot: today a LID
and a GID, later port state and counters (M4, M6).

| Option | Pros | Cons |
|---|---|---|
| **The renderer seeds runtime files with boot values, and on each render merges them against a saved record of the device's identity and boot value: a value set at runtime stays while the device is the same, and resets when it changes** (recommended) | Survives a config change, an agent restart and an unrelated NIC change; resets correctly when a port changes link layer under the same name | A record to keep outside `sys/` |
| The renderer skips files that exist | Simplest | Kept an InfiniBand LID on a port that turned RoCE under the same name |
| `ib` re-applies its values after every render | No record | A window after each render in which consumers read boot values; every runtime writer must hook every render |

The contract [#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434) needs:
- one table of runtime files (LID, GIDs; counters and port state are added in M4 and M6);
- writers write only existing files, in place with a single write, after every simulator has staged (the files sit under the tree D12 overlays into running consumers, and a rename would leave those consumers on the old file);
- the record lives outside `sys/`, so a restart keeps values;
- runtime files leave with their device;
- one owner per pass for each class directory, since simulators stage concurrently.

Nothing writes LIDs or GIDs at run time today, so [#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434) adds the LID writer.

#### D4. Front-end NICs

`gb300`'s BlueField-3 front-end NICs are real devices on the tray, but
MEP-0014 scopes the front-end network out.

| Option | Pros | Cons |
|---|---|---|
| **Render the devices; no LLDP neighbor, fabric or faults in M1** (recommended, decided) | The node shows the NICs it really has (MEP-0016); Topograph drops them, so the mapping covers scale-out NICs only | A real node would have a neighbor on them |
| Render them with a neighbor | Faithful | Topograph publishes them, with their NUMA-node GPUs; the expected mapping must model a network M1 doesn't cover |
| Don't render them | Simplest output | The node misreports its hardware; InfiniBand counts differ from captures |

#### D5. PCI addresses on a host that uses the same domain

PCI addresses come from firmware and hardware: identical nodes show the same
ones, and the `gb300` captures match NVIDIA's GPUDirect guide. Docker Desktop
and most Linux hosts use domain 0000, which is also a `gb300` NIC domain. In an
overlay the mock entry wins on the same address, hiding a host device.

| Option | Pros | Cons |
|---|---|---|
| **Keep the captured addresses; if the host uses a declared domain, move that whole domain to a free one, the same way on every surface, and report it** (recommended, decided, [#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470)) | Configs copied from real nodes keep working; relations (hierarchy, pairing) are unchanged; host devices stay visible | Interface names derived from the address change with it; every surface must apply the same mapping |
| Always use synthetic domains | No clash logic | Breaks configs and expectations copied from real nodes |
| Hide the host's functions | Captured addresses everywhere | Contradicts "real devices first" ([#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450)); breaks host consumers |
| Move single clashing devices | Smallest change | Breaks the hierarchy and the domains GPUs share with Data Direct functions |

How the remap works (validated):

| Choice | Options | Recommended |
|---|---|---|
| Where | In the control plane or resolver; at render time in each simulator; in the node agent's enriched `State` | **A `pcidomain` enricher, first in the agent's chain, rewrites every address, the derived interface names and their references, and mock NVML's engine config.** The control plane can't see the host's `/sys`; render-time translation would need about eight writers to agree. No simulator changes |
| Free domain | A fixed offset; a hash; the lowest free | **The lowest four-hex-digit domain the host doesn't use and the profile doesn't declare, that keeps every derived interface name within 15 characters.** It is kept across restarts in `pci-domains.yaml`. Offsets and hashes break names (`enP4096p3s0f0np0` is 16 characters). On Docker Desktop and x86 hosts, `0000` becomes `0001` |
| Trigger | An address clash only; the host uses the domain at all | **The host uses the domain at all.** With a clash-only rule, two `pci0000:00` roots merge in an overlay, and DRA gives a host NIC and a simulated NIC the same `pcieRoot` |
| When it applies | Always; whenever the gate is on; only where merged host `/sys` delivery is on | **Only where merged host `/sys` delivery is on: nodes whose profile declares NIC slots, with the gate ([D15](#d15-how-the-new-behaviour-is-enabled)) on.** The move exists because the merged `/sys` would otherwise mix host and mock entries in one domain. GPU-only profiles get no merged view, so they keep the captured addresses and their bus IDs, board IDs and DRA attributes don't change |
| Reporting | Logs; Events; status | **`State.PCIDomains`, a never-failing `pci-domains` component in `/readyz`, a Normal `PCIDomainRemapped` and Warning `PCIDomainClash`/`HostNICVisible` Events once per change, and `pci-domains.yaml`.** Domains are chosen at start and when the declaration changes; an unchanged resync doesn't rescan, so a host device added later is seen after the agent restarts ([D24](#d24-where-the-code-and-this-mep-disagreed)). Never renumber a running node |
| Undo | — | **Moves to M2 with [#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359), the only comparison that needs it: `collect --mock` records `pci-domains.yaml`, and `diff nic` (later `diff smi`, `diff nvml`) applies the inverse map.** Measured in the prototype: identical results to a run without a move |

With no free domain, the node warns, `pci-domains` reads `ok: false` with the
reason, and the rest is rendered. A host Mellanox NIC in a declared domain is
only a note: `pci-domains` stays `ok: true` and the `HostNICVisible` Warning
Event fires ([D24](#d24-where-the-code-and-this-mep-disagreed)). Tests take every expected address from the resolved
state; 48 hard-coded `0000` addresses in `tests/e2e/go` change.

### Ethernet ports and LLDP

#### D6. Ethernet port mechanism

Topograph enumerates `class/net`, and drops any NIC without an LLDP neighbor.

| Option | Pros | Cons |
|---|---|---|
| **A veth pair per port; the node end carries the declared name and MAC, the far end sits in an agent-held namespace** (recommended, decided) | Delivers frames, so LLDP works; real carrier and netlink events; a far-end link down is a cable pull | Mokka creates kernel objects; Multus macvlan or ipvlan on them could reach other pods on the node |
| A `dummy` link per port (RoCE PoC) | Simple; real netlink link | Doesn't deliver frames: no LLDP |
| Files only, no kernel link | No kernel objects | Netlink consumers (the RDMA plugin's `LinkByName`, dranet) find nothing |

#### D7. Who sends the switch side of LLDP

| Option | Pros | Cons |
|---|---|---|
| **The node agent writes the switch's frames on each far end over `AF_PACKET`, every 30 s, TTL 120** (recommended, decided 2026-12-02) | One `lldpd` per node and no new component; names are data, so they follow a fabric revision without restarts; 2 `lldpd` processes per node instead of 12 | Mokka builds the frames, so check them against a real or emulated switch's capture; the agent owns teardown |
| One `lldpd` per stand-in switch in its own namespace | Frames from a real implementation; teardown by construction | A daemon per switch on every node, scale tests included; a separate component; renaming means restarting |
| A fake `lldpd` socket | No links needed | The socket speaks `lldpd`'s internal format, which changes between releases |
| Emulated switches (containerlab and similar) | Real switch software | Heavy; cross-node wiring; belongs with the data path |
| A Topograph switch source without LLDP | No Mokka work | Skips the path real clusters use |

Where the far ends live (measured, LLDP prototype round 2):

| Option | Pros | Cons |
|---|---|---|
| **One namespace the agent holds only by a file descriptor** (recommended; see [D8](#d8-link-lifecycle-across-agent-restarts)) | A node's own `lldpd` can't see the far ends; SIGKILL, a crash or an uninstall leave no links, because the kernel removes them with the namespace | Every agent restart re-creates the ports, and running consumers lose them (D8) |
| One namespace of Mokka's, pinned at `/run/nvml-mock/netns/far` | Ports survive agent restarts with the same interface index | Teardown becomes the agent's job (D8) |
| The node's own namespace, far ends tagged with an alias | Ports survive a restart if adopted | A node's own `lldpd` sends on the far ends, so Mokka's socket lists the node as a second neighbor and Topograph rejects every port; after SIGKILL, 36 links stay until the agent returns |
| The agent pod's network namespace | Outlives container restarts | Not tested; needs adoption |
| One namespace per stand-in switch (with option A) | Teardown by construction | Only needed for per-switch daemons |

#### D8. Link lifecycle across agent restarts

A consumer's per-port overlay ([D12](#d12-merging-simulated-entries-into-a-hostpath-sys))
is bound to the kernel's directory for that veth, so it only survives while
the veth does.

| Option | Pros | Cons |
|---|---|---|
| **Ports die with the agent: the kernel removes them with the agent-held namespace, and the agent re-creates them on start. A clean stop sends TTL 0; `lldpd` and the frame sender restart with the agent** (recommended, decided) | No links or processes are ever left behind, SIGKILL included; no RBAC change; no restart-vs-uninstall logic | A running consumer loses all 18 `device` links when the agent restarts, until the consumer restarts; a consumer created while the agent is down isn't served. Acceptable for short-lived test clusters; the e2e installs Topograph after Mokka is ready |
| Ports persist: far ends in a pinned namespace, node ends tagged with Mokka's alias; on start the agent adopts what matches, re-creates what doesn't and deletes aliased links it no longer declares; the sys layer and `/proc/driver` mirror persist; a restart sends no TTL 0 | Validated: container restart, SIGKILL and rollout restart kept the same interface indexes, all 18 `device` links and 16 NICs in Topograph | The agent must tell a restart from an uninstall: on SIGTERM it reads its own DaemonSet and keeps state only on a 200 without `deletionTimestamp`, which needs RBAC `get daemonsets`; after a SIGKILL during an uninstall, links stay until the next install |

This goes against the sys-delivery and integration prototypes, which
recommended persistence ([Appendix A](#appendix-a-validation)). The simpler
lifecycle was chosen because Mokka runs in short-lived test clusters, and the
cost above is recorded.

A two-way door: moving to persistence later changes only the agent's port
code (pin the namespace, adopt by alias, the DaemonSet check and its RBAC).
The live-ports file, the delivery and the frame sender stay as they are.

After a SIGKILL, a stale `lldpd` socket costs Topograph one failed refresh; it
keeps its previous record and succeeds on the next one.

The integration run measured the cost: a selected container that is running
when the agent restarts or is upgraded drops from 18 to 0 `device` links, while
`/readyz` stays green. This lifecycle stays. Selected node daemons must be
restarted after an agent restart or upgrade, and the user docs say so. The NRI
plugin reports it: a Warning Event names the running selected containers whose
ports were re-created after they started.

#### D9. The node's `lldpd`

`lldpcli` 1.0.18 against `lldpd` 1.0.23 returns an empty list with exit 0, and
against 1.0.16 (Debian bookworm) fails to decode; Topograph reads both as "no
neighbors".

| Option | Pros | Cons |
|---|---|---|
| **`lldpd` 1.0.18, built from Debian trixie's source package on the agent's `bookworm-slim` base (about 2.2 MB with `libevent` and `libbsd`, no SNMP or XML), in the agent image; socket at `/run/nvml-mock/lldpd/lldpd.socket` with a configurable group and mode 0660; `-I` lists only Mokka's links** (recommended) | Matches Topograph's `lldpcli` (Ubuntu 24.04); no new image; non-root readers use `supplementalGroups` | Mokka builds and pins a package; the release becomes a documented contract |
| A separate `lldpd` image on Ubuntu 24.04 | Distro package | A second image and DaemonSet |
| bookworm's packaged 1.0.16 | No build | Silently incompatible with Topograph |
| The distro default socket `/run/lldpd.socket` or `/run/lldpd/` | Topograph's default | Clashes with a node's own `lldpd`; `/run/lldpd/` is Debian's chroot; mounting the parent exposes runtime sockets |

A node that already runs its own `lldpd` keeps it: it also sees the stand-in
neighbors, and Mokka's `lldpd` is unaffected (measured).

Readiness: the agent reports LLDP ready only when Mokka's `lldpd` lists a
named neighbor on every scale-out port. Topograph waits a full refresh interval
(10 minutes by default) after a partial read, so a half-ready node is costly.
Front-end ports have no neighbor ([D4](#d4-front-end-nics)) and don't count. A
not-ready LLDP check never fails the agent or blocks GPUs.

#### D10. Stand-in switch names

| Option | Pros | Cons |
|---|---|---|
| **Each port's peer (switch name and switch port) is a field of the port in `State.NICs`, which the `netdev` simulator reads. In M1 a stand-in fills it: one leaf per plane, the same names on every node (`leaf-plane<K>`, K from the port's physical port name `pK`), switch port `swp<slot+1>`; front-end ports get no peer** (recommended) | Looks like one rack on shared leaves, which is closest to a real rack; the generated fabric (M5, [#1448](https://github.com/NVIDIA/k8s-test-infra/issues/1448), MEP-0015's rail and plane names, [PR #1233](https://github.com/NVIDIA/k8s-test-infra/pull/1233)) fills the same field, with no change to `netdev` | Not a real fabric: every node claims the same switch port numbers. Unique ports per node need a node index that file mode doesn't have; the fabric brings it |
| Names unique per node | Never wrong about sharing | Every node looks like it has private switches |
| Peers computed inside `netdev` | No new state field | M5 has to change `netdev`; the live-ports file and the e2e can't read the peer from the state |

#### D18. Who owns the node's network objects

The veths, the far-end namespace, the LLDP frames, `lldpd` and the live-ports
file are the first network objects and the first third-party daemon Mokka
creates. Today's simulators create files in Mokka's tree, `mknod` device nodes
(`gpudriver`, `migcaps`, `imex`), host mounts (`gpudriver`, `numa`) and
in-process loops (`ib`'s `mock-ib`, `fabricmanager`).

| Option | Pros | Cons |
|---|---|---|
| **A new simulator, `netdev`: creates and deletes the veths and the far-end namespace over netlink, runs the frame sender and supervises `lldpd` as a `Daemon`, writes `network/ports`, and reports ready when every scale-out port has a neighbor** (recommended, decided 2026-12-02) | One owner for objects with a lifecycle (create, delete, link down for faults in M4, move into a pod in M3); fits the agent's `Simulator` and `Daemon` interfaces; `pcibus` stays a file renderer | One more simulator; it and `pcibus` must take interface names from the same `State.NICs` |
| `pcibus` (the integration prototype's `netports.go`) | No new simulator | One simulator both renders files and owns live kernel objects and a daemon |
| `ib` | Already runs a daemon | `ib` is InfiniBand-specific; Ethernet ports aren't RDMA devices |

`pcibus` keeps rendering the netdevs' entries in Mokka's own tree, with their
`device` and class links (D1): the file view for pods served by Mokka's
overlay. `netdev` owns the live interfaces that `ip link` and netlink show.

### Delivery to node daemons

#### D11. Which containers get the simulated surfaces

| Option | Pros | Cons |
|---|---|---|
| **A container that mounts the node's `/sys` via hostPath AND carries `nvml-mock.nvidia.com/host-sys: "true"` or matches a pod-label selector in chart values (empty by default)** (recommended; label part decided, selector proposed) | GPU-only users see no change; one rule for sysfs and procfs; the selector covers charts that can't add labels (Topograph doesn't render `podLabels`; the e2e selects `app.kubernetes.io/name: node-data-broker`) | Users must opt each consumer in |
| Any container with a hostPath `/sys` (earlier PoC) | Like a real node: no opt-in | NFD labels every NIC-declaring node `pci-15b3.present` for GPU-only users |
| Every container (MEP-0005 draft) | Matches a real node for kernel state | A hook on every container creation; doesn't cover hostPath `/sys` |

`kube-system` and Mokka's own pods are always excluded, as in MEP-0005
([PR #916](https://github.com/NVIDIA/k8s-test-infra/pull/916)). The agent reads
the real host `/sys`, for example to pick a free PCI domain
([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)), so it must not
get the merged view.

#### D12. Merging simulated entries into a hostPath `/sys`

A veth's kernel entry is `devices/virtual/net/<if>` with no `device` link, and
the node's own entries must stay live.

| Option | Pros | Cons |
|---|---|---|
| **"Ports" mode: overlay Mokka's layer over `devices` and `bus/pci/devices`, bind the kernel's `devices/virtual` back, and one small overlay per simulated port that adds its `device` link** (recommended) | Host netdevs stay on the kernel's sysfs and never go stale; NFD keeps all host labels, node_exporter is unchanged; no agent refresh loop 3 + ports mounts per consumer, up to 5 + ports with [D26](#d26-simulated-rdma-devices-in-a-pods-sysclass); a port re-created after the consumer started has no `device` link until it restarts, so an agent restart takes them away from a running consumer ([D8](#d8-link-lifecycle-across-agent-restarts)) |
| One overlay over all of `/sys/devices` | Two mounts | A host netdev deleted and re-created under the same name returns `Stale file handle` |
| Replace `class/net` with an agent-kept link directory | Follows new ports live | Loses regular files such as `bonding_masters`; needs a netlink watcher |
| Per-entry bind mounts (earlier PoC) | Works without overlayfs | 2 + 21 mounts on a small VM; a refresh loop; new ports unseen until restaged |
| Overmount the node's own `/sys` (harness) | No NRI work | Changes every pod on the node; static copy misses new links |

What the merged `/sys` covers: the PCI tree (`devices` and `bus/pci/devices`),
one entry per simulated port, and `class/infiniband` and
`class/infiniband_verbs` where the node has them ([D26](#d26-simulated-rdma-devices-in-a-pods-sysclass)). A hostPath consumer reaches a simulated port
through the `device` link that its per-port overlay adds, and a simulated RDMA
device either through its PF, `bus/pci/devices/<bdf>/infiniband/<name>`, which
is the path Topograph and `rdma_topo` read, or by name in `class/infiniband`.
`class/net` stays the kernel's: simulated ports are real interfaces there.

Agent rules:

- Probe that the kernel accepts sysfs as an overlay lower layer before
  emitting any overlay.
- List a port only while its veth exists.
- Change layer files in place, not by rename.
- Keep the layer when the agent stops, and bring it up to date in place on the
  next start. An overlay over sysfs keeps serving the old content of a lower
  entry that was deleted and re-created. Measured on Kind: a refilled layer
  shows old contents and empty listings, and a re-linked symlink keeps its old
  target.
- Empty the layer, keeping its top-level directories, only when the node stops
  serving it: the gate is off, or the profile has no NIC slots.
- `helm uninstall` leaves the layer in `/var/lib/nvml-mock`, like the agent's
  other files there.

#### D13. GPU procfs for static Go readers

runc refuses spec mounts inside `/proc`, and `LD_PRELOAD` doesn't reach a
static Go binary. A `cdi.k8s.io` pod annotation doesn't inject a hook either.

| Option | Pros | Cons |
|---|---|---|
| **MEP-0005's hardened `createContainer` hook (`openat2` with `RESOLVE_IN_ROOT`, mount through `/proc/self/fd`, timeout, mirrored host entries, always exit 0), mounting `/proc/driver` only, for containers selected by D11** (recommended) | Reuses a reviewed design with a threat model; small blast radius; doesn't wait for MEP-0005's review; MEP-0005 can later widen the same hook to every container | Diverges from MEP-0005's "every container" until MEP-0005 decides; a pod that needs only GPU UUIDs must still mount `/sys` (no M1 consumer does); runc only verified |
| The prototype's plain hook | Already works | Follows symlinks in the image; hides the host's own `/proc/driver` entries |
| MEP-0005 node-wide | Matches a real node | A hook on every container; its main motivation is gone since GPU Operator v26.7.3 reads `/sys/module/nvidia/initstate` |

Found while validating the hook:
- Bind the parent `/proc/driver` and remount it read-only. The check after the
  bind wrongly expected procfs, so every bind stayed read-write.
- Don't skip containers created while the agent re-creates its `nvidia/`
  files; wait for the staged tree, under the hook's own deadline, which is
  shorter than the OCI timeout. Don't wait for staging when a container is
  selected only for sysfs.
- The hook binary must exit 0 on every path: a non-zero exit fails the
  container. Install it atomically and remove it only after the NRI plugin
  stops.
- A pod created while the NRI plugin is down stays unserved until it restarts,
  as with every NRI adjustment.

### Enablement and testing

#### D14. `class/net/bonding_masters`

With the bonding module loaded, `bonding_masters` is a regular file, and
Topograph's enumeration fails every refresh with `ENOTDIR`.

| Option | Pros | Cons |
|---|---|---|
| **Raise it with Topograph; the e2e checks for the file first and fails with a clear message** (recommended) | Fixes it for real clusters too; Mokka stays faithful | Kind nodes on Docker Desktop have the file, so local e2e runs fail until Topograph fixes it, and so does CI if the runner loads bonding (unknown until the first run) |
| Hide `bonding_masters` from selected consumers | e2e passes anywhere | Hides a real host file; masks a real bug |
| Unload the module in CI | e2e passes | A CI workaround that hides the bug |

#### D15. How the new behaviour is enabled

| Option | Pros | Cons |
|---|---|---|
| **On for every profile with NIC slots: the NIC tree, veths, `lldpd`, hostPath delivery, the procfs hook and the domain remap. One beta gate, `NodeNetworkSurfaces`, on by default, turns all of it off** (recommended, decided) | The Topograph team needs no configuration; GPU-only profiles get no links or daemons; one kill switch, as `IMEXDownload` has | GPU domains move on hosts that use them (D5); one more gate to graduate |
| An alpha gate, off by default | Nothing new runs unless asked | The Topograph team must know to turn it on; no measured cost justifies it (about 15 MB and 0.5 millicores per node) |
| A chart value per profile | Fine-grained | Several switches for one behaviour; not how Mokka stages features |

Health reporting: every M1 surface that can degrade reports it the same way, so
fail-open never means silent. Each gets a never-failing `/readyz` component
and a Warning Event when it degrades, besides the log line:

| Component | Degrades when |
|---|---|
| `pci-domains` | No free domain (D5). A visible host Mellanox NIC is only a note: `ok: true` plus the `HostNICVisible` Warning Event (D24) |
| `rdma-source` | Never; it reports `legacy` or `nic-slots` (D2) |
| `netdev` | A declared port couldn't be created (D6, D8) |
| `lldp` | `lldpd` isn't running, or a scale-out port has no named neighbor (D7, D9) |
| `sys-overlay` | The kernel refuses sysfs as an overlay lower layer, so no merged `/sys` is served (D12), or a listed port has no `device` link yet (D22). A simulated entry in `class/infiniband` or `class/infiniband_verbs` that clashes with a host one is only a note: `ok: true` with the clashing names in the reason, plus the `SysOverlayRDMANameClash` Warning Event (D26) |
| `procfs-hook` | The hook isn't installed, or timed out on a container (D13) |

All six components are listed under `components` in the agent's `/readyz`
after the first reconcile, whether the surfaces are on or off ([D19](#d19-readyz-components-when-the-network-surfaces-are-off)). Up is
`ok: true`; degraded is `ok: false` with a `reason`, and the overall probe
still returns 200; a surface that is off on the node is `ok: true` with the
reason `off: <why>`. `rdma-source` is never off: it always reads `ok: true`
with `nic-slots` or `legacy` as its reason. The e2e asserts that every
component is up before it checks anything else.

#### D16. Pinning Topograph in the e2e

[NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) renamed its API twice (`NodeGPUNICRailMapping` → `NodeGPUNICMapping` →
`NodeNICTopology`).

| Option | Pros | Cons |
|---|---|---|
| **`tests/e2e/topograph.lock.json`: repo, PR, full commit, archive checksum, and an `api` block (group, version, resource, kind, values key, plugin label, `lldpd` release). Expected NIC addresses and switch names are fixed in the test too ([D23](#d23-the-e2es-nic-side-comes-from-a-fixed-table-too)); the expected GPU-to-NIC pairs come from a fixed table taken from the GB300 capture, written by NIC slot and GPU index (`nic0`→GPU 1, `nic1`→GPU 0, `nic2`→GPU 3, `nic3`→GPU 2), so a wrong declaration fails the test** (recommended) | A rename is a one-file bump; the domain move doesn't break the table; the pairing is checked against hardware, not against Mokka's own input | Manual bumps while the PR is open; the table is per profile |
| Track the PR head | Always current | Breaks CI on every upstream push |
| Vendor Topograph | Offline builds | Large; stale |

The lock file and the fixed pairing table live in the parked Topograph PR, not
on `main`, until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges ([D27](#d27-topograph-code-and-tests-on-main)).

#### D17. `rdma_topo` in M1

| Option | Pros | Cons |
|---|---|---|
| **`rdma_topo topology` checked in M1 (closes [#995](https://github.com/NVIDIA/k8s-test-infra/issues/995) with [#1431](https://github.com/NVIDIA/k8s-test-infra/issues/1431)); `rdma_topo check` moves to [#1432](https://github.com/NVIDIA/k8s-test-infra/issues/1432) with config space** (recommended) | Uses what M1 renders; `check` needs ACS capabilities and IOMMU groups | [#995](https://github.com/NVIDIA/k8s-test-infra/issues/995) closes on half its scope |
| Both in M1 | One issue | Pulls config-space work into M1 |

### Decisions from the integration run

All M1 changes were first run together on Kind before any of them merged. The
stack worked, but each track had answered a few shared questions its own way,
and the answers disagreed. These decisions settle them for every track.

#### D19. `/readyz` components when the network surfaces are off

With the gate off, five components read `off: …` and `rdma-source` was
removed from the list; the feature gate docs said it isn't listed; this MEP
said every component is always listed.

| Option | Pros | Cons |
|---|---|---|
| **All six are always listed after the first reconcile. Off reads `ok: true` with reason `off: <why>`. `rdma-source` is never off: it always reads `ok: true` with `legacy` or `nic-slots`** (recommended, decided) | Matches the contract the e2e asserts; "off" can't be confused with "not wired", which is how a dropped wiring line went unnoticed; `rdma-source` stays the signal for which path runs, which matters most when the gate is off | Removing a component from the board goes away; the gate docs change |
| Components are absent when off | Smaller `/readyz` on GPU-only nodes | A missing component means either "off" or "broken wiring"; the legacy-path signal disappears exactly when that path runs |

#### D20. One rule for "this node gets the network surfaces"

There were three rules: one part used "NICs declared or kept" plus its own
last value, one used "declares NIC slots", and `netdev` used "has NICs". They
disagreed on a rejected declaration.

| Option | Pros | Cons |
|---|---|---|
| **One field, `State.NetworkSurfaces`, set once by the first enricher (`pcidomain`): the gate is on and NICs are declared or kept. Every part reads that field and nothing else. A rejected declaration with nothing kept leaves the surfaces on but empty, and the `nics` component says why** (recommended, decided) | One place to change; every component agrees on every node; the gate is read once | Parts that already landed their own rule switch to the field |
| A shared `State` method each part calls with the gate | No new field | Each part still reads the gate on its own, so they can drift |
| Keep the three | No work | They already disagree |

#### D21. One health Board and one way to get it

There were several copies of the health board, two ways to receive it, and
private fallbacks that created a board nobody served, so a dropped wiring line
passed every test and the component silently left `/readyz`.

| Option | Pros | Cons |
|---|---|---|
| **One copy of the board, with `Set` and `Merge` and no `Remove` ([D19](#d19-readyz-components-when-the-network-surfaces-are-off)). The agent builds it; each part gets it as a required `Options.Board` and fails construction on nil. No private fallbacks. A test lists the `/readyz` components after the first reconcile and expects all six. The first M1 change to merge carries the board; the others drop theirs** (recommended, decided) | A wiring mistake fails a test instead of hiding a component | Small edits in tracks 3 and 4 |
| Keep both wiring styles, add the listing test | Less churn | Two patterns to explain; fallbacks still hide mistakes in unit tests |

#### D22. A port re-created after Apply gets its `/sys` device link

`netdev` re-creates a lost port and rewrites the live ports file outside any
reconcile, while `sys-overlay` links ports only during Apply. A port that came
back later never got its `device` link, and `/readyz` stayed green.

| Option | Pros | Cons |
|---|---|---|
| **`netdev` requeues the agent after it changes the live ports file, so `sys-overlay` links the port on the next reconcile. `sys-overlay` also reports a listed but unlinked port as `ok: false` and retries** (recommended, decided) | Uses the agent's existing trigger; no new watcher; the degraded state is visible | A whole reconcile per port change, which is rare |
| `sys-overlay` watches the ports file | Reacts at once | A second trigger path and a watcher to test |
| Only report it degraded | Least code | Needs a restart to recover |

Running consumers still don't see a port re-created after they started
([D8](#d8-link-lifecycle-across-agent-restarts),
[D12](#d12-merging-simulated-entries-into-a-hostpath-sys)); this decision
covers pods created after the port came back.

#### D23. The e2e's NIC side comes from a fixed table too

[D16](#d16-pinning-topograph-in-the-e2e) made the slot-to-GPU side a fixed
table, but the NIC side (MAC or address to slot) still came from the agent's
own resolver, so swapping two NICs' addresses in the profile kept the e2e
green.

| Option | Pros | Cons |
|---|---|---|
| **A fixed slot-to-PF address table from the capture (bus, device, function and declared domain). The test applies only the domain moves the agent recorded in `pci-domains.yaml` and joins Topograph's and `rdma_topo`'s output by address. Switch names come from the stand-in rule as literals** (recommended, decided) | A wrong declaration fails the test; the domain move still works | The e2e no longer needs an exported resolver |
| Keep the resolver join | Already written | The test can't catch a wrong NIC address |

#### D24. Where the code and this MEP disagreed

| Point | Decision |
|---|---|
| With the `MOCK_IB` tier `off`, the new path drops the RDMA devices; this MEP said the tier doesn't decide | **Keep the code; fix the text.** The tier decides whether RDMA devices are shown, on both paths; the path decides where they come from ([D1](#d1-who-renders-the-nic-sysfs-tree), [D2](#d2-legacy-infiniband-block-during-the-transition)) |
| A visible host Mellanox NIC was only logged; this MEP said it degrades `pci-domains` | **Keep the code; fix the text.** `pci-domains` stays `ok: true` with a note, plus the `HostNICVisible` Warning Event. Nothing joins a host NIC to the simulated devices: after the domain move they sit in different PCI domains, and pairing goes only through declared switch ports and the VPD `V3` UUID. The one real overlap, no free domain, already degrades `pci-domains` through `PCIDomainClash` ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)). Degrading on a host NIC flagged healthy nodes and failed the e2e on hosts with a ConnectX card. Name clashes in `/sys/class`: [D26](#d26-simulated-rdma-devices-in-a-pods-sysclass) |
| Domains aren't rescanned on an unchanged resync; this MEP said they are | **Keep the code; fix the text.** Domains are chosen at start and when the declaration changes; a host device added later is seen after the agent restarts ([D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain)) |

#### D25. What the gate changes on a GPU-only node

With the gate on, a GPU-only node (for example `h100`) got 44 new kernel files
on its existing PCI functions (`modalias`, `uevent`, `subsystem`, and `driver`
on GPUs), and the chart mounted the node's network sysfs path there too. The
Goals say GPU-only users see no change.

| Option | Pros | Cons |
|---|---|---|
| **Nothing changes on a GPU-only node: the kernel files and the mount follow [D20](#d20-one-rule-for-this-node-gets-the-network-surfaces)'s rule. Wider kernel-file fidelity for GPU-only profiles becomes its own change later** (recommended, decided) | Matches the Goals; gate on and gate off are identical on GPU-only nodes, which the e2e can assert | GPU-only nodes wait for the kernel files |
| Keep the kernel files on every node; fix the Goals | GPUs look more real everywhere today | GPU-only users see a change |

#### D26. Simulated RDMA devices in a pod's `/sys/class`

The merged `/sys` first covered only the PCI tree and one entry per port, and
every `/sys/class/*` stayed the node's own. A selected pod therefore never saw
the simulated RDMA devices in `class/infiniband` or `class/infiniband_verbs`: it
saw the host's (a real `mlx5_0` on a host with a ConnectX card), or nothing.
The simulated devices were reachable only through their PCI path. `class/net`
is fine: simulated ports are real interfaces.

| Option | Pros | Cons |
|---|---|---|
| **Merge `class/infiniband` and `class/infiniband_verbs` too. The renderer writes their links into the rendered tree, `sys-overlay` copies them, and the NRI plugin adds two overlays with the simulated layer on top. On a name clash the simulated entry wins (the pod is meant to see the simulated node; the host device stays reachable by its PCI path), and `sys-overlay` stays `ok: true` with the clashing names in its reason, plus a `SysOverlayRDMANameClash` Warning Event** (recommended, decided; a clash is a note, as for a host NIC in [D24](#d24-where-the-code-and-this-mep-disagreed), because GitHub's hosted runners and Azure VMs carry a real `mlx5_0` and `uverbs0`) | A pod sees the same RDMA devices as a direct reader of the rendered tree; tools that start from `class/infiniband` work in M1 | Two more overlays; depends on the renderer writing the class links |
| Keep `/sys/class` the node's; document the PCI path | No work | Pods see the host's RDMA devices, or none, under the class names |
| Number simulated devices after the host's | No clash | Stops matching the capture |

What the renderer writes for this: `class/infiniband/mlx5_N` is already a link
to `<PF>/infiniband/mlx5_N`. `class/infiniband_verbs` used to be plain
directories written by `ib`; `nicsysfs` now renders
`<PF>/infiniband_verbs/uverbsN` (`ibdev`, `abi_version`, `dev` and the device
link) with its class link, and owns the whole class, because the two
simulators stage in parallel and each prunes what it doesn't own.
`class/infiniband_mad` stays with `ib` as plain directories and is not merged
into pods in M1.

The overlay needs the class directory to exist on the node, which happens only
where the kernel loaded the RDMA modules, and sysfs refuses `mkdir`. The agent
loads the modules where they are missing ([D28](#d28-the-node-agent-loads-the-rdma-core-modules)). Where the directory is still
missing, the NRI plugin adds no overlay and `sys-overlay` reads `ok: true`
with a note that pods reach the simulated RDMA devices by their PCI path.

The NRI plugin and `sys-overlay` treat an interface as a simulated port only if
it carries `netdev`'s alias, as for the per-port overlays
([D12](#d12-merging-simulated-entries-into-a-hostpath-sys)).

#### D27. Topograph code and tests on `main`

Topograph's GPU-to-NIC mapping is still an open PR ([NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676)), and it has
renamed its API twice. A Mokka e2e pinned to it would put an unmerged upstream
PR into Mokka's `main` CI.

| Option | Pros | Cons |
|---|---|---|
| **Nothing from Topograph lands on `main` (lock file, harness, CI job, docs) until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges upstream, ideally in a release. `main` proves the pairing with `rdma_topo` and Mokka's own checks; the Topograph run stays a local Kind check and a parked PR, with its results recorded in the M1 PRs** (recommended, decided) | `main` depends only on released or merged upstream code; no churn from the upstream renames | Topograph's acceptance isn't in `main`'s CI until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges |
| Land the pinned e2e now (D16 as first written) | CI proves the headline use case | An unmerged upstream PR in `main`'s CI; red jobs while it changes |

[D16](#d16-pinning-topograph-in-the-e2e)'s lock file and fixed pairing table
still apply, inside the parked PR.

#### D28. The node agent loads the RDMA core modules

[D26](#d26-simulated-rdma-devices-in-a-pods-sysclass)'s class overlays need
`/sys/class/infiniband` and `/sys/class/infiniband_verbs` on the node, which
exist only once the kernel has loaded `ib_core` and `ib_uverbs`. GitHub's
hosted runners already have them (Azure attaches a Mellanox VF); most Linux
hosts without RDMA hardware don't, so their pods would reach the simulated
RDMA devices only by PCI path. The modules need no hardware.

| Option | Pros | Cons |
|---|---|---|
| **The node agent loads `ib_core` and `ib_uverbs` before it reports ready, on a node with `State.NetworkSurfaces` and simulated RDMA devices whose kernel lacks the class directories. It reads the node's `/lib/modules` read-only and needs `CAP_SYS_MODULE`. A chart value turns it off. It never unloads them: other software may use them, and an idle module costs nothing. If loading fails (no RDMA in the kernel, as on Docker Desktop, or modules blocked), it fails open: `sys-overlay`'s note says which class is missing and why** (recommended, decided) | Full class view on any stock Linux host with no setup; same result on CI and dev hosts | Mokka changes the host kernel's state, and the modules stay after uninstall (documented); one more capability for the agent |
| Document a manual `modprobe` | Mokka never touches the kernel | Every user must know and run it; most won't, and fidelity silently drops |

### Test plan

- Unit tests per renderer package against rendered trees, including the
  crosswise `V3` pairing and every profile with NIC slots.
- In the parked Topograph PR, off `main` until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges ([D27](#d27-topograph-code-and-tests-on-main)):
  Topograph's `pkg/pcitopo` and mapping code against a rendered tree in Go
  tests, at the pinned commit.
- The rendered-level check against the GB300 captures in CI ([#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359)), with the domain move undone: M2.
- The Topograph e2e ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455)), on a local Kind cluster and in the parked PR ([D27](#d27-topograph-code-and-tests-on-main)): every health component up first; unmodified Topograph on Kind; pairs and NIC addresses against fixed tables from the capture ([D23](#d23-the-e2es-nic-side-comes-from-a-fixed-table-too)); switch names as literals from the stand-in rule; a port flap; front-end NICs absent; on a GPU-only profile, gate on and gate off look the same ([D25](#d25-what-the-gate-changes-on-a-gpu-only-node)).
- Once on an x86 GitHub-hosted runner (`ubuntu-latest`) before track 3 merges: the integration prototype, to check the merged `/sys` and the domain move with a host `pci0000:00`.
- Lifecycle: restart and uninstall leave no links, namespaces or processes.

### Implementation order

Tracks 1–4 start in parallel from `main`. Inside a track, tasks land in order,
one PR per task. Track 5 can be written now, but its tests pass only once
tracks 2–4 merge; its Topograph part stays a parked PR until [NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) merges
([D27](#d27-topograph-code-and-tests-on-main)).

Before merging, tracks 2–5 become one stack of dependent PRs in the order
2 → 4 → 3 → 5, so the shared wiring (`cmd/node-agent/main.go`,
`internal/agent`, the chart helpers, the live ports package, the docs)
conflicts once instead of on every landing. The restack happens once the code
is ready: no open decisions, an integration run with every gap closed, CI green
and the review bot clean on every PR. Until then each track keeps its own
chain of PRs, and shared files stay byte-identical where two tracks carry
them. At the restack, each PR keeps the commits a reviewer has seen, as they are,
and folds later small fixes into one or two commits; merging squashes each PR
anyway. Stacked PRs are not merged by the merge bot.

Moved to M2 during review: [#1359](https://github.com/NVIDIA/k8s-test-infra/issues/1359), the rendered-level check against captures, with the `diff` undo of the domain move. It waits on PR [#1353](https://github.com/NVIDIA/k8s-test-infra/pull/1353) and [#1268](https://github.com/NVIDIA/k8s-test-infra/issues/1268), and the e2e's fixed pairing table covers the risk it guarded in M1.

#### Tracks

| Track | What we're building | Tasks, in order | Key decisions | Depends on |
|---|---|---|---|---|
| 1. Design | This decision record, published as a MEP so reviewers agree on the approach before the code lands. It may stay standalone or fold into the MEP-0014 amendment ([#1456](https://github.com/NVIDIA/k8s-test-infra/issues/1456)) | This MEP | All | — |
| 2. NIC hardware view | A simulated node shows its NICs in the PCI device tree as real hardware does: each port's PCI function with real IDs and driver, the PCIe switches above it, the Data Direct functions next to each GPU and the VPD that says which NIC serves which GPU. Each RDMA device then hangs off its NIC, all drawn by one renderer | [#1430](https://github.com/NVIDIA/k8s-test-infra/issues/1430) → [#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470) → [#1431](https://github.com/NVIDIA/k8s-test-infra/issues/1431) → [#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434); [#265](https://github.com/NVIDIA/k8s-test-infra/issues/265) reviewed, no PR | [D1](#d1-who-renders-the-nic-sysfs-tree) on the new path, one renderer draws the whole NIC tree and `ib` only fills in runtime values<br>[D2](#d2-legacy-infiniband-block-during-the-transition) profiles with NIC slots take the new path; today's `ib` code stays, unchanged, for every other node and when the gate is off<br>[D3](#d3-runtime-values-across-a-re-render) values set at runtime, such as LIDs, survive a re-render<br>[D4](#d4-front-end-nics) front-end NICs are shown as devices but get no switch<br>[D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain) on nodes with NIC slots, move a PCI domain the host already uses to a free one | `main` |
| 3. Daemons see the simulated node | Node daemons such as Topograph read the node's real `/sys` through a hostPath and GPU UUIDs from `/proc`. Mokka's NRI plugin merges the simulated NICs and GPUs into what selected pods see, without hiding the host's own entries and without ever failing a container | [#1454](https://github.com/NVIDIA/k8s-test-infra/issues/1454) → [#1442](https://github.com/NVIDIA/k8s-test-infra/issues/1442) | [D11](#d11-which-containers-get-the-simulated-surfaces) only pods that mount the node's `/sys` and opt in get the view<br>[D12](#d12-merging-simulated-entries-into-a-hostpath-sys) merge into the host's `/sys` without hiding host entries<br>[D13](#d13-gpu-procfs-for-static-go-readers) a hardened hook adds `/proc/driver` for static Go readers | `main`; a sample live-ports file until track 4 merges; one run on an x86 runner before it merges |
| 4. Network ports and LLDP | Each simulated Ethernet port becomes a real network interface on the node, cabled to a stand-in switch that announces itself over LLDP, so tools that ask "which switch is this NIC on?" get an answer | [#1440](https://github.com/NVIDIA/k8s-test-infra/issues/1440) → [#1447](https://github.com/NVIDIA/k8s-test-infra/issues/1447) | [D6](#d6-ethernet-port-mechanism) each Ethernet port is a veth<br>[D7](#d7-who-sends-the-switch-side-of-lldp) the agent sends the switch's LLDP frames itself<br>[D8](#d8-link-lifecycle-across-agent-restarts) ports die with the agent and come back when it starts<br>[D9](#d9-the-nodes-lldpd) one `lldpd` 1.0.18 per node, with a Mokka-owned socket<br>[D10](#d10-stand-in-switch-names) each port's switch is a field in the state; a stand-in fills it for now<br>[D18](#d18-who-owns-the-nodes-network-objects) a new `netdev` simulator owns ports and LLDP | `main` |
| 5. Proof end to end | Unmodified Topograph on Kind publishes the right GPU-to-NIC pairs and switch names for a GB300 Ethernet node, checked against a pairing table from the real tray, after confirming every simulated surface reports healthy; `rdma_topo` reads the same pairs | [#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455) → [#995](https://github.com/NVIDIA/k8s-test-infra/issues/995) | [D14](#d14-classnetbonding_masters) `bonding_masters`: Topograph fixes it; the e2e reports it clearly<br>[D16](#d16-pinning-topograph-in-the-e2e) pin Topograph in a lock file; check pairs against a fixed table from the capture<br>[D17](#d17-rdma_topo-in-m1) `rdma_topo topology` now, `check` later<br>[D27](#d27-topograph-code-and-tests-on-main) Topograph stays off `main` until it merges upstream | Tracks 2–4 to pass |

All of tracks 2–4 apply [D15](#d15-how-the-new-behaviour-is-enabled) on by default; one gate turns it all off.

Why five tracks: [#1454](https://github.com/NVIDIA/k8s-test-infra/issues/1454) sits with [#1442](https://github.com/NVIDIA/k8s-test-infra/issues/1442) because both use the same rule for which
pods get the view (D11), and [#265](https://github.com/NVIDIA/k8s-test-infra/issues/265) sits with the NIC tree because its open items
are PCI work.

#### Tasks

| Track | Task | What it does | Key decisions | Validated by ([Appendix A](#appendix-a-validation)) |
|---|---|---|---|---|
| 1 | This MEP | Records the decisions and opens them for review | All | — |
| 2 | [#1430](https://github.com/NVIDIA/k8s-test-infra/issues/1430) NIC PCI functions | Each NIC port appears as a PCI device: `lspci` shows it with the real vendor, device and class, bound to `mlx5_core`, on the right NUMA node. On nodes with NIC slots, GPUs also get the `config`, `modalias` and `driver` entries Topograph needs ([D25](#d25-what-the-gate-changes-on-a-gpu-only-node)) | — | [NIC PCI tree](#nic-pci-tree-data-direct-and-vpd) |
| 2 | [#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470) Move a clashing PCI domain | On a node with NIC slots, if the host already uses a PCI domain the profile declares (Docker Desktop and most Linux hosts use `0000`), Mokka moves its own simulated devices in that domain to a free one, usually `0001`, so they never hide the host's devices in the merged `/sys`. Bus, device and function numbers stay; NVML, DRA and interface names follow the move; the agent reports it. GPU-only profiles never move | [D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain) on nodes with NIC slots, move a PCI domain the host already uses to a free one<br>[D15](#d15-how-the-new-behaviour-is-enabled) on by default; one gate turns it all off | [PCI domain remap](#pci-domain-remap) |
| 2 | [#1431](https://github.com/NVIDIA/k8s-test-infra/issues/1431) NIC-to-GPU pairing data | Adds what ties a NIC to its GPU: the PCIe switch ports above each NIC, a Data Direct function in each GPU's PCI domain, and the VPD whose `V3` UUID pairs them, crosswise on GB300 as on the real tray | [D1](#d1-who-renders-the-nic-sysfs-tree) on the new path, one renderer draws the whole NIC tree and `ib` only fills in runtime values | [NIC PCI tree](#nic-pci-tree-data-direct-and-vpd) |
| 2 | [#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434) RDMA devices on their NICs, one renderer | Each RDMA device (`mlx5_0`…) points to its NIC's PCI function, as in Linux. On nodes whose profile declares NIC slots, `pcibus` draws the whole NIC tree through a new `nicsysfs` library and `ib` only writes runtime values such as LIDs, which survive a re-render. Every other node, and every node with the gate off, keeps today's `ib` code untouched; the agent reports which path a node runs, and today's InfiniBand tests keep running on the legacy path | [D1](#d1-who-renders-the-nic-sysfs-tree) on the new path, one renderer draws the whole NIC tree and `ib` only fills in runtime values<br>[D2](#d2-legacy-infiniband-block-during-the-transition) profiles with NIC slots take the new path; today's `ib` code stays, unchanged, for every other node and when the gate is off<br>[D3](#d3-runtime-values-across-a-re-render) values set at runtime, such as LIDs, survive a re-render<br>[D4](#d4-front-end-nics) front-end NICs are shown as devices but get no switch | [One renderer](#one-renderer-and-runtime-values) |
| 2 | [#265](https://github.com/NVIDIA/k8s-test-infra/issues/265) PCIe topology tracker | Checks what M1 leaves open and records it on the tracking issue; no code | — | — |
| 3 | [#1454](https://github.com/NVIDIA/k8s-test-infra/issues/1454) Who gets the view, and GPU `/proc` | Picks the pods that get the simulated view: they mount the node's `/sys` and carry a Mokka label or match a selector in chart values. Gives them `/proc/driver/nvidia`, where static Go programs read GPU UUIDs, through a hardened container hook that never fails a container | [D11](#d11-which-containers-get-the-simulated-surfaces) only pods that mount the node's `/sys` and opt in get the view<br>[D13](#d13-gpu-procfs-for-static-go-readers) a hardened hook adds `/proc/driver` for static Go readers | [Merged `/sys` and GPU procfs](#merged-sys-and-gpu-procfs); MEP-0005's hook ([PR #916](https://github.com/NVIDIA/k8s-test-infra/pull/916)) |
| 3 | [#1442](https://github.com/NVIDIA/k8s-test-infra/issues/1442) Merged `/sys` | Those pods see the simulated PCI tree, `class/infiniband` and `class/infiniband_verbs` merged into the node's `/sys`, and each simulated interface gets its `device` link to its NIC, while host devices stay live | [D12](#d12-merging-simulated-entries-into-a-hostpath-sys) merge into the host's `/sys` without hiding host entries | [Merged `/sys` and GPU procfs](#merged-sys-and-gpu-procfs); [Node integration](#node-integration-and-lifecycle) |
| 4 | [#1440](https://github.com/NVIDIA/k8s-test-infra/issues/1440) Ports as network interfaces | A new `netdev` simulator creates a veth per Ethernet port with the declared name and MAC; the far ends live in a namespace the agent holds; ports go away with the agent and come back when it starts; it publishes the list of live ports for track 3 | [D6](#d6-ethernet-port-mechanism) each Ethernet port is a veth<br>[D8](#d8-link-lifecycle-across-agent-restarts) ports die with the agent and come back when it starts<br>[D18](#d18-who-owns-the-nodes-network-objects) a new `netdev` simulator owns ports and LLDP | [Node integration](#node-integration-and-lifecycle); [LLDP over veth](#lldp-over-veth) |
| 4 | [#1447](https://github.com/NVIDIA/k8s-test-infra/issues/1447) LLDP neighbors | Each port's switch comes from a peer field in the state, filled by a stand-in for now; the agent sends that switch's LLDP announcements on the far ends; one `lldpd` on the node records them for consumers; the node is ready once every scale-out port has a neighbor | [D4](#d4-front-end-nics) front-end NICs are shown as devices but get no switch<br>[D7](#d7-who-sends-the-switch-side-of-lldp) the agent sends the switch's LLDP frames itself<br>[D9](#d9-the-nodes-lldpd) one `lldpd` 1.0.18 per node, with a Mokka-owned socket<br>[D10](#d10-stand-in-switch-names) each port's switch is a field in the state; a stand-in fills it for now | [LLDP over veth](#lldp-over-veth) |
| 5 | [#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455) Topograph e2e | Checks every health component is up, then installs pinned, unmodified Topograph on Kind with `gb300` on Ethernet and checks each scale-out NIC's GPU against the fixed crosswise table from the capture, its switch, front-end NICs absent, and a port flap. Stops with a clear message if the node has `bonding_masters`. Stays a parked PR, off `main`, until Topograph's mapping merges upstream ([D27](#d27-topograph-code-and-tests-on-main)) | [D4](#d4-front-end-nics) front-end NICs are shown as devices but get no switch<br>[D14](#d14-classnetbonding_masters) `bonding_masters`: Topograph fixes it; the e2e reports it clearly<br>[D16](#d16-pinning-topograph-in-the-e2e) pin Topograph in a lock file; check pairs against a fixed table from the capture | [Topograph harness](#topograph-harness); [Node integration](#node-integration-and-lifecycle) |
| 5 | [#995](https://github.com/NVIDIA/k8s-test-infra/issues/995) `rdma_topo` | `rdma_topo topology` lists the same NIC-GPU pairs from the rendered tree | [D17](#d17-rdma_topo-in-m1) `rdma_topo topology` now, `check` later | — |

The prototypes are throwaway code and are not published. Each PR rebuilds
what they proved at production quality, without prototype-only workarounds
such as hiding `bonding_masters` from consumers.

#### Contracts between parallel tracks

- **Feature gate** `NodeNetworkSurfaces` (beta, on by default): tracks 2
  ([#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470)), 3 and 4 need it. The first PR to merge registers it; the others rebase.
  Parts don't read the gate themselves: they read `State.NetworkSurfaces` ([D20](#d20-one-rule-for-this-node-gets-the-network-surfaces)).
- **Live ports** (track 4 writes, track 3 reads): the `netdev` simulator
  writes `network/ports` under the agent's host path, one line per port whose veth exists:
  `<ifname> <mac> <function> <switch> <switch-port>`, with `-` for a port
  without a neighbor. A line is added only after the veth exists and removed
  before the veth is deleted. The file is changed in place with a single
  write, never by rename, like every file under the delivered tree (D3, D12).
  The format lives in one shared Go type that both tracks import.
- **PF paths** (track 2 renders, track 3 reads): a port's `device` link targets
  the PF that the rendered tree lists at `bus/pci/devices/<bdf>`. Track 3
  resolves it from the tree, never from a fixed layout.
- **Interface names** come from `State.NICs`, so track 2's domain remap reaches
  track 4's veths without extra work.
- **Health components** (tracks 2–4 set them, track 5 asserts them):
  `pci-domains` and `rdma-source` (track 2), `sys-overlay` and `procfs-hook`
  (track 3), and `netdev` and `lldp` (track 4), in the `/readyz` form given
  under [D15](#d15-how-the-new-behaviour-is-enabled) and [D19](#d19-readyz-components-when-the-network-surfaces-are-off). All parts publish
  through one shared health board that the agent's readiness merges last
  without changing the overall result; each part gets it as a required
  `Options.Board` ([D21](#d21-one-health-board-and-one-way-to-get-it)). A simulator whose surface degrades stays ready.
- **NIC slot in the e2e** (track 5): the e2e takes each slot's PF address
  from a fixed table, applies only the domain moves recorded in
  `pci-domains.yaml`, and joins Topograph's and `rdma_topo`'s output by
  address ([D23](#d23-the-e2es-nic-side-comes-from-a-fixed-table-too)). The slot-to-GPU table stays fixed in the test
  ([D16](#d16-pinning-topograph-in-the-e2e)).

## Open Questions

- Check the agent's LLDP frames against a capture from a real or emulated switch.
- Whether the GitHub-hosted runner loads the bonding module (D14); the parked Topograph PR's first CI run answers it ([D27](#d27-topograph-code-and-tests-on-main)).
- x86 hosts: answered by the one-off run on `ubuntu-latest` before track 3 merges (Test plan).
- What to ask MEP-0005 ([PR #916](https://github.com/NVIDIA/k8s-test-infra/pull/916)): update its motivation for GPU Operator v26.7.3, treat node-wide procfs as a later widening of the same hook, and say hostPath `/sys` delivery belongs to MEP-0014 (D13).
- CRI-O and crun for the procfs hook (D13).
- Whether the values selector in D11 stays once Topograph renders `podLabels`.
- Gaps to raise with Topograph, none posted yet: `bonding_masters` (D14); an
  Ethernet PF without RDMA maps to `none`; an empty `lldpcli` reply passes
  silently (D9); one unreadable VPD fails the node; the docs say Pod Security
  `baseline` where the broker needs `privileged`; `podLabels` is not rendered;
  the default `lldpd` socket path.

## Drawbacks

- Mokka creates kernel objects, runs a daemon and may load kernel modules
  ([D28](#d28-the-node-agent-loads-the-rdma-core-modules)) on the node for the first time, which widens what an install can
  affect.
- Mokka builds LLDP frames itself, so their fidelity rests on a comparison
  with a real switch.
- The delivery rule needs each consumer opted in, unlike a real node.

## Alternatives

Each decision lists its alternatives. Approaches rejected for M1 as a whole:

- **Ask Topograph for a test-only switch source** — skips the LLDP path real
  clusters use, so the test proves less.
- **Wait for the generated fabric (M5)** — the Topograph team wants to test
  now, and the node surfaces are needed either way.

## Appendix A: Validation

Seven throwaway prototypes tested the recommended options before this MEP was
written. Their code is not published; this appendix records what each one
measured. Unless a section says otherwise, they ran on temporary Kind clusters
(Kind v0.31.0, node image v1.35.0, containerd 2.2.0, runc 1.2.9) on Docker
Desktop, arm64, kernel 6.12.65; used Topograph from
[NVIDIA/topograph#676](https://github.com/NVIDIA/topograph/pull/676) at commit
`c42edfd`, unmodified; and rendered the `gb300` profile with its four
ConnectX-8 slots in `eth-multiplane` (16 scale-out ports, 2 BlueField-3
front-end ports). Identifiers were synthetic.

### LLDP over veth

Backs [D6](#d6-ethernet-port-mechanism), [D7](#d7-who-sends-the-switch-side-of-lldp),
[D9](#d9-the-nodes-lldpd) and [D10](#d10-stand-in-switch-names).

- A veth per port, with one `lldpd` 1.0.18 in the node's network namespace
  limited by `-I` to the simulated ports, gave a named neighbor on 18 of 18
  ports. A non-root reader shaped like Topograph's broker (uid 65532, the
  socket's group in `supplementalGroups`) ran Topograph's own LLDP parsing and
  switch binding and kept 18 of 18 NICs, each with its stand-in switch name.
  Without the group it got `Permission denied`.
- Two switch sides were compared. One `lldpd` per stand-in switch, each in its
  own namespace, took 17 processes per node (12 `lldpd` and 5 namespace
  holders). The agent writing each port's frame over `AF_PACKET` took 2 `lldpd`
  processes and the sender, about 15 MB RSS in all. Idle CPU was the same
  for both, about 0.5 millicores, almost all of it the node's `lldpd`. Both
  passed the same checks.
- Far ends in the node's own namespace failed next to a node's own `lldpd`
  (Debian's 1.0.16 on all interfaces): Mokka's socket listed the node itself as
  a second neighbor on every port, and Topograph rejected every port. After a
  SIGKILL, 36 links stayed on the node. With the far ends in a namespace held
  only by the sender, SIGTERM, SIGKILL and `kubectl delete ds` all left no links,
  and a node's own `lldpd` did not affect Mokka's socket.
- With the start order veths, then the node's `lldpd` until it lists every
  port, then the switch side, all neighbors appeared 0.3–0.9 s after the veths
  at the default 30 s interval. A far end taken down dropped its neighbor at
  once; brought up, it was back within 1 s. Frames that stopped dropped every
  neighbor after the 120 s TTL.
- Version matrix: `lldpcli` and `lldpd` 1.0.18 and 1.0.19 interoperate in both
  directions; 1.0.16 and 1.0.23 work with neither. An older `lldpcli` against a
  newer daemon prints an empty neighbor list and exits 0.
- `lldpd` 1.0.18 built from Debian trixie's source package on the agent's
  `bookworm-slim` base adds about 2.2 MB, including `libevent` and `libbsd`.

### NIC PCI tree, Data Direct and VPD

Backs [D1](#d1-who-renders-the-nic-sysfs-tree), [D2](#d2-legacy-infiniband-block-during-the-transition),
[D4](#d4-front-end-nics) and [D17](#d17-rdma_topo-in-m1).

- From `State.NICs`, the prototype rendered root ports, the NICs' PCIe switch
  ports, network PFs, a Data Direct function in each GPU's PCI domain, binary
  VPD whose `V3` keyword is shared by each PF and its chip's Data Direct
  function, and RDMA devices and netdevs inside their PFs.
- Topograph's `pkg/pcitopo` and `pkg/addons/nictopology`, run in Go tests
  against the rendered tree, put all 16 ConnectX-8 interfaces in `data-direct`
  mode with the crosswise GPU of the real tray (`nic0`→GPU 1, `nic1`→GPU 0,
  `nic2`→GPU 3, `nic3`→GPU 2), in both `eth-multiplane` and the default
  InfiniBand configuration. The front-end NIC fell back to its NUMA node's GPUs.
- `rdma_topo topology` (rdma-core `4b7b208c6`) gave the same four pairs.
  `rdma_topo check` failed on ACS capabilities in config space and IOMMU
  groups.
- `lspci -nn` and `lspci -t` in a Kind pod listed the functions with their real
  IDs and drew the captured hierarchy.
- The legacy `infiniband` block and `State.NICs` agreed on RDMA device names
  only, and only in the InfiniBand default; PCI addresses, IDs, counts and GPU
  pairs all differed. With both rendered, Topograph's mapping aborted.
- Compared with a GB300 RoCE hardware capture, every PCI identity, PCIe switch,
  GPU placement and Data Direct relation matched (683 checks). The 580
  differences came from 6 classified causes: attributes the prototype doesn't
  render, or values the profile declares differently. The remaining checks
  were out of scope by design, such as VFs that cluster software creates.
- Requirements it found: every function, GPUs included, needs `config` and
  `modalias`; GPUs need a `driver` link; `vpd` must be owned by root with mode
  0600.

### One renderer and runtime values

Backs [D1](#d1-who-renders-the-nic-sysfs-tree) and [D3](#d3-runtime-values-across-a-re-render).

- `ib`'s scanner, the `mock-ib` daemon and `ibstat`, `ibstatus`,
  `ibv_devinfo -l`, `ibv_devices`, `sminfo` and `ibping` ran on the single
  renderer's tree after four changes in `ib`: prune only its own scope, remove
  only its own files on discard, derive the port GUID from GID 0 (the kernel
  has no `port_guid` file), and point `MOCK_IB_ROOT` at the shared root. The
  shims needed no change. The prototype moved every node to the shared root;
  D2 keeps legacy nodes on today's code instead.
- Nodes showed exactly the declared RDMA devices: 6 on `gb300` by default, 18
  in `eth-multiplane`. Legacy profiles (`h100`, `gb200`) rendered byte-identical
  trees.
- A LID, a GID and a counter written at run time survived a config change, an
  agent restart and a NIC change that left the device as it was, and reset
  when the device's identity changed under the same name. Skipping files that
  already exist failed that last case: an InfiniBand LID stayed on a port that
  had turned RoCE.
- Removing a NIC, shrinking the device set, failing open and re-adding the
  slots each left every class link resolving into a function and no entry
  without its link.

### PCI domain remap

Backs [D5](#d5-pci-addresses-on-a-host-that-uses-the-same-domain).

- An enricher that runs before every simulator rewrote the addresses, derived
  interface names and mock NVML's engine config. No simulator changed, and
  every surface agreed.
- The Docker Desktop VM uses only domain `0000` (14 functions), which moved to
  `0001`. A real GB300 tray uses 14 domains, so all nine declared domains would
  move there; identical hosts chose identically.
- An offset of `0x1000` gives `enP4096p3s0f0np0`, 16 characters, which the
  kernel refuses as an interface name.
- Topograph, `rdma_topo topology`, mock NVML bus IDs and the DRA library's
  `pcieRoot` (`k8s.io/dynamic-resource-allocation` v0.37.1, run against the
  tree) gave the declared pairs and roots after `0000` moved, and again with
  `0008` forced to move as well.
- With the move undone, the comparison with the RoCE capture was
  byte-identical to a run without a move; without the undo it reported 215
  unclassified differences.
- When the host and the mock share a domain, their two `pci0000:00` roots
  merge in an overlay, and DRA gives a host NIC and a simulated NIC the same
  `pcieRoot`.
- The prototype moved domains on every profile; D5 restricts the move to
  nodes with NIC slots and the gate on.

### Merged `/sys` and GPU procfs

Backs [D11](#d11-which-containers-get-the-simulated-surfaces),
[D12](#d12-merging-simulated-entries-into-a-hostpath-sys) and
[D13](#d13-gpu-procfs-for-static-go-readers).

- In "ports" mode, a pod's hostPath `/sys/class/net/<port>` kept the kernel's
  live attributes and gained a `device` link into the simulated tree, while
  `eth0` and every other host entry stayed the kernel's own. It took 3 mounts
  plus one per port, against 2 + 21 bind mounts for the earlier per-entry
  approach on the same kind of VM, and no refresh loop.
- NFD kept all 53 host labels and added `pci-15b3.present` and `rdma.capable`.
  node_exporter's CPU, disk and collector results matched a run without Mokka;
  the simulated ports appeared among its interfaces.
- Serving every container with a hostPath `/sys` changed NFD's labels on nodes
  of GPU-only users, which is why D11 selects by label.
- `hostNetwork` makes no difference to a hostPath `/sys`: it shows the node's
  network namespace either way.
- A non-root static Go reader got 0 of 4 GPU UUIDs from `/proc/driver/nvidia`,
  in a GPU pod and a non-GPU pod alike. With an OCI `createContainer` hook,
  attached through NRI, that binds the staged `/proc/driver`, it got 4 of 4,
  and Topograph's sysfs topology collector succeeded.

### Topograph harness

Backs [D14](#d14-classnetbonding_masters) and [D16](#d16-pinning-topograph-in-the-e2e).

- Topograph's chart, installed unchanged with a hand-built GB300 fixture,
  published a `NodeNICTopology` that was correct for each chip's PF0,
  crosswise pairing and switch names included. Link down and link up behaved
  as documented.
- PFs without an RDMA device published `mappingMode: none`; this is the
  bonded-port gap listed under Notes.
- Its input contract, read from the code and confirmed at run time: hostPath
  `/sys` is fixed in the chart; GPU UUIDs come from the broker's own `/proc`; the
  VPD reader runs as uid 0 without `CAP_DAC_OVERRIDE`, so `vpd` must be owned
  by root; any unparseable PCI link or unreadable Mellanox VPD fails the whole
  refresh; a regular file in `class/net` (`bonding_masters`) fails every
  refresh with `ENOTDIR`; the release namespace needs Pod Security
  `privileged`.
- After a successful refresh Topograph waits the full refresh interval (10
  minutes by default), so a partial first read lasts that long.

### Node integration and lifecycle

Backs [D8](#d8-link-lifecycle-across-agent-restarts), [D11](#d11-which-containers-get-the-simulated-surfaces),
[D13](#d13-gpu-procfs-for-static-go-readers) and [D18](#d18-who-owns-the-nodes-network-objects).

The LLDP, sysfs and procfs prototypes merged into one agent, with unmodified
Topograph at a 15 s refresh interval.

- Topograph published 16 NICs, all `data-direct`, with the crosswise pairs,
  switch names `leaf-plane0` to `leaf-plane3`, and no front-end NICs. Taking
  one far end down dropped that NIC at the next refresh; bringing it up
  restored it. This run needed a prototype-only mask for `bonding_masters`.
- Ports that die with the agent (D8's recommended option): after a container
  restart, a SIGKILL or a rollout restart, LLDP neighbors and GPU UUIDs came
  back within seconds, but a running consumer lost all 18 `device` links until
  it restarted. A consumer created while the agent pod was down was not served.
- Ports that persist (D8's alternative): the same interface indexes and 18 of
  18 `device` links across all three restarts. Telling a restart from an
  uninstall needed the agent to read its own DaemonSet on SIGTERM and treat any
  API error as teardown, since Helm deletes the ServiceAccount first. A Helm
  pre-delete hook missed `kubectl delete ds`.
- `lldpd` restarting with the agent brought neighbors back in about 3 s. After
  a SIGKILL, one Topograph refresh failed on the stale socket and the next
  succeeded.
- The hardened `/proc/driver` hook gave a non-root reader 4 of 4 GPU UUIDs, kept
  the host's own `/proc/driver/rtc`, and mounted read-only. A 10 s stall hit
  the hook's 2 s deadline and the container still started; a missing staged
  tree let it start without the entries; a hook that exits 1 failed the
  container. The bind-the-parent and read-only fixes in D13 came from this run.
- The selection rule served only pods with a hostPath `/sys` and the label or a
  selector match, and never `kube-system`.
