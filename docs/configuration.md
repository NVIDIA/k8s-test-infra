# Configuration Reference

Complete guide to Mock NVML configuration options.

## Configuration Methods

Mock NVML supports two configuration methods:

| Method | Use Case | Flexibility |
|--------|----------|-------------|
| **YAML File** | Full control, per-device settings | High |
| **Environment Variables** | Simple scenarios, CI/CD | Low |

YAML configuration takes precedence when `MOCK_NVML_CONFIG` is set.

## Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `MOCK_NVML_CONFIG` | Path to YAML configuration file | (none) — the library then tries, in order, `config/config.yaml` in the driver root it was loaded from, the CDI mount `/etc/nvml-mock/config.yaml` and the NRI mount `/opt/nvml-mock/driver/config/config.yaml` |
| `MOCK_MIG_PROFILES_CONFIG` | Path to the board's [MIG profile table](mig.md#declaring-the-profile-table), which lives in a document of its own | (none) — a sibling of `MOCK_NVML_CONFIG` is tried instead |
| `MOCK_NVML_NUM_DEVICES` | Number of GPUs to simulate | 8 |
| `MOCK_NVML_DRIVER_VERSION` | NVIDIA driver version string | 550.163.01 |
| `MOCK_NVML_DEBUG` | Enable debug logging (any value) | (disabled) |

**Example**:

```bash
export MOCK_NVML_NUM_DEVICES=4
export MOCK_NVML_DRIVER_VERSION=550.163.01
LD_LIBRARY_PATH=. nvidia-smi
```

## YAML Configuration Structure

```yaml
version: "1.0"                    # Config format version (required)

system:                           # System-level settings
  driver_version: "550.163.01"    # Required; also gates which NVML functions exist and picks the nvidia-smi
  nvml_version: "12.550.163.01"
  cuda_version: "12.4"
  cuda_version_major: 12
  cuda_version_minor: 4
  driver_branch: "r550_00"        # Optional; derived from driver_version when unset
  product_name: "VR NVL72"        # Optional; the DMI product name GFD labels nvidia.com/gpu.machine (default: the GPU name)
  absent_features: not_supported  # Optional; what a feature the profile leaves out answers (default: legacy_defaults; see below)
  hic:                            # Optional; host interface cards `nvidia-smi -q -u` prints
    - id: 0
      firmware_version: "1.2.3.4"

device_defaults:                  # Default settings for all devices
  name: "NVIDIA A100-SXM4-40GB"
  # ... (see Device Properties below)

devices:                          # Per-device overrides
  - index: 0
    uuid: "GPU-12345678-1234-1234-1234-123456780000"
    pci:
      bus_id: "0000:07:00.0"
  - index: 1
    uuid: "GPU-12345678-1234-1234-1234-123456780001"
    pci:
      bus_id: "0000:0F:00.0"
  # ...

nvlink:                           # Optional NVLink configuration
  version: 4
  links_per_gpu: 18

p2p_status:                       # Optional per-capability P2P status overrides
  pci: "not_supported"
```

## Device Properties

### Basic Identification

```yaml
device_defaults:
  name: "NVIDIA A100-SXM4-40GB"      # GPU name shown in nvidia-smi
  brand: "nvidia"                     # nvidia, tesla, quadro, geforce
  serial: "1234567890123"             # Serial number
  board_part_number: "900-21001-0000-000"
  vbios_version: "92.00.45.00.03"
  hostname: "gpu-node-0"              # nvmlDeviceGetHostname_v1; Blackwell or newer

devices:
  - index: 0
    pdi: "0x9c1f4d2e8a7b6c50"         # nvmlDeviceGetPdi; quoted, 0x and up to 16 hex digits
```

The PDI (Per Device Identifier) is a 64-bit ID fused into each GPU, which
`nvidia-smi -q` prints as `PDI` from driver 580. Without `pdi` the mock derives
one from the GPU's UUID, so it differs between GPUs and stays the same in every
process. Set it per device to report the IDs a captured node or an external
inventory assigned. A MIG device reports the PDI of the GPU it is carved from.

Write the value as a quoted string. YAML reads an unquoted `0x…` as a number,
and the config is rejected with an error asking for quotes. Two devices that would
report the same PDI, for example from one `pdi` set in `device_defaults`, are
rejected too.

### Architecture

```yaml
device_defaults:
  architecture: "ampere"              # kepler, maxwell, pascal, volta, turing,
                                      # ampere, ada, hopper, blackwell, rubin
  compute_capability:
    major: 8
    minor: 0
  num_gpu_cores: 6912
```

Names are matched case-insensitively with surrounding whitespace trimmed, and
`ada_lovelace` is accepted as a spelling of `ada`. An unrecognized name is
logged as a warning and reported as `NVML_DEVICE_ARCH_UNKNOWN`, which fails
every architecture-gated feature — T.Limit temperatures and GPM support among
them.

### Memory

```yaml
device_defaults:
  memory:
    total_bytes: 42949672960          # 40 GiB
    reserved_bytes: 0
    free_bytes: 42949672960
    used_bytes: 0

  bar1_memory:
    total_bytes: 68719476736          # 64 GiB
    free_bytes: 68719476736
    used_bytes: 0
```

#### Memory limits

A GPU memory limit caps what the processes of one cgroup may allocate on one
GPU. The NVIDIA Container Toolkit sets one from its container-creation hook when
a container is given a share of a GPU's memory, by calling
`nvmlDeviceSetMemoryLimits_v1` with the container's cgroup path, a soft limit
and a hard limit. The mock records the limit in the
[runtime override document](nvml-mock-ctl.md), like a power cap, so
`nvmlDeviceGetMemoryLimits_v1` reads it back from any process on the node.

The mock records limits and does not enforce them: no simulated allocation
fails because of one, and `memory.used_bytes` is unaffected.

| Call | Result |
|------|--------|
| Set, soft limit 0 and hard limit `NVML_DEVICE_MEMORY_LIMIT_MAX` | Clears the cgroup's limits |
| Set, soft limit above the hard limit, or either above `memory.total_bytes` | `NVML_ERROR_INVALID_ARGUMENT`. A hard limit of `NVML_DEVICE_MEMORY_LIMIT_MAX` means no hard limit and is accepted |
| Set, no config or an overrides file the mock cannot write | `NVML_SUCCESS` with a warning in the mock's log, and the limit is not recorded. The container toolkit's hook treats a failed set as fatal, and an unrecorded limit only loses the read-back |
| Get, no limit recorded for that GPU and cgroup, or after a clear | `NVML_ERROR_NOT_FOUND` |
| Either call on a MIG device handle | `NVML_ERROR_NOT_SUPPORTED` |

`currentUsed` is the `used_memory_mib` of the device's
[processes](#processes) whose `cgroup` is the queried cgroup or one nested
below it. A process with no `cgroup` counts against no limit.

The cgroup path is a key, not a file the mock opens, so a limit outlives its
cgroup. Limits stay recorded until they are cleared through NVML or the GPU's
overrides are dropped by a reset (`nvidia-smi -r`, or `nvml-mock-ctl reset`).

A profile can also declare limits, for a reader that needs one without a
toolkit to set it:

```yaml
device_defaults:
  memory_limits:
    /sys/fs/cgroup/kubepods.slice/pod-a/ctr-1:
      soft_limit_bytes: 10737418240   # 10 GiB
      hard_limit_bytes: 21474836480   # 20 GiB; omit for no hard limit
```

Limits declared under a [per-device override](#per-device-overrides) are added
to the defaults cgroup by cgroup; a `null` entry removes a default one from that
device.

### PCI/PCIe

```yaml
device_defaults:
  pci:
    device_id: 0x20B010DE             # A100 device ID
    subsystem_id: 0x134F10DE
    bus_id: "0000:07:00.0"        # Usually per-device

  pcie:
    max_link_gen: 4
    current_link_gen: 4
    max_link_width: 16
    current_link_width: 16
    replay_counter: 0
    tx_throughput_kbps: 0
    rx_throughput_kbps: 0
```

`lspci` sees these through the rendered sysfs tree and enumerates every GPU, but
two of its lines are missing next to real hardware. `Kernel driver in use:
nvidia` needs a `driver` symlink, which the tree does not render and the
`libmockfs.so` shim could not surface anyway — it intercepts `open`/`stat`, not
`readlink`. `Kernel modules:` needs libkmod, which fails to initialise in a
container with no `/lib/modules`; that is where the `Unable to load libkmod
resources: error -2` on `lspci -v` comes from, and a container on real hardware
prints it too. Both are display-only: `lspci` still exits 0, and a consumer
reading identity out of sysfs gets the full picture.

`device_defaults.pcie.host_max_link_gen` optionally sets the independent
`Host Max` value in `nvidia-smi -q` and `max_host_link_gen` in `-q -x`. An absent
value returns `NVML_ERROR_NOT_SUPPORTED`, which renders as `N/A`; it does not
fall back to `max_link_gen`. The shipped `gb300` and `vrnvl72` profiles set it
to `4` and `6`, respectively. The other shipped profiles, including `gb200` and
`b200`, report `N/A`.
This host value does not cap the device or negotiated maximum: real GB300
reports device Max `6` and Host Max `4`.

### Platform identity (rack location)

Where the node's boards sit in a rack, which `nvidia-smi -q` renders as its
`Platform Info` block. Rack-scale fault correlation reads it to turn a GPU fault
into a physical location. Only `gb200`, `gb300` and `vrnvl72` ship it; on every other
profile the whole block reads `N/A`, which is the correct reading for a board
whose platform reports no location.

```yaml
device_defaults:
  platform:
    chassis_serial_number: "1822725100200"  # serial of the chassis (the rack)
    slot_number: 21                 # absolute physical slot, switch trays included
    tray_index: 11                  # position among compute trays only
    host_id: 1                      # the OS domain within the tray — this node
    peer_type: "switch_connected"    # or "direct_connected"
    gpu_fabric_guid: "pdi"          # or a quoted hex value, set per device

devices:
  - index: 0
    platform:
      module_id: 1                  # ID of this GPU within the node
  - index: 1
    platform:
      module_id: 2
```

Only `module_id` and `gpu_fabric_guid` vary between the GPUs of a node: NVML
defines the module ID as the ID of the GPU within the node, while the location
fields describe the node, which occupies exactly one tray in one slot of one
chassis. Every field is settable per device anyway, and a device override merges
field by field, so a device declares just its `module_id`.

`slot_number` counts switch trays and compute trays alike while `tray_index`
counts compute trays only, so on an NVL72 rack — 18 compute trays, 9 switch
trays — slot runs ahead of tray for a tray above the switch group.

`peer_type` says how the GPU reaches its NVLink peers: `switch_connected`
(through an NVSwitch tray) renders as `Switch Connected`, and anything else,
including an absent key, renders as `Direct Connected`.

As everywhere else in a device override, a zero is indistinguishable from an
unset key, so `module_id` numbers from 1.

`gpu_fabric_guid` is the `GPU Fabric GUID` row of the block
(`platform.gpu_fabric_guid` in `nvidia-smi --query-gpu`). NVLink fabric
managers identify a GPU by it, so it has to differ between GPUs. It takes one
of three forms:

| Value | Reported GUID | Use it for |
|-------|---------------|------------|
| absent | `0x0000000000000000` | Boards nothing reads the GUID from |
| `"pdi"` | The GPU's own PDI, derived or set with [`pdi`](#basic-identification) | Grace-Blackwell (GB200, GB300), whose captures report the PDI here |
| `"0x…"` | The value as given | Boards that report a GUID of their own, such as B200 and Vera Rubin |

`gb200` and `gb300` set `"pdi"` in `device_defaults`, so a tool that rewrites
their UUIDs per node still gets a distinct GUID per GPU without listing one. A
fixed value names one GPU, so it belongs in that GPU's `devices` entry. Two
devices that would report the same GUID are rejected, whether it is fixed or
taken from a PDI. The check covers every value known when the config loads; a
GPU with no `uuid` and no `pdi` gets its PDI only at startup, so it is left out.

!!! note "Distinct within a node, not across nodes"
    By default every node that loads the same profile reports the same GPU
    UUIDs, and so the same PDIs and fabric GUIDs. That is fine for software that
    reads one node at a time. A consumer that compares GPUs across nodes, such as
    an NVLink partition manager or an inventory keyed on `gpu_uuid`, sees them
    collide. Set [`identity.derive: node`](#per-node-identities) to give each
    node its own, from one release.

Declaring the block also requires a driver new enough to have the API:
`nvmlDeviceGetPlatformInfo` arrived in 560, so a profile on an older
`system.driver_version` reports `N/A` regardless.

### Per-node identities

A profile hard-codes its GPU `uuid`, board `serial` and
[platform identity](#platform-identity-rack-location), so every node running it
reports the same values. Set the chart's `identity.derive` to `node` to derive
them per node, from one Helm release:

```yaml
identity:
  derive: node
```

| Field | Derived from |
|-------|--------------|
| `devices[].uuid` | node name and the profile's UUID. MIG UUIDs, PDIs and `gpu_fabric_guid: "pdi"` follow |
| `serial`, `devices[].serial` | node name and the profile's serial. GPUs sharing a board serial still share one |
| `platform.chassis_serial_number` | the node's [topology](helm-chart-values.md) domain, one per rack |
| `platform.tray_index`, `platform.slot_number` | the node's position in its domain. The slot keeps the profile's slot-minus-tray offset, so the node at the profile's own tray reports the profile's own slot |

The result depends only on the node name, the profile and the topology, so it is
the same after a restart. A device entry that sets its own `platform` chassis,
tray or slot is placed the same way. A node no `topology.domains` entry lists
keeps the profile's chassis, tray and slot, as does any node past the 18th of a
domain. Only the fields in the table are derived: a per-device `pdi` or a hex
`platform.gpu_fabric_guid` stays the same on every node, and so does a GPU the
profile does not list under `devices`, which keeps the base mock's UUID. Slots
are unique but approximate: a real rack numbers the switch trays between compute
trays, and a tray on the other side of them is off by that gap.

The node agent derives the config it stages, and every NVML reader on the node
loads that file, `nvidia-smi` in the node pod included. The default, empty,
leaves the profile's values untouched.

This is for nodes the [control plane](control-plane.md) does not manage. Once a
node bound to a rack takes its GPU identities from the rack
([MEP-0001](../enhancements/meps/0001-mokka-control-plane/README.md)), the rack is
the source of truth for that node, and `identity.derive` applies only to nodes no
rack binds.

### Power

```yaml
device_defaults:
  power:
    management_supported: true
    management_mode: "enabled"
    default_limit_mw: 400000          # 400W
    enforced_limit_mw: 400000
    min_limit_mw: 100000              # 100W
    max_limit_mw: 400000              # 400W
    current_draw_mw: 72000            # 72W (idle)
    power_state: "P0"
```

### Thermal

```yaml
device_defaults:
  thermal:
    temperature_gpu_c: 33             # Current temperature
    temperature_memory_c: 31
    shutdown_threshold_c: 92
    slowdown_threshold_c: 87
    max_operating_c: 83
    target_temperature_c: 83
    target_temperature_min_c: 65      # optional; defaults to max_operating_c
    target_temperature_max_c: 88      # optional; defaults to max_operating_c
```

`target_temperature_c` is the acoustic threshold, the `GPU Target Temperature`
row of `nvidia-smi -q`. The two range keys are the `Supported GPU Target Temp`
rows. A range whose minimum ends up above its maximum, once an unset bound
takes `max_operating_c`, fails the config load. `nvidia-smi -gtt` (`nvmlDeviceSetTemperatureThreshold` with the acoustic
threshold) moves the target within that range and refuses a value outside it
with `NVML_ERROR_INVALID_ARGUMENT`. No other threshold can be set. The write is
recorded in the [runtime override document](#static--held-until-the-config-changes).

How these thresholds are reported depends on `device_defaults.architecture`,
as on real hardware. Ada and later expose them as signed T.Limit offsets
(`nvmlDeviceGetMarginTemperature` and the `NVML_FI_DEV_TEMPERATURE_*_TLIMIT`
field IDs), which `nvidia-smi -q` renders as the "T.Limit" rows. Pre-Ada
architectures report `NVML_ERROR_NOT_SUPPORTED` for both, so `nvidia-smi -q`
falls back to the absolute `GPU Shutdown / Slowdown / Max Operating Temp` rows.
The target follows the [optional feature support](#features-a-profile-leaves-out)
rules. In `not_supported` profiles, threshold kinds without a modeled value return
`NVML_ERROR_NOT_SUPPORTED`; legacy profiles retain the max-operating temperature.

By default the T.Limit view is derived from the absolute thresholds, measured
from the slowdown threshold. A real driver reports the two views separately and
they don't currently agree, so a profile captured from hardware can state the T.Limit
view directly. The absolute thresholds above still answer
`nvmlDeviceGetTemperatureThreshold`:

```yaml
  thermal:
    tlimit:
      reference_c: 88      # the margin reads reference_c - current temperature
      shutdown_c: -5       # NVML_FI_DEV_TEMPERATURE_SHUTDOWN_TLIMIT
      slowdown_c: -2       # NVML_FI_DEV_TEMPERATURE_SLOWDOWN_TLIMIT
      max_operating_c: 0   # NVML_FI_DEV_TEMPERATURE_GPU_MAX_TLIMIT
```

A distance left out of the block is derived as without it.

### Fan

```yaml
device_defaults:
  fan:
    count: 0                          # 0 = liquid cooled (A100 SXM)
    speed_percent: "N/A"
    target_speed_percent: "N/A"
```

`count` gates the whole family. A device that declares no dedicated fans answers
`NVML_ERROR_NOT_SUPPORTED` to every fan query, which `nvidia-smi` renders as
`[N/A]` — the behaviour of every profile shipped with Mokka, matching every
hardware capture in the repository, including the passively cooled L40S and T4
PCIe boards.

A device that does declare fans reports the rest of the block. The fan block is
per-device as well as a default, so a profile can mix a fanned board with
fanless modules:

```yaml
devices:
  - index: 0
    fan:
      count: 2
      speed_percent: "40"             # what the fans are running at
      target_speed_percent: "45"      # what the driver's curve is aiming for
      max_speed_rpm: 5000             # tachometer reading at 100 %
      min_speed_percent: 30           # floor a manual write may ask for
      max_speed_percent: 90           # ceiling a manual write may ask for
```

`speed_percent` and `target_speed_percent` are strings because `"N/A"` is a
legitimate value: a board whose fans are driven but not reported. Anything
unparseable is treated the same way.

`max_speed_rpm` is scaled by the current duty cycle to answer
`nvmlDeviceGetFanSpeedRPM`, so the fans above read 2000 RPM. Leaving it unset
models a board whose fans are driven but not measured — the RPM reading is
refused while the percentage still answers, which is a split real hardware
shows.

`min_speed_percent` and `max_speed_percent` are the window
`nvmlDeviceGetMinMaxFanSpeed` advertises and the bound `nvmlDeviceSetFanSpeed_v2`
enforces; a write outside it is refused with `NVML_ERROR_INVALID_ARGUMENT`. An
unset ceiling reads as 100.

#### Fan control

Each fan follows either the driver's temperature curve or a duty cycle a
consumer asked for. `controls` seeds that state per fan, for a board that should
come up under manual control:

```yaml
fan:
  count: 2
  controls:
    - fan: 0
      policy: manual                  # or "temperature", the default
      speed_percent: 75
```

`fan` is the index NVML's per-fan entry points address, so an entry naming a fan
the device does not have is ignored rather than applied to one it does.

The four setters — `nvmlDeviceSetFanSpeed_v2`,
`nvmlDeviceSetDefaultFanSpeed_v2`, `nvmlDeviceSetFanControlPolicy` and, through
it, a policy switch — write to this state. Like the power management limit they
are recorded in the runtime override document rather than in the writing
process, so a later process reads the write back and it holds until a reset
(`nvidia-smi -r`, or `nvml-mock-ctl reset`). A mock with nowhere to record the
write refuses it with `NVML_ERROR_NO_PERMISSION` rather than reporting a success
nothing would observe.

Holding a fan at a duty cycle implies manual control, because a fan the driver
is still steering by temperature would not stay where it was put.
`nvmlDeviceSetDefaultFanSpeed_v2` returns the fan to the curve and drops the
duty cycle with it. Switching to manual through `nvmlDeviceSetFanControlPolicy`
does not invent one: the fan keeps running where it was until something asks for
a different speed.

Only part of this is visible through `nvidia-smi`. Versions 575 and 580 call
just `nvmlDeviceGetFanSpeed`, which reports the board's first fan, so
`--query-gpu=fan.speed` and the `<fan_speed>` element are the whole fan surface
they expose: a manual write to fan 0 shows up there, and nothing else in this
section does. The remaining entry points answer a consumer holding NVML
directly.

`nvml-mock-ctl fan` is a separate convenience path. It pins `speed_percent` and
forces `count` to at least 1, so a speed becomes observable on a profile that
ships fanless.

#### S-class units

`nvmlUnitGetFanSpeedInfo` reports the fans of an S-class chassis. Units are the
management processors of the S870/S1070 generation; nothing Mokka models has
one, and nor does any GPU a modern driver sees, so the unit enumeration is
empty. `nvidia-smi -q -u` reports a node with no units rather than failing:

```console
$ nvidia-smi -q -u
HIC Info                                  : N/A
Attached Units                            : 0
```

There is no configuration for units, and no handle the unit queries will accept.

### Clocks

```yaml
device_defaults:
  clocks:
    graphics_current: 210             # MHz
    graphics_max: 1410
    graphics_app: 1410
    graphics_app_default: 1410
    sm_current: 210
    sm_max: 1410
    memory_current: 1215
    memory_max: 1215
    memory_app: 1215
    memory_app_default: 1215
    video_current: 585
    video_max: 1290
```

`graphics_max` answers two rows of `nvidia-smi -q`, not one: Max Clocks and Max
Customer Boost Clocks. NVML keeps them apart — the second is an OEM-defined
ceiling that may legally sit below the boost maximum — but every real board
captured in `tests/e2e/go/assertions/nvidiasmi/testdata/hardware` reports the two
as equal, so the mock resolves both from this key rather than carrying a second
one that profiles would have to keep in step by hand. A profile with no
`graphics_max` reports both rows as `N/A`.

Only the graphics domain answers the customer-boost row; `nvidia-smi` emits no
other child under it. `nvmlDeviceGetClock` resolves the whole clock-type ×
clock-id matrix from the keys above, and returns `NVML_ERROR_NOT_SUPPORTED` for
the combinations no key carries — application clocks for the SM and video
domains, and the OEM ceiling for anything but graphics.

#### Supported clocks

```yaml
device_defaults:
  supported_clocks:
    memory_clocks:                    # highest first, as NVML returns them
      - freq_mhz: 2619
        graphics_clocks: [1980, 1965, 1950, 1935]   # truncated; see h100.yaml
      - freq_mhz: 1593
        graphics_clocks: [1980, 1965, 1950, 1935]
```

The table is what `nvidia-smi -q -d SUPPORTED_CLOCKS` and
`--query-supported-clocks` print, and the set of pairs `nvidia-smi -ac`
accepts. The shipped profiles carry the full table their board reports in
`tests/e2e/go/assertions/nvidiasmi/testdata/hardware`, and a unit test keeps
them equal. A profile without the block reports the section as `N/A`.

The mock models one P-state: the device's `performance_state`. The table
supplies its clock envelope (`nvmlDeviceGetMinMaxClockOfPState`,
`nvmlDeviceGetPerformanceModes`), and any other P-state is reported as not
supported.

#### Tuning clocks at runtime

The tuning commands write to the runtime override document, the same way
[`nvidia-smi -pl`](#static--held-until-the-config-changes) does. Every process
on the node sees the result, and it holds until the matching reset command,
`nvidia-smi -r`, or `nvml-mock-ctl reset`.

| Command | Effect on the readings |
|---------|------------------------|
| `-ac <mem,graphics>` / `-rac` | Sets the applications clocks. A pair missing from `supported_clocks` is refused, and `-rac` restores the `*_app_default` pair |
| `-lgc <min,max>` / `-rgc` | Clamps the current graphics and SM clocks into the range |
| `-lmc <min,max>` / `-rmc` | Clamps the current memory clock into the range |

The locked ranges are stored as `clocks.locked_graphics` and
`clocks.locked_memory` (`min_mhz`, `max_mhz`), so a profile can also start a
device locked. `-rgc` and `-rmc` unlock the GPU even then, because unlocked
is the driver default. A full reset (`nvidia-smi -r` or `nvml-mock-ctl
reset`) drops every runtime write instead, so the profile's lock comes back.
NVML's symbolic bounds behave as in `nvml.h`: unlimited on both
ends unlocks, a mix of a symbolic bound and a MHz bound is refused, and the
TDP bound is not supported.

Clock offsets (`nvmlDeviceSetClockOffsets` and the `*ClkVfOffset` calls) are
opt-in, because no captured board reports them:

```yaml
device_defaults:
  clocks:
    offsets:
      graphics: {min_mhz: -200, max_mhz: 300}
      memory: {min_mhz: 0, max_mhz: 1000}
    adaptive_clocking: "enabled"      # or "disabled"; absent = not supported
```

An offset write is range-checked and read back, but it does not move the
reported clocks. Auto boost (`--auto-boost-default`) is refused as not
supported, matching the `N/A` every Pascal-or-newer board reports.

```yaml
device_defaults:
  clocks_throttle_reasons:
    gpu_idle: true
    applications_clocks_setting: false
    sw_power_cap: false
    hw_slowdown: false
    hw_thermal_slowdown: false
    hw_power_brake_slowdown: false
    sync_boost: false
    sw_thermal_slowdown: false
    display_clocks_setting: false

    # Cumulative time each cause has already cost the GPU, in microseconds.
    # The flags above answer "is it throttled now"; these answer "how long has
    # it been", which is what a slow workload is diagnosed from. Omit the block
    # for a GPU that has never been throttled: every counter then reports 0 us,
    # which is an answer, where the pre-#678 N/A was not.
    counters:
      sw_power_cap_us: 39595
      sync_boost_us: 0
      sw_thermal_slowdown_us: 0
      hw_thermal_slowdown_us: 0
      hw_power_brake_slowdown_us: 0
```

A per-device `clocks_throttle_reasons` block replaces the `device_defaults` one
wholesale rather than merging into it, as `memory`, `power`, `thermal` and
`clocks` already do. A `devices:` entry carrying only `counters` therefore drops
the inherited flags, so restate the ones that still apply — which is why the
`gpu_idle: true` above is repeated in each per-device block of
`tests/mocknvml/util-test-config.yaml`.

The counters appear under `Clocks Event Reasons Counters` in `nvidia-smi -q`,
and are readable through `nvmlDeviceGetFieldValues` (the path DCGM uses) and
`nvmlDeviceGetViolationStatus`. A device accrues further time on top of its
configured baseline for as long as the matching flag is set. Accrual is per
process, like the dynamic-metrics simulator: a long-lived consumer such as
dcgm-exporter watches the counter climb, while each `nvidia-smi` invocation
accrues only over its own lifetime and so reports essentially the baseline.

That per-process scope is why the flags and the counters have to be configured
to agree rather than agreeing by construction. A GPU thrown into a throttle
state at runtime carries no history: `nvidia-smi` renders the reason `Active`
beside a counter of a microsecond or two, which is the age of that `nvidia-smi`
process and not of the throttle. To describe a GPU that has been throttling for
a while, seed the counter alongside the flag — both land in the same override
document, so the second command keeps the first:

```bash
nvml-mock-ctl throttle --gpu 3 thermal
nvml-mock-ctl set --gpu 3 clocks_throttle_reasons.counters.hw_thermal_slowdown_us=39595
```

### Performance

```yaml
device_defaults:
  performance_state: "P0"             # P0-P15

  utilization:
    gpu: 0                            # 0-100%
    memory: 0
    encoder: 0                        # see Encoder/Decoder
    decoder: 0
    jpeg: 0
    ofa: 0
```

### ECC

```yaml
device_defaults:
  ecc:
    mode_current: "enabled"
    mode_pending: "enabled"
    default_mode: "enabled"
    errors:
      volatile:
        single_bit:
          device_memory: 0
          l1_cache: 0
          l2_cache: 0
          register_file: 0
          texture_memory: 0
          total: 0
        double_bit:
          device_memory: 0
          total: 0
      aggregate:
        single_bit:
          total: 0
        double_bit:
          total: 0
```

#### SRAM ECC

Hardware counts on-die SRAM errors separately from the DRAM counters above and
reports them through their own API, so they are a sibling block rather than
another memory location under `errors`. Omitting the block reports zeros, which
is what a healthy ECC-enabled GPU does; with ECC off the counters are reported
unsupported (`N/A`), as on real hardware.

```yaml
device_defaults:
  ecc:
    sram:
      volatile:                         # reset when the driver reloads
        correctable: 0
        uncorrectable_parity: 0
        uncorrectable_secded: 0
      aggregate:                        # persisted in the InfoROM
        correctable: 0
        uncorrectable_parity: 0
        uncorrectable_secded: 0
      # Which unit reported the aggregate uncorrectable errors; nvidia-smi
      # renders it as "Aggregate Uncorrectable SRAM Sources".
      uncorrectable_sources:
        l2: 0
        sm: 0
        microcontroller: 0
        pcie: 0
        other: 0
      # Whether the accumulated errors passed the driver's threshold — the
      # signal that the GPU needs servicing rather than just a count going up.
      threshold_exceeded: false
```

Inject these at runtime with `nvml-mock-ctl sram-ecc` (see
[nvml-mock-ctl.md](nvml-mock-ctl.md)).

How `nvidia-smi` renders these counters depends on the profile's
`architecture`, mirroring real hardware: Ampere and later split the uncorrectable
count into `SRAM Uncorrectable Parity` and `SRAM Uncorrectable SEC-DED` and print
the source breakdown and threshold flag, while pre-Ampere (`t4`) prints one
combined `SRAM Uncorrectable` row and omits the rest. The configuration is the
same either way — only the presentation differs.

#### Memory repair state

Health agents decide between a reset, a row remap and a replacement from three
queries: the repair status, the unrepairable-memory flag and the SRAM unique
uncorrectable error counts. They are derived from the state above and from
[`remapped_rows`](#remapped-rows), so an injected fault moves all of them
together:

| Query | Reports | Architecture |
|---|---|---|
| Repair status | A channel repair is pending when `remapped_rows.pending` is set or an `ecc_uncorrectable` failure is injected. A TPC repair is never pending. | Ampere and later |
| Unrepairable-memory flag | Set when `remapped_rows.failure_occurred` is set, an `ecc_uncorrectable` failure is injected, or `ecc.sram.threshold_exceeded` is set. | Hopper and later |
| SRAM unique uncorrectable errors | One entry per non-zero `ecc.sram.uncorrectable_sources` unit, carrying the unit and its count. | Blackwell and later, with ECC on |

Earlier architectures report each query as unsupported.

The same NVML calls write back. They persist in the runtime override document,
so a separate process sees the result:

- `nvidia-smi -e` sets `mode_pending` only; `mode_current` takes it when the GPU
  is reset with [`nvidia-smi -r`](nvml-mock-ctl.md#reset-via-nvidia-smi), as on
  hardware.
- Clearing the volatile or aggregate error counters zeroes the DRAM and SRAM
  counters of that scope. Clearing the aggregate scope also zeroes
  `uncorrectable_sources` and `threshold_exceeded`, which are derived from the
  counters.
- Setting the DRAM encryption mode writes `dram_encryption.mode_pending`.

```yaml
device_defaults:
  ecc:
    dram_encryption:        # Blackwell and later; earlier parts report it unsupported
      mode_current: "disabled"
      mode_pending: "disabled"
```

The InfoROM validation query succeeds for any profile with an `inforom` block.
Its configuration checksum is a CRC-32 of the declared versions, so it is stable
for a profile and differs between profiles with different InfoROM versions.

### Remapped rows

`availability_histogram` is how many memory banks still have spare rows to remap
future failures. Row remapping is Ampere and later, so leaving the block out —
as `t4` does — reports the histogram as unsupported.

```yaml
device_defaults:
  remapped_rows:
    correctable: 0
    uncorrectable: 0
    pending: false
    failure_occurred: false
    availability_histogram:
      max: 640                          # banks with full spare capacity
      high: 0
      partial: 0
      low: 0
      none: 0                           # banks with no capacity left
```

### Bank remapper

Rubin and later GPUs repair a failing DRAM bank by remapping it to a spare.
`bank_remapper` is what `nvmlDeviceGetBankRemapperStatus_v1` reports, and what
`nvidia-smi -q` renders under `Remapped Banks`. The same values are field IDs
303–307 (`NVML_FI_DEV_ACTIVE_BANK_REMAPPINGS` through
`NVML_FI_DEV_PENDING_BANK_REMAPPING`).

```yaml
device_defaults:
  bank_remapper:
    active_remappings: 0
    inactive_remappings: 0
    pending: false                      # a bank remap waits for the next reset
    histogram:
      max_spare_groups: 252             # bank groups with every spare left
      no_spare_groups: 0                # bank groups with no spare left
```

- Architectures before Rubin report the bank remapper as unsupported, with or
  without the block.
- The call and its field IDs first appear in the `615` driver. On an older
  profile the call answers `FUNCTION_NOT_FOUND`, and the fields `NOT_SUPPORTED`.
- Leaving the block out reports nothing remapped, nothing pending and no
  exhausted group, unless the profile sets
  [`absent_features: not_supported`](#features-a-profile-leaves-out).
- An injected `ecc_uncorrectable` failure queues a row remap, which
  [`remapped_rows`](#remapped-rows) reports. It does not change the bank
  remapper.

### Display

```yaml
device_defaults:
  display:
    mode: "disabled"
    active: "disabled"
```

### Modes

```yaml
device_defaults:
  persistence_mode: "enabled"
  compute_mode: "default"             # default, exclusive_thread,
                                      # prohibited, exclusive_process
  addressing_mode: "hmm"              # hmm, ats, none
  egm: false                          # Extended GPU Memory capability
  api_restrictions:
    applications_clocks: "restricted" # restricted (default), unrestricted
```

`nvidia-smi -c` (`nvmlDeviceSetComputeMode`) changes `compute_mode` at once. It
refuses `exclusive_thread`, which the driver no longer supports, and refuses
any mode on a GPU with MIG enabled, where NVML sets the mode per MIG device and
the mock does not model that.

`api_restrictions` is what `nvmlDeviceGetAPIRestriction` reports, the
`Applications Clocks Permission` setting of `nvidia-smi -acp`. The mock does not
model the caller's privileges, so the setting is reported back but does not
refuse anyone. Auto boost answers `NOT_SUPPORTED`, as the auto-boost calls
themselves do. A value other than `restricted` or `unrestricted` fails the
config load. Under the default `legacy_defaults`, a profile without the key
reports applications clocks as restricted; see
[Features a profile leaves out](#features-a-profile-leaves-out).

Both setters record the write in the
[runtime override document](#static--held-until-the-config-changes).

`addressing_mode` is the `Addressing Mode` row of `nvidia-smi -q`: how the GPU
reaches memory the host allocated with `malloc` or `mmap`. It belongs to the
host as much as the board: `hmm` needs kernel support, and `ats` needs a Grace
CPU translating over NVLink-C2C. The same GPU on the same driver can report
either, so each built-in profile declares the mode its captured node reported.
A `devices[]` entry can set it for one GPU. Leaving the key unset, or
misspelling it, renders `N/A`. The row needs a driver
of `580` or newer: on an older profile the query does not exist, as on real
hardware.

`egm` sets the EGM bit of `nvmlDeviceGetCapabilities`, the `EGM` row under
`Capabilities` in `nvidia-smi -q`. The host's kernel module turns Extended GPU
Memory on, so it is off unless a profile sets it; `vrnvl72` does, as its
captured tray reported. A `devices[]` entry can turn it on for one GPU.

### Features a profile leaves out

`system.absent_features` sets what a feature the profile leaves out answers:

- `not_supported`: `NOT_SUPPORTED`, which `nvidia-smi` renders as `N/A`, as on
  a real GPU without the feature. A profile checked against a capture of real
  hardware sets it; `vrnvl72` does.
- `legacy_defaults`, the default: the mock's built-in values, as if the
  feature existed. The other profiles were written before captures were
  available and rely on these values, so they keep them until each is checked
  against its capture. An unknown value also keeps them, and the mock logs a
  warning.

| Profile key left out | NVML calls that answer `NOT_SUPPORTED` |
|---|---|
| `gpu_operation_mode` | `nvmlDeviceGetGpuOperationMode`, `nvmlDeviceSetGpuOperationMode` |
| `retired_pages` | `nvmlDeviceGetRetiredPages`, `nvmlDeviceGetRetiredPages_v2`, `nvmlDeviceGetRetiredPagesPendingStatus` |
| `ecc.dram_encryption` | `nvmlDeviceGetDramEncryptionMode`, `nvmlDeviceSetDramEncryptionMode` |
| `bank_remapper` | `nvmlDeviceGetBankRemapperStatus_v1` and field IDs 303–307, on Rubin and later |
| `api_restrictions` | `nvmlDeviceGetAPIRestriction`, `nvmlDeviceSetAPIRestriction` |
| `thermal.temperature_memory_c` | `nvmlDeviceGetTemperatureThreshold` for the memory maximum |
| `thermal.target_temperature_c` | `nvmlDeviceGetTemperatureThreshold` for the acoustic thresholds (the target temperature and its range), `nvmlDeviceSetTemperatureThreshold` |
| `sparse_operation_mode` | Sparse operation mode through the internal export table |
| none | `nvmlDeviceGetTemperatureThreshold` for the GPS threshold |

An explicit `target_temperature_c: 0` declares the acoustic target, just as a
nonzero value does. The current acoustic threshold returns the configured
target for `not_supported` profiles. Legacy profiles retain the max-operating
temperature even when a target is configured. A target written through
`nvidia-smi -gtt` is reported on both.
`sparse_operation_mode: false` declares a supported, disabled mode; `true`
enables it. A missing sparse mode returns `NOT_SUPPORTED` in strict profiles
and the previous disabled response in legacy profiles. Per-device values
override defaults, including explicit zero and false; a per-device thermal
block replaces the default thermal block in full.

With `accounting` disabled, `nvmlDeviceGetAccountingPids` lists no processes
and `nvmlDeviceGetAccountingStats` answers `NOT_FOUND`, instead of
`NOT_SUPPORTED`.

### NVLink telemetry on a 615 driver

A `615` or newer driver reports NVLink counters through field values only. As
on a real 615 tray, these answer `NOT_SUPPORTED` for every link:

- `nvmlDeviceGetNvLinkErrorCounter` and `nvmlDeviceGetNvLinkUtilizationCounter`
- the per-link speed fields (`NVML_FI_DEV_NVLINK_SPEED_MBPS_L0`–`L11` and
  `_COMMON`, ids 84–90 and 132–137)
- the data-link error fields (`NVML_FI_DEV_NVLINK_ERROR_DL_REPLAY`, `_RECOVERY`,
  `_CRC`, ids 161–163)

The NVLink5 counter fields (`NVML_FI_DEV_NVLINK_COUNT_*`) keep answering. They
are what `nvidia-smi nvlink -e` reads, and where an
[NVLink error injection](#nvlink-error-injection-per-device) shows.

Unlike `system.absent_features` above, this follows the driver version, not the
profile: which calls exist is the driver's. Any profile run on a `615` driver
answers this way, `gb300` with `driverVersion: 615.71.09` included, and older
drivers keep answering the getters and fields.

### Drain, removal and exclusion

These model what the driver does with a GPU rather than the GPU itself: taking
a GPU out of service while the driver stays loaded, and a GPU the driver was
told never to manage. NVML addresses all of them by PCI address
(domain, bus and device; the function is ignored), and a GPU that matches none
returns `NVML_ERROR_INVALID_ARGUMENT`.

**Exclusion** is configuration. A device marked `excluded`, the equivalent of
listing it in the kernel module's `NVreg_ExcludedGpus`, is never enumerated:
the remaining GPUs are numbered as if it were absent. It is reported only by
`nvmlGetExcludedDeviceCount` and `nvmlGetExcludedDeviceInfoByIndex`, with its
PCI address and UUID, which is what `nvidia-smi -B` lists. Set it per device,
typically in a [per-device override](#per-device-overrides), or at runtime with
`nvml-mock-ctl set --gpu 3 excluded=true`:

```yaml
devices:
  - index: 3
    excluded: true
```

**Drain and removal** are runtime state, set by a consumer through NVML and
recorded in the [runtime override document](nvml-mock-ctl.md) as the
`draining` and `removed` fields. Like a power cap, they are visible to every
process on the node and hold until a reset clears them (`nvml-mock-ctl reset`).
The bundled `nvidia-smi` has no drain subcommand, so to drain a GPU without
writing an NVML client, set the field directly:
`nvml-mock-ctl set --gpu 1 draining=true`.

| Call | Effect | Refused with `NVML_ERROR_IN_USE` when |
|------|--------|---------------------------------------|
| `nvmlDeviceModifyDrainState` | Marks the GPU draining, or clears the mark. A process that initialises afterwards does not enumerate a draining GPU; processes that already see it keep it. | Draining a GPU in persistence mode — run `nvidia-smi -pm 0` first |
| `nvmlDeviceQueryDrainState` | Reports whether the GPU is draining. | — |
| `nvmlDeviceRemoveGpu` | Detaches the GPU from the driver. Every process stops enumerating it, the calling one included, and the rest are renumbered. The calling process's handles to the GPU, its MIG devices and instances return `NVML_ERROR_INVALID_ARGUMENT` from then on. | The GPU is in persistence mode, or the device has configured `processes` |
| `nvmlDeviceDiscoverGpus` | Re-attaches removed GPUs: all of them when domain, bus and device are zero, otherwise the one at that address. As in NVML, the `busId` string is not read. A rediscovered GPU is no longer draining. | — |

!!! note
    A process that is already running sees a removal or rediscovery made by
    another process only once it next calls `nvmlInit`. The process that made
    the change sees it immediately.

### MIG

```yaml
device_defaults:
  mig:
    mode_current: "disabled"
    mode_pending: "disabled"
    max_gpu_instances: 7
```

Those three keys are the whole of `device_defaults.mig`, and they are all a
profile needs to describe what the silicon can do. The board's partition
table, where that table lives, and the two ways to declare a layout have a
page of their own: [MIG](mig.md).

### Virtualization

```yaml
device_defaults:
  virtualization:
    mode: "none"                    # none, passthrough, vgpu, host_vgpu
    host_vgpu_mode: "N/A"           # host_vgpu only: sriov, non_sriov
```

`vgpu` and `host_vgpu` simulate the two sides of NVIDIA vGPU and take a
`virtualization.vgpu` block; its fields, defaults and validation are on a page
of their own: [vGPU](vgpu.md).

`nvmlDeviceSetVirtualizationMode` records `mode` in the
[runtime override document](#static--held-until-the-config-changes) and leaves
the rest of the block alone. It accepts the following modes:

| Target mode | Accepted when |
|---|---|
| `none`, `passthrough` | Always, except on a vGPU guest |
| `host_vgpu` | The block declares vGPU types and a `host_vgpu_mode`, and MIG is disabled |
| `vgpu`, host vSGA | Never: `NOT_SUPPORTED` |

A vGPU guest cannot change the mode its hypervisor gave it and gets
`NVML_ERROR_NO_PERMISSION`.

### InfoROM

```yaml
device_defaults:
  inforom:
    image_version: "G500.0212.00.02"
    oem_object: "2.0"
    ecc_object: "6.16"
    pwr_object: "1.0"
```

### Accounting

Per-process accounting is what `nvidia-smi --query-accounted-apps` and DCGM's
job statistics read. With `mode: "enabled"` the buffer holds a record for every
configured [process](#processes) still running, plus the `terminated` records
you declare for processes that have already exited:

```yaml
device_defaults:
  accounting:
    mode: "enabled"                   # enabled, disabled
    buffer_size: 4000                 # records kept; the oldest drop first
    terminated:                       # oldest first
      - pid: 3131
        gpu_util: 62                  # lifetime GPU utilization %
        mem_util: 31                  # lifetime memory utilization %
        max_memory_mib: 1024
        time_ms: 120000               # how long it ran
```

A running process's record takes its utilization and memory from its
`processes` entry and reports a run time of 0, as NVML does until a process
exits. Every process counts as started when the driver loaded. If a PID appears
twice, the later record wins, which matches NVML reusing a PID after the first
process exited.

With accounting disabled, and on a GPU with MIG enabled, the accounting queries
return `NVML_ERROR_NOT_SUPPORTED`. A PID with no record returns
`NVML_ERROR_NOT_FOUND`. `nvmlDeviceGetAccountingStats_v2` needs a configured
driver of `600` or newer.

`nvidia-smi -am` (`nvmlDeviceSetAccountingMode`) and `nvidia-smi -caa`
(`nvmlDeviceClearAccountingPids`) are recorded in the
[runtime override document](nvml-mock-ctl.md), like a power cap. Clearing
drops the terminated records and keeps the running ones. Disabling accounting
drops the terminated records too, so they do not come back when it is enabled
again. Both calls are refused on a GPU with MIG enabled.

### Encoder/Decoder

```yaml
device_defaults:
  encoder_stats:
    session_count: 0
    average_fps: 0
    average_latency_us: 0

  fbc_stats:
    session_count: 0
    average_fps: 0
    average_latency_us: 0
```

`session_count` also decides how many sessions `nvmlDeviceGetEncoderSessions`
and `nvmlDeviceGetFBCSessions` list. Each session reports the configured
`average_fps` and `average_latency_us` and is assigned to the configured
[processes](#processes) in turn; with no processes, the sessions report pid 0.
`nvmlDeviceGetEncoderUtilization` reports `utilization.encoder`, which
mokka-capture records from the real node. When that is 0, it reports the sum of
the processes' `enc_util` instead, so a profile can model the load process by
process; an explicit 0 alongside processes with `enc_util` therefore reads as
their sum. Either is capped at 100. `nvmlDeviceGetEncoderCapacity` reports what
is left of 100 for every codec, so the two always add up to 100.

### Board and operation mode

```yaml
device_defaults:
  gpu_operation_mode:
    current: "all_on"               # all_on, compute, low_dp
    pending: "all_on"               # defaults to current
```

`gpu_operation_mode` is what `nvmlDeviceGetGpuOperationMode` reports; an
unknown value is rejected when the profile loads. `nvidia-smi --gom`
(`nvmlDeviceSetGpuOperationMode`) records `pending` in the
[runtime override document](#static--held-until-the-config-changes) and leaves
`current` alone. A GPU reset with
[`nvidia-smi -r`](nvml-mock-ctl.md#reset-via-nvidia-smi) makes it current, as a
reboot does on hardware.

```yaml
devices:
  - index: 0
    board_id: "0x4100"              # quoted, 0x and up to 8 hex digits
  - index: 1
    board_id: "0x4100"              # same board as GPU 0
```

`board_id` is what `nvmlDeviceGetBoardId` reports. Without it the board ID is
derived from the GPU's PCI address, so every GPU is a board of its own. GPUs
that share a `board_id` sit on one board, as the GPUs of a dual-GPU card do:
`nvmlDeviceOnSameBoard` reports 1 for them and `nvmlDeviceGetMultiGpuBoard`
reports 1 for each. A board ID wider than 32 bits is rejected when the profile
loads, and so is one equal to the board ID another GPU derives from its PCI
address, which would put that GPU on a board its profile does not declare. The CPER log and system events still name each GPU by its own
PCI-derived ID.

### Processes

`processes` drive the running-process queries, `nvmlDeviceGetProcessUtilization`,
`nvmlDeviceGetProcessesUtilizationInfo`, the running records in
[accounting](#accounting) and the memory used against a cgroup's
[memory limit](#memory-limits). The utilization fields
(`sm_util`/`mem_util`/`enc_util`/`dec_util`, all percent) are reported for every
process, whatever its type.

`type` decides which running-process query reports the process:

| `type` | Reported by |
|--------|-------------|
| `C` (or omitted) | `nvmlDeviceGetComputeRunningProcesses` |
| `G` | `nvmlDeviceGetGraphicsRunningProcesses` |
| `M` | `nvmlDeviceGetMPSComputeRunningProcesses` only |

An `M` process is an MPS client. Under MPS (Multi-Process Service) a client's
work runs in the MPS server's context, so NVML lists the server among the
compute processes and the client only in the MPS list. To model an MPS node,
declare the server as a `C` process named `nvidia-cuda-mps-server` and its
clients as `M`. `nvmlDeviceGetRunningProcessDetailList` returns the same
processes as the query for its mode, or all of them for
`NVML_PROCESS_MODE_ALL`. The mock does not run an MPS daemon.

They also show up in `nvidia-smi`: the default table's Processes box, `-q`, and
`--query-compute-apps`. Two caveats there — `nvidia-smi` labels every row `M+C+G`
regardless of `type`, because the call it enumerates processes through carries no
type field, and `nvidia-smi pmon` uses a different entry point that the mock does
not implement, so it lists nothing.

```yaml
device_defaults:
  processes:
    - pid: 1234
      type: "C"                       # C=compute, G=graphics
      name: "python"
      used_memory_mib: 1024
      sm_util: 75                     # SM (compute) utilization %
      mem_util: 40                    # memory-bandwidth utilization %
      cgroup: /sys/fs/cgroup/kubepods.slice/pod-a/ctr-1   # charged to this cgroup's memory limit
    - pid: 5678
      type: "G"
      name: "ffmpeg"
      used_memory_mib: 512
      enc_util: 60                    # encoder utilization %
      dec_util: 30                    # decoder utilization %
    - pid: 9012
      type: "M"                       # MPS client
      name: "train.py"
      used_memory_mib: 4096
```

## Per-Device Overrides

Override any property for specific devices:

```yaml
devices:
  - index: 0
    uuid: "GPU-12345678-1234-1234-1234-123456780000"
    minor_number: 0
    pci:
      bus_id: "0000:07:00.0"
    # Override thermal for this device only
    thermal:
      temperature_gpu_c: 35

  - index: 1
    uuid: "GPU-12345678-1234-1234-1234-123456780001"
    minor_number: 1
    pci:
      bus_id: "0000:0F:00.0"
    thermal:
      temperature_gpu_c: 37
```

`index` is the NVML enumeration position and the key the override matches on.
`minor_number` is the `N` in `/dev/nvidia<N>`, which the agent stages and both
CDI specs point at. It defaults to the index — the numbering a driver produces
when it probes in PCI enumeration order — so set it only to describe a node
where the two differ.

Minor numbers are a permutation of the device indices: remapping one device
means remapping whichever device held the minor it took. A profile that leaves
two devices on the same minor is rejected, defaults included, as is a minor
outside 0-254 (255 is `nvidiactl`).

## NVLink Configuration

```yaml
nvlink:
  version: 4
  links_per_gpu: 18
  bandwidth_per_link_mbps: 26562
  c2c_enabled: false
  multi_node: false
  nvle_enabled: false                # see bandwidth mode, low power and NVLE
  bw_mode:                           # see bandwidth mode, low power and NVLE
    scope: system
  links:
    - link: 0
      state: "active"
      remote_device_type: "GPU"
      remote_pci_bus_id: "0000:0F:00.0"
  switches:                          # see NVSwitches below
    - bdf: "0000:05:00.0"
      uuid: "NVSwitch-H100-0000-0000-0000-000000000000"
      device_id: 0x22A310DE
```

`c2c_enabled` is node-level and drives the `GPU C2C Mode` row of `nvidia-smi -q`
on every attached GPU: `true` reports `Enabled`, while `false` or an absent key
reports `N/A` — never `Disabled`, because NVML answers
`NVML_ERROR_NOT_SUPPORTED`, the correct reading for a board with no NVLink-C2C
link to a host CPU. Only `gb200`, `gb300` and `vrnvl72` enable it. This is the only key that
drives the row: `device_defaults.features.nvlink_c2c` is descriptive metadata and
is not read.

`multi_node` marks a board whose NVLink domain spans nodes, as in a rack-scale
NVLink system, as opposed to an NVLink fabric that stays on one baseboard, such
as HGX H100 or B200. Of the shipped profiles, `gb200`, `gb300` and `vrnvl72`
set it.

On every profile the node agent stages the IMEX capability surface a loaded
NVIDIA kernel module registers on any node, which the DRA driver's ComputeDomain
kubelet plugin reads at startup: a substitute `/proc/devices` entry and the
`fabric-imex-mgmt` capability file. On a `multi_node` board it also stages the
`channel0` device node, as a driver loaded with `NVreg_CreateImexChannel0=1`
creates it, and the IMEX node software. The chart's `imex.deviceNumbers` values
set the device majors; a major the node's kernel already gives to another driver
is replaced by a free one from 384 to 511. A node whose surface cannot be
staged stays ready without IMEX, and the node agent logs why.

### Bandwidth mode, low power and NVLE

Three optional node-level keys sit here. `h100`, `b200`, `gb200` and `gb300`
declare `bw_mode`, and `gb300` also declares `firmware`; an omitted key reports
the default below:

```yaml
nvlink:
  nvle_enabled: true                 # default false; the NVLE: row of `nvidia-smi nvlink --info`
  bw_mode:                           # default: none; every bandwidth-mode call answers NOT_SUPPORTED
    scope: device                    # system or device
    supported: [0, 1, 2, 3, 4]       # default: all five
    mode: 0                          # default: the best supported mode
  firmware:                          # default: none, which renders as N/A
    mse: "15:3:0"
```

NVLink Reduced Bandwidth Mode comes as two independent NVML function families,
and a real board answers on one and declines the other. `bw_mode.scope` picks
the one that answers; the other returns `NVML_ERROR_NOT_SUPPORTED`. A `scope`
that names neither is warned about and treated as an absent block.

| | `scope: system` | `scope: device` |
|---|---|---|
| NVML | `nvmlSystemGetNvlinkBwMode`, `nvmlSystemSetNvlinkBwMode` | `nvmlDeviceGetNvlinkBwMode`, `nvmlDeviceSetNvlinkBwMode`, `nvmlDeviceGetNvlinkSupportedBwModes` |
| `nvidia-smi` | `nvlink -gBwMode`, `nvlink -sBwMode` | no flag reaches it — NVML callers only |
| Shipped profiles | `h100` | `b200`, `gb200`, `gb300`, `vrnvl72` |

Either way, `supported` is the set the setter accepts, and the reported mode is
the last value a setter recorded, else `mode`, else the best supported mode.

!!! note "Choosing a scope for a new profile"
    The NVML reference documents the node-wide family for Hopper or newer and
    the per-device family for Blackwell or newer. The `nvidia-smi` manual,
    however, marks `-gBwMode` and `-sBwMode` deprecated for Blackwell, and a
    real GB300 answers `-gBwMode` with `Getting nvlink bandwidth mode is not
    supported`. A Hopper board therefore takes `system`, a Blackwell board
    `device`, and a board before Hopper omits the block. On a `device` profile
    the mode is visible to NVML callers only.

The `nvidia-smi` manual documents the five mode names and what each does, but
nothing states which index the NVML calls carry for a name. The mapping below
was established against the `nvidia-smi` the mock image bundles, and the set
stops at four because a sixth value would index past its name table.

| Value | Name | Effect |
|---|---|---|
| 0 | `FULL` | all links at maximum bandwidth |
| 1 | `OFF` | NVLink unused; GPU-to-GPU traffic inside the node goes over PCIe instead |
| 2 | `MIN` | minimum speed |
| 3 | `HALF` | about half of `FULL` |
| 4 | `3QUARTER` | about 75% of `FULL` |

A `supported` value above 4 is accepted, since the indices are the driver's and
a later one may define more. With `scope: system` it has no name to print, and
the profile is warned about it; with `scope: device` no `nvidia-smi` flag shows
it, so it is not (`vrnvl72` lists the tray's 0, 4, ... 36). A `mode` outside the effective `supported` set is ignored with
a warning and the best supported mode is reported instead —
`nvmlDeviceSetNvlinkBwMode` answers `NVML_ERROR_INVALID_ARGUMENT` for that very
value, so honouring it would have the getter hand out a mode the setter refuses.

`mode` is an initial value only. Both setters record into the config override
document rather than into process memory, so a mode set by one process is read
by every other process on the node and outlives the writer. A node-wide write
also clears the per-device records, which would otherwise outrank it. Inspect
either with [`nvml-mock-ctl status`](nvml-mock-ctl.md#status--inspect-active-overrides).

On `architecture: rubin`, a `scope: device` profile that also sets `fabric`
answers `nvmlDeviceSetNvlinkBwModeAsync_v1` as well. It accepts the same modes
as `nvmlDeviceSetNvlinkBwMode` and records the new mode at once. For the next
two seconds, `nvmlDeviceGetGpuFabricInfo`, `nvmlDeviceGetGpuFabricInfoV` and
`nvmlDeviceGetGpuFabricInfo_v4` report `NVML_GPU_FABRIC_STATE_IN_PROGRESS`
instead of `COMPLETED`, so a caller that polls for completion sees the
transition. A synchronous `nvmlDeviceSetNvlinkBwMode` in that window ends the
transition at once, since that call returns only after the mode has changed.
The call reports an
`asyncPollTimeoutMs` of 5000. Earlier architectures answer
`NVML_ERROR_NOT_SUPPORTED`.

Rubin boards with NVLink also answer `nvmlDeviceGetNvLinkTelemetrySamples_v1`.
Each requested link returns up to 32 raw TX or RX throughput samples, oldest
first and 100 ms apart, ending at the moment of the call. The newest sample
therefore equals the `NVML_FI_DEV_NVLINK_THROUGHPUT_RAW_TX` or `_RX` field
value read at the same time. A `sampleCount` of
0 asks for the supported depth (32). A link that is not up returns
`NVML_ERROR_NOT_SUPPORTED` in its own slot. Earlier architectures answer
`NVML_ERROR_NOT_SUPPORTED`.

Both calls need a configured driver of `600` or newer. Of the shipped profiles,
`vrnvl72` answers both.

`firmware` fills the `Firmware Version:` rows that `nvlink --info` prints under
`NVLE:`. Each value is `major:minor:subMinor` — the form `nvidia-smi` prints —
so a line read off real hardware transfers to a profile unchanged:

```yaml
nvlink:
  firmware:
    mse: "15:3:0"
    netir: "36:2014:4784"
    netir_uphy: "7:0:0"
    netir_cln: "0:10:0"
    netir_dln: "0:10:0"
```

The five keys are the microcontrollers NVML defines a ucode type for
(`NVML_NVLINK_FIRMWARE_UCODE_TYPE_MSE` through `..._NETIR_DLN`), and
`nvidia-smi` renders them in that order whatever order the profile lists it in.
A sixth is not expressible, which is deliberate: `nvidia-smi` abandons the
whole `--info` render on a ucode type it cannot label. Omit a key and
its row is left out; omit the block and the table is empty, which `nvidia-smi`
renders as `Firmware Version: N/A`. A value that is not three unsigned
colon-separated parts is dropped with a warning rather than failing the load.
`gb300` ships the set above, read off a GB300 NVL; no other profile declares
one.

The two remaining surfaces follow what the profile declares, so a board without
the hardware declines instead of answering:

| Surface | Requirement |
|---|---|
| `nvlink -gLowPwrInfo`, `-sLowPwrThres` | A GPU with an active NVLink. The threshold is `1`-`1023`, or `0xFFFFFFFF` to restore the driver default |
| the `NVLE:` and `Firmware Version:` rows of `nvlink --info` | Driver 580 or newer, on a board that has NVLink (`links_per_gpu`). Below 580 the function itself is absent, so `nvidia-smi` reports `Function Not Found` rather than an unsupported device. There is no architecture floor: a Hopper board prints the rows too, with NVLE off and no firmware |

### NVLE bring-up and the remap table

NVLink encryption (NVLE) encrypts the traffic between GPUs of an NVLink domain.
Before a GPU carries any, a bring-up service sets it up: it reads every GPU's
Address Lookup ID (ALID) and opaque private info, sets an encryption key up for
each pair of GPUs, locks the NVLink remap table so the Multi-Socket Engine
(MSE) can no longer change it, and marks the GPU NVLE-ready. The mock keeps the
state that sequence leaves behind. It holds no keys and encrypts nothing.

| Call | Answer |
|---|---|
| `nvmlDeviceGetNvLinkInfo_v3` | The `nvmlDeviceGetNvLinkInfo` answer, plus `isNvleReady` |
| `nvmlDeviceSetNvlinkNvleReady_v1` | Records the GPU's ready flag |
| `nvmlDeviceGetNvlinkNvlePrivateInfo_v1` | A 68-byte blob derived from the GPU's ALID and UUID, the same in every process |
| `nvmlDeviceSetupNvlinkNvleEncryptionKey_v1` | Records that a key exists between this GPU and the remote ALID |
| `nvmlDeviceGetNvlinkRemapTableInfo_v1` | The GPU's ALID and one placeholder FLA and GPA address per ALID of the domain |
| `nvmlDeviceLockNvlinkRemapTable_v1` | Locks the table and reports it locked; locking is never disabled |

`nvmlDeviceGetNvLinkInfo_v3` answers wherever `nvmlDeviceGetNvLinkInfo` does,
and a GPU with NVLE off is never ready. The other five need NVLE on and answer
`NVML_ERROR_NOT_SUPPORTED` otherwise. NVLE is on when the GPU has NVLink,
`nvlink.nvle_enabled` is `true`, and
[Confidential Computing](#confidential-computing) runs with
`multi_gpu_mode: nvle`:

```yaml
nvlink:
  nvle_enabled: true
confidential_compute:
  mode: "on"
  multi_gpu_mode: nvle
```

All six calls need a configured driver of `620` or newer; below it they answer
`FUNCTION_NOT_FOUND`. No shipped profile declares one, so set the chart's
`driverVersion` or the profile's `system.driver_version`.

The NVLink domain is the node's clique: every node the
[topology](#default-and-admin-created-partitions) lists in the same clique on a
`multi_node` board (`nvlink.multi_node: true`), or the node alone otherwise. Each node gets a block of 8 ALIDs, in
the order the clique lists its nodes, and a GPU's ALID is its node's first ALID
plus its GPU index. Every node derives the same ALIDs without asking the others,
even when nodes carry different GPU counts; a node with fewer than 8 GPUs leaves
the rest of its block unused. The remap table has one entry per ALID of the
domain, 8 per node. It holds at most 4096 entries, so on a clique of more than
512 nodes the five NVLE calls answer `NVML_ERROR_NOT_SUPPORTED` and the engine
logs a warning.

The key setup refuses with `NVML_ERROR_INVALID_ARGUMENT` unless the local ALID
and private info are this GPU's and the remote ALID is another GPU of the
domain. A remote GPU on the same node must pass its exact private info. One on
another node must pass a 68-byte blob that begins with its ALID, because this
node cannot derive the rest.

The ready flag, the lock and the key peers are per GPU, and recorded in the
runtime override document as `nvlink_nvle_ready`, `nvlink_remap_table_locked`
and `nvlink_nvle_key_peers`. Every process on the node reads them back, and a
GPU reset (`nvidia-smi -r`, or `nvml-mock-ctl reset`) clears them. A mock with
nowhere to record a write refuses it with `NVML_ERROR_NO_PERMISSION`.

### NVSwitches

`switches:` lists the NVSwitches on the node. They are modelled as NVLink remote
endpoints: declaring them (with `links_per_gpu > 0` and no explicit per-device
`links:`) is what makes the engine fan each GPU's links across them, which is
what `nvidia-smi topo -m` renders as `NV<links_per_gpu>` between every GPU pair.
NVML offers no per-switch API, so the `nvmlUnit*` chassis calls stay stubbed, as
they are on real DGX/HGX nodes.

```yaml
nvlink:
  switches:
    - bdf: "0000:05:00.0"
      uuid: "NVSwitch-H100-0000-0000-0000-000000000000"
      device_id: 0x22A310DE         # 10de:22a3 GH100 [H100 NVSwitch]
```

`device_id` is the packed `(device << 16) | vendor` word, the same form
`device_defaults.pci.device_id` takes for a GPU. It is optional, and it decides
whether the node can see the switch over PCIe at all:

| `device_id` | Meaning | Profiles |
|---|---|---|
| set | Baseboard switch on the node's PCIe bus. Rendered into the PCI tree as a bridge, so `lspci` lists it beside the GPUs — see [NVSwitches on the PCI bus](helm-chart.md#nvswitches-on-the-pci-bus). `nvmlDeviceGetNvLinkRemotePciInfo` reports the switch's BDF, and auto-expanded switch links assign a distinct `remote_port` (NVML field 146) per link. | `a100`, `h100` |
| unset | NVLink endpoint only. The node never enumerates it, which is how a rack-scale switch tray presents. `nvmlDeviceGetNvLinkRemotePciInfo` reports `FFFFFFFF:FF:FF.0` and the remote link id is `0`. | `gb200`, `gb300` |

When authoring explicit per-device `links:` or `device_links[].links` entries
instead of auto-expansion, an optional `remote_port` integer sets the far-end
link id reported by NVML field 146 (`nvidia-smi nvlink -R`); omitting it
reports port `0` on every link.

### NVLink error injection (per device)

A device can be given a rising NVLink DL error rate on its switch links, so its
uplinks report climbing replay/recovery/CRC errors — the GPU-side signal DCGM's
`DCGM_HEALTH_WATCH_NVLINK` reads (→ `DCGM_FR_NVLINK_*`). Set it in a device
override, or at runtime with [`nvml-mock-ctl nvlink-error`](nvml-mock-ctl.md#nvlink-error--inject-nvlink-dl-errors-on-switch-links):

```yaml
devices:
  - index: 0
    nvlink_error:
      rate: 250        # errors/second added on top of the healthy baseline
      links: [0, 1, 2] # optional; omit to inject on all active links
```

The count accrues monotonically off the shared counter epoch (same model as
`nvlink.defaults.error_rate`); `rate: 0` (or omitting the block) is healthy. On
a `615` or newer driver it shows only in the NVLink5 counter fields (see
[NVLink telemetry on a 615 driver](#nvlink-telemetry-on-a-615-driver)). This
is deliberately *not* an "NVSwitch entity health" knob — DCGM's NVSwitch/SXID
health is NSCQ/kernel-log sourced and cannot be driven from a `libnvidia-ml.so`
mock.

## Fabric Health

`fabric:` describes the GPU's NVLink fabric attachment — the identity fields
(`cluster_uuid`, `clique_id`, `state`) plus the health `nvidia-smi -q` renders
under `Fabric` → `Health`. A `fabric:` block with no health keys means a healthy
fabric, so the shipped Grace-Blackwell profiles report `Summary: Healthy` and
`Bandwidth: Full` without configuring anything:

```yaml
device_defaults:
  fabric:
    cluster_uuid: "00000000-0000-0000-0000-000000000001"
    clique_id: 0
    state: "auto"      # couple registration to fake fabricmanager readiness
```

Fault a single condition by naming it. Every other condition stays healthy, so a
consumer sees exactly the fault you configured:

```yaml
devices:
  - index: 3
    fabric:
      health:
        route_unhealthy: true
```

| `health:` key | `nvidia-smi -q` row | values |
| ------------- | ------------------- | ------ |
| `degraded_bandwidth` | `Bandwidth` | `false` → `Full`, `true` → `Degraded` |
| `route_recovery` | `Route Recovery in progress` | `false` / `true` |
| `route_unhealthy` | `Route Unhealthy` | `false` / `true` |
| `access_timeout_recovery` | `Access Timeout Recovery` | `false` / `true` |
| `incorrect_configuration` | `Incorrect Configuration` | `none` (default), `no_partition`, `insufficient_nvlinks`, `incompatible_gpu_fw`, `invalid_location`, `incorrect_sysguid`, `incorrect_chassis_sn`, `gpu_state_invalid` |

### Health summary

The `Summary` row is derived from the conditions above, so an injected fault
moves it: all clear → `Healthy`, degraded bandwidth alone → `Limited Capacity`,
any other fault → `Unhealthy`. Pin it with `health_summary` when you need a
summary that disagrees with the conditions (a driver that reports a fault
without classifying it, say):

```yaml
fabric:
  health_summary: "limited_capacity"   # healthy | unhealthy | limited_capacity
                                       # | not_supported | auto (default)
```

`not_supported` reproduces the pre-#677 rendering: `nvidia-smi` treats an
unreported summary as "no health data" and prints `N/A` for the whole `Health`
block.

### Raw `health_mask`

`health_mask` sets the NVML v2/v3 health bitmask directly, for encodings the
`health:` keys cannot express. It replaces the derived mask wholesale, and the
summary is derived from it:

```yaml
fabric:
  health_mask: 0x1aa    # what `health:` with everything clear produces
```

An explicit `health_mask: 0` means "the driver reported no health at all" and
renders the whole block as `N/A` — that is why the shipped profiles no longer
set it.

### `Partition Assigned`

The mock reports this field as `NOT_SUPPORTED`, which is what a real GB300 tray
in a healthy rack reports (the driver does not answer it). Whether the row
appears at all is up to the `nvidia-smi` build: 580.173.02 prints
`Partition Assigned : N/A`, while the 580.65.06 binary the mock image runs for
580 profiles has no such label and omits the row for every mask value.

Fabric health can also be degraded and restored at runtime with
[`nvml-mock-ctl fabric-health`](nvml-mock-ctl.md#fabric-health--degrade-nvlink-fabric-health),
without restarting the consumer.

## Fabric Cliques

`nvmlDeviceGetGpuFabricInfo_v4` replaces the single clique ID of the earlier
fabric structs with a list of cliques, one per fabric operation type. The mock
builds the list from the profile's `architecture`, and every clique in it
carries `clique_id`. A consumer therefore reads the same clique from the v4
struct as from `nvmlDeviceGetGpuFabricInfoV`.

The call exists from driver `615`. On an older driver it answers
`FUNCTION_NOT_FOUND`, because that driver's library has no such symbol, and a
consumer falls back to `nvmlDeviceGetGpuFabricInfoV`. Of the shipped profiles
only `vrnvl72` declares a `615` driver; run another one with
`driverVersion: 615.71.09` to read its cliques.

| Clique type | Reported on | `cliques:` type |
| ----------- | ----------- | --------------- |
| Unicast Pointer | every GPU with a `fabric:` block | none: always `clique_id` |
| Multicast Pointer | Hopper and newer | `multicast_pointer` |
| Unicast Logical Endpoint | Blackwell and newer | `unicast_logical_endpoint` |
| Multicast Logical Endpoint | Blackwell and newer | `multicast_logical_endpoint` |

### Default and admin-created partitions

A clique is an NVLink partition. Fabric Manager keeps the GPUs of a rack in a
default partition until an administrator creates partitions of their own. Mokka
configures the two in different places:

| Partition | Configured in | Reported by |
| --------- | ------------- | ----------- |
| Default | the profile's `fabric.clique_id` and `fabric.cliques` | a node that no topology names |
| Admin-created | the chart's [`topology.domains`](helm-chart-values.md) | the nodes a clique of the topology lists |

The profile therefore describes a rack nobody has partitioned. `clique_id` is
the ID of its default partition, and `cliques` lists the clique types that carry
another ID there. A Vera Rubin NVL72 tray reports its logical-endpoint cliques
under another ID than its pointer cliques, and the `vrnvl72` profile reproduces
that:

```yaml
device_defaults:
  fabric:
    clique_id: 65534    # default partition: every type not listed below
    cliques:            # default partition: the types with another ID
      - type: unicast_logical_endpoint
        id: 32766
      - type: multicast_logical_endpoint
        id: 32766
```

A topology takes precedence over the profile, as an admin-created partition
replaces the default one. It gives a node a single clique ID, so every clique
type on that node reports that ID and the profile's `cliques` do not apply. A
node the topology leaves out keeps the profile's default partition.

### The `cliques` list

The entries of a type replace its default. A type can be listed several times,
and on an architecture that does not report it by default. The library reports
the cliques sorted by type and then by ID, as NVML does.

A GPU reports at most 64 cliques. That count includes the unicast-pointer clique
and the default of every type `cliques` leaves out, and a profile that exceeds
it is rejected. So is a profile that lists `unicast_pointer`, because that
clique is the one `clique_id` sets for every struct version.

`nvidia-smi -q` from a 615 driver renders the list under `Fabric` → `Cliques`;
the 580 binary does not know the block.

## Confidential Computing

Confidential Computing (CC, called CoCo in the mock's code and runtime keys)
keeps a tenant's data unreadable to the host: GPU memory sits behind hardware
firewalls, and data crossing PCIe is encrypted. It is one setting per host (a
server, or a compute tray in a rack-scale system such as GB200 NVL72), covering
every GPU in it, so a profile describes it once, in a top-level
`confidential_compute` block, rather than per device:

```yaml
confidential_compute:
  mode: "on"                          # off (default), on, devtools
  multi_gpu_mode: none                # none (default), protected_pcie, nvle
  cpu_caps: none                      # none (default), amd_sev, intel_tdx, amd_sev_snp, amd_snp_vtom
  key_rotation_attacker_advantage: 60 # 50..65
  unprotected_mem_kib: 0              # unprotected size every GPU reports with CC on
```

With the chart, non-empty `gpu.confidentialCompute` fields (`mode`,
`multiGpuMode` and `cpuCaps`) overlay the profile's block.
Omitted fields retain the profile's values; the node agent refuses the config
when a GPU cannot honour it.

A node is CC capable when every GPU is Hopper or newer. The loader refuses
`mode` other than `off` or a `multi_gpu_mode` other than `none` on a node that
is not. Protected PCIe requires Hopper and `mode: off`; it cannot run with
CC `on` or `devtools`. NVLE requires Blackwell or newer and CC `on` or
`devtools`: on Blackwell it is part of the CC feature, set with the CC mode,
where Protected PCIe is a separate setting that switches CC off. The loader also refuses an attacker advantage outside 50..65 and an
unprotected size larger than a GPU's framebuffer. With NVLE, the GPUs also answer
the [NVLE bring-up calls](#nvle-bring-up-and-the-remap-table).

`nvidia-smi conf-compute` is in the 615 `nvidia-smi` the image bundles, not in
the 580.65.06 one the shipped profiles run. To drive it, put the node on a 615
driver with the chart's `driverVersion: "615.71.09"` (or the profile's
`system.driver_version`); the NVML calls answer on 580 as well.

| `nvidia-smi conf-compute` | Not capable (A100, L40S, T4) | Capable, CC off | Capable, CC on |
|---|---|---|---|
| `-gg` GPU capabilities | none | `CC Capable` | `CC Capable` |
| `-f` CC status, `-e`, `-d`, `-mgm` | `OFF` | `OFF`, environment unavailable | configured values; environment production, or simulation with `devtools` |
| `-grs` / `-srs` ready state | not supported | `not-ready` / refused, unless Protected PCIe | read and write |
| `-gkr` / `-skr` key rotation threshold | not supported | not supported | read and write |
| `-gm` / `-sm` memory split | `0` / refused | `0` / refused | the profile's split, the whole framebuffer protected by default / accepted, changes nothing |

nvidia-smi prints "No CC capable devices found" on a node whose GPUs predate
Ampere, such as T4.

**Protected PCIe.** `mode: off` with `multi_gpu_mode: protected_pcie` on
Hopper models a node that protects traffic between GPUs without the CC feature: `-f` reads `OFF`,
`-mgm` reports the mode, and the ready state starts `not-ready` and is read and
written as with CC on. Key rotation and the memory split require the CC feature.

**Ready state at boot.** The driver decides it, not the profile: `devtools`
accepts work from boot, except with `multi_gpu_mode: nvle`, whose multi-GPU
setup has to finish first. CC `on` starts not ready, so a tenant cannot skip
attestation, and so does a node protecting multi-GPU traffic with CC off.
`-srs` (`nvmlSystemSetConfComputeGpusReadyState`) moves it from there. The CC
environment follows the mode the same way: unavailable while the CC feature is
off, production with CC `on`, and simulation with `devtools`.

**Revocation.** From driver 550, leaving the ready state is one-way: `-srs 0`
on ready GPUs revokes CC work until the driver reloads. The ready state then
reads `not-ready`, every later `-srs` fails with "Invalid Argument", and the
threshold stays refused. `-srs 0` on GPUs that are not ready
changes nothing. `nvml-mock-ctl reset --gpu all` stands in for the driver
reload. Older drivers move the ready state both ways.

The setters persist in the node's runtime override document, so a value one
process writes is the one the next process reads: the ready state and the key
rotation threshold, both for the whole node. While the GPUs are ready, the
threshold refuses to move ("Resource not in correct state").
`nvml-mock-ctl reset --gpu all` returns both to their boot values.

**Memory split.** `-sm` (`nvmlDeviceSetConfComputeUnprotectedMemSize`)
succeeds and changes nothing, as on the driver, whose handler only checks its
locks at every branch from 535 to 615. `-gm` keeps reporting what the memory
allocator holds, which the mock takes from the profile's `unprotected_mem_kib`:
the whole framebuffer is protected by default.

`nvmlDeviceGetConfComputeGpuAttestationReport` and
`nvmlDeviceGetConfComputeGpuCertificate` answer while CC or Protected PCIe is
on. Both return
deterministic placeholder bytes derived from the GPU's UUID. The report opens
with the SPDM 1.1 `GET_MEASUREMENTS` request it answers, as a real one does:
the header `11 E0 01 FF`, the caller's nonce at byte offset 4, and slot 0, so a
consumer can check that the report answers its request. The signed
`MEASUREMENTS` response after it is placeholder bytes, and the chains are not
real X.509, so attestation tooling that verifies signatures, such as NVIDIA's
local GPU verifier, rejects them.

The CC entry points need `system.driver_version` 535 or later; settings and
key rotation need 550.

## P2P Status

`nvmlDeviceGetP2PStatus` evaluates each `nvmlGpuP2PCapsIndex_t` capability
(`read`, `write`, `nvlink`, `atomics`, `pci`, `unknown`). By default, a device
reports `OK` with itself, `OK` for NVLink-connected pairs, and `NOT_SUPPORTED`
for unconnected pairs.

A profile can override the status returned for any capability across both
self-pairs and cross-GPU pairs:

```yaml
p2p_status:
  pci: "not_supported"
```

| Field | Capability index |
|-------|------------------|
| `read` | `NVML_P2P_CAPS_INDEX_READ` |
| `write` | `NVML_P2P_CAPS_INDEX_WRITE` |
| `nvlink` | `NVML_P2P_CAPS_INDEX_NVLINK` |
| `atomics` | `NVML_P2P_CAPS_INDEX_ATOMICS` |
| `pci` | `NVML_P2P_CAPS_INDEX_PCI` |
| `unknown` | `NVML_P2P_CAPS_INDEX_UNKNOWN` |

Accepted values are `ok`, `chipset_not_supported`, `gpu_not_supported`,
`ioh_topology_not_supported`, `disabled_by_regkey`, `not_supported`, and
`unknown`. Any omitted capability falls back to the topology-derived default.

## Available GPU Profiles

Standalone configuration files are provided for each supported GPU model:

| File | GPU Model | Memory | Architecture |
|------|-----------|--------|--------------|
| `pkg/gpu/mocknvml/configs/mock-nvml-config-gb300.yaml` | NVIDIA GB300 NVL | 278 GiB | Blackwell Ultra |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-gb200.yaml` | NVIDIA GB200 NVL | 186 GiB | Blackwell |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-b200.yaml` | NVIDIA B200 | 180 GiB | Blackwell |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-h100.yaml` | NVIDIA H100 80GB HBM3 | 80 GiB | Hopper |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-a100.yaml` | NVIDIA A100-SXM4-40GB | 40 GiB | Ampere |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-l40s.yaml` | NVIDIA L40S | 48 GiB | Ada Lovelace |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-t4.yaml` | NVIDIA T4 | 16 GiB | Turing |
| `pkg/gpu/mocknvml/configs/mock-nvml-config-vrnvl72.yaml` | NVIDIA Graphics Device (Vera Rubin) | 280 GiB | Rubin |

Each file contains a complete configuration with every device configured: 8 for
the baseboard profiles, 4 for the rack-scale ones (`gb200`, `gb300`, `vrnvl72`),
which model one compute tray, the unit a real node reports.

## Integration Values

When deploying via Helm, additional values control integration with external projects:

| Key | Default | Description |
|-----|---------|-------------|
| `integrations.fakeGpuOperator.enabled` | `false` | Create per-profile ConfigMaps named `gpu-profile-<profile>`, keyed `profile.yaml`, in the shape fake-gpu-operator's loader reads |
| `integrations.fakeGpuOperator.targetNamespace` | `""` (release namespace) | Namespace for the profile ConfigMaps. Set to FGO's release namespace for FGO to find them; requires FGO's `builtinProfiles.enabled=false` |
| `integrations.fakeGpuOperator.profileLabels` | `run.ai/gpu-profile: "true"` | Extra labels on profile ConfigMaps. The contract labels are always emitted |

See the [fake-gpu-operator guide](guides/runai-fgo/README.md) for setup details.

## Metric Fidelity

Every value the mock reports comes from configuration, from a clock-driven
simulator, or from a fixed derivation — never from real GPU work, because the
mock never executes a kernel. This section states which is which, so a dashboard
built against nvml-mock is read with the right expectations.

### Simulated — changes between calls

The driver is **elapsed time, not workload**: these numbers move on a completely
idle node, and they do not move any faster under load.

**Utilization is live in every shipped profile.** Each profile carries its own
`device_defaults.dynamic_metrics.utilization` block — `pattern: steady`, GPU
10–45%, memory 5–25% — so `nvmlDeviceGetUtilizationRates`, and therefore
`DCGM_FI_DEV_GPU_UTIL_RATIO`, never reports a constant 0 on a default install. The
floor is deliberately above 0 so "utilization is reported" is a deterministic
assertion rather than a flaky one. Because every `DCGM_FI_PROF_*` activity
metric is a fixed fraction of `utilization.gpu` (see *Deliberately fixed*
below), the whole profiling surface is non-zero as a consequence.

Temperature and power stay **opt-in**: set `gpu.dynamicMetrics.enabled=true`
(Helm) or add `dynamic_metrics.temperature` / `dynamic_metrics.power` to the
config. Note that enabling the Helm overlay *replaces* the profile's
`dynamic_metrics` block wholesale with the chart baseline, whose utilization
default is `pattern: burst` across 0–100 — that band's idle phase does report
near 0. Pin `gpu.dynamicMetrics.utilization.*` if you need a floor.

| Metric | Config | Behaviour |
|--------|--------|-----------|
| `temperature.gpu` | `dynamic_metrics.temperature` | `base_c`, plus a sine ramp over `ramp_period_sec` bounded by `ramp_c`, plus uniform noise in ±`variance_c`; clamped to the thermal shutdown threshold when known |
| `power.draw` | `dynamic_metrics.power` | `base_mw` ± `variance_mw`, clamped to `min_limit_mw` / `max_limit_mw` when those are set |
| `utilization.gpu`, `utilization.memory` | `dynamic_metrics.utilization` | random within the configured band, shaped by `pattern` (`idle` / `busy` / `burst` / `steady`) |
| NVLink throughput counters | — | accrue deterministically from a process-independent epoch (`MOCK_NVML_EPOCH`, else `/proc/stat` btime), so they grow monotonically across separate `nvidia-smi` runs |

### Static — held until the config changes

Everything else resolved through the effective config: device memory
(`memory.total_bytes` / `free_bytes` / `used_bytes` / `reserved_bytes`), ECC mode
and counters, clocks, fan speed, performance state, power limits, `processes`,
and failure injection. Each holds its configured value until the profile changes
or `nvml-mock-ctl` writes a runtime override, which takes effect within one
override TTL — see [nvml-mock-ctl](nvml-mock-ctl.md).

Several of these also accept writes from the consumer: the power management
limit, persistence mode, clocks, and the device-state settings below. Clock
tuning (`nvidia-smi -ac`, `-lgc`, `-lmc`) works like the power limit below; see
[Tuning clocks at runtime](#tuning-clocks-at-runtime).

The power management limit (`nvidia-smi -pl`, in milliwatts and inclusive of
`min_limit_mw` / `max_limit_mw`; a cap outside those bounds is refused) is
recorded in the runtime override document, so it behaves like the driver-level
write it models: every process on the node reads the new cap, including ones
started afterwards, and it holds until a reset clears it (`nvidia-smi -r`, or
`nvml-mock-ctl reset`). A cap moves both the power management limit and the
enforced limit, but not `default_limit_mw`. A mock with nowhere to record the
write — no config, or an overrides file it cannot write — refuses the cap with
`NVML_ERROR_NO_PERMISSION` rather than reporting a success that nothing would
observe.

Persistence mode (`nvidia-smi -pm`) is recorded the same way, under the same
reset and the same `NVML_ERROR_NO_PERMISSION` refusal. It matters beyond its own
query: a GPU in persistence mode refuses to drain — see
[Drain, removal and exclusion](#drain-removal-and-exclusion).

The device-state setters are recorded the same way, under the same reset and
the same refusal:

| Call | `nvidia-smi` | Recorded as |
|---|---|---|
| `nvmlDeviceSetComputeMode` | `-c` | `compute_mode` — see [Modes](#modes) |
| `nvmlDeviceSetGpuOperationMode` | `--gom` | `gpu_operation_mode.pending` — see [Board and operation mode](#board-and-operation-mode) |
| `nvmlDeviceSetVirtualizationMode` | — | `virtualization.mode` — see [Virtualization](#virtualization) |
| `nvmlDeviceSetAPIRestriction` | `-acp` | `api_restrictions` — see [Modes](#modes) |
| `nvmlDeviceSetTemperatureThreshold` | `-gtt` | `thermal.applied_target_temperature_c`, kept apart from the profile's target — see [Thermal](#thermal) |
| `nvmlDeviceSetRusdSettings_v1` | — | `rusd_poll_mask`, a quoted hex string. NVML has no getter for it |

`nvmlDeviceSetCpuAffinity` and `nvmlDeviceClearCpuAffinity` succeed without
changing the calling thread's scheduler affinity, because the simulated CPU
topology need not match the host's CPUs. The set call answers `NOT_SUPPORTED`
on a node without a PCIe topology, as `nvmlDeviceGetCpuAffinity` does.

### Workload power profiles

`power.workload_power_profiles` opts a device into the Blackwell workload power
profile feature, which `nvidia-smi power-profiles` reads and writes. Absent — the
default — the device declines the feature the way every pre-Blackwell board does.
`requested` seeds the set a consumer sees until one of the setters overrides it:

```yaml
power:
  workload_power_profiles:
    supported:
      - id: 0                  # NVML_POWER_PROFILE_MAX_P, rendered "Max-P"
        priority: 10           # lower value wins arbitration
        conflicts: [1, 5]      # cannot be enforced alongside these
      - id: 6                  # "LLM Inference"
        priority: 40
    requested: []              # profile ids to ask for
```

`id` is an `NVML_POWER_PROFILE_*` index (0-254) and doubles as the profile's bit
position in NVML's 255-bit masks, so ids must be unique. It is also what
nvidia-smi renders as the name: `-l` lists the supported set, `-ld` adds the
priority and conflicts, `-gr` and `-ge` report the requested and enforced sets,
and `-sr` / `-cr` add to and remove from the requested set.

Requested and enforced differ because asking for mutually exclusive profiles is
allowed: enforced is what survives arbitration, dropping any profile that
conflicts with a higher-priority one that was also requested. A requested id the
device does not advertise is ignored in config, but refused with
`NVML_ERROR_INVALID_ARGUMENT` when a consumer asks for it at runtime.

`requested` is empty in the shipped profiles, because every real GB200, GB300 and
B200 capture reports no requested or enforced profile — which is what
`nvidia-smi -q -x` renders as `N/A` in its `<power_profiles>` block.

A write outranks `requested` from the moment it lands, and like `nvidia-smi -pl`
it is recorded in the runtime override document rather than in the writing
process — so a later `nvidia-smi` reads it back, and it holds until a reset:

```console
$ nvidia-smi power-profiles -sr 2 -i 0
Successfully set the requested profiles.
$ nvidia-smi power-profiles -gr -i 0
2. Compute
```

Within a single invocation only `-ge` reflects a write, because nvidia-smi
evaluates `-sr` and `-cr` before `-ge` but after `-gr`:

```console
$ nvidia-smi power-profiles -sr 0,2 -cr 0 -ge -i 0
Successfully set the requested profiles.
Successfully cleared the requested profiles.
2. Compute
```

Because the request persists, a consumer that wants the board back at its
configured state has to clear what it asked for, or reset the device. Two further nvidia-smi
behaviours are worth knowing, neither of them the mock's: it refuses an id the
board does not advertise before calling NVML at all, and it applies a
comma-separated list in full only to the first GPU it visits, passing just the
first profile to the rest.

Two axes decide whether the feature answers at all, and they fail differently. A
device that declares no `workload_power_profiles` reports the feature as
unsupported; one whose `system.driver_version` is older than 570 does not export
the symbols, so nvidia-smi cannot find the function. Of the shipped profiles only
`gb200` and `gb300` satisfy both; the others run a new enough driver but declare
no profiles.

### Power smoothing

Power smoothing is the Blackwell feature that holds a GPU's power draw above a
floor so that load swings do not ripple back into the facility's supply. It
renders as the "Power Smoothing" block of `nvidia-smi -q` and is driven by
`nvidia-smi power-smoothing`. Blackwell and later devices support it by default,
which on the shipped profiles means `b200`, `gb200` and `gb300`; earlier
architectures report it as `N/A`. It also needs a `system.driver_version` of 570
or later: an older driver reports none of the power smoothing fields and lacks the
setters. `power.smoothing` seeds its state:

```yaml
power:
  smoothing:
    supported: true                    # override the architecture default
    state: "enabled"                   # default "disabled"
    active_profile: 1                  # preset 0-4, default 0
    profiles:
      1:
        percent_tmp_floor: 65.5        # floor as % of the power ceiling, 0-100
        ramp_up_rate_mw_per_s: 30000   # rendered as 30.00 W/s
        ramp_down_rate_mw_per_s: 15000
        ramp_down_hysteresis_ms: 250
```

The device has five preset profiles, numbered 0 to 4. A preset the config does
not list reads as all zeros. The power ceiling ("Current TMP") is the enforced
power limit, so it follows `nvidia-smi -pl`. While smoothing is enabled, the floor
is that ceiling times the active preset's `percent_tmp_floor`. Disabled, the floor
is 0 W. Smoothing does not change the simulated power draw.

`-s`, `-spp`, `-ptf`, `-rur`, `-rdr` and `-rdh` are recorded in the runtime
override document like `nvidia-smi -pl`, so a later `nvidia-smi` reads them back
and they hold until a reset:

```console
$ nvidia-smi power-smoothing -i 0 -s 1
Successfully Enabled Power Smoothing
$ nvidia-smi power-smoothing -i 0 -p 2 -rur 30000
Successfully updated Ramp Up Rate for Preset Profile ID 2
$ nvidia-smi power-smoothing -i 0 -spp 2
Successfully Activated Preset Profile ID: 2
$ nvidia-smi -i 0 -q | grep -A3 "Current Profile"
        Current Profile
            % TMP Floor                   : 0.00%
            Ramp Up Rate                  : 30.00 W/s
            Ramp Down Rate                : 0.00 W/s
```

A preset outside 0-4, a floor outside 0-100 %, a negative ramp rate or a
fractional hysteresis is refused with `NVML_ERROR_INVALID_ARGUMENT`. Admin
overrides are not modelled and read `Not Set`; the privilege level reads `N/A`,
immediate ramp-down `Disabled`, and the remaining hardware lifetime 100 %.

!!! note
    Captures from real B200, GB200 and GB300 nodes render the whole block as
    `Insufficient Permissions`. The mock does not model NVML privileges, so it
    always renders the full block.

Like workload power profiles, the feature also needs `system.driver_version` 570
or later; an older driver does not export the symbols.

### PowerMizer mode and power source

`power.power_mizer_mode` sets the mode `nvmlDeviceGetPowerMizerMode_v1` reports:
`adaptive`, `prefer_maximum_performance`, `auto` (the default) or
`prefer_consistent_performance`. Earlier than Maxwell, both calls decline.
`power.supported_power_mizer_modes` lists the modes the device accepts, by the
same names; it becomes the `supportedPowerMizerModes` mask. Left out, empty, or
naming no NVML mode, all four are supported. Names NVML does not define are
ignored, with a warning. The `vrnvl72` profile lists `adaptive`, `prefer_maximum_performance`
and `auto`, which is the mask of 7 the real tray reports.

```yaml
power:
  power_mizer_mode: "adaptive"
  supported_power_mizer_modes: ["adaptive", "prefer_maximum_performance", "auto"]
```

`nvmlDeviceSetPowerMizerMode_v1` writes the mode to the runtime override
document, so other processes read it back. It refuses a mode the device does
not list with `NVML_ERROR_INVALID_ARGUMENT`, as it does an undefined mode.
Both entry points need `system.driver_version` 580 or later. nvidia-smi 580 does
not show this mode, so only an NVML consumer observes it.

`nvmlDeviceGetPowerSource` reports AC power on every device.

### Adaptive TGP Mode

Adaptive TGP (total graphics power) Mode gives the two binned GPUs in one module
tailored base power budgets. NVML documents it for Rubin and newer, but the
captured VR NVL72 tray declines it, so a device has it only when it is Rubin or
newer and its profile sets `power.adaptive_tgp.supported`. Without both,
`nvmlDeviceGetAdaptiveTgpModeInfo_v1` and `nvmlDeviceSetAdaptiveTgpMode_v1`
answer `NVML_ERROR_NOT_SUPPORTED`. Both also need `system.driver_version` 615 or
later; an older driver does not export them.

```yaml
power:
  default_limit_mw: 2100000
  adaptive_tgp:
    supported: true
    requested: "disabled"        # in-band request; the setter writes it
    allowed_by_admin: true       # out-of-band policy; default true
    admin_override: false        # out-of-band override; default false
    adjusted_limit_mw: 1900000   # default: power.default_limit_mw
```

| Field | Reported as | Source |
| --- | --- | --- |
| `requested` | `inBandEnableRequest` | profile, then `nvmlDeviceSetAdaptiveTgpMode_v1` |
| `allowed_by_admin` | `featureAllowedByAdmin` | profile only |
| `admin_override` | `adminOverrideEnabled` | profile only |
| — | `enablementStatus` | enabled when allowed, and either requested or overridden |
| `adjusted_limit_mw` | `adjustedLimitMw` | profile; 0 unless `enablementStatus` is enabled |

The setter accepts `NVML_FEATURE_ENABLED` or `NVML_FEATURE_DISABLED` and refuses
any other value with `NVML_ERROR_INVALID_ARGUMENT`. Like the power limit, it
writes the request to the runtime override document, so other processes read it
back. Only the reported state is simulated: the feature does not change the
enforced power limit.

### Deliberately fixed

**Profiling metrics (`DCGM_FI_PROF_*`).** DCGM reads these on Hopper+ through the
NVML GPM API. The mock derives every activity metric as a fixed fraction of
`utilization.gpu`:

| GPM metric | Fraction of `utilization.gpu` |
|------------|-------------------------------|
| SM utilization, graphics utilization | 1.00 |
| SM occupancy | 0.75 |
| Any-tensor activity | 0.50 |
| HMMA (FP16 tensor) | 0.40 |
| FP16 | 0.35 |
| FP32 | 0.25 |
| Integer | 0.10 |
| FP64, DMMA, IMMA | 0.05 |
| DFMA | 0.02 |

DRAM bandwidth activity mirrors `utilization.memory`, and PCIe / NVLink
throughput come from the counter snapshots. The fractions approximate the shape
of a tensor-dominated Hopper training step; they are **intentionally not** tied to
execution. SM occupancy and tensor-core activity are properties of kernels the
mock does not run, so deriving them from anything other than the configured
utilization would be fabrication rather than simulation. They stay fixed by
design and are not a gap to be closed.

With MIG enabled, a GPU instance can be sampled by its ID
(`nvmlGpmMigSampleGet`) or through one of its MIG device handles
(`nvmlGpmSampleGet`); both answer the same. The mock spreads the board's load
evenly across its slices, so every GPU instance reports the board's activity
percentages, while PCIe and NVLink throughput are its slice share of the
board's: a `1g` instance on a seven-slice board reports one seventh of the
board's PCIe rate.

**CC protected memory.** With Confidential Computing off — every
shipped profile — the `Conf Compute Protected Memory Usage` block of
`nvidia-smi -q` reports `0 MiB` for Total, Used and Free. NVML reports `0 MiB`
rather than an unsupported query whether or not the part could do CC: every
board in `tests/e2e/go/assertions/nvidiasmi/testdata/hardware` reports it that
way, including A100, L40S and T4. A profile pinned to a driver older than `525`
reads `N/A`, as real hardware of that vintage does. Switching CC on splits the
framebuffer instead; see [Confidential Computing](#confidential-computing).

**Board diagnostics.** No key changes these answers. Wherever `nvidia-smi -q`
renders one, it matches the hardware captures of a freshly loaded driver:

| Query | Answer |
|-------|--------|
| Bus type | PCIe, on every profile including Grace boards |
| EGM (`capabilities` block) | `disabled` |
| Clock monitor | No faults, on Ampere and newer |
| InfoROM BBX flush | `N/A`: not flushed yet during this driver run |
| Bridge chips, IRQ number, PRM registers | Not supported |

**Sample buffers.** `nvmlDeviceGetSamples` reports 20 samples one second
apart, and every one of them carries the current reading of the matching
getter: power draw, GPU and memory utilization, the graphics and memory clocks,
and encoder, decoder, JPEG and OFA utilization. The mock keeps no history, so
the minimum, maximum and average over the window all equal the current value,
even under [dynamic metrics](#simulated--changes-between-calls). Timestamps
sit on a fixed one-second grid, so a poller that passes back the last
timestamp it saw gets only the samples taken since, and `NVML_ERROR_NOT_FOUND`
when there are none. On a GPU with MIG enabled, the GPU, memory, encoder and
decoder utilization samples are not supported. Module power samples are not
supported on any profile.

**Identity and topology.** Device `name`, `architecture`, `brand`,
`compute_capability`, `uuid`, PCI `bus_id`, and the BAR1 aperture
(`bar1_memory`) are baked onto the device at construction and need a pod restart
to change. [`identity.derive: node`](#per-node-identities) fixes them per node
at startup and does not make them vary over time.

### Allocation-aware — opt in

`memory.used_bytes` and `memory.free_bytes` follow Kubernetes GPU allocation
when `allocationWatcher.enabled=true`. A sidecar in the nvml-mock DaemonSet
polls the kubelet pod-resources API and writes the same runtime override file
`nvml-mock-ctl` writes, which the engine re-reads within one override TTL.
Scheduling a pod that claims a GPU moves that GPU's number; deleting the pod
returns it.

| Value | Behaviour |
|-------|-----------|
| `allocationWatcher.usedFractionPerClaim` | Share of the usable aperture (`total - reserved`) attributed per claim. Default `0.5` |
| Time-sliced GPUs | Each holding container is a separate claim; claims on one device add up and clamp at the aperture |
| Unclaimed GPUs | Report `used_bytes: 0` and the profile's idle `free_bytes` |

The reported bytes are **synthetic**. The mock runs no kernel and allocates no
device memory, so the number says a claim *exists* — not what a workload
touched. It reads per device: a claim on GPU 3 moves GPU 3 only.

The design is level-triggered. Each poll recomputes every device from the full
current allocation, so a missed event self-heals on the next tick rather than
leaving a GPU pinned at a stale value. A failed poll publishes nothing and keeps
the previous reading, because publishing zeros on a transient kubelet error
would report the whole node idle.

While the watcher runs it **owns** those two fields: an `nvml-mock-ctl set --gpu
N memory.used_bytes=…` is overwritten on the next poll. Every other field
`nvml-mock-ctl` writes is preserved — both writers take the same lock.

Off by default, because enabling it mounts the kubelet pod-resources socket
(read-only, node-local; no RBAC, since it is not the API server).

### Still not workload-aware — known gap

`processes` stays empty regardless of allocation, so `nvidia-smi` reports no
running processes even on a claimed GPU. Tracked in
[#506](https://github.com/NVIDIA/k8s-test-infra/issues/506) item 2.

Read the *Simulated* section carefully here too: `utilization.gpu` is no longer
a constant 0, but it is **not** evidence of work either. It moves on elapsed
time. A busy-looking utilization on an idle node is exactly what that block
produces, by design.

What each container *can see* has always been allocation-aware, and is a
separate thing from what the values say: the engine filters its visible GPU set
by which `/dev/nvidia*` nodes are present, so a pod allocated one GPU on an
eight-GPU node sees exactly one in `nvidia-smi -L`.

To move any of these explicitly, use `nvml-mock-ctl set`.

## Validation

The configuration is validated on load:

- `version` field is required
- `system.driver_version` is required
- Device indices must be unique
- Invalid YAML syntax causes fallback to defaults

Enable debug mode to see validation errors:

```bash
MOCK_NVML_DEBUG=1 LD_LIBRARY_PATH=. nvidia-smi
```
