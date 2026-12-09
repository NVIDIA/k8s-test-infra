# vr-nvl72

One compute tray of a rack-scale NVLink system, captured on 4 November 2026.

| | |
| --- | --- |
| Platform | DMI product `VR NVL72`; each tray has 4 GPUs and 352 logical CPUs in 2 NUMA nodes (GPUs 0-1 on node 0, GPUs 2-3 on node 1) |
| GPUs | 4 per tray, `NVIDIA Graphics Device`, architecture `Rubin`, PCI `10de:3041`, compute capability 10.7, 286,524 MiB of memory each |
| NICs | 12 RDMA devices per tray: 8 ConnectX-9 and 4 BlueField-4 ports, all Ethernet (RoCE) |
| Host | Ubuntu 26.04.1, kernel `7.0.0-2022-nvidia-bos-64k`, aarch64, 64 KiB pages |
| Driver | 615.71.09 (open kernel module), CUDA 13.4, installed by the GPU Operator in a driver container |
| Kubernetes | v1.36.3, GPU Operator, device plugin, GPU Feature Discovery, DCGM, MIG manager, DRA driver (compute domains only) |

`node-a` is that tray. A second tray of the same kind was captured and is not
committed, because it adds almost nothing: 6,192 of its 6,196 NVML calls returned
the same code as `node-a`'s, and what differed is per unit (tray index, slot
number, device minors, and the identifiers, which are placeholders here). Treat
those as per-node fields in a profile. The node was idle when captured.

`node-b` is another tray of the same platform, read on 7 December 2026 with
read-only commands (kernel `7.0.0-2024-nvidia-bos-64k`, the same driver). It
holds only what `node-a` lacks: the PCI tree as `rdma_topo` reads it, every
VPD keyword, and the host's versions.

## Layout

- `node-a/`: the tray. File names say what they hold: `smi-*` is `nvidia-smi`,
  `nvml-dump.json.gz` is the NVML recording (gzipped JSON, one entry per getter and
  device; `nvml-dump diff` reads it as it is; identifiers in it are redacted by
  field name), `proc-*` is `/proc/driver/nvidia`, `host-*` and `pci-*` are host
  topology and devices, `rdma-*` and `net-*` are NICs, `cdi-*` are CDI specs.
- `node-a/nic-surfaces.tsv`: the tray's NIC surfaces as `mokka-capture
  nic-surfaces` lists them, converted from the files above by the NIC
  conformance tests (`tests/nic-conformance`), so `mokka-capture diff nic` can
  compare them.
  `TestConvertedCapturesAreCurrent` keeps it in step. It lacks what the older
  files don't record, such as PCI link speeds, modalias, P_Keys, counters and
  which uverbs file serves which device, and its first line names the capture
  files it has no counterpart of.
- `node-b/`: the second tray's NIC topology.
  `rdma-topo-v66.txt` is `rdma_topo` from rdma-core v66: `topology`,
  `topology -j` and `check`, each followed by its exit status; each board's
  serial number is replaced by `BOARD-SN-<n>`. `pci-vpd-keywords.txt` lists each PCI function
  with VPD, its device ID, its product name and every keyword, the values that
  name the unit (`SN`, `V3`, `VA`, `V0`, `VU`, and the NVMe drives' vendor
  fields) reduced to their length in bytes, such as `<13B>`. `host-versions.txt`
  holds the kernel, DMI product and BIOS, each RDMA device's firmware and
  board ID, the loaded NIC and GPU modules, and the host's verbs packages.
- `cluster/`: the Kubernetes view of the whole cluster on 4 November, so it
  still covers both nodes of that capture (labels, capacity, a second DCGM exporter for GPUs 4-7, the compute domain); only
  the node-level files in `node-a/` are limited to one tray. `nodes-labels-capacity.yaml` holds each node's
  labels, capacity and `nodeInfo` only; the full node objects, operator pod and
  ConfigMap listings and validator logs are left out.

## What is not in this capture

- **Bulk the committed files already summarise.** The captures were taken with
  `lspci -vv` listings for the GPUs and NICs, the `nvidia-smi nvlink -e` error
  counters and the `-q -d SUPPORTED_CLOCKS` table (about 0.7 MB). They are
  left out: `smi-q.xml` holds the supported clocks and the PCI summary files hold the
  topology. Take them with `hack/capture-node.sh` if a profile needs them.

- **Fabric topology.** Which NIC sits on which rail or leaf, and the number of
  planes, are switch-side facts a node cannot report.
- **A DRA GPU driver and a network DRA driver.** Neither was installed, so the
  attributes they publish are missing; the only ResourceSlices are for compute
  domains.
- **The Network Operator** and SR-IOV operator objects, for the same reason.
- **A healthy ComputeDomain.** The one in the capture is `NotReady`, and no IMEX
  channel devices existed.
- **MIG enabled.** MIG was capable but disabled, so the profile tables are
  present and instance listings are empty.
- **Load.** Readings are idle values.
- **One driver branch.** Only 615.71.09 was captured; return codes and field IDs differ
  between branches. `node-a/kernel-log-nic-gpu.txt` shows an earlier load of 615.78.08
  before the captured driver was installed, and the build host in its NVRM lines is
  replaced with `build-host`.
- **`nvidia-smi -gBwMode`**, which this driver does not recognise; the NVML
  bandwidth-mode getters are in `nvml-dump.json.gz`.
- **`nvidia-ctk cdi generate`**, which is not in the driver container; the CDI
  specs are read from the host.
- **The driver's `libnvidia-ml.so`**, which is NVIDIA's; `node-a/nvml-symbols.txt`
  lists its exported symbols.

## Notable facts

These are the observations that shape a profile for this platform. They come from
the files above, not from documentation.

- NVLink: 36 links per GPU, `NV36` between every pair of GPUs in the tray, fabric
  state Completed and healthy.
- Power: a 2300 W limit, minimum 200 W.
- The NVML field-ID layout differs from the existing profiles' (135 of 400 probed
  IDs answer, 82 in common with the `gb300` profile).
- NVML NVLink error and utilisation counters answer `NOT_SUPPORTED`; telemetry has
  moved to field values.
- The NICs are RoCE, not InfiniBand: no `smi*` devices, no Data Direct functions,
  no `umad` or `issm` device nodes, and `/sys/module/mlx5_core/version` does not
  exist because the driver is in-kernel.
- GPU Feature Discovery labels the family `blackwell` while NVML reports `Rubin`.
- `rdma_topo` (`node-b`) finds one NIC complex per NUMA node: two GPUs and two
  dual ConnectX-9 boards, each board two NIC functions under different parents.
  `check` fails only on the ACS settings of the CPU's root ports, and the
  NICs have no ATS.
- ConnectX-9 VPD (`node-b`) carries `PN`, `EC`, `V2`, `SN`, `V3`, `VA`, `V0`
  and `VU`; `V2` repeats the part number. No `mlx5_dd` module is loaded.
- The host has `ibverbs-providers` and `libibverbs1` but no `rdma-core`
  package, `mstflint` or MFT.
