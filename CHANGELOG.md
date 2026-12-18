# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.10.0] - 2026-12-18

### Added

- control-plane: each `SGPURack` records in `status.published` a generation, with the inventory, profile and runtime policy revisions its state is built from. It advances when the rack spec changes, such as when a Node is bound, moved or released, and when an inventory, profile or runtime policy change alters those inputs ([#1257](https://github.com/NVIDIA/k8s-test-infra/issues/1257)). ([#1256](https://github.com/NVIDIA/k8s-test-infra/issues/1256))
- helm: `identity.derive: node` gives every node its own GPU UUIDs, board serials and, for rack-scale profiles, chassis serial, slot and tray, so one release covers all nodes of a profile. See [Per-node identities](https://nvidia.github.io/k8s-test-infra/configuration/#per-node-identities).
- releases: each GitHub release carries an SPDX SBOM for every published image (one per platform for the control plane), a `checksums.txt` over them, and signed build provenance in `provenance.intoto.jsonl` that `gh attestation verify` checks.
- nvml-mock: `nvidia-smi -c`, `--gom`, `-acp` and `-gtt` now take effect, as do the virtualization-mode, CPU-affinity and RUSD setters; `-gtt` needs the new `thermal.target_temperature_min_c`/`_max_c` range keys, which no shipped profile sets. See [the device-state setters](docs/configuration.md#static--held-until-the-config-changes). ([#1039](https://github.com/NVIDIA/k8s-test-infra/issues/1039))
- profiles: `vrnvl72`'s ConnectX-9 NICs can run on InfiniBand: select `ib-xdr-4plane` in `nics.configurations`, with `nics.rdma: {umad: true, ipoib: true}` for the umad files and the IPoIB sysfs entries. See the NIC slots section of docs/helm-chart.md. ([#1564](https://github.com/NVIDIA/k8s-test-infra/issues/1564))
- nvml-mock: in a node daemon's merged `/sys`, each simulated port's `/sys/class/net/<port>` links into its NIC's PCI function, so dranet publishes it there. See [The merged `/sys`](docs/components/nri-plugin.md#the-merged-sys). ([#1569](https://github.com/NVIDIA/k8s-test-infra/issues/1569))
- node-agent: stage /proc/driver/nvidia-nvswitch/devices/*/information for PCIe switches and redirect it in libmockfs.
- nvml-mock: on a node whose kernel has no RDMA classes, such as Docker Desktop, selected node daemons now find the simulated RDMA devices under `/sys/class/infiniband` and `/sys/class/infiniband_verbs`, as dranet and libibverbs need. ([#1578](https://github.com/NVIDIA/k8s-test-infra/issues/1578))
- node-agent: on NIC-slot profiles, selected node daemons such as dranet find `uverbsN`, `umadN`, `issmN` (InfiniBand ports without planes only) and `rdma_cm` character devices at their `/dev/infiniband` and hand them to pods that request an RDMA device; see [RDMA device files](docs/components/node-daemon.md#rdma-device-files). ([#1436](https://github.com/NVIDIA/k8s-test-infra/issues/1436))
- nvml-mock: a selected node daemon's merged `/sys` now also lists the simulated `umadN` (and `issmN` on InfiniBand ports without planes) under `/sys/class/infiniband_mad`, where dranet and libibumad find a device's MAD files; see [The merged `/sys`](docs/components/nri-plugin.md#the-merged-sys). ([#1436](https://github.com/NVIDIA/k8s-test-infra/issues/1436))
- nvml-mock: vGPU hosts now report a scheduler (policy, ARR parameters, capabilities and log) that nvmlDeviceSetVgpuSchedulerState can change while no instance runs; set it under virtualization.vgpu.scheduler, see docs/vgpu.md. ([#1600](https://github.com/NVIDIA/k8s-test-infra/issues/1600))
- nvml-mock: a vGPU host now answers utilization, encoder capacity, session, guest PCI ID, mdev UUID, accounting, BAR1 and capability calls, so DCGM's vGPU fields and `nvidia-smi vgpu -q` report values; see docs/vgpu.md. ([#1599](https://github.com/NVIDIA/k8s-test-infra/issues/1599))
- helm: Select pods with `nri.hostSys.pciDiscovery.podSelectors` to discover simulated PCI devices alongside host devices without network simulation. With NRI enabled, a nonempty list can change conflicting GPU PCI addresses across the node. ([#1522](https://github.com/NVIDIA/k8s-test-infra/issues/1522))
- nvml-mock: a vGPU host can declare placements, including separate homogeneous ones, and run instances of different types side by side in heterogeneous mode, and reports and sets its device vGPU capabilities; see docs/vgpu.md. ([#1601](https://github.com/NVIDIA/k8s-test-infra/issues/1601))

### Changed

- control-plane: profile and runtime policy changes no longer write Nodes, and a released Node keeps an unassigned tombstone in `mokka.nvidia.com/sgpu-assignment`; the drain check before an uninstall is in [Disable or uninstall safely](docs/control-plane.md#disable-or-uninstall-safely). ([#1258](https://github.com/NVIDIA/k8s-test-infra/issues/1258))
- node-agent: simulated RDMA device files' `dev` read major 120, which Linux reserves for local use, instead of 231, and the agent also loads `ib_umad` where a profile renders the MAD class and the node lacks it. ([#1436](https://github.com/NVIDIA/k8s-test-infra/issues/1436))
- node-agent: each simulated Ethernet port is now a tap instead of a veth, with operstate `up`, so dranet's default filter keeps it; leftover veths with Mokka's alias are replaced. ([#1568](https://github.com/NVIDIA/k8s-test-infra/issues/1568))
- nvml-mock: a node daemon's merged `/sys` now covers `/sys/class/net` too, so there it is read-only (writes such as to `bonding_masters` fail with `EROFS`), a simulated port a DRA driver moved away stays listed, and a node link deleted and re-created while the daemon runs reads `stale file handle` there until it restarts. ([#1569](https://github.com/NVIDIA/k8s-test-infra/issues/1569))
- nvml-mock: built against go-nvml v0.13.5-0 (NVML 13.5). The library exports the eight functions NVML 13.5 adds, such as `nvmlDeviceGetGpuUptime_v1` and `nvmlDeviceGetNvLinkInfo_v3`; each answers `NVML_ERROR_NOT_SUPPORTED` instead of being missing. ([#1612](https://github.com/NVIDIA/k8s-test-infra/issues/1612))
- control-plane: a rollback to v0.9.0 or earlier is not supported. Those releases do not accept the `mokka.nvidia.com/sgpu-assignment` annotation that this release writes, so each `SGPUInventory` with assigned Nodes reports `Programmed=False` with reason `NodeMetadataConflict`. ([#1258](https://github.com/NVIDIA/k8s-test-infra/issues/1258))

### Fixed

- nvml-mock: a node daemon given the merged `/sys` no longer reads `stale file handle` under `/sys/devices` for host devices the kernel removes and re-creates, such as network interfaces under a PCI root complex or hot-plugged CPUs. ([#1532](https://github.com/NVIDIA/k8s-test-infra/issues/1532))
- nvml-mock: when a scale-out port leaves the node, for example into a pod through a DRA driver, or comes back, the node agent changes the running lldpd's interfaces instead of restarting it, so the other ports keep their LLDP neighbors. ([#1526](https://github.com/NVIDIA/k8s-test-infra/issues/1526))
- node-agent: multi-plane InfiniBand ports, such as `gb300`'s, no longer get `issmN` files, as real ones have none, and an InfiniBand port without planes now numbers its `issmN` with its `umadN`'s N, as the kernel does. ([#1585](https://github.com/NVIDIA/k8s-test-infra/issues/1585))
- nvml-mock: a program built against an older NVML header no longer has its buffer overrun when it calls an unversioned entry point such as nvmlDeviceGetPciInfo or nvmlEventSetWait; each answers with that header's struct, so unversioned process lists return 16-byte entries, as a real driver does. ([#1048](https://github.com/NVIDIA/k8s-test-infra/issues/1048))
- nvml-mock: evaluate nvmlDeviceGetP2PStatus per capability and return NOT_SUPPORTED for PCI on the h100 profile, matching hardware. ([#1499](https://github.com/NVIDIA/k8s-test-infra/issues/1499))
- NRI plugin: a pod whose DRA claim takes a GPU and an Ethernet NIC through dranet now gets the node's GPUs; it used to get the mock library's default GPUs. ([#1449](https://github.com/NVIDIA/k8s-test-infra/issues/1449))
- profiles: `gb200`, `gb300` and `vrnvl72` declare their NVSwitches at `0000:c1` to `0000:c4`, not `0000:01` to `0000:04`, so a profile whose GPUs are moved to low PCI buses, as on a VM, is no longer rejected for a duplicate PCI address.
- node-agent: publish the live-ports file by rename, so a reader racing a rewrite gets one whole list instead of a cut line or a port that isn't there. ([#1654](https://github.com/NVIDIA/k8s-test-infra/issues/1654))

### Security

- build: images and binaries are now built with Go 1.27.5 and golang.org/x/net v0.64.0, which fix CPU and memory exhaustion in net/http, HTTP/2, mime/multipart and encoding/json.

## [0.9.0] - 2026-12-09

### Added

- nvml-mock: simulate Confidential Computing on Hopper or newer and Protected PCIe on Hopper; nvidia-smi conf-compute reads state, changes readiness (revoked on leaving it, from driver 550) and key rotation, ignores memory-split changes as the driver does, and attestation returns placeholder bytes. ([#377](https://github.com/NVIDIA/k8s-test-infra/issues/377))
- helm: gpu.confidentialCompute configures Confidential Computing on Hopper or newer and Protected PCIe on Hopper; individual settings overlay the profile without requiring an explicit mode. ([#377](https://github.com/NVIDIA/k8s-test-infra/issues/377))
- control-plane: rack groups take `node.type`, `CPU` by default or `KWOK` to bind existing virtual Nodes; it is immutable, so create a rack group with a new ID to change it. ([#1263](https://github.com/NVIDIA/k8s-test-infra/issues/1263))
- mokka-kwok: `kwok.enabled` runs one replica of the KWOK data-plane service, which watches its racks and bound Pods. ([#1263](https://github.com/NVIDIA/k8s-test-infra/issues/1263))
- nvml-mock: Rubin devices answer nvmlDeviceGetNvLinkTelemetrySamples_v1 and nvmlDeviceSetNvlinkBwModeAsync_v1, whose fabric state moves from IN_PROGRESS to COMPLETED; earlier architectures return NOT_SUPPORTED. ([#1205](https://github.com/NVIDIA/k8s-test-infra/issues/1205))
- helm: the `mokka-crds` chart adds `SGPURackAllocation` to store GPU UUIDs and optional NUMA zones for containers on each rack. ([#1247](https://github.com/NVIDIA/k8s-test-infra/issues/1247))
- nvml-mock: `nvmlDeviceGetBankRemapperStatus_v1` and field IDs 303–307 report Rubin's bank remapper on a `615` or newer driver, from a new `bank_remapper` profile block; see [Bank remapper](docs/configuration.md#bank-remapper). ([#1206](https://github.com/NVIDIA/k8s-test-infra/issues/1206))
- mokka-capture: `collect -exec-in namespace/name-part[/container]` takes the `host` and `network` captures read-only in a pod already on each node, creating nothing (rejects `-mock` and `-host-driver`); a dropped connection is retried, and `network` reads only the captured nodes' NFD `NodeFeature`s. ([#1353](https://github.com/NVIDIA/k8s-test-infra/issues/1353))
- mokka-capture: `collect network` also takes each NIC function's sysfs attributes and VPD, the RDMA device files and kernel modules, ECN and QoS settings, `ethtool`, `devlink`, and where present the NIC's firmware configuration, image and cable; `scrub` replaces the serials and IDs they print. ([#1353](https://github.com/NVIDIA/k8s-test-infra/issues/1353))
- mokka-capture: `nic-surfaces` lists a captured node's NIC surfaces as one normalized list, keyed by PCI function and port rather than device name, each record with the capture file it came from. ([#1353](https://github.com/NVIDIA/k8s-test-infra/issues/1353))
- mokka-capture: `diff nic` compares two captured nodes' NIC surfaces, one check per surface, counting every difference by cause (schema gap, rule bug, capture blind spot, by design); a causes file explains known ones, `-report` writes a Markdown summary, and an unexplained difference exits 1. ([#1353](https://github.com/NVIDIA/k8s-test-infra/issues/1353))
- mokka-capture: `diff nic` also reads a listing `nic-surfaces` wrote in place of either capture node directory, so a saved listing, or one generated from a declared node, compares like a capture. ([#1366](https://github.com/NVIDIA/k8s-test-infra/issues/1366))
- helm: the `mokka-crds` chart adds `status.published` and `spec.nodes[].nodeRef.assignmentGeneration` to `SGPURack`, which version rack state and Node assignments (MEP-0001); nothing writes them yet. ([#1254](https://github.com/NVIDIA/k8s-test-infra/issues/1254))
- node-agent: a NIC declaration that doesn't resolve leaves the GPUs serving: the agent keeps the NICs it last accepted while they fit the node's PCI tree, records a Warning Event on its pod, and names the error under `nics` in `/readyz`. See the chart guide's NIC slots section. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))
- helm: `nics.configurations` selects the configuration NIC slots run, and the chart adds a Role that lets the node agent record Events, with a ServiceAccount token mounted in its container only. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))
- mokka-capture: `collect -host-driver` captures nodes whose driver is installed on the host, such as EKS GPU AMIs, which `driver` used to skip with "no driver pod"; see [mokka-capture](docs/tools/mokka-capture.md#a-driver-installed-on-the-host). ([#1400](https://github.com/NVIDIA/k8s-test-infra/issues/1400))
- mokka-capture: `profile` writes an `imex` block recording whether the driver registers the IMEX devices in `/proc/devices` and creates channel0, including on boards without an NVLink fabric such as H100. ([#1400](https://github.com/NVIDIA/k8s-test-infra/issues/1400))
- mokka-capture: `dump` records `nvmlDeviceGetP2PStatus` for every GPU pair and P2P capability. ([#1471](https://github.com/NVIDIA/k8s-test-infra/issues/1471))
- mokka-capture: `collect driver` records `/proc/driver/nvidia-nvswitch/devices/*`. ([#1472](https://github.com/NVIDIA/k8s-test-infra/issues/1472))
- nvml-mock: `nvmlDeviceGetAdaptiveTgpModeInfo_v1` and `nvmlDeviceSetAdaptiveTgpMode_v1` work on a Rubin profile that sets `power.adaptive_tgp` and a `615` or newer driver; see [Adaptive TGP Mode](docs/configuration.md#adaptive-tgp-mode). ([#1208](https://github.com/NVIDIA/k8s-test-infra/issues/1208))
- nvml-mock: `nvmlDeviceGetMemoryLimits_v1` reads back the GPU memory limits `nvmlDeviceSetMemoryLimits_v1` set for a cgroup, from any process on the node, with the memory used by `processes` that declare that `cgroup`. Limits are recorded, not enforced; a limit the mock cannot record still sets successfully. ([#1207](https://github.com/NVIDIA/k8s-test-infra/issues/1207))
- node-agent: on a profile with NIC slots, such as gb300 and vrnvl72, the PCI tree lists each NIC function with its IDs, class, NUMA node and driver. A NIC declaration whose devices name another NUMA node than the GPU in their root complex is rejected. ([#1430](https://github.com/NVIDIA/k8s-test-infra/issues/1430))
- node-agent: on a profile with NIC slots, such as gb300, each Ethernet port is a network interface in the node's network namespace with its declared name and MAC, listed in network/ports under the agent's host path; the NodeNetworkSurfaces feature gate (beta, on) turns it off. ([#1440](https://github.com/NVIDIA/k8s-test-infra/issues/1440))
- nvml-mock: on profiles with NIC slots, node daemons that mount the node's /sys with the `nvml-mock.nvidia.com/host-sys` label find the simulated GPUs at /proc/driver (`NodeNetworkSurfaces` gate); see [Node daemons](docs/components/nri-plugin.md#node-daemons-that-read-the-node). ([#1454](https://github.com/NVIDIA/k8s-test-infra/issues/1454))
- node-agent: on a profile with NIC slots, a PCI domain the host already uses, such as 0000, renders as a free one where one fits, so the simulated devices don't hide the host's; NVML, DRA and interface names follow the move, which /readyz (pci-domains) and Events report. ([#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470))
- node-agent: on a profile with NIC slots, each scale-out Ethernet port has a stand-in leaf switch as its LLDP neighbor, listed by an lldpd 1.0.18 in the node's network namespace on /run/nvml-mock/lldpd/lldpd.socket; an lldp component of /readyz reports it. ([#1447](https://github.com/NVIDIA/k8s-test-infra/issues/1447))
- node-agent: on a profile with NIC slots, each NIC renders below its PCIe switch, with any GPU that shares it, so `lspci -t` shows the pairing; on gb300, each NIC's Data Direct function renders in its GPU's domain, with VPD tying the two, so `rdma_topo topology` pairs them too. ([#1431](https://github.com/NVIDIA/k8s-test-infra/issues/1431))
- nvml-mock: on NIC-slot profiles, node daemons that mount /sys with the `nvml-mock.nvidia.com/host-sys` label see the simulated PCI and RDMA devices; unless `nodeAgent.rdmaModules.load=false`, the agent loads `ib_core` and `ib_uverbs` for good ([docs](docs/components/nri-plugin.md#the-merged-sys)). ([#1442](https://github.com/NVIDIA/k8s-test-infra/issues/1442))
- node-agent: on a profile with NIC slots, RDMA devices, ports and netdevs render on their NICs' PCI functions; runtime values such as LIDs, GIDs and counters survive a re-render, and /readyz reports the source under rdma-source. ([#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434))
- nvml-mock: on a driver 615+ profile, `nvmlEventSetWait_v3` delivers an injected Xid, as a structured GPU Operational Event with a legacy-Xid context record for GPUs subscribed through `nvmlEventSetRegisterGpuOperationalEvents_v1`; see Failure Injection in the Helm chart docs. ([#1204](https://github.com/NVIDIA/k8s-test-infra/issues/1204))
- nvml-mock: `nri.hostSys.podSelectors` selects node daemons for the simulated node by labels they already carry, for charts that cannot add the `nvml-mock.nvidia.com/host-sys` label; see [Node daemons](docs/components/nri-plugin.md#node-daemons-that-read-the-node). ([#1455](https://github.com/NVIDIA/k8s-test-infra/issues/1455))
- nvml-mock: `nvidia-smi topo -m` fills its NIC rows and columns from the simulated PCI tree, so on `gb300` and `vrnvl72` each GPU-NIC and NIC-NIC cell matches the captured `gb300-ib` and `vr-nvl72` trays instead of repeating a placeholder such as `NV36`. ([#1433](https://github.com/NVIDIA/k8s-test-infra/issues/1433))
- mokka-capture: `collect network` also records LLDP neighbours and frames, `rdma_topo` output (or the PCI sysfs it reads), every VPD keyword and the host verbs stack. The pinned `rdma_topo` is downloaded on your machine, or read from the new `-rdma-topo` flag. `scrub` covers the new files. ([#1543](https://github.com/NVIDIA/k8s-test-infra/issues/1543))

### Changed

- **Breaking:** nvml-mock: nvmlDeviceGetNvLinkVersion returns NVML enum values (H100: 6 for NVLink 4); update consumers that treated the result as a generation number. ([#377](https://github.com/NVIDIA/k8s-test-infra/issues/377))
- **Breaking:** profiles: `gb300` and `vrnvl72` also declare their NICs as NIC slots (MEP-0016), which the node agent resolves and reports; with NodeNetworkSurfaces off, their `infiniband` block still sets what a node shows. `gb300` GPUs move to their captured PCI addresses, its NVSwitches off the NIC ones; update anything that pins a `gb300` GPU's PCI bus ID. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))
- **Breaking:** helm: NIC declarations change shape (MEP-0016): `SGPUInventory` selects each NIC slot's configuration with `nicConfigurations`, replacing `nicOverrides`; NIC slots drop `configuration` and `firmwareVersion`; `functionTypes` and a slot's `devices` become lists keyed by `name`. The CRDs stay at `v1alpha1` with no conversion, so `SGPURackProfile`s and `SNICProfile`s stored in the 0.8.0 shape no longer decode, and inventories lose their `nicOverrides`. Upgrade `mokka-crds`, rewrite and re-apply your rack profiles, NIC profiles and inventories that declare NICs, then upgrade the `nvml-mock` chart. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))
- node-agent: on a profile with NIC slots, every PCI function now has modalias, uevent, subsystem and driver links, and served containers see the agent's /sys/bus/pci/drivers instead of the host's; featureGates.NodeNetworkSurfaces=false keeps the previous tree. ([#1430](https://github.com/NVIDIA/k8s-test-infra/issues/1430))
- node-agent: gb300 and vrnvl72 now take their RDMA devices from their NIC slots and ignore their infiniband block, so names, GUIDs, rates and attributes follow the captured NICs. Set featureGates.NodeNetworkSurfaces=false to keep the infiniband block's devices. ([#1434](https://github.com/NVIDIA/k8s-test-infra/issues/1434))
- **Breaking:** helm: on a profile with NIC slots, such as gb300, the chart refuses `updateStrategy.rollingUpdate.maxSurge` while the NodeNetworkSurfaces feature gate is on, since two node pods would replace each other's network ports; drop `maxSurge` or turn the gate off. ([#1440](https://github.com/NVIDIA/k8s-test-infra/issues/1440))
- node-agent: nvidia-smi and the other tools in the node-agent pod now read the config the agent stages, so they show the node's GPUs and addresses as workloads see them, rather than every device in the profile ConfigMap. ([#1470](https://github.com/NVIDIA/k8s-test-infra/issues/1470))
- nvml-mock: the InfiniBand tools and libraries come from rdma-core 55.0 (was 44), so `ibv_devinfo` lists ConnectX-9 NICs. In injected pods, libibverbs may print extra warnings to stderr; output and exit status are unchanged. ([#1437](https://github.com/NVIDIA/k8s-test-infra/issues/1437))
- nvml-mock: on `b200` and `l40s`, `nvidia-smi topo -m` prints `SYS` instead of `PIX` between GPUs on different NUMA nodes, matching `nvmlDeviceGetTopologyCommonAncestor`. ([#1433](https://github.com/NVIDIA/k8s-test-infra/issues/1433))

### Fixed

- nvml-mock: MIG-capable GPUs now report GPU-instance profiles, placements, and capacity while MIG is disabled. Creating instances still requires MIG to be enabled. ([#1173](https://github.com/NVIDIA/k8s-test-infra/issues/1173))
- nvml-mock: profiles that set `system.absent_features: not_supported` report omitted sparse operation mode as N/A. Temperature threshold, GOM, retired-page and sparse-mode reads also count toward configured failure injection schedules. ([#1192](https://github.com/NVIDIA/k8s-test-infra/issues/1192))
- mokka-capture: `scrub` no longer leaves half of a ConnectX-8 VPD `VU` ID, the port GUID inside an IPoIB address, or a NIC switch ID in a scrubbed capture, and keeps a GID's relation to its GUID or MAC. ([#1353](https://github.com/NVIDIA/k8s-test-infra/issues/1353))
- node-agent: the DRA driver's compute-domain kubelet plugin starts on h100 and other single-node profiles: every profile now stages the IMEX /proc/devices entries a real driver registers, and only multi-node NVLink profiles get channel0. ([#1399](https://github.com/NVIDIA/k8s-test-infra/issues/1399))
- profiles: h100 reports a zero NVLink fabric cluster UUID, as a real HGX H100 does, so the DRA driver and GFD no longer place it in a multi-node clique. ([#1399](https://github.com/NVIDIA/k8s-test-infra/issues/1399))
- mokka-capture: `dump` no longer dies with "undefined symbol" on drivers older than its NVML headers, such as 580.105.08; a getter the driver lacks is recorded as `ERROR_FUNCTION_NOT_FOUND`. ([#1400](https://github.com/NVIDIA/k8s-test-infra/issues/1400))
- nvml-mock: on the a100 and h100 profiles, `nvidia-smi nvlink -R` reports each NVSwitch's PCI address and a distinct remote link instead of `FFFFFFFF:FF:FF.0` and link `0`. ([#1473](https://github.com/NVIDIA/k8s-test-infra/issues/1473))
- node-agent: a container that sets `NVIDIA_VISIBLE_DEVICES=none` on a node where the agent sets up the container runtime starts, with no GPU, instead of failing with "unresolvable CDI devices nvidia.com/gpu=none". ([#1495](https://github.com/NVIDIA/k8s-test-infra/issues/1495))
- nvml-mock: `nvmlDevicePerfMetricsGetSamples_v1` answers `FUNCTION_NOT_FOUND` on a profile whose driver is older than 615, as the real library does, instead of `NOT_SUPPORTED`. ([#1209](https://github.com/NVIDIA/k8s-test-infra/issues/1209))
- node-agent: the PCI tree is mirrored into the driver root at `driver/sys`, so the NVIDIA DRA driver can publish `pcieRoot` and `numaNode` for mock GPUs; its GPU kubelet plugin reads that copy through the interim override `NVIDIA_DRA_SYSFS_ROOT=/driver-root/sys`, an optional step in the DRA guide. ([#1373](https://github.com/NVIDIA/k8s-test-infra/issues/1373))
- nvml-mock: `ibv_devinfo -l` in a pod that opts into InfiniBand through NRI lists the mock HCAs instead of `0 HCAs found`. ([#558](https://github.com/NVIDIA/k8s-test-infra/issues/558))

### Security

- build: the Go module now requires github.com/google/cel-go v0.30.0, clearing GO-2026-6094 from dependency scans; no shipped image or binary links cel-go. ([#1509](https://github.com/NVIDIA/k8s-test-infra/issues/1509))

## [0.8.0] - 2026-11-25

### Added

- nvml-mock: encoder and FBC sessions, encoder utilization and capacity, and GPU operation mode now come from the profile instead of fixed values, and a new board_id field puts GPUs on a shared board, which nvmlDeviceGetBoardId, nvmlDeviceOnSameBoard and nvmlDeviceGetMultiGpuBoard report; see the configuration reference. ([#1049](https://github.com/NVIDIA/k8s-test-infra/issues/1049))
- node-agent: add opt-in NUMA simulation for GPU, CPU, and memory allocation. Reapply CPU, memory, or GPU placement changes, restore the original setup when disabled, and reapply after reboot; memory locality is simulated through NRI. ([#1148](https://github.com/NVIDIA/k8s-test-infra/issues/1148))
- nvml-mock: `nvmlDeviceGetGpuFabricInfo_v4` reports per-type fabric cliques on a `615` or newer driver; see [Fabric Cliques](docs/configuration.md#fabric-cliques). ([#1203](https://github.com/NVIDIA/k8s-test-infra/issues/1203))
- A `--hami` Tilt consumer that installs HAMi 2.11.0 and packs two pods onto one mock GPU, each capped by its own `nvidia.com/gpumem`, with a `hami-smoke` trigger that checks the path end to end. The HAMi guide walks through the same setup from published artifacts.
- helm: the `mokka-crds` chart adds the `SNICProfile` CRD, NIC slots and `software.rdma` in `SGPURackProfile`, and `nicOverrides` in `SGPUInventory`, which declare NIC hardware as data (MEP-0016); nothing reads them yet. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))

### Changed

- mokka-capture: `mokka-capture <command> --help` lists that command's own flags and arguments, a bad invocation prints the reason and that help on standard error, and flags may follow the arguments; flag names, defaults and exit codes are unchanged.
- mokka-capture: `profile` writes the `fabric.cliques` a capture reports through `nvmlDeviceGetGpuFabricInfo_v4`, and `diff smi` no longer compares clique IDs, which the fabric manager assigns; see [mokka-capture](docs/tools/mokka-capture.md#diff-smi).
- helm: the GPU Operator chart that Tilt, CI and the guides install moves from v26.3.3 to v26.7.3, whose operands start on the mock; v26.7.1 and v26.7.2 still hang in toolkit-validation. ([#911](https://github.com/NVIDIA/k8s-test-infra/issues/911))
- observability: the Mokka GPU dashboard and the `inject-thermal` and `inject-xid` scenarios read the metric names and units that dcgm-exporter 4.9.0 serves (for example `DCGM_FI_DEV_GPU_TEMP_CELSIUS`), the version GPU Operator v26.7.3 deploys.

### Removed

- helm: **Breaking:** `SGPURackProfile` drops `spec.node.topology.network`, which nothing read; remove it from rack profiles, and declare NICs as NIC slots in `topology.nics` instead. ([#1266](https://github.com/NVIDIA/k8s-test-infra/issues/1266))

### Fixed

- nvml-mock: Host Max PCIe generation reports N/A unless explicitly configured; GB300 reports Gen4 independently of its Gen6 device maximum, and VRNVL72 reports Gen6. ([#692](https://github.com/NVIDIA/k8s-test-infra/issues/692))
- nv-sentinel demo: keep idle mock-GPU NVLink suppressions so recovery is not blocked by mock-data warnings. ([#1154](https://github.com/NVIDIA/k8s-test-infra/issues/1154))
- nvml-mock: `nvmlDeviceGetMemoryInfo` (v1) reported 0 MiB used on an idle GPU, leaving free plus used short of the total, and `nvmlDeviceGetMemoryInfo_v2` reported the parent GPU's reserved memory on a MIG device.
- helm: the NRI plugin container no longer fails to start with `error reading from server: EOF` while the node agent restarts containerd on a new node; NRI now starts after that restart.

### Security

- build: nvml-mock-ctl and the control plane move to golang.org/x/net v0.63.0, fixing GO-2026-6860 (excessive CPU when parsing HTML with many short text runs); klauspost/compress moves to v1.20.5, fixing CVE-2026-116591 (zstd decoder panic).

## [0.7.0] - 2026-11-12

### Added

- profiles: new `vrnvl72` profile simulates one Vera Rubin compute tray (four Rubin GPUs, compute capability 10.7, multi-node NVLink); select it with `--set gpu.profile=vrnvl72`. ([#1174](https://github.com/NVIDIA/k8s-test-infra/issues/1174))
- profiles: `system.product_name` sets the machine type GPU Feature Discovery labels as `nvidia.com/gpu.machine`; profiles without it keep the GPU name. ([#1165](https://github.com/NVIDIA/k8s-test-infra/issues/1165))
- nvml-mock: nodes on a 615 driver (a profile's `system.driver_version` or the chart's `driverVersion`) now run nvidia-smi 615.71.09 instead of 580.65.06; nodes on other drivers are unchanged. ([#1169](https://github.com/NVIDIA/k8s-test-infra/issues/1169))
- profiles: `system.absent_features: not_supported` makes a feature the profile leaves out answer `NOT_SUPPORTED` (N/A), as a real GPU without it does; the default, `legacy_defaults`, keeps the mock's built-in values. `vrnvl72` sets it. ([#1172](https://github.com/NVIDIA/k8s-test-infra/issues/1172))
- nvml-mock: profiles can set each GPU's PDI (`pdi`) and GPU Fabric GUID (`platform.gpu_fabric_guid`, a hex value or "pdi"); gb200 and gb300 now report each GPU's PDI as its fabric GUID instead of zero. See the configuration docs. ([#1187](https://github.com/NVIDIA/k8s-test-infra/issues/1187))

### Changed

- nvml-mock: on a 615 or newer driver, the NVLink error and utilization counter getters and the per-link speed and data-link error fields answer NOT_SUPPORTED, as on a real 615 tray; NVLink errors, injected ones included, show in the NVLink5 counter fields that `nvidia-smi nvlink -e` reads. Output on older drivers is unchanged. ([#1165](https://github.com/NVIDIA/k8s-test-infra/issues/1165))

### Fixed

- nvml-mock: field ids now follow `system.driver_version`, so a profile on a newer 580 driver (580.95.05+) serves throttle counters and power smoothing at the ids that driver uses; 580.65.06 profiles are unchanged. ([#1096](https://github.com/NVIDIA/k8s-test-infra/issues/1096))
- nri-plugin: containers created soon after containerd restarts, as the container toolkit does on each rollout, are no longer started without the mock. ([#1137](https://github.com/NVIDIA/k8s-test-infra/issues/1137))
- node-agent: short InfiniBand verbs queries no longer crash mock-ib. Connection handler panics are logged and close the affected connection. ([#588](https://github.com/NVIDIA/k8s-test-infra/issues/588))

### Security

- build: images and binaries are now built with Go 1.27.4, which fixes GO-2026-6859 (HTTP/1 servers in net/http crashing on a MaxBytesReader header race). ([#1222](https://github.com/NVIDIA/k8s-test-infra/issues/1222))

## [0.6.0] - 2026-10-28

### Added

- nvml-mock: system event sets, the CPER error log, the driver branch, the HIC version and the per-device hostname are implemented; marking a GPU lost with `nvml-mock-ctl` reports a driver unbind, and recovering it reports a bind. ([#1041](https://github.com/NVIDIA/k8s-test-infra/issues/1041))
- helm: new `driverBranch` and `hic[]` values feed the NVML driver branch and `nvidia-smi -q -u`. ([#1041](https://github.com/NVIDIA/k8s-test-infra/issues/1041))
- nvml-mock: a profile can declare its GPUs vGPU hosts or guests. `nvidia-smi vgpu` lists a host's types and running instances; a guest reports its license in `nvidia-smi -q` and carries the PCI capability GPU Feature Discovery reads. See the vGPU reference. ([#376](https://github.com/NVIDIA/k8s-test-infra/issues/376))
- helm: `gpu.vgpu` makes every GPU a vGPU host, running the types and instances it declares, or a vGPU guest of the host driver it names. ([#376](https://github.com/NVIDIA/k8s-test-infra/issues/376))
- profiles: `nvlink.multi_node` marks a board whose NVLink domain spans nodes; `gb200` and `gb300` set it. Only such boards run IMEX and take part in DRA ComputeDomains. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- node-agent: on gb200 and gb300, stages `nvidia-imex` and `nvidia-imex-ctl` into the mock driver tree from the pinned NVIDIA archive placed in `/opt/mokka/imex`, for the DRA ComputeDomain daemon. Without that archive the node stages no IMEX and stays ready. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- helm: `imex.binaries.image` delivers the pinned IMEX archive to multi-node NVLink nodes, such as gb200 and gb300, from an image. Mokka does not publish that image: build it with `make imex-binaries-image`, then load it into the cluster or push it to a private registry. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- node-agent: the `IMEXDownload` feature gate (beta, on) downloads the pinned IMEX archive from NVIDIA when none is provided, on multi-node NVLink profiles such as the default `gb300`, for about a minute; `imex.binaries.download.timeout` limits each attempt. Turn it off without internet access. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- node-agent: while IMEX is staged, the GPU CDI spec (`/var/run/cdi/nvidia.yaml`) mounts `nvidia-imex` and `nvidia-imex-ctl` into GPU containers, as the NVIDIA Container Toolkit does on a real GB200 or GB300 node. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- nri-plugin: gives the DRA driver's `compute-domain-daemon` container the real IMEX daemon behind Mokka's `nvidia-imex` shim while the node agent has IMEX staged. The container is never refused: without IMEX it fails as on a real node without the IMEX package. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- nvml-mock: Blackwell profiles report power smoothing in `nvidia-smi -q`, and `nvidia-smi power-smoothing` can enable it, switch presets and tune them; see `power.smoothing` in the configuration reference. ([#1044](https://github.com/NVIDIA/k8s-test-infra/issues/1044))
- nvml-mock: NVML reports the PowerMizer mode (configurable with `power.power_mizer_mode` and settable at runtime) and an AC power source instead of NOT_SUPPORTED. ([#1044](https://github.com/NVIDIA/k8s-test-infra/issues/1044))
- nvml-mock: GPM profiling metrics can be read per MIG GPU instance through `nvmlGpmMigSampleGet`, which no longer returns NOT_SUPPORTED; each instance, sampled by ID or MIG device handle, reports the board's activity and its slice share of PCIe and NVLink throughput. ([#1045](https://github.com/NVIDIA/k8s-test-infra/issues/1045))
- nvml-mock: per-process accounting reports a record for each configured process and each declared `accounting.terminated` entry, and enabling, disabling or clearing it through NVML holds node-wide. See Accounting in the configuration reference. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- nvml-mock: a process with `type: "M"` is an MPS client, listed by `nvmlDeviceGetMPSComputeRunningProcesses` and not among compute processes. The `_v2` running-process queries and `nvmlDeviceGetRunningProcessDetailList` now answer instead of NOT_SUPPORTED. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- nvml-mock: `nvmlDeviceGetSamples` and `nvmlDeviceGetProcessesUtilizationInfo` return data instead of NOT_SUPPORTED. Each sample carries the current reading of the matching getter; see Metric Fidelity in the configuration reference. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- nvml-mock: memory repair status, the unrepairable-memory flag, SRAM unique error counts, DRAM encryption and the InfoROM checks now answer from the ECC and row-remap state; the ECC mode, counter-clear and DRAM encryption setters persist. See the configuration reference. ([#1040](https://github.com/NVIDIA/k8s-test-infra/issues/1040))

### Changed

- tilt: `tilt up` without `--gpu-profile` now simulates the default GPU profile of the chart instead of `a100`; pass `--gpu-profile a100` to keep the previous shape. `--fgo` stays on `a100`.
- node-agent: profiles with `nvlink.multi_node` stage the IMEX `/proc/devices` entry, capability file and `channel0`, the only channel a real node's driver creates; other profiles never do. Device majors the node already uses are replaced by free ones. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- helm: on multi-node NVLink profiles the install notes turn on DRA ComputeDomains and point the driver's `altProcDevices` at the node agent's `/proc/devices` substitute; Tilt `--compute-domain --dra` does the same with the standard nvml-mock image. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- nvml-mock: without `MOCK_TOPOLOGY_CONFIG`, reads the ComputeDomain topology beside the `config.yaml` it loaded; the node agent stages the document there too. The DRA driver's kubelet plugin, which mounts only the driver root, now sees each node's own clique. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- tilt: the compute-domain cluster now has two NVLink cliques of two workers, and `--topograph` labels each worker with the clique the mock driver reports, as `accelerator.topograph.run/domain`; recreate the cluster with `make cluster-create PROFILE=compute-domain`.
- **Breaking:** helm: the mock InfiniBand NetworkPolicy admits peers from the release's namespace only; a fleet split across namespaces must list the others in `infiniband.ping.networkPolicy.peerNamespaces`.

### Removed

- **Breaking:** helm: `imex.mockChannels` is removed; the GPU profile now decides whether a node simulates IMEX. Move `channelMajor` and `capsMajor` to `imex.deviceNumbers`, and drop `enabled` and `channelCount`. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))
- nvml-mock: `Dockerfile.compute-domain-daemon` and the Tilt images `nvml-mock:compute-domain-imex` and `nvml-mock:compute-domain-daemon`; the DRA driver runs ComputeDomains with its upstream images, and the node agent stages IMEX for them. ([#821](https://github.com/NVIDIA/k8s-test-infra/issues/821))

### Fixed

- helm: overriding `driverVersion` now changes the driver version NVML reports, not only the node labels.
- nvml-mock: error strings from `nvmlErrorString` stay valid after `nvmlShutdown`, so a client that collected a status before tearing NVML down no longer reads garbage.
- helm: the mock InfiniBand NetworkPolicy is no longer created below the `full` `infiniband.mockTier`, where nothing listens on its port; on OVN-Kubernetes it cost every node CPU on each Pod event in the cluster.
- nvml-mock: an `accounting` block under `devices:` now takes effect; the device used to keep the `device_defaults` accounting settings. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- nvml-mock: running-process queries report no MIG instance (0xFFFFFFFF) for each process instead of 0, which read as MIG instance 0. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- nvml-mock: a GPU in an injected lost or fallen-off-bus state now returns GPU_IS_LOST from the running-process and process-utilization queries instead of still listing its processes. ([#1038](https://github.com/NVIDIA/k8s-test-infra/issues/1038))
- profiles: `b200` reports PCIe Gen5 rather than Gen6 for Max, Current, Device Current and Device Max, matching a real B200. ([#1053](https://github.com/NVIDIA/k8s-test-infra/issues/1053))
- nvml-mock: acknowledge GPU memory-limit requests so fractional containers can start; memory limits are not stored or enforced.

### Security

- ci: repository automation moves to undici 6.29.1, fixing two high-severity denial-of-service advisories (GHSA-4qv8-2p9j-2685, GHSA-xjj6-f33q-929c).

## [0.5.1] - 2026-10-21

### Security

- build: images and binaries are now built with Go 1.27.3, which fixes GO-2026-6809 (crypto/x509 trusting compromised intermediate certificates).

## [0.5.0] - 2026-10-14

### Added

- node-agent: an HGX baseboard's NVSwitches now appear on the node's PCI bus, so
  `lspci` in a served container lists them beside the GPUs with their real PCI
  IDs: six on `a100`, four on `h100`. A switch is rendered when it declares
  `device_id` under `nvlink.switches`; see `docs/configuration.md`.
- node-agent: containers now see the NVIDIA kernel modules as loaded (`lsmod`,
  `/sys/module/nvidia/refcnt`), plus `nvidia_peermem` and `mlx5_core` when
  `infiniband.enabled` is set, so the GPU Operator validators for GDRCopy,
  GPUDirect Storage and GPUDirect RDMA pass. This simulates presence, not a
  working data path.
- nvml-mock: `nvidia-smi power-profiles` now works on `gb200` and `gb300`: `-l` and `-ld` list the profiles from `power.workload_power_profiles`, `-gr` and `-ge` report the requested and enforced sets, and `-sr` and `-cr` change the request node-wide. `b200` declares no workload power profiles, so it stays unsupported.
- nvml-mock: `nvidia-smi -pl` and `nvmlDeviceSetPowerManagementLimit` now set
  the power cap instead of returning NOT_SUPPORTED. The cap applies node-wide
  until a reset, and a value outside the device's
  `min_limit_mw`/`max_limit_mw` is refused. Only the GPU-wide limit is
  modelled.
- nvml-mock: MIG is implemented rather than stubbed: `nvidia-smi -mig 1` and
  `nvidia-smi mig -cgi/-cci/-dgi/-dci` work, and partitions are visible
  node-wide to DCGM and GFD. Only the NVML view changes: the device plugin
  cannot allocate a runtime repartition until the `nvml-mock` pod restarts.
  See `docs/guides/mig/README.md`. ([#241](https://github.com/NVIDIA/k8s-test-infra/issues/241))
- nvml-mock: a profile or override can declare MIG partitions explicitly, with a
  fixed ID per GPU instance and named compute instances. MIG UUIDs stay stable
  across processes, and a changed layout creates and destroys only the
  instances that differ. ([#241](https://github.com/NVIDIA/k8s-test-infra/issues/241))
- helm: `gpu.mig.enabled` boots a board already partitioned into the layout
  `gpu.mig.gpuInstances` names, which is required. The device plugin then
  serves MIG resources, so MIG workloads schedule on CPU-only nodes. Off by
  default, since under `migStrategy=single` a partitioned board publishes each
  partition as `nvidia.com/gpu` instead of the whole GPU. ([#241](https://github.com/NVIDIA/k8s-test-infra/issues/241))
- control-plane: an opt-in controller materializes `SGPURackProfile` and
  `SGPUInventory` declarations into stable `SGPURack` Node bindings and
  projects the assignment metadata onto Nodes. It rebuilds its state from
  Kubernetes after a restart.
- Changelog entries are now `changie` fragments under `.changes/unreleased/`,
  added with `make changelog`, so pull requests no longer conflict over
  `CHANGELOG.md`.
- nvml-mock: `nvidia-smi nvlink` now answers `-gBwMode`, `-sBwMode`, `--info`,
  `-gLowPwrInfo` and `-sLowPwrThres` instead of reporting them unsupported.
  A profile picks which NVML bandwidth-mode calls answer with
  `nvlink.bw_mode.scope`; see `docs/configuration.md`. ([#861](https://github.com/NVIDIA/k8s-test-infra/issues/861))
- helm: `global.imageRegistry` pulls every nvml-mock chart image (nvml-mock, NRI and control plane) from one registry mirror. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: `global.imagePullSecrets` and `imagePullSecrets` attach pull secrets to every nvml-mock chart pod. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: `image.digest` and `controlPlane.image.digest` pin the nvml-mock and control-plane images by digest and take precedence over their tags. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: an empty `pullPolicy` resolves to the Kubernetes default for the rendered image: `Always` for `latest`, `IfNotPresent` otherwise. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: `priorityClassName`, `affinity`, `podAnnotations` and `podLabels` apply to the node DaemonSet pods. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: the node-agent probes are configurable through `nodeAgent.livenessProbe` and `nodeAgent.readinessProbe`; set one to `null` to drop it. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- helm: `extraObjects` renders additional Kubernetes objects with the nvml-mock release, such as a pull Secret for a mirror; see [Installation](docs/helm-chart.md). ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- tilt: `--nvmlmock-image` accepts `repo@sha256:<hex>` and `repo:tag@sha256:<hex>` and pins the nvml-mock image by digest. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- repository-automation: scheduled scans repair metadata and needs-rebase labels
  on all open pull requests, including older and stacked requests, with live
  state checks and per-request results.
- repository-automation: accept pinned main label scan dispatches and publish two
  bounded reports after live label and pull request fence checks.
- Repository automation: automatically approve files covered by a verified human PR author's trusted OWNERS authority. Independent current-head LGTM, complete file coverage, and GitHub branch rules remain required.
- nvml-mock: the NRI plugin no longer injects containers while node-agent
  restarts or restages the driver tree; it leaves them unmodified and reports
  why on `/readyz`. Set `nri.nativeSidecar=false` where the
  `SidecarContainers` feature gate is disabled.
- Repository automation: a policy-labels mode and Merge evaluation job, gated by REPOSITORY_AUTOMATION_POLICY_LABELS_ENABLED, that keeps the lgtm, approved and do-not-merge labels current without the merge-policy check or native auto-merge, and never removes do-not-merge/hold, so another controller can own the merge.
- Issue commands workflow (`issue-commands.yml`) that the Mokka agent dispatches with workflow_dispatch to apply `/assign`, `/unassign`, `/cc`, `/uncc`, `/close`, `/reopen` and `/retitle` on an issue or pull request after it applies Prow's rules for who may use them. Repository automation's comment handler skips these commands instead of reporting them as unsupported. The workflow runs only when `REPOSITORY_AUTOMATION_ISSUE_COMMANDS_ENABLED` is `true`.
- node-agent: mock HCAs now expose their PCI vendor, address and NUMA node, mlx5 `hw_counters` and `port_xmit_wait`, and a `sys/class/net` netdev for RoCE, so sysfs-based NIC monitors and exporters can discover them. ([#923](https://github.com/NVIDIA/k8s-test-infra/issues/923))
- nvml-mock: GPUs can be drained, removed and rediscovered through NVML; a device marked `excluded: true` is hidden from enumeration and appears in the excluded-GPU list that `nvidia-smi -B` and DCGM read.
- control-plane: `SGPURuntimePolicy` resources are evaluated and report in an `Accepted` condition whether they apply; no component applies them to simulated GPUs yet. Upgrade the `mokka-crds` chart before the control plane; see [Override runtime state](docs/control-plane.md#override-runtime-state). ([#921](https://github.com/NVIDIA/k8s-test-infra/issues/921))
- node-agent, nri-plugin, control-plane, helm: Kubernetes-style feature gates, set with `--feature-gates`, `MOKKA_FEATURE_GATES` or the chart's `featureGates` map. No gates are registered yet. ([#859](https://github.com/NVIDIA/k8s-test-infra/issues/859))
- nvml-mock: `nvidia-smi nvlink --info` now reports NVLink firmware versions
  where a profile declares `nvlink.firmware`; `gb300` ships the set read off
  a GB300 NVL. Other profiles report `N/A` as before.
  See `docs/configuration.md`. ([#861](https://github.com/NVIDIA/k8s-test-infra/issues/861))
- A `--dynamo` Tilt consumer that installs NVIDIA Dynamo 1.5.0 and serves an OpenAI-compatible endpoint from a mocker worker scheduled onto a mock GPU, with a `dynamo-smoke` trigger that checks the path end to end.
- helm: schedule and label the control-plane pods with `controlPlane.affinity`, `controlPlane.priorityClassName`, `controlPlane.podLabels` and `controlPlane.podAnnotations`, matching the node DaemonSet keys.
- helm: spread control-plane replicas across zones or nodes with `controlPlane.topologySpreadConstraints`.
- helm: set `controlPlane.pdb.enabled` to keep node drains and cluster upgrades from evicting more control-plane replicas than the budget allows; it applies only with `controlPlane.replicas` above 1.
- node-agent: Slurm's gres.conf AutoDetect=nvidia now finds mock GPUs, so slurmd registers them as gres/gpu instead of marking the node INVALID (0 < N); see the Slinky guide.
- A `--slinky` Tilt consumer that installs the Slinky slurm-operator and a Slurm cluster whose slurmd pods autodetect mock GPUs as GRES, so `srun --gres=gpu:N` jobs schedule against them.
- **Breaking:** node-agent: installs the NVIDIA container runtime as containerd's default handler, turns NRI on and restarts containerd, unless `nodeAgent.containerRuntime.enabled=false`; nodes without containerd are left alone. With this setup on, the chart refuses `updateStrategy.rollingUpdate.maxSurge`. ([#881](https://github.com/NVIDIA/k8s-test-infra/issues/881))
- nvml-mock: `nvidia-smi -q -d SUPPORTED_CLOCKS` lists the board's clock table instead of N/A, and `nvidia-smi -ac`, `-lgc` and `-lmc` (with their resets) now tune clocks for every process on the node; see the Clocks section of the configuration reference.
- docs: add a generated Control Plane API reference for the Mokka CRDs, built with `make crd-docs`. ([#815](https://github.com/NVIDIA/k8s-test-infra/issues/815))
- nvml-mock: `nvidia-smi -q` now reports Addressing Mode, PDI and EGM where the profile driver has them, and handle lookups by serial or versioned UUID resolve devices instead of failing with NOT_SUPPORTED. ([#1042](https://github.com/NVIDIA/k8s-test-infra/issues/1042))
- profiles: new `addressing_mode` device key (`hmm`, `ats` or `none`); every built-in profile declares the mode its hardware capture reports. See the configuration reference. ([#1042](https://github.com/NVIDIA/k8s-test-infra/issues/1042))
- nvml-mock: profiles can declare dedicated fans with `fan.count`, which enables RPM, target speed, min/max envelope, cooler info, control policy and the fan setters; boards with no fans refuse these queries as SXM hardware does. See [Configuration](docs/configuration.md). ([#1046](https://github.com/NVIDIA/k8s-test-infra/issues/1046))

### Changed

- nvml-mock: `device_defaults.architecture` accepts `rubin` and matches
  case-insensitively with surrounding whitespace trimmed. Such values used to
  degrade silently to `NVML_DEVICE_ARCH_UNKNOWN`, failing every
  architecture-gated feature.
- e2e: the test harness rejects a chart profile whose
  `device_defaults.architecture` is missing or unrecognized. The chart and the
  mock still accept such a profile and report `NVML_DEVICE_ARCH_UNKNOWN`.
- Local runs and the `e2e-dra` job install the DRA driver from
  `nvidia/dra-driver-nvidia-gpu` `0.5.0` instead of the unpinned
  `nvidia/nvidia-dra-driver-gpu`. Pod labels change:
  `app.kubernetes.io/name=dra-driver-nvidia-gpu`, and
  `dra-driver-nvidia-gpu-component=kubelet-plugin` replaces
  `app.kubernetes.io/component=kubelet-plugin`.
- `libpcisysfs.so` is renamed `libmockfs.so`, since the shim now redirects
  kernel-module paths as well as PCI sysfs. `MOCK_PCI_ROOT` is unchanged.
- The mock CUDA library moved from `pkg/gpu/mockcuda` to `shims/libcuda`; the
  image still ships `libcuda.so`, so nodes are unchanged. Its e2e scenario is
  now the standalone-GFD check under the Ginkgo label `gfd`. ([#789](https://github.com/NVIDIA/k8s-test-infra/issues/789))
- nvml-mock: the `t4` and `l40s` profiles no longer carry a `mig` section, and NVML answers MIG mode queries on them with `NVML_ERROR_NOT_SUPPORTED`, as on hardware, instead of reporting MIG disabled, so the device plugin no longer sees them as MIG-capable. `gpu.mig.enabled` refuses them.
- **Breaking:** nvml-mock: a board's MIG profile table is declared in YAML under `supported_profiles`, so supporting a new board is a YAML edit. A config that sets `mig.max_gpu_instances` without a table is no longer MIG-capable: add `supported_profiles` to externally-authored configs. See `docs/mig.md`.
- nvml-mock: a board's MIG profile table lives in its own file, found through `MOCK_MIG_PROFILES_CONFIG` or beside the config (`config.mig.yaml`), which chart installs of a built-in profile set up. A config that declares `supported_profiles` inline while such a file resolves is refused. See `docs/mig.md`.
- nvml-mock: the `gb300` profile moves to the 580 driver line: driver
  `580.65.06`, NVML `13.580.65`, CUDA 13.0. Its `570.124.06` pin predates
  `nvmlDeviceGetNvLinkInfo`, so `nvidia-smi nvlink --info` reported
  `Function Not Found` on the newest simulated part. A consumer that pins the
  `gb300` driver string sees the new value. ([#861](https://github.com/NVIDIA/k8s-test-infra/issues/861))
- helm: nvml-mock chart images default to the chart `appVersion` instead of a tag written into `values.yaml`, so a released chart installs its own release; `appVersion` no longer names the mocked driver version. ([#929](https://github.com/NVIDIA/k8s-test-infra/issues/929))
- CI: the nvml-mock E2E jobs install Kind, Helm and Tilt and create the Kind
  cluster through one script, `hack/e2e-ci-cluster.sh`, with retried
  downloads. Helm is pinned to v4.3.0 instead of the latest release.
- helm: the NRI plugin now runs beside node-agent in the same pod instead of a separate DaemonSet, so the two share scheduling, version and rollouts.
- **Breaking:** nvml-mock: the NRI plugin injects the mock GPU driver only into
  containers that hold a GPU allocation or whose pod is annotated
  `nvml-mock.nvidia.com/devices: "true"`; annotate pods that relied on every
  container being injected. ([#814](https://github.com/NVIDIA/k8s-test-infra/issues/814))
- **Breaking:** nvml-mock: NRI injects mock InfiniBand only into pods annotated
  `nvml-mock.nvidia.com/infiniband: "true"`, and an IMEX-only pod gets only its
  channel devices; add that annotation, or `devices: "true"` for mock NVML, to
  pods that relied on either. ([#814](https://github.com/NVIDIA/k8s-test-infra/issues/814))
- node-agent: the profile and topology documents reload from filesystem events instead of a 5s poll, so an edit applies in milliseconds and an idle node costs nothing. `nodeAgent.resyncInterval` (default `1m`) still re-reads both on a timer, covering a node whose kernel reports no events. ([#813](https://github.com/NVIDIA/k8s-test-infra/issues/813))
- control-plane: logs are leveled for operators: Info records lifecycle and state changes, Warn flags Node metadata conflicts that block a projection, Debug records each event and decision, and requeues caused by a moving informer cache no longer log at Error. ([#921](https://github.com/NVIDIA/k8s-test-infra/issues/921))
- **Breaking:** helm: the NRI plugin now runs by default, so a container holding a GPU allocation gets the mock driver. It needs NRI in containerd, which the node agent enables while `nodeAgent.containerRuntime.enabled` is on. Set `nri.enabled=false` to opt out; upgrade from 0.4.x without `--reuse-values`. ([#814](https://github.com/NVIDIA/k8s-test-infra/issues/814))
- node-agent: NVML now reports a GPU's CPU affinity (nvidia-smi topo -m) as only the CPUs the node has online, matching the driver's local_cpulist, so Slurm's AutoDetect=nvml can use GPUs on nodes smaller than the profile's machine. ([#1014](https://github.com/NVIDIA/k8s-test-infra/issues/1014))
- helm: only a stable `vX.Y.Z` tag publishes the nvml-mock and mokka-crds charts, under the tag's version; main publishes only `-dev` chart and nvml-mock image versions, and release candidate tags no longer publish the charts or the nvml-mock or mokka-control-plane images. ([#1034](https://github.com/NVIDIA/k8s-test-infra/issues/1034))
- **Breaking:** control-plane: `ghcr.io/nvidia/mokka-control-plane` is now signed by `.github/workflows/mokka-control-plane-publish.yaml@<ref>` and its SBOM attestations sit on the `linux/amd64` and `linux/arm64` digests, not the index; run `cosign verify-attestation --type spdxjson` against each platform digest.
- profiles: `a100`, `b200`, `h100`, `l40s` and `t4` now report driver 580.65.06 and CUDA 13.0, matching the nvidia-smi the image ships, so queries added since 550 answer on them. Set `system.driver_version` in `gpu.customConfig` to keep an older driver. ([#1042](https://github.com/NVIDIA/k8s-test-infra/issues/1042))
- helm: the control plane's default memory limit rises from 256Mi to 1Gi, set with `controlPlane.resources.limits.memory`. ([#690](https://github.com/NVIDIA/k8s-test-infra/issues/690))

### Removed

- The `tests/e2e/validate-*.sh`, `tests/e2e/spike-*.sh` and `tests/redeploy.sh`
  scripts, replaced by the Go suite under `tests/e2e/go`. Their fabric checks
  now run as specs under the `ibfabric` label.

### Fixed

- nvml-mock: a container served through mokka's `nvidia.com/gpu` CDI spec now
  sees the node's profile instead of the built-in eight-A100 default. When
  `MOCK_NVML_CONFIG` is unset, the library falls back to
  `/etc/nvml-mock/config.yaml`, where the CDI mount puts it.
- nvml-mock: throttle-counter field reads now honor simulated GPU loss and
  delayed failure triggers, matching the dedicated violation-status API.
- node-agent: a profile the mock library would refuse is no longer staged. The
  library silently falls back to eight A100s on such a profile, so a node
  asked for two GB300s came up as eight A100s; the agent now reports the error
  and keeps the last good state.
- `--observability`: GPU dashboard panels no longer stay empty with GPU Operator
  v26.7.0 or later. dcgm-exporter is now scraped every 10s instead of 5s, so
  injected faults take up to 10s longer to appear.
- nvml-mock: `b200`, `gb200` and `gb300` report their real memory capacity, 180, 186 and 278 GiB instead of 192, 192 and 288 GiB, and offer NVIDIA's MIG profiles for it; see `docs/guides/mig/README.md`.
- nri-plugin: an injected container with a `Bidirectional` volume, such as a
  DRA kubelet plugin, no longer copies the overlay's writable config bind onto
  the node. The copies doubled with each such container and stayed after the
  pods were gone; both overlay binds are now `rprivate`.
- node-agent: tools that parse the staged /proc/driver/nvidia/params by key now find their lines; the file uses the driver's bare key names (ModifyDeviceFiles: 1) instead of NVreg_-prefixed ones.
- control-plane: the Mokka API types moved out of `internal/` to `github.com/NVIDIA/k8s-test-infra/api/v1alpha1`, so other Go modules can now use the `pkg/generated` clientset, informers and listers. ([#920](https://github.com/NVIDIA/k8s-test-infra/issues/920))
- nvml-mock: `nvidia-smi -pm` now changes persistence mode for every process on the node instead of only the one that set it. ([#849](https://github.com/NVIDIA/k8s-test-infra/issues/849))
- nvml-mock: a process in an NRI-served container that loses MOCK_NVML_CONFIG, such as a Slurm job, now reports the node's GPU profile instead of the built-in A100 defaults.
- profiles: H100, B200, GB200, GB300 and L40S report the memory clock their real board does (for example 2619 MHz on H100, not 1593), and A100 reports 1095 MHz default applications clocks.
- nvml-mock: `nvidia-smi -q -u` now reports 0 attached units instead of exiting 3 with "Unable to determine number of available units". ([#1047](https://github.com/NVIDIA/k8s-test-infra/issues/1047))

## [0.4.1] - 2026-10-12

### Changed

- build: images and binaries are now built with Go 1.27.2; building Mokka from
  source now requires Go 1.27 or newer. (#1024)
- Kubernetes client libraries bumped to v0.37.1, ginkgo to v2.33.0, gomega to
  v1.44.0 and urfave/cli to v3.13.0, and GitHub Actions pins refreshed to match
  `main`. (#879, #957, #992)
- Helm charts are published by a dedicated `helm-publish` workflow that runs
  on pushes to `main` and on `v*` tags, instead of by `helm.yaml` on pushes to
  `main` and `release-*` that touched a chart. A release branch now publishes
  its charts when it is tagged. Publishing is still gated on the chart lint,
  unit tests and CRDs render, which `helm.yaml` now runs on pull requests and
  as a reusable workflow. Every push to `main` re-publishes the current chart
  versions, not only pushes that change a chart.
- A push to `main` now tags the `ghcr.io/nvidia/nvml-mock` image with the
  `appVersion` from the `nvml-mock` chart's `Chart.yaml` instead of `latest`,
  overwriting that tag on each push. Pushes to `main` no longer update
  `latest`. A release tag still publishes the semver tags and moves `latest`
  to the release, and every build keeps its `sha-` tag.

### Security

- Go pins bumped 1.26.6/1.26.8 -> 1.27.2 across the build (deployment and test
  Dockerfiles, `devel` image, mocknvml/mockcuda Makefiles, helper scripts), and
  `golang.org/x/net` v0.58.0 -> v0.60.0. That clears the 11 advisories that
  `govulncheck` reports as reachable from this code on go1.26.8:
  GO-2026-6599 and GO-2026-6600 (`html/template`), GO-2026-6607
  (`crypto/tls`), GO-2026-6608 (`net/textproto`), GO-2026-6605 and
  GO-2026-6613 (`net/http`), and GO-2026-6603, GO-2026-6610, GO-2026-6611,
  GO-2026-6612 and GO-2026-6617 (`net/http` and `golang.org/x/net`).
  (#1023, #1024)

## [0.4.0] - 2026-09-23

### Added

- profiles: a cross-check holds every profile to its hardware capture, on both
  PCI identity words and across both the chart and engine copies. It enumerates
  the profile directories rather than a fixed list, so a profile added without a
  matching capture fails the suite, as does a SKU present in one copy and not
  the other. It is what found the `subsystem_id` drift and the retired default.
- nvml-mock: the node agent announces an injected Xid on the node's kernel log,
  the way a driver's printk does, so agents that watch kernel messages see the
  fault instead of only NVML clients. It watches the runtime override document,
  so an Xid raised through `nvml-mock-ctl fail --xid` or any other writer is
  announced alike, naming each device by the address it serves through NVML.
  Opt in with `nodeAgent.kernelLog.enabled=true`: it makes the node agent
  PRIVILEGED and mounts `/dev/kmsg`, because the device cgroup rejects the write
  from an unprivileged pod even with the device mounted, so it is off unless
  asked for and no `helm upgrade` widens an install's privileges on its own. The
  local Tilt values and the nv-sentinel demo turn it on. `MOCK_NVML_KMSG` picks
  a different log or disables the announcement, which is always best-effort: a
  node with no writable kernel log keeps the NVML injection.
- nv-sentinel demo: `run.sh` now configures `journald` on each Kind node
  (`Storage=persistent`, `ReadKMsg=yes`), giving the node a kernel-log "syslog"
  NVSentinel's syslog monitor can read. Stock Kind nodes drop kernel messages
  and keep a volatile journal, so the monitor sees nothing.

- The `mokka-crds` chart is published to
  `oci://ghcr.io/nvidia/k8s-test-infra/chart` and cosign-signed, alongside the
  `nvml-mock` chart. It was previously linted and template-rendered in CI but
  never pushed, so the CRDs could only be applied from a source checkout. The
  chart moves from 0.1.0 to 0.4.0 to line up with the release.
- The Mokka control plane is published as a container image at
  `ghcr.io/nvidia/mokka-control-plane`, multi-arch, cosign-signed and carrying
  an SBOM attestation, on the same triggers as the nvml-mock image. It was
  previously buildable from `deployments/control-plane/Dockerfile` but never
  pushed anywhere, so it could only be run from a local build.
- The node agent gains `pcibus`, `cdi` and `imex` simulators, each an
  `agent.Simulator` with the same stage/apply/discard lifecycle as the existing
  `gpudriver`. Together they subsume the device-surface construction that
  `deployments/nvml-mock/scripts/setup.sh` performed at pod start, which loses
  369 lines (`cleanup.sh` loses 18). Staging a surface can now fail without
  leaving a half-built node, because the agent discards what it staged instead
  of exiting partway through a shell script. (#TBD)
- The `imex` simulator renders the capability surface the NVIDIA DRA driver's
  compute-domain kubelet plugin needs on a node with no NVIDIA kernel driver:
  the `nvidia-caps-imex-channels` channel device nodes, the `/proc/devices`
  substitute the plugin reads through `ALT_PROC_DEVICES_PATH`, and the
  `fabric-imex-mgmt` capability file. Without the `/proc/devices` entry the
  plugin aborts at startup, and without the channel nodes containerd refuses to
  admit a pod carrying a compute-domain CDI spec. Gated on
  `imex.mockChannels.enabled`. (#TBD)
- The node agent gains an `nvlink` simulator that stages the cluster
  ComputeDomain topology document into the node overlay, subsuming that phase of
  `setup.sh`. Topology edits now reach workloads without a DaemonSet restart,
  and disabling topology removes the staged document. (#750)
- `host.Host.Mknod` centralises privileged character-device creation, so
  `gpudriver` and `imex` share one primitive rather than each carrying its own
  copy of the `mknod`-then-`chmod` sequence. (#TBD)
- `make build` now also builds the Go shims under `shims/`, and
  `make test-nvidia-imex-shim` runs the shim's integration tests against that
  built binary instead of compiling one during the test run. (#TBD)
- mocknvml: the `Conf Compute Protected Memory Usage` block of `nvidia-smi -q`
  now reports `0 MiB` for Total, Used and Free instead of `N/A`. Both NVML
  getters behind it were generated stubs that `nvidia-smi` calls once per GPU on
  every `-q` run, so the mock said the driver could not tell whether any memory
  is protected, where every real board answers that none is. The values are not
  configurable and are not gated on the part: all seven real-hardware captures
  in-tree report `0 MiB` here on drivers 570 and later, including the A100, L40S
  and T4 boards that cannot do Confidential Compute at all. Nothing partitions
  protected memory until CC mode is on, which stays unmodelled (#377). The two
  exports are registered as arriving in driver `525`, so a profile pinned below
  that reports `N/A` as real hardware of that vintage does. The unread
  `features.confidential_compute` key is removed from the `h100`, `b200`,
  `gb200` and `gb300` profiles: gating this surface on it would have made a T4
  report `N/A` where a real one reports `0 MiB`. (#711)
- A `--observability` Tilt consumer that runs kube-prometheus-stack and the GPU
  Operator's `dcgm-exporter` over mock GPUs and ships a Grafana dashboard
  in-tree, so the real exporter is scraped and rendered on a cluster with no
  GPUs. Adds two manual triggers that inject a temperature or Xid fault through
  `nvml-mock-ctl` and fail if it never reaches Prometheus, making the scrape
  path asserted rather than eyeballed. (#597)
- mocknvml: the `Clocks Event Reasons Counters` block of `nvidia-smi -q` now
  reports microsecond totals instead of `N/A` for all five causes. The counters
  are how throttling is diagnosed after the fact — a workload that ran slow is
  investigated by reading accumulated `SW Power Capping` or `HW Thermal
  Slowdown` time, not by sampling the instantaneous flag and hoping to catch it
  — and the block previously contradicted the flags directly above it, which
  stated confidently that no reason was active while the counters could not say
  whether one ever had been. A 580-era `nvidia-smi` reads them through
  `nvmlDeviceGetFieldValues`, which had no case for the field ids behind them, so
  each came back per-field `NOT_SUPPORTED` while the overall call succeeded and
  no unimplemented-symbol stub was reached. A new
  `clocks_throttle_reasons.counters` block seeds the accrued time per cause per
  device, defaulting to `0 us` — a real answer, where `N/A` was not — and a
  device accrues further time on top of that baseline for as long as the
  matching flag is set, within one process. A throttle state entered at runtime
  therefore carries no history of its own, so seed the counter alongside the
  flag when a GPU is meant to have been throttling for a while.
  `nvmlDeviceGetViolationStatus` now honours its `perfPolicyType` and
  timestamps the reading, where it previously returned a zero
  `nvmlViolationTime_t` for every policy, leaving the five causes
  indistinguishable. The limiters the mock does not model (board limit, low
  utilization, reliability, total base clocks) keep reporting `0 ns`, since they
  are real policies that simply never fired; `NVML_PERF_POLICY_TOTAL_APP_CLOCKS`
  now reports `NOT_SUPPORTED`, which is the one policy `nvml.h` marks
  "DEPRECATED, Do not use", and a value outside the enum reports
  `INVALID_ARGUMENT` rather than a zero violation time. A counter can also be
  seeded while a workload runs, with
  `nvml-mock-ctl set --gpu <idx>
  clocks_throttle_reasons.counters.sw_power_cap_us=<us>`. (#678)
- mocknvml: `nvidia-smi -q` now reports the `Platform Info` block on the
  `gb200`/`gb300` profiles — chassis serial number, slot number, tray index,
  host ID, peer type and module ID, where every row previously read `N/A`. These
  are the fields rack-scale fault correlation reads to turn a GPU fault into a
  physical location, so a Grace-Blackwell rack was indistinguishable from a PCIe
  workstation card by location. `nvmlDeviceGetPlatformInfo` (both struct
  versions) and `nvmlDeviceGetModuleId` are implemented and no longer generated
  stubs, and a new `device_defaults.platform` block configures the identity —
  per device, though only `module_id` varies between the GPUs of a node, since
  NVML scopes the rest to the node, which sits in exactly one tray of one
  chassis. Profiles that declare no block, and any profile on a driver older
  than 560, keep reporting `N/A`. The `GPU Fabric GUID` row of the same block is
  not modelled and now renders `0x0000000000000000` where it used to read `N/A`.
  (#642)
- mocknvml: SRAM ECC errors and row-remap availability are now modelled, so SRAM
  fault handling can be tested. Every SRAM row of `nvidia-smi -q` read `N/A`
  while `nvmlDeviceGetSramEccErrorStatus` and
  `nvmlDeviceGetRowRemapperHistogram` were generated stubs, which told a consumer
  the feature was unsupported rather than that the GPU was healthy. A new
  `ecc.sram` config block carries the correctable, uncorrectable-parity and
  uncorrectable-SEC-DED counters for both scopes, the aggregate per-unit source
  breakdown (L2, SM, microcontroller, PCIe, other) and the
  `SRAM Threshold Exceeded` flag; `remapped_rows.availability_histogram` carries
  the bank remap availability the Ampere-and-later profiles now ship (`t4` leaves
  it out and keeps reporting the histogram unsupported, as Turing does). Errors
  can be injected into a running workload with
  `nvml-mock-ctl sram-ecc --gpu <idx> --type secded --source sm
  --threshold-exceeded <count>`, and a count of `0` heals. The same values are
  visible through the per-location ECC field values DCGM reads, and
  `nvmlDeviceGetMemoryErrorCounter` now honours its `locationType` and
  `counterType` arguments instead of returning the DRAM counter for every
  location. (#641)
- mocknvml: GPU fabric health is now decoded and configurable, so
  `nvidia-smi -q` reports `Summary : Healthy` / `Bandwidth : Full` on the
  shipped Grace-Blackwell profiles instead of `N/A` for every row of the
  `Fabric` → `Health` block. A `fabric:` block with no health keys means a
  healthy fabric; individual conditions (`degraded_bandwidth`,
  `route_recovery`, `route_unhealthy`, `access_timeout_recovery`,
  `incorrect_configuration`) can be faulted under `fabric.health`, and the
  `Summary` row is derived from them (degraded bandwidth alone reports
  `Limited Capacity`) unless pinned with `fabric.health_summary`. The raw
  `fabric.health_mask` stays available as an escape hatch and is no longer
  silently dropped — it previously had no effect on the rendered output
  because the health summary was always zero. Fabric health can also be
  degraded and restored while a workload runs, with
  `nvml-mock-ctl fabric-health --gpu <idx> route_unhealthy` and
  `... fabric-health --gpu <idx> healthy`. `Partition Assigned` is reported as
  NOT_SUPPORTED, matching hardware, which newer `nvidia-smi` builds render as
  `N/A`. v1/v2 `nvmlDeviceGetGpuFabricInfo` callers are unaffected by the
  now non-zero summary: the field lives past the end of the v2 struct, pinned
  by a unit test on the struct-tail boundary. (#677)
- mocknvml: configured `processes:` now surface in nvidia-smi — the default
  table's Processes box, `-q`, and `--query-compute-apps` all report the
  configured PIDs, names and GPU memory instead of always reporting none.
  Processes can also be driven at runtime, per device, with
  `nvml-mock-ctl set --gpu <idx> 'processes=[{pid: 100, type: C, name: train.py,
  used_memory_mib: 8192}]'`. nvidia-smi enumerates processes through the
  internal export table rather than the public
  `nvmlDeviceGet*RunningProcesses` APIs, and its entry layout carries an
  inline 4096-byte name buffer (4128-byte stride), so the name must be written
  into the entry itself — without it nvidia-smi drops the rows from the default
  table. `nvmlSystemGetProcessName` is also implemented (was a stub); it is
  what `--query-compute-apps=...,process_name` resolves each pid through.
  Remaining gaps: the Type column always reads `M+C+G` because the entry
  carries no process-type field, and `nvidia-smi pmon` still does not work — it
  reads processes through a separate internal entry point that is not mapped.
  `pmon` now reports "Not supported on the device(s)" and exits non-zero where
  it previously printed nothing and exited 0; it has never listed processes on
  the mock. DCGM is unaffected; it reads per-process utilization through the
  public NVML APIs.

### Changed

- The GPU Operator chart is now pinned at `v26.3.3` in
  `local/gpu-operator/gpu_operator.tiltfile`, which drives both local Tilt runs
  and the `e2e-gpu-operator` job, and in the `with-gpu-operator` guide script
  (override with `GPU_OPERATOR_VERSION`). It floated before, so v26.7.1 reached
  CI without a commit here. That release gates every operand's
  `toolkit-validation` init container on an `nvidia` line in `/proc/modules`,
  which the mock cannot serve to those containers, and GFD, the device plugin
  and dcgm-exporter never start. Lifting the pin is tracked in
  [#911](https://github.com/NVIDIA/k8s-test-infra/issues/911).
- The chart's install notes and the GPU Operator guide now install the GPU
  Operator chart with `--version v26.3.3`. Without it, `helm install` resolves
  v26.7.1, whose operands never start on the mock
  ([#911](https://github.com/NVIDIA/k8s-test-infra/issues/911)).
- nvml-mock: `terminationGracePeriodSeconds` defaults to `10` and
  `nodeAgent.shutdownTimeout` to `5s`, so the agent's teardown finishes before
  SIGKILL instead of being cut short.

- `nvml-mock-ctl` parses its command line with `urfave/cli` v3, the library the
  node agent and NRI plugin already use, instead of one hand-rolled
  `flag.FlagSet` shared by every subcommand. Each command now declares only its
  own flags and positional arguments, so `nvml-mock-ctl <command> --help`
  documents that command rather than offering `--mode`, `--links` and `--type`
  on all of them, and `--help` is generated from the commands themselves rather
  than a usage string maintained by hand beside them. Command names, aliases,
  positional arguments, the `--file`/`--config` global flags and their
  environment fallbacks, the exit codes (2 for a bad invocation or an invalid
  value, 1 for an override file that could not be locked, read or written) and
  every stderr message are unchanged. Two invocations that used to work no
  longer do: `--gpu` was global, so it could precede the command
  (`nvml-mock-ctl --gpu 0 temp 85`), and it now has to follow it
  (`nvml-mock-ctl temp --gpu 0 85`) — the form every doc, script and e2e caller
  already uses; and `status --gpu ""` is now a usage error rather than a report
  of every override, so a script whose index variable came out empty is told
  instead of being handed the whole node's state as if it had asked for it.
- Dependencies no longer ship in `vendor/`. Go resolves them through a module
  proxy — NVIDIA's DGXC Artifactory in CI and for the published `nvml-mock`
  image, the public proxy locally — so builds and `make gen` need network access
  where they could once run offline. `make vendor` and `make modules` are gone.
  (#756)
- mocknvml: the `grace_superchip:` profile block is now `cpu:`, with `cpu_cores`
  and `cpu_memory_gb` renamed to `cores` and `memory_gb` and the `enabled` flag
  replaced by a free-form `type:` (`grace` on the gb200 and gb300 profiles). The
  old key hardcoded one CPU family into the schema, so a profile for a part
  behind any other host had no way to describe it. A profile that omits the
  block makes no claim about its host, which is the honest reading for a PCIe or
  SXM part. Profiles carrying `grace_superchip:` must be updated — the key is no
  longer read.
- The NRI plugin binary is renamed from `nvml-mock-nri` to `nri-plugin`, and its
  injection logic moves from `pkg/nri/nvmlmock` into `internal/`. The chart gains
  `nri.logging.level` and `nri.logging.format`, and `nri.*` values are now
  schema-validated, so a typo fails at install instead of crash-looping the
  plugin on every node. (#751)
- mocknvml: `nvmlEventSetWait_v1`/`_v2` now return `NVML_ERROR_GPU_IS_LOST`
  immediately for a `lost` or `fallen_off_bus` device, matching real NVML
  after Xid 79, instead of only ever returning `TIMEOUT`. A device the config
  declares immediately lost (a bare `mode:` block, no `after_calls` /
  `probability`) fails the wait on its own, so a client that only loops on
  `nvmlEventSetWait` — the DRA driver's NVML health monitor, KEP-4680 — sees the
  lost GPU the way real NVML surfaces one that fell off the bus, without having
  to call a guarded getter first; it can then heartbeat on that error and taint
  the lost GPUs, which the previous `TIMEOUT`-only wait made untestable. When a
  guarded getter has already tripped the device, the configured Xid is still
  delivered once (`SUCCESS`) before the lost errors begin. The wait itself never
  trips the injector and never advances an `after_calls` / `probability` gate —
  it only observes a device the config already declares lost.
- The mock renderers move out of `pkg/` now that their CLI entry points are
  gone: `pkg/system/mockpcisysfs/render` becomes `internal/pcisysfs` and
  `pkg/system/mockimex/render` becomes `internal/imex`. Each had one in-repo
  consumer, so `pkg/` was advertising an importable contract that nothing
  outside the repo used. (#TBD)
- The LD_PRELOAD and `execve` shims are collected under a single `shims/`
  directory: `pkg/system/mockpcisysfs/c` becomes `shims/libpcisysfs`, and
  `cmd/imex-nogpu-shim` becomes `shims/nvidia-imex-shim` — named after the
  binary it wraps rather than the flag it appends, and moved out of `cmd/`
  because it is not a CLI anyone invokes. (#TBD)
- The chart's IMEX environment moves from the `nvml-mock` container to
  `node-agent`, which is the process that now materialises the surface those
  variables describe. (#TBD)
- Tilt's `docker_build(only=…)` allowlists now cover `shims/`, `internal/` and
  `Makefile`. They had drifted from the Dockerfiles they feed, and because
  `only=` is a context allowlist rather than a cache hint, `COPY shims/ shims/`
  failed with `"/shims": not found` — the path was absent from the build
  context entirely. (#TBD)
- The local-dev and CI Kind clusters no longer run nvml-mock on the control-plane
  node. The chart tolerates every taint, so the DaemonSet landed there too, but
  nothing follows it: GPU Operator operands, FGO and NFD workers all stop at the
  `NoSchedule` taint. That left a node advertising a GPU driver footprint no
  consumer could use, and scenarios that pick a mock pod by list position
  intermittently targeted it. Every Kind worker now carries
  `mokka.nvidia.com/type=sgpu` and `local/nvml-mock.values.yaml` selects on it;
  the compute-domain overlay repeats the selector because its Tiltfile installs
  the chart without that baseline, and its `topology.yaml` gives the control
  plane no clique to report. Pinning stays additive — Helm deep-merges maps, so
  the FGO pool selector and `--multi-gpu-profile`'s hostname pin compose with
  it. (#724)
- The nvml-mock chart now defaults `gpu.profile` to `gb300` instead of `a100`, so
  a bare `helm install` simulates current-generation hardware. Ampere is the
  architecture least likely to expose a gap in software being tested against a
  simulated fleet; GB300 exercises the newer surfaces (Grace-Blackwell C2C, FP4/FP6,
  NVLink v5, the 570 driver line) that consumers are actually being ported to.
  Pass `--set gpu.profile=a100` to keep the previous behaviour.
- CI no longer depends on the third-party `ttl.sh` registry to share e2e images
  between jobs. The nvml-mock and kind-node images are exported as tarballs and
  handed to the legs that need them as run-scoped GitHub Actions artifacts, which need no
  credentials (fork PRs keep working) and remove a single-attempt external
  dependency that could fail the whole matrix. Each leg stages its tarball with
  a new `make image-load TARBALL=<tar> IMAGE=<repo:tag>` target, so the step is
  reproducible outside CI. Digest pinning went with it:
  artifacts are immutable and scoped to the run, so there is no tag-overwrite
  surface to defend against. `deployments/kind-nvidia-cdi/Makefile` drops its
  `ttl.sh` default too: `make build` now tags `kind-nvidia-cdi:local` in the
  local docker daemon, which is all `kind create cluster --image` reads, and
  `make push` requires a registry-qualified `IMAGE`. (#566)
- The ComputeDomain demo now runs real IMEX as a separate, ordinary workload;
  NRI supplies its mock NVML overlay, per-node topology, and annotated channel
  devices. Reruns deterministically reuse only compatible NRI-enabled Kind
  clusters, while incompatible clusters require explicit recreation with
  `FORCE_RECREATE=true`.
- The `e2e-nri` CI leg drops from ~12min to ~6min per GPU profile. `sleep` as
  PID 1 ignores SIGTERM, so all 13 pod deletions waited out the 30s grace period
  (6.7min of the leg). The keepalive now traps SIGTERM and exits in ~0.1s, with
  `terminationGracePeriodSeconds` capped at 1 as a backstop. `e2e-gpu-operator`
  is now the pipeline's critical path.
- Test pod manifests moved into a generic `pod.tpl.yaml` under
  `tests/e2e/go/framework/pod`, rendered from a `Spec` carrying only what varies.
- The `gb200` and `gb300` profiles now model 4 GPUs per node over 2 PCI root
  complexes, not 8 over 4. Both were written to the 8-GPU baseboard shape the
  other profiles use, but an NVL72 rack reaches 72 GPUs as 18 compute trays of
  4, and `nvidia-smi` runs per node: the real captures in
  `tests/e2e/go/assertions/nvidiasmi/testdata/hardware/` report 4 attached GPUs
  on one tray, in one slot, of one chassis. A node twice its real size inflates
  every count a consumer derives from it — allocatable GPUs, GFD's
  `nvidia.com/gpu.count`, ResourceSlice sizes — and invents a second pair of
  Grace CPUs and NUMA nodes that no such node has. Two details the captures
  report are now reproduced with it: the two GPUs of a superchip share one board
  serial, and `module_id` does not follow the device index (2, 1, 4, 3 across
  devices 0..3), so a consumer that assumes either breaks here rather than on
  real hardware. `gpu.count` left empty still derives from the profile, so the
  chart needs no change, but `gb300` is the chart default: a default install now
  exposes 4 GPUs per node rather than 8. Set `gpu.profile` to one of the 8-GPU
  baseboards, or `gpu.count` explicitly, for a larger node. The standalone and
  node-wide demos now default the count from the selected profile's device list
  instead of a hardcoded 8.

### Removed

- nvml-mock: the DaemonSet no longer runs the `nvml-mock` container; the node
  agent is the only simulation container.
- nvml-mock: the chart no longer labels nodes `nvidia.com/gpu.present=true`, and
  no longer requests any cluster RBAC. GPU labels under `nvidia.com/` come from
  NFD, GFD, GPU Operator when deployed, as on real hardware. Workloads that selected on the
  label must select on their cluster's GPU node-pool label instead.
- nvml-mock: the top-level `resources` value is gone; use `nodeAgent.resources`.
- nvml-mock: `kubectl` is no longer installed in the image. Its only callers
  were the deleted setup/cleanup scripts, and the pod now has neither a
  ServiceAccount token nor cluster RBAC to use it with.

- Chart value `nodeLabels.pciVendorPresent`. The NFD feature file behind
  `feature.node.kubernetes.io/pci-10de.present` is now always written. A
  leftover `--set nodeLabels.pciVendorPresent=false` is silently ignored, not
  rejected. (#719)

- `cmd/fake-imex` (both the daemon and the ctl). The real `nvidia-imex` in NO
  GPU mode, reached through `shims/nvidia-imex-shim`, supersedes the
  marker-file simulation, completing the deprecation announced in 0.3.0. (#304)
- `cmd/render-imex-procdevices` and `cmd/render-pci-sysfs`. Both were one-shot
  renderers that `setup.sh` invoked; the `imex` and `pcibus` simulators call
  the same rendering code in-process. (#TBD)
- `pkg/imexcoord` and the chart's `imex.enabled` / `imex.stateDir` values,
  along with the `host-imex-state` hostPath they mounted. This was the
  marker-file protocol the removed fakes coordinated through; real daemons
  coordinate over the pod network and need no hostPath. `imex.mockChannels` is
  unaffected. The chart schema permits unknown keys, so a values file still
  setting `imex.enabled: true` installs silently with no state directory
  mounted rather than failing. (#304)

### Fixed

- The nvml-mock chart now defaults `image.tag` and `controlPlane.image.tag` to
  the image of its own release instead of `latest`. `latest` is republished
  from `main` on every merge, so a released chart could run an image built for
  a different version of the chart. See
  [#919](https://github.com/NVIDIA/k8s-test-infra/issues/919).
- profiles: every shipped profile now reports the PCI identity of the board it
  models, in both the `device_id` and the `subsystem_id` word, matching the
  real-hardware `nvidia-smi -q -x` capture it is modelled on. Previously four
  SKUs named a different GPU through `device_id`: `gb300` reported `0x2941`,
  which is the HGX GB200 ID, where the captured board reports `10de:31c2`;
  `gb200` reported `0x2341` and `b200` reported `0x2340`, where the captures
  report `10de:2941` and `10de:2901`; and `l40s` reported `0x26b5`, an L40,
  rather than the captured `10de:26b9`. `subsystem_id` was wrong in six of the
  seven profiles against the same captures. Both words reach consumers two ways,
  so this was never cosmetic: `nvmlDeviceGetPciInfo` returns them directly, and
  the rendered PCI tree exposes them where `lspci` resolves and names a board.
  The engine's own profile copies carried the same errors and are corrected
  alongside the chart's.
- nvml-mock: a device configured without a `pci` block reported a retired
  subsystem ID (`0x1347`) through `nvmlDeviceGetPciInfo`. The built-in default
  is now the captured A100 identity in both words.
- node-agent: fixed the GPU Operator validator getting stuck retrying driver
  validation forever if its pod started before node-agent had finished, or
  restarted while node-agent was mid-restart. `/run/nvidia/driver` is now a
  bind mount of the staged driver root instead of a symlink to it, so a
  consumer that already mounted the path keeps seeing it as content lands,
  the way it would with a real driver. Teardown unmounts but never deletes
  the directory, and never touches a path it did not mount.
  **Breaking (security):** the node-agent container is now privileged on
  every install, not only when `nodeAgent.kernelLog.enabled` is set —
  Kubernetes rejects `mountPropagation: Bidirectional` (needed for that bind
  mount to reach other containers) on anything less, regardless of
  capabilities granted. A cluster whose PodSecurity admits no privileged pod
  will refuse this release's DaemonSet on `helm upgrade`. See
  [#857](https://github.com/NVIDIA/k8s-test-infra/issues/857).
- agent: the InfiniBand simulator no longer reports ready before the mock-ib
  socket exists. It flipped its serving flag and only then called
  `ListenAndServe`, which creates the socket directory, clears a stale socket
  and binds, so `/readyz` could pass while there was still nothing to connect
  to. A workload whose shims dialled in that window got
  `connect: no such file or directory`. The daemon now exposes `Listen` and
  `Serve` separately, the way `net/http` does, and the simulator binds first:
  readiness can only be true between a successful bind and the listener's
  close, which also means it is withdrawn before the socket goes away on
  shutdown or on a profile-driven restart.
- agent: GPU character devices, both CDI specs and the NVML visibility filter
  now address a device by its `minor_number` rather than by its NVML index. The
  two match on a node whose driver probed in PCI enumeration order, which every
  shipped profile describes, but where a profile sets them apart a container was
  handed the `/dev/nvidia<N>` belonging to a different GPU. NVML indices are
  unchanged, so `nvidia-smi` and CDI device names still enumerate from 0. A
  device that omits `minor_number` keeps taking its index. A profile is now
  rejected, by the agent as well as the engine, when two devices would end up on
  the same minor number — including where one of them defaulted to it — or when
  a minor falls outside the range a GPU node can carry.
- mocknvml: keep device indices consistent after visibility filtering, preserve
  physical GPU targets for reset, and exclude hidden devices from topology results
  and event waits (#807).
- mocknvml: a per-device `pci` override no longer leaks into every device
  merged after it. `GetDeviceConfig` copied `device_defaults` by value, but the
  copy still aliased the shared `pci` block and the per-device merge wrote
  through that pointer. A profile setting `devices[0].pci.device_id` left every
  later device reporting device 0's ID, so `nvidia-smi -q` showed the wrong
  Device Id and anything keying product identity off the PCI ID mislabelled
  them. Heterogeneous profiles were the affected case.
- mocknvml: `nvidia-smi --gpu-reset` (`-r`) now resets a GPU instead of
  segfaulting. The mock's export-table dispatcher ended every per-device call by
  writing a zero count through `arg1`, which the reset slots do not carry, so the
  most common GPU remediation died with a bare exit 139. The reset is also a real
  operation now: it clears the device's injected overrides under the same flock
  as `nvml-mock-ctl reset --gpu <n>`, so an existing remediation controller or
  runbook works unmodified against the mock. It runs from an injected consumer
  container as well as the nvml-mock pod — CDI and NRI mount the config directory
  writable for it, while the mock library and `nvidia-smi` stay read-only.
  `-i <n>` resets one GPU, a bare `--gpu-reset` every device. Two consequences,
  documented in `docs/nvml-mock-ctl.md`: state injected with `--gpu all` still
  needs `reset --gpu all`, and resetting a GPU with nothing injected rewrites
  nothing.
- mocknvml: `Max Customer Boost Clocks` in `nvidia-smi -q` now reports the
  profile's `clocks.graphics_max` instead of `N/A`. Both NVML entry points that
  can answer the row were generated stubs — the dedicated
  `nvmlDeviceGetMaxCustomerBoostClock` and `nvmlDeviceGetClock`, which
  `nvidia-smi` calls once per GPU on every `-q` run — so the mock said the driver
  could not report an OEM boost ceiling where every real board reports one. Both
  are now hand-written, and `nvmlDeviceGetClock` answers its whole clock-type ×
  clock-id matrix from the `clocks:` block rather than only the one combination
  this row needs, so DCGM and other go-nvml callers reaching it for current or
  application clocks no longer get `NOT_SUPPORTED` either.
  The ceiling is derived from `clocks.graphics_max` rather than from a new key.
  #712 proposed a `clocks.customer_boost_max` on the premise that the OEM limit
  sits below the boost maximum on real parts; the seven real-hardware captures
  in-tree say otherwise — A100, H100, L40S, T4, B200, GB200 and GB300 all report
  `max_customer_boost_clocks` equal to `max_clocks`. The reference GB300 tray
  reporting `2070 MHz` where the profile said `2200` was the `gb300` profile's
  `graphics_max` being wrong, not a customer-boost-specific limit, so a second
  key would only have given profiles two values to keep in step by hand. The
  e2e check pins the equality as well as the value, so a board that ever needs
  the two to differ has to change the check and say why. (#712)
- mocknvml: the `b200`, `gb200` and `gb300` profiles reported graphics and SM
  boost clocks their real counterparts do not — `2100`/`2100`/`2200 MHz` against
  the `1965`/`2062`/`2070 MHz` in the captures — so `Max Clocks`,
  `Applications Clocks` and `Default Applications Clocks` were all off on the
  three Blackwell profiles. The application clocks move with the maximum because
  a real board reports them equal, and leaving them behind would have claimed an
  application clock above the GPU's own ceiling. `supported_clocks` is capped at
  the corrected maximum for the same reason. The `video_max` and memory clock
  values on these profiles are still off against their captures and are left for
  a follow-up. (#712)

- mocknvml: Xid critical-error events are now attributed to the whole GPU the
  way real NVML does — `nvmlEventData_t.gpuInstanceId`/`computeInstanceId`
  carry the `0xFFFFFFFF` "not a MIG instance" sentinel instead of `0`/`0`,
  which consumers (e.g. the DRA driver's health monitor) treat as MIG GI 0 /
  CI 0 and drop on a GPU without MIG enabled.
- mocknvml: device state (tripped failure injection, ECC counters, undelivered
  Xid events) now survives a full `nvmlShutdown()`/`nvmlInit()` cycle, as it
  does on real hardware. Previously the devices were recreated on re-init, so
  a failure tripped during one init cycle was silently forgotten before a
  client that inits NVML again (e.g. for an event-set wait loop) could observe
  it. This also means the `after_calls` counter and the seeded `probability`
  roll sequence continue across a re-init within one process rather than
  starting over. Handles issued before the shutdown remain invalid, and their
  addresses are never reused for new handles.
- node-agent: the rendered PCI sysfs tree now reaches Go consumers. Only the
  `libpcisysfs.so` `LD_PRELOAD` shim redirected the kernel paths to it, and Go
  bypasses the shim — `os.Open` issues `openat` directly — so GPU Feature
  Discovery read the node's real `/sys`, found none of the mock GPUs, and
  labelled the node `nvidia.com/gpu.mode=unknown`; the NVIDIA DRA driver omitted
  `dra.k8s.io/pcieRoot` for the same reason. The agent's `nvidia.com/gpu` CDI
  spec now bind-mounts `sys/devices` and `sys/bus/pci/devices` read-only over
  the kernel paths, as a pair, since the PCI entries are relative symlinks into
  `../../../devices/pciDDDD:BB`. Tearing the tree down empties those two
  directories in place rather than removing them, so a container already holding
  the mount is not left on a replaced inode reading an empty tree.
  `/sys/devices` is served whole, so a served
  container no longer sees the host's other device classes, CPU topology among
  them; #689 tracks narrowing it. The node's DMI attributes are reproduced
  inside the tree, without which kind's product-file bind-mounts lose their
  target and every served pod fails to start. (#673)
- node-agent: the rendered tree now follows the devices NVML reports rather than
  `pcie_topology` as the profile writes it. `gpu.count` caps the device list
  without touching the layout, so a capped node rendered PCI entries that read
  as GPUs — NVIDIA vendor ID, GPU device class — with no NVML device behind
  them. Declared BDFs no device claims are dropped along with any root left
  empty. A device no root claims is still rendered, since one missing from the
  tree is one no consumer can resolve, but under a root its own address implies
  and reporting `numa_node` `-1` — the kernel's own "no proximity information" —
  rather than borrowing the locality of a root the profile never put it in. A
  `bus_id` that is not an address in the kernel's `DDDD:BB:DD.F` form is dropped
  rather than placed: it named the default root, which every shipped profile
  declares, so the device inherited that root's NUMA node — and since a `bus_id`
  becomes a directory name, one carrying `/` or `..` rendered outside the tree.
  A profile declaring no `bus_id` now empties the tree instead of leaving the
  previous profile's GPUs served. (#673)
- node-agent: `nvidia.com/gpu.machine` no longer reads `unknown`. GFD's default
  source for it, `/sys/class/dmi/id/product_name`, is a path no mock can own
  under kind — the node image writes `kind` there and re-binds it into every
  container — and hosts without DMI have no such path at all. The agent now
  writes the machine type to `driver/config/machine-type`, and the NRI plugin
  points `GFD_MACHINE_TYPE_FILE` at it, so an install needs no GPU Operator
  override. Deployments using the CDI path still need one, because the toolkit
  resolving `nvidia.com/gpu` applies the spec's mounts and drops its env (#747).
  The value is the GPU product name for want of a platform name in the
  profiles, so the label reads
  `NVIDIA-GB300-NVL`, matching `gpu.product`, rather than the
  `NVIDIA-GB300-NVL72` a real compute tray reports. (#681)
- mocknvml: `nvmlPciInfo_t.busId` now reports the 8-digit PCI domain real NVML
  uses (`00000000:07:00.0`, `NVML_DEVICE_PCI_BUS_ID_FMT`) while `busIdLegacy`
  keeps the 4-digit one (`0000:07:00.0`). Both were filled with the profile's
  4-digit `bus_id` verbatim, and consumers recover a sysfs BDF by stripping a
  leading `0000` from `busId` — so go-nvlib derived the malformed `:07:00.0` and
  every `/sys/bus/pci` lookup built from it failed. GPU Operator's
  gpu-feature-discovery logged `unable to read PCI device vendor id for
  :07:00.0` and labelled `nvidia.com/gpu.mode=unknown`. NVLink remote PCI info
  follows the same split, `nvidia-smi` reports the address hardware shows, and
  bus-ID handle lookups now accept either domain width and either case, so a
  consumer that hands back the `busId` it just read (DCGM) still resolves the
  device. (#671)
- mocknvml: `nvidia-smi` no longer reports impossible per-GPU PCIe identity
  values. `Board ID` is derived from the device's PCI address the way NVML does
  — `(domain << 16) | (bus << 8) | (device << 3)`, so a GPU at `0000:07:00.0`
  reports `0x700` — instead of `0x0` for every GPU, which left an eight-GPU node
  indistinguishable by board ID. `nvmlDeviceGetGpuMaxPcieLinkGeneration` is now
  hand-written in the bridge, so the `Device Max` PCIe generation reads Gen3 on
  `t4` through Gen6 on Blackwell instead of `N/A`. `Host Max` now matches the
  device maximum instead of an impossible Gen0: no public NVML API exposes a
  host-side maximum, and nvidia-smi reads it through a slot of the internal
  export table whose catch-all stub wrote a zero count over the caller's
  reading — the same class of bug as the phantom processes above. All three
  maxima now agree in `nvidia-smi -q`, `-q -x` (`<max_host_link_gen>`) and
  `--query-gpu=pcie.link.gen.hostmax`. (#638)
- mocknvml: `nvidia-smi -q` reports `Virtualization Mode : None` instead of
  `N/A`. `nvmlDeviceGetVirtualizationMode` was a generated stub — the most
  frequently called one in a single `-q` run — so the mock claimed it could not
  tell whether it was virtualized, where bare-metal hardware always answers
  `None`. The export is now hand-written and resolves the `virtualization.mode`
  the profiles already carried (`none`, `passthrough`, `vgpu`; anything
  unrecognised reads as bare metal). vGPU stays out of scope: `Host VGPU Mode`
  and `vGPU Heterogeneous Mode` still read `N/A`, matching bare metal. An
  earlier attempt at this fix was reverted during PR #630 because it moved
  `nvidia-smi pmon` onto a different code path and segfaulted it, so an e2e spec
  now pins `pmon -c 1` to a graceful refusal or success and requires `topo -m`
  to succeed, guarding the neighbouring internal-export-table path. (#640)
- Wire eight NVML device exports that already had engine implementations but
  were still generated stubs (`GetEncoderStats`, `GetFBCStats`,
  `GetAccountingBufferSize`, `GetEncoderCapacity`, `GetEncoderSessions`,
  `GetFBCSessions`, `GetRetiredPages_v2`, `GetViolationStatus`). Profile
  `encoder_stats` / `fbc_stats` and the accounting buffer size now reach
  `nvidia-smi -q` instead of silently reporting `N/A`. A regression guard
  fails when an engine method is left behind a `stubReturn` export. (#636)
- mocknvml: the internal export-table shim no longer writes a process list into
  memory the caller never handed it. Every table slot pointed at one stub, so
  the process-list call was recognised from the shape of its arguments; slots
  that take fewer arguments left a stale register in the position the stub read
  as the array pointer, and any configured `processes:` entry was then written
  through it. On arm64 that faulted, so `nvidia-smi -q` (and `-q -x`) died with
  a SIGSEGV mid-output as soon as a process was configured; elsewhere it wrote
  into whatever the stale value addressed. Each slot now has its own trampoline
  and only the three slots that carry a process array are filled.
- mocknvml: `nvidia-smi -q -d UTILIZATION` reports the configured
  `utilization.jpeg` and `utilization.ofa` percentages instead of `N/A`. Both
  keys were parsed into the device config and then dropped: there was no engine
  getter for either, and `nvmlDeviceGetJpgUtilization` /
  `nvmlDeviceGetOfaUtilization` were generated stubs returning
  `NVML_ERROR_NOT_SUPPORTED`. Both are now hand-written in the bridge and read
  their config field, matching the existing encoder and decoder getters. The
  values are also settable at runtime with
  `nvml-mock-ctl set --gpu <idx> utilization.jpeg=35 utilization.ofa=12`. (#637)
- Report `GPU C2C Mode` in `nvidia-smi -q` from `nvlink.c2c_enabled`.
  `nvmlDeviceGetC2cModeInfoV` was a generated stub, so the Grace-Blackwell
  profiles (`gb200`, `gb300`) reported `N/A` for the NVLink-C2C link to the
  Grace CPU that defines them, silently dropping a configured value. Boards
  with no such link keep reporting `N/A`, which is correct for them: `a100`,
  `h100` and `b200` set `c2c_enabled: false`, `l40s` and `t4` omit the key, and
  both cases answer `NVML_ERROR_NOT_SUPPORTED`. (#639)

- Gate the T.Limit temperature surfaces on Ada and later: the field IDs
  193–196 (`NVML_FI_DEV_TEMPERATURE_*_TLIMIT`) and
  `nvmlDeviceGetMarginTemperature`. Pre-Ada profiles (`t4`, `a100`) report
  `NVML_ERROR_NOT_SUPPORTED` for both, so `nvidia-smi -q` renders the absolute
  `GPU Shutdown/Slowdown/Max Operating Temp` rows from
  `nvmlDeviceGetTemperatureThreshold` instead of signed T.Limit margins shown
  as impossible (negative / inverted) absolute temperatures. Ada and later,
  including the NVSentinel thermal-margin demo on `h100`, are unchanged. (#635)

- mocknvml: `nvidia-smi -q` and `nvidia-smi --query-compute-apps` no longer
  report hundreds of phantom processes (PID 0, empty name, 0 MiB) per GPU when
  no processes are configured. nvidia-smi enumerates processes through the
  internal export table, whose catch-all C stub returned `NVML_SUCCESS` without
  writing back the caller's count, so nvidia-smi rendered its uninitialized
  buffer. The stub now writes back a real count for the per-device process-list
  call. Unrecognized internal calls still return `NVML_SUCCESS`: every slot of
  the export table points at the same stub, and `nvidia-smi topo -m` aborts with
  "Failed to run topology matrix" on any error from it. nvidia-smi does not fall
  back to the public process APIs for these views. E2E `NvidiaSMI` gained a
  regression guard.

### Security

- Go pins bumped 1.26.5 -> 1.26.6 across the build (deployment and test
  Dockerfiles, `devel` image, mocknvml/mockcuda Makefiles, helper scripts).
  1.26.5 is affected by seven standard-library advisories that `govulncheck`
  reports as reachable from this code — GO-2026-6218 (`net/url`), GO-2026-6091
  (`html/template`), GO-2026-6090 (`crypto/tls`), GO-2026-6089 and GO-2026-5026
  (`net/http`), GO-2026-6088 (`encoding/xml`) and GO-2026-5972
  (`encoding/asn1`) — all fixed in 1.26.6. CI derives its toolchain from
  `deployments/devel/Dockerfile`, so the stale pin failed `make lint` on every
  branch once the advisories were published.

## [0.3.0] - 2026-08-01

### Added
- Allocation-aware GPU memory, opt-in via `allocationWatcher.enabled`. A sidecar
  in the nvml-mock DaemonSet polls the kubelet pod-resources API and mirrors each
  pod's `nvidia.com/gpu` claim into `memory.used_bytes` / `memory.free_bytes`, so
  scheduling a workload moves the number and deleting it returns the number.
  Reads per device — a claim on GPU 3 moves GPU 3 only — and time-sliced GPUs
  accumulate one claim per holding container, clamped at the aperture. The bytes
  are **synthetic**: the mock runs no kernel, so the value says a claim exists,
  not what a workload touched. Level-triggered, so a missed event self-heals on
  the next poll and a failed poll keeps the previous reading rather than
  reporting the node idle. While enabled the watcher owns those two fields and
  overwrites an `nvml-mock-ctl set` of them; every other overridden field is
  preserved, since both writers take the same lock. Off by default because it
  mounts the kubelet pod-resources socket (read-only, node-local, no RBAC).
  New subcommand: `nvml-mock-ctl watch-allocations`. (#506)

- Mock IMEX channel injection through the NRI plugin. A pod annotated
  `nvml-mock.nvidia.com/imex-channels: "true"` receives the mock
  `/dev/nvidia-caps-imex-channels/channelN` nodes, so a ComputeDomain-style
  workload can see an IMEX fabric surface on a node with no NVIDIA kernel
  module. The channels come from the existing `imex.mockChannels` surface —
  enable it too, or the annotation is a no-op that logs a warning and starts
  the pod anyway. Injection is independent of the MEP-0002 device-plugin
  suppression, because the device plugin never allocates an IMEX channel.
  Configured by `nri.imexChannelAnnotation`. (#437)

- DCGM / dcgm-exporter support for the mock GPU stack. `nvmlDeviceGetFieldValues`
  now backs the `DCGM_FI_DEV_*` field surface (ECC, remapped rows, memory
  temperature, and the NVLink field set), and a mock GPM implementation serves
  `DCGM_FI_PROF_*` profiling metrics on Hopper+ profiles — architecture-gated
  like real NVML, with `gpm.supported` / PCIe-rate config overrides; pre-Hopper
  reports GPM unsupported. E2E coverage runs real dcgm-exporter under the GPU
  Operator via the Go harness (`gpu-operator` scenario, `dcgm`/`xid` labels):
  it asserts DEV + PROF and time-varying telemetry, plus `DCGM_FI_DEV_XID_ERRORS`
  under failure injection. `spike-dcgm.sh` provides a container-level recipe. (#370)
- `docs/configuration.md` gains a **Metric Fidelity** section stating, per metric,
  which reported values are simulated (clock-driven via `dynamic_metrics`), which
  are static until the config changes, and which are fixed by design — including
  the exact fractions of `utilization.gpu` behind each `DCGM_FI_PROF_*` activity
  metric, and why tying them to real work is out of scope for a library that
  never runs a kernel. It also records that no reported value is workload-aware:
  a pod holding an `nvidia.com/gpu` claim does not move `memory.used_bytes`,
  `processes`, or `utilization.gpu`. (#506)
- NRI foundation for container-level device injection: a node-wide NRI plugin
  injects mock NVIDIA device nodes into annotated containers, shipped as an
  opt-in DaemonSet with its own labels and selector so the main nvml-mock
  DaemonSet cannot adopt its pods. (#433) The plugin now also renders the mock
  IMEX surface (`/dev/nvidia-caps-imex-channels`) that the DRA compute-domain
  plugin expects. (#541)
- `nvml-mock-ctl`, a runtime control plane for the mock: mutate device state in
  a live pod (memory, utilization, failure modes) through override entries with
  a TTL, without restarting the DaemonSet. (#476) Adds an `nvlink-error`
  subcommand that injects NVLink DL replay / recovery / CRC errors. (#494)
- NVSwitch topology and `nvidia-fabricmanager` simulation, so fabric-aware
  consumers see a coherent NVSwitch-attached node. (#387)
- mockib subnet manager: `sminfo` and `ibnetdiscover` resolve against the mock
  InfiniBand fabric. (#401)
- Per-process `nvmlDeviceGetProcessUtilization` with a per-device `processes`
  config override, including the two-call probe/fill contract real NVML uses.
  (#381)
- Local development standardised on Tilt: one `tilt up` creates the Kind
  cluster and deploys the chart with live reload. (#470)
- A dedicated Kind node image carrying `nvidia-container-toolkit` and CDI, so
  e2e legs exercise a realistic container-runtime path instead of patching the
  runtime at test time. (#464)
- The chart autodiscovers the GPU profiles bundled in the image instead of
  carrying a hand-maintained profile list. (#463)
- The e2e suite reports a Ginkgo skipped-spec summary, so silently skipped
  coverage is visible in CI output. (#469)
- A Mock Enhancement Proposal (MEP) process and template under
  `docs/enhancements/`. (#521)
- A documented NVSentinel demo that drives thermal-margin detect / remediate /
  recover against mock GPUs. (#493)

### Changed
- Every shipped GPU profile now reports a moving, non-zero `utilization.gpu`.
  Each profile carries its own live `device_defaults.dynamic_metrics.utilization`
  block (`pattern: steady`, GPU 10-45%, memory 5-25%), so a default install no
  longer reads a constant 0 through `DCGM_FI_DEV_GPU_UTIL` — nor through the
  `DCGM_FI_PROF_*` metrics, which the mock derives as fixed fractions of it.
  The floor sits above 0 deliberately, so "utilization is reported" is a
  deterministic assertion rather than a flaky one. The value still tracks
  **elapsed time, not workload**: it moves on a fully idle node. Temperature and
  power simulation stays opt-in behind `gpu.dynamicMetrics.enabled`; note that
  enabling that overlay replaces the profile block with the chart baseline,
  whose `burst` 0-100 band does dip to near 0. (#506)

- ComputeDomain simulation now runs the REAL `nvidia-imex` daemon in NO
  GPU mode (`--nogpu`) instead of the fake marker-file binaries: the new
  `imex-nogpu-shim` injects the flag around upstream's hard-coded argv,
  `Dockerfile.compute-domain-daemon` installs the 595-branch package
  from Ubuntu jammy multiverse at LOCAL build time (never published),
  and the compute-domain demo asserts real gRPC domain readiness over
  the pod network, including peer-death detection. (#304) The chart's
  ibping NetworkPolicy now also admits the IMEX peer and command ports
  between nvml-mock pods (kind's kindnetd enforces NetworkPolicy on current
  releases, so the allow-list is load-bearing on Kind).
- **Breaking (profile config):** NVLink bandwidth is expressed as a single
  `bandwidth_per_link_mbps` field. Profiles carrying the previous aggregate and
  per-link pair must be updated. (#405)
- The nvml-mock E2E suite is a Go/Ginkgo harness under `tests/e2e` instead of
  the previous shell scripts. The harness owns the whole lifecycle (Kind
  create/teardown, image build/load, Helm install, validation, diagnostics)
  behind one `make e2e` entrypoint that runs identically locally and in CI.
  (#442) Cluster setup inside the harness now goes through Tilt, and the mock
  deploys into the `mokka` namespace. (#492)
- CI builds the nvml-mock image once and shares it with every e2e leg through
  the ephemeral ttl.sh registry, pulled by digest. This removes a per-leg
  rebuild and works on fork PRs, which have no registry credentials. (#465)
- `golangci-lint` now covers `e2e`- and `integration`-tagged sources, which
  were previously invisible to lint. (#516)
- CI closes the tier-1 gaps found by the AICR pre-silicon preflight review.
  (#512)

### Deprecated
- The fake `nvidia-imex` / `nvidia-imex-ctl` binaries, `pkg/imexcoord`,
  and the chart's `imex.enabled` hostPath coordination — superseded by
  the real daemon's NO GPU mode; removal in a follow-up release. Both
  fakes print a deprecation notice (the ctl only on non-READY paths, to
  preserve the upstream `CombinedOutput == "READY\n"` probe contract). (#304)

### Fixed
- `nvmlEventSetWait_v1`/`_v2` now block for the caller's timeout (re-checking
  every 100 ms) instead of returning `NVML_ERROR_TIMEOUT` immediately. Clients
  loop on the wait with no sleep of their own, so the immediate return turned
  `nvidia-device-plugin`'s health monitor into a busy spin that burned a full
  CPU core per pod. A pending Xid is still delivered on the first poll;
  `timeoutms=0` remains a non-blocking poll.
- `pkg/gpu/mocknvml` no longer drops `BUILD_TAGS` in the default (two-pass,
  padded) build path — `make BUILD_TAGS=foo` compiled without `foo` unless the
  tag set also disabled padding.
- `cleanup.sh` now removes `nvml-mock-nri.yaml`, the NRI CDI spec `setup.sh`
  stages, alongside the `nvidia.yaml` it already removed. It had been left
  behind while the same hook deleted the device nodes the spec names, so the
  runtime kept resolving a CDI reference to hostPaths that no longer existed:
  every annotated pod on the node landed in `CreateContainerError` ("failed to
  stat CDI host device"), retried by the kubelet indefinitely, while the NRI
  DaemonSet stayed Ready because `/readyz` reports registration. Nothing
  surfaced it. Introduced in this release by (#550).
- The NRI plugin now logs when device injection is requested and the device
  tree is present but holds no device nodes. A missing tree already warned; an
  empty one returned success with an empty set, so the container started with
  the overlay, no `/dev/nvidia*`, and no diagnostic — and the engine then
  derived a zero-GPU visible set as though that were configured.
- Documentation corrected against measured behaviour: the quick start's
  `kind load docker-image` step (which cannot load the multi-arch published
  image from Docker Desktop's containerd store), the seven profile files
  claiming the NVIDIA DRA driver resolves `dra.k8s.io/pcieRoot` (it does not —
  it is a Go binary and cannot see the `LD_PRELOAD`-shimmed sysfs tree, #265),
  the fake-gpu-operator guide's `gb200` product label and its
  library-path troubleshooting command, `docs/cuda-mock.md`'s claim that the
  mock is sufficient for `cuda-sample:vectoradd`, and `VERSION-MATRIX.md`,
  which listed floating chart versions as pinned and three never-run scenarios
  as tested in CI.
- The NRI device opt-in no longer offers the `nvidia-caps-imex-channels`
  DIRECTORY to the runtime as a device node. It sits inside the device root the
  plugin scans and matched the `nvidia` prefix filter, so any annotated pod on a
  node with `imex.mockChannels` enabled was affected. (#437)
- `make e2e-nfd` pins `E2E_PROFILES=a100` to match the profile the scenario
  actually instantiates. It had inherited `gb200` from the default set, so the
  run announced a profile it never exercised — indistinguishable in a log from
  one that did.
- `nvml-mock-ctl set --gpu <n> memory.total_bytes|free_bytes|used_bytes=...` now
  takes effect within one override TTL instead of silently doing nothing until
  the pod restarts. `nvmlDeviceGetMemoryInfo` and `nvmlDeviceGetMemoryInfo_v2`
  read device memory from the effective (override-merged) config rather than a
  struct baked at device construction. Values are reported verbatim: overriding
  `used_bytes` alone does not recompute `free_bytes`. The BAR1 aperture
  (`bar1_memory`) is still baked at construction. (#506)
- The NRI plugin no longer wedges silently. It detects a stalled or
  unregistered plugin and recovers, and the failure modes are covered by
  dedicated probes rather than inferred from a healthy-path test. (#434, #540)
- The NRI device helper decodes the full Linux `dev_t` (32-bit major, 32-bit
  minor across the split encoding) instead of truncating it, so injected
  device nodes carry the right major/minor. The helper set gained unit
  coverage. (#439, #539)
- `lspci` enumerates the mock GPUs: `mockpcisysfs` renders the sysfs
  attributes the tool reads, not only the ones NVML needs. (#477)
- The `pci-10de` node label is derived by NFD from the rendered PCI sysfs tree
  instead of being hand-written by the mock, which was masking whether the
  sysfs rendering was correct. (#534)
- The GFD e2e scenario asserts the expected `nvidia.com/gpu.*` labels instead
  of logging a warning when they are absent, so a regression fails the leg.
  (#542)
- The CGo bridge stubs are regenerated for `go-nvml` 0.13.2 and the e2e device
  plugin is scoped correctly. (#413)
- IB validation scripts no longer report a false negative from `SIGPIPE` when
  a downstream reader closes early. (#409)

### Security
- Go pins bumped 1.26.4 -> 1.26.5 across the build (deployment and test
  Dockerfiles, mocknvml/mockcuda Makefiles, e2e dispatch default, helper
  scripts) to resolve `GO-2026-5856` (Encrypted Client Hello privacy leak
  in `crypto/tls`), which was failing the `govulncheck` CI check.
- Dependency refreshes across the release, most consequentially `go-nvml`
  0.13.0-1 -> 0.13.3-1 and NFD 0.19.0. The `go-nvml` bump added three NVML
  entry points, so the CGo bridge stubs were regenerated; without that the
  built `libnvidia-ml.so` fails an `RTLD_NOW` `dlopen` on the first
  unresolved symbol. (#455, #520, #444, #410, #481)

## [0.2.1] - 2026-06-12

### Fixed
- Release machinery: chart pushes to ghcr retry through the registry's tag
  read-after-write lag (#390); image publishing now triggers on `v*` tag
  pushes (a `paths:` filter silently suppressed every tag-triggered run)
  and supports `workflow_dispatch` (#391).
- Stale Go pins bumped to 1.26.4 across the build (deployment and test
  Dockerfiles, mocknvml/mockcuda Makefiles, e2e dispatch default, helper
  scripts), unbreaking the documented `make docker-build`; bundled
  `kubectl` bumped v1.32.0 -> v1.36.1, cutting the image's CRITICAL/HIGH
  CVE findings from that binary from 17 to 8. (#394)
- mocknvml: `nvmlDeviceGetHandleByUUID` returns `NOT_FOUND` for unknown
  UUIDs; the legacy default UUID scheme no longer assigns device 0 the
  canonical nil UUID; the `tests/mocknvml` harness builds again (broken
  since #269). (#395)
- mockib hardening from review: peer-registration I/O carries deadlines
  (one wedged peer no longer halts re-registration), `recv` waits are
  bounded and honor daemon shutdown, peer discovery and registration
  sweeps respect context cancellation, missing sysfs `node_guid` no
  longer renders an all-zero NodeGUID, and steady-state re-register
  logging only fires on change. (#396)

## [0.2.0] - 2026-06-12

### Added
- New GPU profile `gb300` modeling the NVIDIA GB300 NVL (Grace-Blackwell
  Ultra Superchip): 8 GPUs/node arranged as 4 Grace+2×B300 trays, 288 GiB
  HBM3e per GPU, 1.4 kW default TDP / 1.6 kW boost, PCIe Gen6, NVLink v5
  with NVLink-C2C to Grace, FP4/FP6/FP8 + Transformer Engine, MIG-capable,
  and the Blackwell Ultra driver line (`570.124.06`). Ships with a
  canonical 4-digit-BDF layout and a `pcie_topology:` block describing
  4 PCI root complexes (one per Grace pair, 2 B300 GPUs each), so the
  `render-pci-sysfs` step lights up an NVL72-shaped `/sys/bus/pci/devices`
  tree out of the box. Driver-version derivation, NOTES.txt profile list,
  fake-gpu-operator ConfigMap fanout, the e2e workflow profile matrix,
  and Helm unittests / Go profile-consistency tests were all extended to
  cover `gb300` in lockstep with the existing profiles.
- nvml-mock library-size padding: the built `libnvidia-ml.so` is now padded
  in a dedicated `.data.nvml_mock_padding` section to land within ~10% of
  the real driver-shipped library (≈14 MiB for driver 550.x), so detection
  / security tools that sanity-check the NVML file size accept the mock.
  Configurable via `TARGET_LIB_SIZE` (auto two-pass build, default), an
  explicit `PADDING_BYTES`, or fully disabled with `NO_PADDING=1` /
  `BUILD_TAGS=nopadding` for minimal images. No functional impact on the
  NVML API surface. (#247)
- nvml-mock PCIe topology: profiles now carry a `pcie_topology:` block
  describing PCI root complexes, NUMA nodes, and device-to-root mapping.
  A new `render-pci-sysfs` binary (built from `cmd/render-pci-sysfs/`,
  schema and renderer in `pkg/system/mockpcisysfs/`) materializes a fake
  `/sys/bus/pci/devices` + `/sys/devices/pciDDDD:BB` tree under
  `/var/lib/nvml-mock/sys/` from the init container, so topology-aware
  consumers (NVIDIA DRA driver's `dra.k8s.io/pcieRoot`, device-plugin
  NUMA hints) can resolve PCIe root complex via `readlink()` + path
  parse. Defaults populated for every profile: `a100`/`b200`/`h100`/`l40s`
  -> 2 root complexes (dual-socket), `gb200` -> 4 root complexes (one per
  Grace pair), `t4` -> 1 root complex. (#263)
- Dynamic per-query metric sampling: utilization, temperature, power, and
  clocks vary plausibly across calls instead of returning static values.
  (#323)
- GPU failure injection: profiles can trip `ecc_uncorrectable`, `lost`,
  and `fallen_off_bus` modes at runtime, including Xid 79 propagation.
  (#328)
- ComputeDomain / NVLink fabric simulation: `nvmlDeviceGetGpuFabricInfo`
  (+`InfoV`) driven by a cluster-level topology ConfigMap, plus fake
  `nvidia-imex` / `nvidia-imex-ctl` binaries coordinating peer readiness
  through marker files on a shared volume. (#337, #342)
- Toolkit-ready marker file for GPU Operator validator compatibility.
  (#346)

### Changed
- nvml-mock profile `bus_id` fields now use the canonical Linux sysfs
  4-digit-domain form (`0000:07:00.0`) instead of the NVML 8-digit
  `busIdLegacy` form (`00000000:07:00.0`). The bridge already returned
  the same string verbatim in `nvmlPciInfo.busId`; the new format aligns
  the mock with what real Linux PCI sysfs exposes and is a hard
  prerequisite for the PCIe sysfs renderer above. (#263)
- InfiniBand mock: real `ibstat`, `ibstatus`, `iblinkinfo`, and other
  `infiniband-diags` / `rdma-core` tools now work inside the nvml-mock
  DaemonSet without IB hardware. Implementation: `LD_PRELOAD` shim
  (`libibmocksys.so`) redirects libc filesystem accesses against
  `/sys/class/infiniband*` and `/dev/infiniband` to a fake tree rendered
  at startup by `mock-ib` from each profile's new `infiniband:`
  block. Defaults: `a100` -> ConnectX-6 HDR; `h100` / `b200` / `gb200`
  -> ConnectX-7 NDR; `l40s` / `t4` -> disabled.
- Cross-node `ibping`, `iblinkinfo`, and `ibv_devinfo` via `mock-ib`,
  `libibmockumad.so`, and `libibmockverbs.so`. The chart preloads the shims,
  starts the in-pod daemon, and relays MAD traffic between nvml-mock pods
  over the Kubernetes pod network; the daemon and its Service are only
  created for profiles whose `infiniband:` block is enabled. E2E:
  `tests/e2e/validate-ibping.sh` plus a multi-node ibping CI job. (#367)
- Test suite standardized on `testify/require` across all packages; soft
  `t.Errorf` checks upgraded to hard failures, expect-error assertions made
  explicit with `require.Error`. No test functions were added or removed.
  (#386)

### Fixed
- `docs/guides/standalone/demo.sh` no longer uses the bash 4 `mapfile`
  builtin and runs on macOS's stock bash 3.2. (#385)
- Helm chart OCI publishing: the cosign signing step now authenticates to
  GHCR via the Docker config and signs the chart by digest; chart signing
  had failed with UNAUTHORIZED on every publish since 2026-05-25. (#388)

## [0.1.0] - 2026-04-07

### Added
- Mock NVML library (`libnvidia-ml.so`) with 400 C API exports (111 hand-written,
  289 auto-generated stubs)
- Mock CUDA library (`libcuda.so.1`) with 15 functions
- Real `nvidia-smi` binary with RPATH patch backed by mock NVML
- YAML-configurable GPU profiles: A100, H100, B200, GB200, L40S, T4
- Helm chart for DaemonSet deployment on Kubernetes
- CDI (Container Device Interface) spec generation for GPU Operator
- E2E test suites: Device Plugin, DRA Driver, GPU Operator, Multi-Node Fleet
- fake-gpu-operator integration (FGO-style labels and ConfigMaps)
- Standalone and with-fgo demo scripts
- Comprehensive documentation: quickstart, architecture, configuration,
  development guide, troubleshooting

### Changed
- Rebranded from gpu-mock to nvml-mock (PRs #273, #274, #275, #281, #282)

[0.10.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/NVIDIA/k8s-test-infra/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/NVIDIA/k8s-test-infra/releases/tag/v0.1.0
