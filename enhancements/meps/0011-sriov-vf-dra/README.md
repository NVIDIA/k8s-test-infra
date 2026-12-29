# MEP-0011: Simulate SR-IOV virtual functions for the SR-IOV DRA driver

Author: [Giulio Calzolari](https://github.com/giuliocalzo)

Status: draft. Builds on the NIC stack of
[MEP-0014](../0014-network-simulation/README.md) (architecture),
[MEP-0016](../0016-nic-declaration/README.md) (NIC declaration) and
[MEP-0017](../0017-gpu-nic-locality/README.md) (M1 rendering). This document
records only what SR-IOV virtual functions (VFs) add to them.

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [What the driver reads](#what-the-driver-reads)
  - [What the NIC stack already provides](#what-the-nic-stack-already-provides)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Evidence](#evidence)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Declaration: where the VFs sit](#declaration-where-the-vfs-sit)
  - [Boot state: how many VFs are enabled](#boot-state-how-many-vfs-are-enabled)
  - [Resolved state](#resolved-state)
  - [Rendering](#rendering)
  - [Delivery to the driver](#delivery-to-the-driver)
  - [Guide](#guide)
  - [Test plan](#test-plan)
  - [Compatibility](#compatibility)
  - [Implementation order](#implementation-order)
- [Open Questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

A simulated node already shows its NIC physical functions (PFs) in a
kernel-shaped PCI tree, with a netdev per Ethernet port. This MEP adds the VFs
a real node shows once an administrator enables SR-IOV. The profile's NIC
declaration already says how many VFs a function can have (`totalVFs`) and
what they look like (`vfType`); this MEP adds where they sit (`vfOffset`,
`vfStride`) and a node-image setting for how many are enabled at boot
(`software.sriov.numVFs`, beside `software.rdma`). The node agent resolves the
VFs into `State.NICs` and `pcisysfs` renders them with the `physfn`,
`virtfnN` and `sriov_*` entries the kernel produces.

The [SR-IOV DRA driver](https://github.com/k8snetworkplumbingwg/dra-driver-sriov)
then discovers them unmodified, publishes each VF as a `ResourceSlice` device,
and allocates claims against them. Delivery of the PCI tree to the driver's
container uses the per-container `/sys` view being built for the RDMA device
plugin ([#1443](https://github.com/NVIDIA/k8s-test-infra/issues/1443)); this
MEP adds no mechanism of its own. The guide runs the driver in
`configurationMode=MULTUS`, where a claimed pod reaches `Running`.

## Motivation

[MEP-0014](../0014-network-simulation/README.md) lists the SR-IOV DRA driver
as use case D6 and notes that it "needs a user" (an NCP that slices NICs for
VMs). It is also the second DRA consumer of simulated NICs, after dranet, and
the one that publishes slices of a card, so topology-aware allocation of a GPU
together with a VF depends on it (P5). MEP-0014's prototypes already ran the
driver against Mokka's NICs and VFs; this MEP turns the prototype's hand-made
VFs into a declared, rendered and tested part of the NIC stack.

### What the driver reads

The driver discovers devices once, at plugin start, from plain file reads:

1. It lists `/sys/bus/pci/devices` and keeps functions whose `class` is
   `0x02xxxx`, skipping any with a `physfn` entry (a VF).
2. It needs a netdev name for each PF. `sriovnet.GetUplinkRepresentor`
   returns `ErrRepresentorNotFound` on a device that isn't in switchdev
   mode, and the driver then lists the PF's `net/` directory. A PF with no
   netdev is skipped.
3. It reads `numa_node`, resolves the PCIe root by following the PF's
   `/sys/bus/pci/devices/<bdf>` symlink, reads the link type from
   `/sys/class/net/<ifname>/type`, and asks devlink for the eswitch mode,
   falling back to `legacy` on any error.
4. It lists the PF's `virtfnN` symlinks. Each target's basename is a VF
   address, `N` is the VF index, and the VF's `device` file is its device ID.

Nothing is published until a `SriovResourcePolicy` in the driver's namespace
selects the node and device; advertisement is opt-in. Discovery never reads
`sriov_totalvfs` or `sriov_numvfs`.

### What the NIC stack already provides

Everything on the PF side exists on `main`:

- PFs render from `State.NICs` into the kernel-path PCI tree, behind the
  `NodeNetworkSurfaces` gate (on by default). Real symlinks give the driver's
  `pcieRoot` resolution something to follow, and
  [#1486](https://github.com/NVIDIA/k8s-test-infra/pull/1486) moves a PCI
  domain the host already uses.
- Each Ethernet PF gets a real link with its declared name and MAC
  ([#1482](https://github.com/NVIDIA/k8s-test-infra/pull/1482)), linked into
  its function's `net/` directory
  ([#1576](https://github.com/NVIDIA/k8s-test-infra/pull/1576)). The kernel
  serves `operstate` and `carrier`; Mokka renders nothing under
  `/sys/class/net`.
- The declaration carries `totalVFs` and `vfType` per function type
  ([MEP-0016](../0016-nic-declaration/README.md)), and `State.NICs` carries
  both into `Function.TotalVFs` and `Function.VF`.

What is missing is every VF-shaped file. Nothing renders `sriov_totalvfs` yet,
even for the PF, and no VF function exists in the state.

### Goals

- A node with the `gb300` profile on its Ethernet configuration shows the VFs
  an administrator enabled, matching the real capture
  (`tests/hardware-captures/gb300-roce`): the PF's `sriov_totalvfs`,
  `sriov_numvfs` and `virtfn0`, and a VF beside it with `physfn`, the VF
  device ID, the PF's driver and NUMA node.
- `dra-driver-sriov`, unmodified and unpatched, discovers those VFs,
  publishes them, and allocates a claim.
- VF addresses come from the SR-IOV capability's offset and stride, so the
  PCI-domain remap and the capture checks cover VFs without special cases.
- One runnable guide, and an e2e scenario that ends on a running pod.

### Non-Goals

- **Creating VFs at runtime.** The enabled count is a boot-state value, like
  `software.rdma`. Writing `sriov_numvfs` from a running node is the driver
  reaction [MEP-0016](../0016-nic-declaration/README.md) leaves to its own
  proposal.
- **Switchdev mode and VF representors.** Rendered NICs are in `legacy` mode;
  the driver's devlink query degrades to that on its own.
- **VF netdevs and moving an interface into a pod.** In the driver's
  `STANDALONE` mode its NRI hook runs sriov-cni, which needs a real VF
  netdev and PF netlink operations. The guide uses `MULTUS` mode instead.
- **RDMA devices on VFs**, so VFs publish `rdmaCapable: false`
  ([Open Questions](#open-questions)).
- **Control-plane mode.** VF counts follow the NIC declaration there once
  [#1428](https://github.com/NVIDIA/k8s-test-infra/issues/1428) lands.
- A new delivery mechanism, annotation or `/sys/class/net` rendering.

## Proposal

VFs are part of the NIC declaration, not a second declaration. The profile
says what a function can do; the node image says how many VFs are on at boot;
resolve turns both into VF functions in `State.NICs`; `pcisysfs` renders them
beside their PF; and the driver's container sees the result through the
delivery #1443 builds.

```
SNICProfile.functionTypes: totalVFs, vfType, vfOffset, vfStride     (declaration)
SGPURackProfile.software.sriov.numVFs  / Helm nics.sriov.numVFs     (boot state)
        └─ compileNICs ─▶ State.NICs.Functions (+ one per VF) ─▶ pcibus ─▶ pcisysfs
                                                                          │
                              per-container /sys view (#1443) ◀───────────┘
                                          └─▶ dra-driver-sriov kubelet plugin
```

### User Stories

#### Story 1: DRA networking on a laptop

A developer working on `SriovResourcePolicy` matching rules installs Mokka on
Kind with `nics.sriov.numVFs=4`, installs the driver from its chart, and sees
four VFs per PF in `kubectl get resourceslices`. Each policy edit shows in
seconds, with no lab hardware booked.

#### Story 2: Scale testing ResourceSlice publication

A scheduler engineer starts 200 Kind workers that advertise 16 VFs on each of
four PFs, and measures apiserver and scheduler behaviour with 12,800 network
devices in `ResourceSlice`s.

#### Story 3: GPU and NIC alignment

A platform team reads a VF's `resource.kubernetes.io/pcieRoot` next to a GPU's
in the GPU DRA driver's slice and checks both come from the same root, because
the declared slot places the NIC the way the real board does
([MEP-0016](../0016-nic-declaration/README.md#slots-place-pci-devices)).

### Evidence

- **Spike (11 Nov).** `dra-driver-sriov:latest`, unmodified, ran on Kind
  against a hand-built tree of the files in
  [What the driver reads](#what-the-driver-reads), bind-mounted over the
  plugin container's `/sys`. Discovery found the PF and its VFs, the
  `ResourceSlice` carried the full attribute set, and a claim reached
  `allocated,reserved`. In `STANDALONE` mode the pod failed in sriov-cni, as
  the Non-Goals predict.
- **MEP-0014 prototypes.** The 24 October run installed the driver from its
  released chart with no patches, served by a prototype of the per-container
  `/sys` layering, and all its rows, including D6 and P5, passed
  ([MEP-0014](../0014-network-simulation/README.md), prototype table).
- **`MULTUS` mode (14 Dec).** The same hand-built tree with
  `kubeletPlugin.configurationMode=MULTUS`: the claim was
  `allocated,reserved`, four VFs were published, and the claimed pod reached
  `Running`. In this mode the driver prepares the claim and makes no CNI
  call.
- **Real hardware.** `tests/hardware-captures/gb300-roce` holds a ConnectX-8
  with four PFs at `.0`–`.3`, `sriov_totalvfs=16` on each, and one VF enabled
  on PF0 at `0000:03:00.4`, device `101e`, beside the PF under the same
  parent, with `physfn` pointing back.

### Notes/Constraints/Caveats

- Discovery runs once, at plugin start. A new `numVFs` re-renders the tree,
  and the driver needs a restart to see it, as it would after a real
  `sriov_numvfs` write.
- The driver skips a PF with no netdev. An Ethernet configuration
  (`eth-multiplane`) gives every PF a link; an InfiniBand one gives a PF a
  netdev only with `software.rdma.ipoib` (on in `gb300`). The guide uses
  `eth-multiplane`.
- The driver publishes the PF's vendor ID, and the VF's device ID, so both
  come from the declaration.
- `STANDALONE` mode needs a VF netdev and PF netlink operations that no file
  render supplies; it stays unsupported until a proposal covers them.
- The driver has no tagged release and its CRDs are `v1alpha1`. The guide and
  the e2e pin the image by digest and state the Kubernetes floor (1.34,
  `resource.k8s.io/v1`).

### Risks and Mitigations

- **The driver moves.** Discovery could start reading files this MEP doesn't
  render. Mitigation: render the kernel's SR-IOV surface (`sriov_totalvfs`,
  `sriov_numvfs`, `sriov_offset`, `sriov_stride`, `sriov_vf_device`,
  `virtfnN`, `physfn`, the VF's driver link), not today's read set, and check
  it against the capture.
- **Wrong offset and stride.** A VF at an address real firmware wouldn't give
  breaks capture comparison and any consumer that parses addresses.
  Mitigation: the values come from captures, and validation rejects
  collisions ([Declaration](#declaration-where-the-vfs-sit)).
- **Delivery isn't merged.** The guide can't ship before #1443. Mitigation:
  steps 1–3 stand alone and are tested at the rendered level against the
  capture ([Implementation order](#implementation-order)).

## Design Details

### Declaration: where the VFs sit

`SNICProfile` function types gain two fields next to `totalVFs` and `vfType`.
They are the SR-IOV capability's First VF Offset and VF Stride, as
`sriov_offset` and `sriov_stride` show them:

```yaml
# SNICProfile cx8-c8280z, functionTypes[network]
totalVFs: 16
vfType: vf
vfOffset: 4        # int: routing-ID distance from a PF to its first VF; required with vfType
vfStride: 4        # int: routing-ID distance between a PF's VFs; required with vfType
```

VF `n` (from 0) of a PF at routing ID `r` (bus, device and function, with
ARI's 8-bit function) sits at `r + vfOffset + n*vfStride`, on the PF's bus.
The values above are an illustration of the rule, not capture data: the
`gb300-roce` capture shows PF0's first VF 4 above it, and lists
`sriov_offset` and `sriov_stride` among the PF's files without their values.
Implementation step 1 records them (`mokka-capture collect network`), and the
profile declares what the capture shows.

Validation extends MEP-0016's profile rules: `vfOffset` and `vfStride` are
positive, and set exactly when `vfType` is. Checked per
configuration with the largest `numVFs` the profile allows (`totalVFs`): no
two functions of one device share an address, and every VF address stays in
its PF's bus.

### Boot state: how many VFs are enabled

The declaration stops at the boot state
([MEP-0016](../0016-nic-declaration/README.md#the-declaration-stops-at-the-boot-state)),
and the VF count at boot is a node-image setting: real nodes set it through
udev or systemd. It goes next to `software.rdma`:

```yaml
# SGPURackProfile / GPU profile gb300
software:
  rdma: {umad: true, ipoib: true, driverVersion: 25.10-2.4.1}
  sriov: {numVFs: 0}       # VFs enabled on every PF whose function type has a vfType
```

Helm overrides it through `nics.sriov`, as `nics.rdma` overrides
`software.rdma`: `--set nics.sriov.numVFs=4`. The default is `0`, so no profile
changes until it is set. The count applies to every PF whose type declares a
`vfType` (the Data Direct function has none), and may not exceed that type's
`totalVFs`; the chart fails the render on a larger value, as it does for the
other mistakes it can see.

One count for the node, not one per slot: real images set it once, and a
per-slot override can be added where a capture needs one.

### Resolved state

`compileNICs` resolves the setting into `State.NICs`
(`internal/nic/state`):

- a PF `Function` gains `NumVFs int32`;
- each enabled VF is a `Function` of its own with `PhysFn` (the PF's
  address), `VFIndex`, the PF's slot, root complex, parent and NUMA node, the
  `vfType`'s PCI IDs, subsystem, revision and driver, and the PF's class. Its
  ID is `<pf id>vf<n>`, which never enters an identifier, per MEP-0016.

Every value is decided at resolve, so `pcibus` derives nothing and a change
is a state comparison, as for the rest of `State.NICs`.

### Rendering

`pcibus` adds VFs to the topology it already builds from `State.NICs`, each
under its PF's parent, so a VF is a sibling of its PF as in the capture
(`.../0000:02:00.0/0000:03:00.4`). `pcisysfs` learns the two relations:

| Where | Entry |
|---|---|
| PF | `sriov_totalvfs`, `sriov_numvfs`, `sriov_offset`, `sriov_stride`, `sriov_vf_device`, and `virtfnN -> ../<vf bdf>`; absent when `totalVFs` is 0 |
| VF | the standard attribute files with the VF identity, `physfn -> ../<pf bdf>`, `driver` bound to the VF type's driver, no `sriov_*` files |

Link attributes of a VF follow the capture (current speed and width unknown,
maximum those of the PF). Pruning, the domain remap
([#1486](https://github.com/NVIDIA/k8s-test-infra/pull/1486)) and the
`NodeNetworkSurfaces` gate need no VF-specific code, since VFs are functions in
the same tree. Disabling the gate or setting `numVFs` to 0 retracts them on
the next reconcile.

### Delivery to the driver

The driver's chart mounts no `/sys` through a `hostPath`, so the "node daemons
that read the node" selection in
[NRI Plugin](../../../docs/components/nri-plugin.md#node-daemons-that-read-the-node),
which needs that mount, doesn't pick it up. It fits the per-container view
that [#1443](https://github.com/NVIDIA/k8s-test-infra/issues/1443) builds for
the RDMA device plugin: the plugin serves the PCI tree in the container's own
`/sys`, chosen by pod label or selector, and merges it with the container's
real entries, so tools that read the rest of `/sys` keep working. The driver
needs from it:

- `/sys/bus/pci/devices` and `/sys/devices`, with the VF entries;
- nothing under `/sys/class/net`. The driver pod runs with `hostNetwork`, so
  the kernel shows it the PF links the agent created, and each PF's `net/`
  directory is already linked.

The selector matches the chart's own pod labels
(`app.kubernetes.io/name: dra-driver-sriov-chart`), so neither the chart nor
Mokka needs a new annotation. This MEP specifies no mount, label or hook; if
#1443's selection rule changes, only the guide's selector changes.

### Guide

`docs/guides/sriov-dra.md`, in the Scenarios table of `docs/guides/README.md`
(about 10 minutes):

1. Kind cluster from the shared `kind.yaml` (NRI on; Kubernetes 1.34 or
   newer).
2. Install Mokka with the `gb300` profile, `nics.configurations` selecting
   `eth-multiplane`, `nics.sriov.numVFs=4`, and the pod selector for the
   driver.
3. Install the driver by digest, with `kubeletPlugin.configurationMode=MULTUS`.
4. Apply a `SriovResourcePolicy` and `DeviceAttributes` matching vendor
   `15b3`.
5. Read the `ResourceSlice`: four VFs on each of four PFs, with `pfName`,
   `vfID`, `pciAddress` and `pcieRoot`.
6. Create a `ResourceClaimTemplate` and a pod; the claim is
   `allocated,reserved` and the pod `Running`.
7. Troubleshooting: the driver's "could not retrieve PCI devices" (selector or
   gate off), an empty slice list (policy), PFs skipped (no netdev: an
   InfiniBand configuration without `ipoib`), and a driver that has to be
   restarted after `numVFs` changes.

### Test plan

- **Declaration and state.** `vfOffset`/`vfStride` validation, including
  colliding VFs and an out-of-bus address; a `numVFs` above `totalVFs`; resolve
  of PF `NumVFs` and VF functions; determinism and identifier stability.
- **Rendered level, against the capture.** Stage `gb300` on its Ethernet
  configuration with `numVFs: 1` into a temporary host root and compare with
  `tests/hardware-captures/gb300-roce` through `mokka-capture diff nic`: the VF
  at `0000:03:00.4`, `sriov_numvfs=1`, `virtfn` count 1, `physfn`, the VF
  device. Every difference must match a recorded cause.
- **`pcisysfs`.** Golden render of a PF with VFs, the ARI case (a VF past function
  7), and removal when `numVFs` drops.
- **Helm.** `make helm-tests` for the `nics.sriov` values, schema and fail
  checks.
- **e2e.** `tests/e2e/go/scenario_sriov_test.go`, `Label("sriov")`, `make
  e2e-sriov`: install the driver by digest in `MULTUS` mode, assert the
  slice's device count and attributes (a VF's `pcieRoot` equals its PF's), run
  a claimed pod to `Running`. `sriov` joins the default label filter's
  exclusions and the CI matrix.

### Compatibility

`software.sriov.numVFs` defaults to `0`, so every existing profile renders the
same tree as today, apart from a PF's `sriov_totalvfs` and `sriov_numvfs`
(which a real PF has). The declaration fields are additive and only the
`network` function type of `cx8-c8280z` gains values. No API, CRD or shim
changes beyond the two optional fields; control-plane mode follows
[#1428](https://github.com/NVIDIA/k8s-test-infra/issues/1428).

### Implementation order

1. Capture: record `sriov_offset` and `sriov_stride` values; declaration
   fields, validation and the `cx8-c8280z` values.
2. Boot state and resolve: `software.sriov`, `nics.sriov`, `State.NICs`
   VFs; Helm schema and checks.
3. `pcisysfs` and `pcibus`: the PF and VF entries, with the capture
   comparison.
4. Guide and e2e, once #1443 delivers the per-container view.

Each lands separately. Steps 1–3 need no delivery and change nothing until
`numVFs` is set.

## Open Questions

- **PFs after the first.** The capture enables VFs on PF0 only. How firmware
  places the VFs of PF1–PF3 when several PFs have them decides whether one
  `vfOffset`/`vfStride` per function type is enough or each PF needs its own.
  Step 1 settles it from a capture with VFs on every PF.
- **RDMA devices on VFs.** The driver reports `rdmaCapable` from the VF's RDMA
  devices, and MEP-0014's 24 October run gave each pod its VF's RDMA device
  files. A configuration declares at most one RDMA device per PF function, so
  VFs have none here. Whether to declare VF RDMA devices (and how their names
  and GUIDs derive) is for a follow-up, with the RDMA device plugin work.
- **The selector.** #1443 decides the label or selector that picks a plugin
  container; the guide follows it.

## Drawbacks

- One more value to keep honest against a moving `v1alpha1` consumer. The
  rendered surface is the kernel's, which limits but doesn't remove that.
- `MULTUS` mode never exercises the driver's own CNI path, so the guide shows
  allocation and the device files, not an attached secondary interface.
- VFs are static for a run of the node agent: a test that enables VFs at
  runtime has no mechanism until a driver-reaction proposal exists.

## Alternatives

An earlier revision of this MEP proposed a parallel design. Review showed the
NIC stack that has since landed already covers most of it, and these parts are
dropped:

- **A top-level `sriov:` profile block** (`nics_per_gpu`, `nic_count`,
  `vfs_per_nic`). It declared NICs a second way and rendered VFs at boot from
  the profile, against MEP-0016's rule that the profile only says what the
  hardware allows. The count is now a node-image setting beside
  `software.rdma`; the NIC count and placement come from slots.
- **VF addresses from `nextFreeBus`.** It drifts from captured addresses, caps
  VFs at six per PF where `cx8` declares 16, and bypasses the domain remap.
  The SR-IOV offset and stride give captured addresses and the cap goes.
- **Rendering `sys/class/net`.** It would shadow the kernel's live `operstate`
  and `carrier`, which fault injection needs, and the agent's per-port links
  already provide the netdevs.
- **A `nvml-mock.nvidia.com/sriov` annotation with three whole-directory
  binds.** Whole-directory binds replaced the container's `/sys`; earlier
  attempts broke NFD's host labels and node_exporter, which is why MEP-0014
  merges. The per-container view of #1443 replaces both the annotation and
  the binds.
- **Ending the guide at an allocated claim.** `STANDALONE` mode stops in
  sriov-cni; `MULTUS` mode runs the pod.
- **Per-slot `numVFs`.** Real images set one count; added later if a capture
  needs it.
- **A Mokka stub CNI** so `STANDALONE` mode could run. Deferred: it needs VF
  netdevs and PF netlink operations, and is separate from discovery and
  allocation.
