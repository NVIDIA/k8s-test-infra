# vGPU

Everything the `virtualization.vgpu` block of a profile means: how a GPU
becomes a vGPU host or a vGPU guest, the fields each side takes, what NVML and
`nvidia-smi` report for them, and what is refused at load.

This is a reference. For installing a host or a guest node and reading it back
with `nvidia-smi`, see the [vGPU host and guest guide](guides/vgpu/README.md);
for the rest of a profile, [Configuration](configuration.md).

## What it simulates

NVIDIA vGPU splits a physical GPU into virtual GPUs that a hypervisor hands to
virtual machines (VMs). Two drivers are involved, and each sees something
different. The **host** is the hypervisor's physical GPU, running the vGPU
manager and the vGPU instances carved from it. The **guest** is the vGPU as
the VM sees it: a GPU that knows it is virtual, which host driver it runs on,
and whether it holds a vGPU software license. Mokka simulates either view at
the driver level, so `nvidia-smi` and go-nvml consumers read it as they would
on a real hypervisor or VM. No hypervisor or VM is involved.

## Choosing a side

`device_defaults.virtualization.mode` selects what NVML reports:

| `mode` | `nvmlDeviceGetVirtualizationMode` | What else changes |
|---|---|---|
| `none` | `NVML_GPU_VIRTUALIZATION_MODE_NONE` | Nothing: bare metal. Every shipped profile declares it |
| `passthrough` | `NVML_GPU_VIRTUALIZATION_MODE_PASSTHROUGH` | Nothing else |
| `vgpu` | `NVML_GPU_VIRTUALIZATION_MODE_VGPU` | With a [`guest` block](#guest): licensing, and the PCI capability GFD reads |
| `host_vgpu` | `NVML_GPU_VIRTUALIZATION_MODE_HOST_VGPU` | The [host](#host) types and running instances |

`nvidia-smi -q` prints the two vGPU modes as `VGPU` and `Host VGPU`. An
unrecognised mode reports `NONE` and ignores the `vgpu` block.

vGPU is configured in `device_defaults` only: a
[per-device override](configuration.md#per-device-overrides) does not merge
`virtualization`, so every GPU on the node starts on the same side. Only a
[runtime override](#runtime-overrides) can move one GPU to another.

### Under the chart

The chart sets the block from `gpu.vgpu`, so an install names neither the
NVML mode nor the profile key:

| `gpu.vgpu` | Default | Meaning |
|---|---|---|
| `mode` | `""` | `host` renders `mode: host_vgpu`, `guest` renders `mode: vgpu`, `""` leaves the profile's block untouched |
| `hostVgpuMode` | `sriov` | Host only. Becomes `host_vgpu_mode` |
| `types` | `[]` | Host only. The [types](#types), in the profile's snake_case form |
| `instances` | `[]` | Host only. The [running instances](#instances) |
| `scheduler` | `{}` | Host only. The [scheduler](#scheduler), in the profile's snake_case form |
| `guest` | `{}` | Guest only. The [guest block](#guest), in the profile's snake_case form |

`mode: host` passes only `hostVgpuMode`, `types`, `instances` and `scheduler`; `mode: guest`
passes only `guest`. The chart ignores the other mode's fields rather than
refusing them. `mode: guest` with an empty `guest` renders `mode: vgpu` and no
`vgpu` block, which is the [mode-only guest](#a-guest-with-no-block). The chart
refuses to render `mode: host` with no `types` or with `gpu.mig.enabled`; every
other rule is the node agent's, which [validates](#validation) the rendered
block.

### Runtime overrides

[`nvml-mock-ctl set`](nvml-mock-ctl.md#set--set-arbitrary-fields) can change
`virtualization` on a running node, for one GPU or for all of them. An override
is not validated like the profile: only its field names and value types are
checked, not the [validation rules](#validation). A GPU set to `host_vgpu` with
no `vgpu` block, for example, reports `Host VGPU` as its mode and answers
`NVML_ERROR_NOT_SUPPORTED` to every vGPU call. The guest's PCI capability is
written by the node agent from the profile, so an override does not change it.

Toggling a guest's license works:

```bash
nvml-mock-ctl set --gpu 0 virtualization.vgpu.guest.license.state=unlicensed
```

The next `nvidia-smi -q` reports GPU 0 unlicensed.

## Host

```yaml
device_defaults:
  virtualization:
    mode: "host_vgpu"
    host_vgpu_mode: "sriov"           # sriov, non_sriov
    vgpu:
      types:
        - id: 474
          name: "NVIDIA A100-4C"
          framebuffer_mib: 4096
          max_instances: 10
          license: "NVIDIA-Virtual-Compute-Server,9.0"
      instances:
        - type: "NVIDIA A100-4C"
          count: 2
```

No profile ships a type list. Which types a board offers depends on the vGPU
software release, not on the silicon, so an install declares its own, taking
the IDs, names and sizes from that release's documentation.

`host_vgpu_mode` is required: `sriov` or `non_sriov`. `nvidia-smi -q` prints it
as `Host VGPU Mode`.

### Types

| Field | Default | Meaning |
|---|---|---|
| `id` | required | The vGPU type ID NVML hands out. Non-zero, unique within the list. A type ID names the same type on every GPU |
| `name` | required | What `nvidia-smi vgpu` prints, e.g. `NVIDIA A100-4C`. Unique within the list; `instances` refer to it |
| `framebuffer_mib` | required | Framebuffer per instance, non-zero |
| `max_instances` | required | How many instances of this type one GPU holds, `1`–`999` |
| `class` | `Compute` | The type's class string |
| `max_instances_per_vm` | `1` | Instances one VM may hold |
| `license` | `""` | The license string the type requires |
| `num_display_heads` | `1` | Display heads |
| `resolution` | `{width: 4096, height: 2160}` | Maximum resolution, reported for every display head |
| `frame_rate_limit` | `0` | Frame-rate limit |
| `gpu_instance_profile_id` | not MIG-backed (`0xFFFFFFFF`) | The MIG GPU instance profile behind the type |
| `device_id` | the board's `pci.device_id` | The PCI device and vendor ID the type presents to its guest, encoded as in the profile's `pci` block |
| `subsystem_id` | the board's `pci.subsystem_id` | The PCI subsystem and subsystem vendor ID the type presents to its guest |
| `placement_size` | none | How many of the GPU's placement slots one instance occupies. Required with `placements` |
| `placements` | none | The slots an instance of the type may start at, in ascending order. See [Placements](#placements-and-heterogeneous-mode) |
| `homogeneous_placements` | the densest packing of `placements` | The slots instances start at on a GPU running only this type, in ascending order and at least `placement_size` apart. See [Placements](#placements-and-heterogeneous-mode) |
| `bar1_mib` | `256` | The BAR1 aperture the type gives its guest, in MiB |
| `fb_reservation_bytes` | `0` | Framebuffer the host reserves per instance, in bytes |
| `gsp_heap_bytes` | `0` | GPU System Processor (GSP) heap per instance, in bytes |
| `capabilities` | see below | What `nvmlVgpuTypeGetCapabilities` reports |

The two PCI IDs are what `nvmlVgpuTypeGetDeviceID` reports. NVML reports them
per type rather than per board, so each can be set per type; one left unset
takes the board's.

`capabilities` takes five booleans, one per `nvmlVgpuCapability_t`; an omitted
one keeps its default:

| Field | Default | Capability |
|---|---|---|
| `nvlink_p2p` | `false` | `NVML_VGPU_CAP_NVLINK_P2P` |
| `gpudirect` | `false` | `NVML_VGPU_CAP_GPUDIRECT` |
| `multi_vgpu_exclusive` | `false` | `NVML_VGPU_CAP_MULTI_VGPU_EXCLUSIVE` |
| `exclusive_type` | `true`; `false` in [heterogeneous mode](#placements-and-heterogeneous-mode) with `heterogeneous_timeslice_profiles` on | `NVML_VGPU_CAP_EXCLUSIVE_TYPE`: a GPU runs one type at a time |
| `exclusive_size` | `true`; `false` in heterogeneous mode with `heterogeneous_timeslice_sizes` on | `NVML_VGPU_CAP_EXCLUSIVE_SIZE`: a GPU runs one framebuffer size at a time |

### Instances

Each entry asks for `count` running instances of the named type. An omitted
count means one. Instances run from the moment the library loads; no NVML call
creates or destroys them, and only a [runtime override](#runtime-overrides) of
`instances` changes the set.

Without [heterogeneous mode](#placements-and-heterogeneous-mode) a GPU runs one
vGPU type at a time, so every entry names the same type, and their counts
together are bounded by that type's `max_instances`. When the profile sets
`memory.total_bytes`, every type's `max_instances` instances must fit it, so
the instances of one type always do.

| Field | Default | Meaning |
|---|---|---|
| `type` | required | The `name` of a declared type |
| `count` | `1` | How many instances of it run |
| `placements` | none | Heterogeneous mode only. The placements the entry's instances take, in order; an instance without one takes the first placement of its type still free |
| `utilization` | idle: all `0` | What each of the entry's instances reports as busy: `sm`, `memory`, `encoder` and `decoder`, each a percentage from `0` to `100` |
| `accounting_mode` | `disabled` | `enabled` or `disabled`: the instance's per-process accounting mode |

Two more fields sit beside `types` and `instances` and apply to the whole host:

| Field | Default | Meaning |
|---|---|---|
| `hypervisor` | `kvm` | `kvm`, `vmware`, `citrix` or `hyperv`. Only KVM has mediated devices, so any other hypervisor answers `NVML_ERROR_NOT_SUPPORTED` for an instance's mdev UUID |
| `encoder_capacity` | `100` for every instance | Encoder capacity in percent, keyed by instance ID as a string, e.g. `{"1001": 40}` |

`nvmlVgpuInstanceSetEncoderCapacity` writes `encoder_capacity` to the
[runtime override](#runtime-overrides), so the new capacity holds for every
process on the node, not only the caller.

The chart passes `types` and `instances` through and sets neither of these
two; a profile, or `nvml-mock-ctl set`, does.

### Host identities

An instance's ID is `(GPU index + 1) × 1000 + slot + 1`, where the slot counts
the GPU's instances from zero in declaration order: GPU 0's first instance is
`1001`, GPU 1's second is `2002`. The GPU index is the GPU's physical index on
the node, not the enumeration index a container sees: in a container given only
GPU 3, that GPU's first instance is still `4001`. The ID encodes its GPU, so it
is the same in every process.

Each instance's vGPU UUID, VM UUID and, under KVM, mdev UUID are derived from
its GPU's UUID and slot.
They are stable across restarts when the profile declares `devices[].uuid`,
which every shipped profile does.

Every instance runs in a VM of its own. The VM name is blank. The guest driver
version is `Not Available`, which is what NVML reports until a driver loads in
the VM, and no simulated VM loads one; `nvidia-smi` prints it as `N/A`. ECC
mode follows the board's
`ecc.mode_current`, and the GPU
instance ID is not MIG-backed, which `nvidia-smi` prints as `N/A`. With no
guest driver, the guest PCI bus ID is NVML's `00000000:00:00.0`.

### Host behaviour

**Supported and creatable types.** `nvidia-smi vgpu -s` lists every declared
type. `nvidia-smi vgpu -c` lists what could still be created: every declared
type while no instance runs, then only the running type until the GPU holds
`max_instances` of it, then nothing.

**Idle instances.** No process runs in a simulated guest, so every instance
reports no framebuffer used, no encoder or frame buffer capture (FBC) sessions
and no guest processes. Each reports itself licensed, with a permanent license,
in both `nvmlVgpuInstanceGetLicenseInfo` and `nvmlVgpuInstanceGetLicenseStatus`.

**Utilization.** `nvmlDeviceGetVgpuUtilization` and
`nvmlDeviceGetVgpuInstancesUtilizationInfo` return one sample per running
instance, as unsigned ints, carrying the entry's `utilization` or zero. A
`lastSeenTimeStamp` at or after the newest sample returns
`NVML_ERROR_NOT_FOUND`, as `nvmlDeviceGetSamples` does; a host running no
instance returns `NVML_SUCCESS` with no samples. The two
process utilization calls return an empty list.

**Accounting.** With `accounting_mode` disabled, the instance's accounting
PIDs, stats and clear calls return `NVML_ERROR_NOT_SUPPORTED`. Enabled, the PID
list is empty, stats for any PID return `NVML_ERROR_NOT_FOUND`, and clearing
succeeds.

**Not implemented, `N/A`.** These calls return `NVML_ERROR_NOT_SUPPORTED`, which
`nvidia-smi` prints as `N/A`: a type's placements on a GPU instance and
maximum instances per GPU instance, and the device's vGPU driver capabilities.

**Errors.** A host-side vGPU call on a GPU that is not in `host_vgpu` mode
returns `NVML_ERROR_NOT_SUPPORTED`, as a bare-metal driver does, and
`nvidia-smi vgpu` prints `No supported devices in vGPU mode`. An unknown type
ID returns `NVML_ERROR_INVALID_ARGUMENT`. For an instance ID, NVML reserves
`NVML_ERROR_INVALID_ARGUMENT` for `0`; any other ID that matches no running
instance, including one on a GPU the caller cannot see, returns
`NVML_ERROR_NOT_FOUND`. The vGPU calls answer
from configuration and do not advance
[failure injection](helm-chart.md#failure-injection)'s call counter. A call that
takes a device handle or an instance ID reports the loss once failure injection
has made that GPU lost; a call that takes only a type ID answers from any other
GPU that declares the type.

**`nvidia-smi pmon` declines a host GPU**, printing `The feature is not
supported in this configuration` for each one, as it does on a hypervisor.

### Scheduler

The time-sliced vGPUs on a host GPU share it under one scheduling policy:
`best_effort`, or one of the two round-robin policies, `equal_share` and
`fixed_share`. The round-robin policies run adaptive round robin (ARR), tuned by
a scheduling frequency and an averaging factor. The mock reports this state and
lets a caller change it; it does not enforce it, because no simulated work is
ever scheduled.

Every host GPU has a scheduler, so the block is optional:

```yaml
    vgpu:
      scheduler:
        policy: "equal_share"         # best_effort, equal_share, fixed_share
        avg_factor: 33
        frequency_hz: 480
        capabilities:
          policies: ["best_effort", "equal_share", "fixed_share"]
          timeslice_ns: {min: 1000000, max: 30000000}
          frequency_hz: {min: 63, max: 960}
          avg_factor: {min: 1, max: 60}
        log:
          - sw_runlist_id: 1
            timestamp_ns: 1700000000000000000
            time_run_total_ns: 4000000
            time_run_ns: 2000000
            target_timeslice_ns: 2083333
            cumulative_preemption_ns: 0
            weight: 1
```

| Field | Default | Meaning |
|---|---|---|
| `policy` | `best_effort` | The policy the GPU runs |
| `avg_factor` | `33` | The ARR averaging factor. Round-robin policies only |
| `frequency_hz` | `480`, or `960` with 8 or more instances | The scheduling frequency. Round-robin policies only |
| `capabilities.policies` | all three | The policies `nvmlDeviceGetVgpuSchedulerCapabilities` reports, at most three |
| `capabilities.timeslice_ns` | `1000000`–`30000000` | The timeslice range reported |
| `capabilities.frequency_hz` | `63`–`960` | The frequency range a set is checked against |
| `capabilities.avg_factor` | `1`–`60` | The averaging-factor range a set is checked against |
| `log` | none | Up to 200 scheduler log entries. `weight` is reported by the `_v2` call only |

**What the getters report.** The state depends on whether any instance runs:

| Instances | Policy | Averaging factor and timeslice | Log |
|---|---|---|---|
| none | the configured one | `0` | empty |
| running | `best_effort` | `0` | `log` |
| running | `equal_share` or `fixed_share` | the averaging factor, and a timeslice of 1 s ÷ frequency | `log` |

ARR is always on: the v1 state and log report it enabled, and the capabilities
report it supported. The video encoder engines, which the `_v2` calls address
by `engineId`, always report `best_effort` with no parameters and no log. An
`engineId` other than graphics, NVENC0 or NVENC1 returns
`NVML_ERROR_INVALID_ARGUMENT`.

**Setting it.** `nvmlDeviceSetVgpuSchedulerState` and its `_v2` succeed only
while no instance runs on the GPU and MIG is off, and return
`NVML_ERROR_NOT_SUPPORTED` otherwise, before any argument is checked. The
getters return `NVML_ERROR_NOT_SUPPORTED` while MIG is on as well. A policy the
capabilities leave out returns `NVML_ERROR_INVALID_ARGUMENT`. An averaging
factor or frequency outside its range is clamped into it, as the driver does
for `nvidia-smi vgpu set-scheduler-state`. A parameter of `0` asks for its
default, and `best_effort` takes none. The v1 call also refuses a round-robin
policy that asks for ARR off. On a video encoder engine, the `_v2` set accepts
only `best_effort`, which changes nothing.

A set is recorded in the [runtime override](#runtime-overrides) document as
`virtualization.vgpu.scheduler`, so every process on the node reads the new
state. Like the other setters, it advances the
[failure injection](helm-chart.md#failure-injection) call counter, which the
getters do not.

**GPU instances.** The `nvmlGpuInstance*VgpuScheduler*` calls serve MIG-backed
vGPU. They check their arguments, including the version tag of the v1 structs,
then return `NVML_ERROR_NOT_SUPPORTED`.

### Placements and heterogeneous mode

A host GPU's framebuffer is divided into a row of placement slots. An instance
of a type occupies `placement_size` consecutive slots, starting at one of the
type's `placements`. On an A100 40GB, for example, a 4 GB type might take one
slot at any of 0–7 and a 10 GB type two slots at 0, 2, 4 or 6. No profile ships
these numbers; like the types, they come from the vGPU software release.

**Heterogeneous mode** (vGPU 17 and later) lets a GPU run instances of
different types at once, each at a placement no other instance overlaps:

```yaml
    vgpu:
      heterogeneous_mode: true
      types:
        - {id: 474, name: "NVIDIA A100-4C", framebuffer_mib: 4096, max_instances: 8,
           placement_size: 1, placements: [0, 1, 2, 3, 4, 5, 6, 7]}
        - {id: 476, name: "NVIDIA A100-10C", framebuffer_mib: 10240, max_instances: 4,
           placement_size: 2, placements: [0, 2, 4, 6]}
      instances:
        - type: "NVIDIA A100-10C"
          placements: [4]               # occupies slots 4 and 5
        - type: "NVIDIA A100-4C"
          count: 2                      # take the first free slots, 0 and 1
```

Pinned instances are placed first, in declaration order, then every other
instance at the first placement of its type still free. Every type an instance
names must declare placements, each type is bounded by its own
`max_instances`, and the instances' framebuffer together must fit
`memory.total_bytes` when the profile sets it.

Which types may share the GPU depends on the two heterogeneous
[capabilities](#device-vgpu-capabilities), as NVML defines them: types of
differing `framebuffer_mib` need `heterogeneous_timeslice_sizes`, and
differing types of the same `framebuffer_mib` need
`heterogeneous_timeslice_profiles`. Both are on by default.

What the placement calls report:

| Call | Heterogeneous mode | Homogeneous mode |
|---|---|---|
| `nvmlDeviceGetVgpuTypeSupportedPlacements` | the type's `placements` by default; its homogeneous placements when the caller sets `mode` to `NVML_VGPU_PGPU_HOMOGENEOUS_MODE` | the same |
| `nvmlDeviceGetVgpuTypeCreatablePlacements` | the type's placements no running instance overlaps, while the type is below `max_instances`, its framebuffer fits what the running instances leave of `memory.total_bytes`, and the capabilities allow it beside the running types | the type's homogeneous placements the running instances have not filled; none for a type other than the running one |
| `nvmlVgpuInstanceGetPlacementId` | the instance's placement | `NVML_INVALID_VGPU_PLACEMENT_ID` (`65535`) |
| `nvmlDeviceGetVgpuHeterogeneousMode` | `NVML_FEATURE_ENABLED` | `NVML_FEATURE_DISABLED` |

A type's homogeneous placements are its `homogeneous_placements`. A GPU
running only one type can often pack more instances than fit beside other
types; NVIDIA's vGPU type tables list an A10-8C at 3 per GPU in equal-size mode
but 2 in mixed-size mode, for example. When a type omits
`homogeneous_placements`, they are the densest packing of `placements`: walking
them in order, each one that does not overlap the one before. `nvidia-smi vgpu -c`
lists the types the creatable-placements call has a placement for, so a
homogeneous GPU whose placements are all taken lists none.

A type without placements answers the placement calls with
`NVML_ERROR_NOT_SUPPORTED`, and an undeclared type ID with
`NVML_ERROR_INVALID_ARGUMENT`. Both list calls follow NVML's two-call contract:
a buffer too short for the list returns `NVML_ERROR_INSUFFICIENT_SIZE` with the
count it needs.

**Setting the mode.** `nvmlDeviceSetVgpuHeterogeneousMode` succeeds only while
no instance runs on the GPU, and returns `NVML_ERROR_IN_USE` otherwise. A mode
other than enabled or disabled returns `NVML_ERROR_INVALID_ARGUMENT`. Like the
[scheduler](#scheduler), a set is recorded in the
[runtime override](#runtime-overrides) document, here as
`virtualization.vgpu.heterogeneous_mode`, and advances the failure injection
call counter.

The heterogeneous-mode calls return `NVML_ERROR_NOT_SUPPORTED` on a host whose
[capabilities](#device-vgpu-capabilities) support neither heterogeneous
profiles nor heterogeneous sizes, which by default is one whose types declare
no placements. The structs are versioned: a call stamped with another version
returns `NVML_ERROR_ARGUMENT_VERSION_MISMATCH`. The
`nvmlGpuInstance*VgpuHeterogeneousMode` calls serve MIG-backed vGPU; they check
their arguments, then return `NVML_ERROR_NOT_SUPPORTED`.

### Device vGPU capabilities

`nvmlDeviceGetVgpuCapabilities` reports what the host GPU's vGPU manager can
do. The `capabilities` map sets any of them by name, the NVML constant without
its `NVML_DEVICE_VGPU_CAP_` prefix, in lower case:

```yaml
    vgpu:
      capabilities:
        read_device_buffer_bw: 2000000   # MB/s
        mini_quarter_gpu: 1
```

| Name | Default | Settable |
|---|---|---|
| `fractional_multi_vgpu` | `0` | no |
| `heterogeneous_timeslice_profiles` | `1` when a type declares placements, else `0` | no |
| `heterogeneous_timeslice_sizes` | `1` when a type declares placements, else `0` | no |
| `read_device_buffer_bw` | `0` | no |
| `write_device_buffer_bw` | `0` | no |
| `device_streaming` | `0` | no |
| `mini_quarter_gpu` | `0` | yes |
| `compute_media_engine_gpu` | `0` | yes |
| `warm_update` | `0` | no |
| `homogeneous_placements` | `1` when a type declares placements, else `0` | no |
| `mig_timeslicing_supported` | `0` | no |
| `mig_timeslicing_enabled` | `0` | yes, when `mig_timeslicing_supported` is `1` |
| `uvm_stun` | `0` | no |

The two buffer bandwidths are values in MB/s; every other capability is `0` or
`1`. `nvmlDeviceSetVgpuCapabilities` changes only the settable ones and returns
`NVML_ERROR_NOT_SUPPORTED` for the rest, recording a change in the runtime
override document as `virtualization.vgpu.capabilities`. An unknown capability
returns `NVML_ERROR_INVALID_ARGUMENT`. Only the two heterogeneous flags act:
they decide which mixes of types [heterogeneous mode](#placements-and-heterogeneous-mode)
accepts and offers as creatable. The mock reports every other value and does not
act on it.

## Guest

```yaml
device_defaults:
  virtualization:
    mode: "vgpu"
    vgpu:
      guest:
        host_driver_version: "550.163.01"
        host_driver_branch: "r550_00"
        license:
          product: "NVIDIA Virtual Compute Server"
          state: "licensed"           # licensed, unlicensed
          expiry: "2027-01-01T00:00:00Z"
```

| Field | Default | Meaning |
|---|---|---|
| `host_driver_version` | required | The host's vGPU manager version. At most 10 bytes |
| `host_driver_branch` | required | The host driver's branch. At most 10 bytes |
| `license` | absent: unlicensed | The vGPU software license the guest holds |
| `license.product` | `""` | The licensed product name. At most 127 bytes |
| `license.state` | `licensed` | `licensed` or `unlicensed` |
| `license.expiry` | absent: permanent | When a licensed guest's license expires, as an RFC 3339 time |

The two host driver fields are limited to 10 bytes because that is the width of
the fields in the PCI capability that carries them.

What changes for a guest:

- `nvidia-smi -q` prints `Virtualization Mode : VGPU` and a
  `vGPU Software Licensed Product` section with the product and its
  `License Status`, such as `Licensed (Expiry: Permanent)`. An unlicensed guest
  reports the unlicensed state and no expiry.
- The node agent writes the vGPU vendor capability, holding the host driver
  version and branch, into each GPU's config space in its
  [PCI sysfs tree](helm-chart.md#pci-sysfs-in-containers). GPU Feature
  Discovery (GFD) reads it from there and labels the node
  `nvidia.com/vgpu.present`, `nvidia.com/vgpu.host-driver-version` and
  `nvidia.com/vgpu.host-driver-branch`.

Licensing is reported through `nvmlDeviceGetGridLicensableFeatures` (v4, which
the unversioned name resolves to); a GPU that is not a guest with a `guest`
block answers `NVML_ERROR_NOT_SUPPORTED`.

### A guest with no block

`mode: vgpu` with no `guest` block reports `Virtualization Mode : VGPU` and
nothing else: no PCI capability, and licensing answers
`NVML_ERROR_NOT_SUPPORTED`.

## Validation

The block is checked when the config loads, and each failure names the field:

- `host_vgpu` needs `host_vgpu_mode` set to `sriov` or `non_sriov`, and at
  least one type.
- Every type needs a non-zero `id`, a `name` and a non-zero `framebuffer_mib`,
  with `max_instances` between 1 and 999. No two types share an `id` or a
  `name`. When the profile sets `memory.total_bytes`, `max_instances` times
  `framebuffer_mib` does not exceed it.
- A type with `placements` needs a non-zero `placement_size`, and the other
  way round, as does one with `homogeneous_placements`. Placements are in
  ascending order, homogeneous placements at least `placement_size` apart, and
  each placement plus `placement_size` is at most `65535`.
- Every instance names a declared type, and its `count` is not negative. Its
  `utilization` values are at most 100, and `accounting_mode` is `enabled` or
  `disabled`.
- `hypervisor` is `kvm`, `vmware`, `citrix` or `hyperv`. Every
  `encoder_capacity` key is an instance ID written without leading zeros,
  naming a slot the declared instances fill, and every value is at most 100.
  The GPU a key names is not checked, since the node agent sets the GPU count
  at runtime. A runtime override is not checked at all: a value above 100 is
  ignored with a warning. A key naming no running instance matches nothing.
- Without `heterogeneous_mode`, all instances name the same type, their total
  count does not exceed that type's `max_instances`, nor the number of its
  homogeneous placements when it declares placements, and no instance has
  `placements`.
- With `heterogeneous_mode`, every instance's type declares placements, each
  type's instances do not exceed its own `max_instances`, an entry pins no more
  placements than it has instances, each pinned placement is one of its type's
  and overlaps no other instance, and every unpinned instance finds a free
  placement. The capabilities must leave heterogeneous profiles or sizes on,
  and allow each mix the instances run: types of differing framebuffer sizes
  need heterogeneous sizes, differing types of one size heterogeneous
  profiles.
- When the profile sets `memory.total_bytes`, the instances' total framebuffer
  does not exceed it.
- `capabilities` names known capabilities, each flag `0` or `1`, and
  `mig_timeslicing_enabled` only with `mig_timeslicing_supported`.
- `guest` is refused under `host_vgpu`; `types`, `instances`, `scheduler`,
  `heterogeneous_mode`, `capabilities`, `hypervisor` and `encoder_capacity`
  are refused under `vgpu`.
- A `scheduler` names known policies, at most three of them in
  `capabilities.policies` and none twice, and its `policy` is one of them.
  Each capability range has a non-zero `min` no greater than its `max`.
  `avg_factor` and `frequency_hz` are refused under `best_effort`, and must
  fall within their capability ranges. `log` holds at most 200 entries.
- A host runs no GPU in MIG mode: `host_vgpu` is refused when
  `device_defaults.mig` or any per-device `mig` block sets `mode_current:
  enabled`, and `nvmlDeviceSetMigMode` refuses to enable MIG on a host with
  `NVML_ERROR_NOT_SUPPORTED`. A real host with MIG on runs only MIG-backed
  types, which are not simulated.
- A `guest` block needs `host_driver_version` and `host_driver_branch`, each at
  most 10 bytes.
- `license.state` is `licensed` or `unlicensed`, `license.product` is at most
  127 bytes, and `license.expiry` parses as RFC 3339.

Any other `mode` ignores the `vgpu` block, which is why the `host_vgpu_mode:
"N/A"` every shipped profile carries loads.

The node agent refuses an invalid block and does not become ready, logging the
field as a `state source error`. The library rejects the same config and falls
back to its built-in defaults with a warning.

!!! note "Not simulated"
    - The host's mdev and SR-IOV sysfs surfaces.
    - MIG-backed vGPU types, and so a host with MIG mode on.
    - Creating or destroying instances at runtime.
    - Shipped vGPU type catalogues: an install declares its types.
    - Carving the physical GPU's memory: the instances' framebuffer is checked
      against `memory.total_bytes`, and no memory is set aside for them.
    - Enforcing placements or capabilities beyond what NVML reports: only the
      heterogeneous flags decide anything, which types may share the GPU.
    - Enforcing the scheduler: its state is reported, and no work is
      time-sliced.
    - `nvmlGetVgpuVersion` and `nvmlSetVgpuVersion`.
    - vGPU metadata and migration compatibility.
    - Every `Set*` call except the [scheduler's](#scheduler),
      [heterogeneous mode's](#placements-and-heterogeneous-mode), the
      [device vGPU capabilities'](#device-vgpu-capabilities) and
      `nvmlVgpuInstanceSetEncoderCapacity`.
    - Guest processes, encoder and FBC sessions, and load that changes over
      time: utilization is what the profile declares.
    - `nvmlDeviceGetGridLicensableFeatures` v1–v3.
    - KubeVirt or any other VM manager.
