# Mock NVML Library

A configurable mock implementation of NVIDIA's NVML (NVIDIA Management Library)
for testing GPU-dependent software without physical NVIDIA hardware.

## Key Features

- **nvidia-smi compatible**: Works with the real `nvidia-smi` binary
- **DCGM compatible**: Works with real dcgm-exporter / dcgmi (DEV telemetry + `DCGM_FI_PROF_*` via mock GPM)
- **YAML-based configuration**: Full control over GPU profiles (A100, GB200, custom)
- **Zero-config default**: Simulates DGX A100 system (8 GPUs) out of the box
- **Broad NVML surface**: Comprehensive API coverage for nvidia-smi compatibility
- **Auto-generated bridge**: Scalable CGo bridge generated from `go-nvml`
- **Docker build support**: Build Linux binaries on macOS
- **Thread-safe**: Proper synchronization for concurrent access
- **Well-tested**: Comprehensive unit tests + integration test

## Quick Start

```bash
# Build (requires Linux with Go and GCC)
cd pkg/gpu/mocknvml
make

# Test all 3 scenarios:

# 1. Default (8x Mock A100, no config)
LD_LIBRARY_PATH=. nvidia-smi

# 2. A100 profile (8x A100-SXM4-40GB, 40GB, 400W)
LD_LIBRARY_PATH=. MOCK_NVML_CONFIG=configs/mock-nvml-config-a100.yaml nvidia-smi

# 3. GB200 profile (4x GB200 NVL, 192GB, 1000W)
LD_LIBRARY_PATH=. MOCK_NVML_CONFIG=configs/mock-nvml-config-gb200.yaml nvidia-smi

# 4. GB300 profile (4x GB300 NVL Blackwell Ultra, 288GB, 1400W)
LD_LIBRARY_PATH=. MOCK_NVML_CONFIG=configs/mock-nvml-config-gb300.yaml nvidia-smi
```

### Docker Build (Cross-platform)

```bash
cd pkg/gpu/mocknvml
make docker-build
```

Builds the library inside a Docker container, producing Linux-compatible
binaries even on macOS.

### Build Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `LIB_VERSION` | Library version (appears in filename) | 550.163.01 |
| `TARGET_LIB_SIZE` | Target on-disk size in bytes (two-pass auto-pads to this) | `14680064` (≈14 MiB) |
| `PADDING_BYTES` | Explicit padding size in bytes (overrides `TARGET_LIB_SIZE`) | _(unset → auto)_ |
| `NO_PADDING` | Set to `1` to disable padding (small library) | _(unset)_ |
| `BUILD_TAGS` | Extra Go build tags (include `nopadding` to disable padding) | _(unset)_ |

This produces:
- `libnvidia-ml.so.<version>` - The actual library
- `libnvidia-ml.so.1` - Symlink (soname)
- `libnvidia-ml.so` - Symlink (linker name)

**Note:** The `LIB_VERSION` should match the `driver_version` in your YAML
config for consistency.

### Library-size padding

The real `libnvidia-ml.so` shipped by the NVIDIA driver is roughly 14 MiB on
disk (driver 550.x). Some detection / security tools sanity-check the file
size of the loaded NVML library as a (very weak) authenticity heuristic, so
by default the mock pads the built `.so` with an inert blob in a dedicated
`.data.nvml_mock_padding` section to land within ~10% of the real size.

```bash
# Default: two-pass build, auto-sized to ~14 MiB (within 10% of real lib).
make
make size                              # report final size vs target

# Explicit padding size (skips the probe pass).
make PADDING_BYTES=10485760            # exactly 10 MiB of padding

# Disable padding entirely (smaller library, smaller container images).
make NO_PADDING=1
# or equivalently:
make BUILD_TAGS=nopadding
```

The padding has **zero functional impact** on the NVML API — it is a
read-only byte blob with no exported symbol, anchored via an `__attribute__
((used))` accessor so the linker keeps it. You can inspect it with
`readelf -SW libnvidia-ml.so.*` (look for the `.data.nvml_mock_padding`
section).

## Configuration

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `MOCK_NVML_CONFIG` | Path to YAML configuration file | (none - uses defaults) |
| `MOCK_NVML_NUM_DEVICES` | Number of GPUs to simulate (if no YAML, max 8) | 8 |
| `MOCK_NVML_DRIVER_VERSION` | Driver version string (if no YAML) | 550.163.01 |
| `MOCK_NVML_DEBUG` | Enable debug logging to stderr | (disabled) |

> **Note:** The maximum number of simulated GPUs is 8. See [Limitations](#limitations)
> for details.

### YAML Configuration

YAML configs allow full control over GPU properties. See `configs/` for examples:

- `mock-nvml-config-a100.yaml` - DGX A100 (8x A100-SXM4-40GB)
- `mock-nvml-config-h100.yaml` - HGX H100 (8x H100 80GB HBM3)
- `mock-nvml-config-b200.yaml` - B200 (8x B200, 180 GiB HBM3e)
- `mock-nvml-config-gb200.yaml` - GB200 NVL (4x GB200 with 186 GiB HBM3e — one NVL72 compute tray)
- `mock-nvml-config-gb300.yaml` - GB300 NVL (4x Blackwell Ultra with 278 GiB HBM3e, 1.4 kW TDP)
- `mock-nvml-config-l40s.yaml` - L40S (8x L40S, 48 GiB)
- `mock-nvml-config-t4.yaml` - T4 (4x T4, 16 GiB)
- `mock-nvml-config-vrnvl72.yaml` - VR NVL72 (4x Rubin with 280 GiB HBM4, 2.3 kW power limit — one Vera Rubin compute tray)

#### Configuration Structure

```yaml
version: "1.0"

system:
  driver_version: "550.163.01"
  nvml_version: "12.550.163.01"
  cuda_version: "12.4"
  cuda_version_major: 12
  cuda_version_minor: 4

device_defaults:
  name: "NVIDIA A100-SXM4-40GB"
  architecture: "ampere"
  memory:
    total_bytes: 42949672960      # 40 GiB
  power:
    default_limit_mw: 400000      # 400W
    current_draw_mw: 72000        # 72W idle
  thermal:
    temperature_gpu_c: 33
  # ... see full examples in configs/

devices:
  - index: 0
    uuid: "GPU-12345678-1234-1234-1234-123456780000"
    pci:
      bus_id: "0000:07:00.0"
  - index: 1
    uuid: "GPU-12345678-1234-1234-1234-123456780001"
    pci:
      bus_id: "0000:0F:00.0"
  # ... define each GPU
```

> **Note:** `bus_id` uses the canonical Linux sysfs form `DDDD:BB:DD.F`
> (4-digit PCI domain). The 8-digit form (`00000000:07:00.0`) is **not
> accepted** — the PCI sysfs renderer rejects it at validation time so
> half-migrated profiles don't silently produce trees the DRA driver
> can't resolve. NVML reports both widths from the one declaration:
> `nvmlPciInfo_t.busId` carries the 8-digit domain, `busIdLegacy` the
> 4-digit one, matching real hardware.

#### PCIe Topology (optional)

Topology-aware schedulers (e.g. the NVIDIA DRA driver's
`dra.k8s.io/pcieRoot` resource attribute) resolve "which PCIe root
complex a GPU lives on" by `readlink()`ing
`/sys/bus/pci/devices/<bdf>` and parsing the resulting path. The
DaemonSet runs `render-pci-sysfs` (built from `cmd/render-pci-sysfs/`)
to materialize a fake tree under `/var/lib/nvml-mock/sys/` from the
profile's `pcie_topology:` block:

```yaml
pcie_topology:
  root_complexes:
    - id: "pci0000:00"             # sysfs root-complex dir; "pciDDDD:BB"
      numa_node: 0                  # numa_node value for every child device
      devices:
        - "0000:07:00.0"
        - "0000:0F:00.0"
    - id: "pci0000:80"
      numa_node: 1
      devices:
        - "0000:87:00.0"
        - "0000:90:00.0"
```

Rendered tree (matches what the kernel exposes):

```
/var/lib/nvml-mock/sys/
├── bus/pci/devices/
│   ├── 0000:07:00.0 -> ../../../devices/pci0000:00/0000:07:00.0
│   └── 0000:0f:00.0 -> ../../../devices/pci0000:00/0000:0f:00.0
└── devices/
    └── pci0000:00/
        ├── 0000:07:00.0/numa_node     # "0"
        └── 0000:0f:00.0/numa_node     # "0"
```

Constraints (enforced at validation time):

- Every BDF in `pcie_topology.root_complexes[*].devices` must appear in
  `devices[]` — typos fail loudly instead of producing orphan entries.
- Each device may belong to at most one root complex.
- Root complex IDs must match the kernel format `pciDDDD:BB`.
- BDFs use the 4-digit-domain canonical form (`DDDD:BB:DD.F`).

If `pcie_topology:` is omitted, the renderer falls back to a flat
single-root layout: every device under `pci0000:00`, `numa_node: 0`.
Run `render-pci-sysfs --strict` to require an explicit block.

#### Dynamic Metrics (optional)

Real GPUs report metrics that change over time — temperature rises under
load, utilization fluctuates, power draw ramps. By default mock NVML is
fully static: the values you set in `thermal`, `power`, and `utilization`
are returned unchanged on every call.

Set `device_defaults.dynamic_metrics` (or override per device) to get
time-varying readings back from `GetTemperature`, `GetPowerUsage`, and
`GetUtilizationRates`. Each sub-section is independently opt-in; any
section left out stays static.

```yaml
device_defaults:
  thermal:
    temperature_gpu_c: 55              # used as a fallback / shutdown clamp
    shutdown_threshold_c: 92
  power:
    current_draw_mw: 250000
    min_limit_mw: 100000
    max_limit_mw: 400000               # clamps dynamic power

  dynamic_metrics:
    seed: 0                            # 0 = time-based; set non-zero for reproducible runs
    temperature:
      base_c: 55
      variance_c: 3                    # +/- noise on every call
      ramp_c: 20                       # adds 0..ramp_c over a sine wave
      ramp_period_sec: 120
    power:
      base_mw: 250000
      variance_mw: 25000               # +/- noise, clamped to power.min/max_limit_mw
    utilization:
      pattern: burst                   # idle | busy | burst | steady
      gpu_min: 0
      gpu_max: 100
      memory_min: 0
      memory_max: 100
      burst_period_sec: 30             # half-period for "burst" pattern
```

Pattern semantics for utilization (values always clamped to 0..100):

| pattern  | sampled from                                          |
| -------- | ----------------------------------------------------- |
| `idle`   | bottom quarter of `[gpu_min, gpu_max]`                |
| `busy`   | top quarter of `[gpu_min, gpu_max]`                   |
| `burst`  | alternates `idle` / `busy` every `burst_period_sec`   |
| `steady` | full `[gpu_min, gpu_max]` range (default if omitted)  |

#### GPM / DCGM Profiling Metrics (optional)

DCGM's profiling module (`DCGM_FI_PROF_*`, `dcgmi dmon -e 1001..`) reads
Hopper+ GPUs through the NVML GPM API, which the mock implements
(`engine/gpm.go`): activity ratios (GR/SM/tensor/DRAM/FP64/32/16) are derived
from the same utilization source as `nvmlDeviceGetUtilizationRates` — so they
vary over time when `dynamic_metrics` is enabled — and NVLink rates come from
the boot-anchored NVLink counters. GPM support follows the device
architecture (Hopper and newer), like real NVML; pre-Hopper profiles report
GPM unsupported because real DCGM would use the driver-internal perfworks
path there, which cannot be mocked.

```yaml
device_defaults:
  gpm:
    supported: true          # override the architecture-based default
    pcie_tx_mib_per_sec: 4096  # full-utilization PCIe rate (default 2048)
    pcie_rx_mib_per_sec: 4096
```

GPM metrics are asserted end to end by the Go e2e `gpu-operator` scenario
(`dcgm` label, `tests/e2e/go/assertions/dcgm.go`), which scrapes the GPU
Operator's dcgm-exporter operand.

#### Failure Injection (optional)

Real GPUs occasionally fall off the bus, accumulate uncorrectable ECC errors,
or surface Xid events. By default the mock reports healthy hardware on every
device. Set `device_defaults.failure` (or override per device) to test how
consumers — device-plugin, GPU operator, monitoring stack — behave under
failure.

```yaml
device_defaults:
  failure:
    mode: lost            # healthy (default, no-op) | lost | fallen_off_bus | ecc_uncorrectable
    probability: 0.0      # 0..1 chance to trip per guarded NVML call
    after_calls: 100      # deterministic trip after N guarded calls
    seed: 0               # 0 = time-based; set non-zero for reproducible rolls
    xid:
      code: 79            # surfaced via the NVML event set once tripped
```

`mode: healthy` (the default) makes the failure block inert — even when
the block is present, every device reports a healthy GPU. You must set
`mode` explicitly to one of `lost`, `fallen_off_bus`, or
`ecc_uncorrectable` to engage failure injection.

Trigger semantics:

- **No `probability` and no `after_calls`** — the failure activates on the
  first guarded NVML call, so a bare `mode: lost` block produces an
  immediately-lost GPU.
- **`after_calls: N`** — the failure activates as soon as the device has
  observed `N` guarded calls. Use this for reproducible CI runs.
- **`probability: p`** — every guarded call rolls a uniform sample; if it
  lands below `p` the failure trips. Combine with `after_calls` for
  "may fail before, will fail by".

Once tripped, a device stays tripped — real lost / fallen-off-bus GPUs do
not recover without a reboot. Per-mode behaviour:

| mode                | guarded API calls return | handle lookup returns | identity getters    | ECC counters         | event set                       |
| ------------------- | ------------------------ | --------------------- | ------------------- | -------------------- | ------------------------------- |
| `healthy` (default) | normal values            | normal handle         | normal values       | zero                 | empty                           |
| `lost`              | `ERROR_GPU_IS_LOST`      | `ERROR_GPU_IS_LOST`   | `ERROR_GPU_IS_LOST` | error                | `ERROR_GPU_IS_LOST` (Xid once first if `xid:` set and getter-tripped) |
| `fallen_off_bus`    | `ERROR_GPU_IS_LOST`      | `ERROR_GPU_IS_LOST`   | `ERROR_GPU_IS_LOST` | error                | `ERROR_GPU_IS_LOST` (Xid once first if `xid:` set and getter-tripped) |
| `ecc_uncorrectable` | normal values            | normal handle         | normal values       | strictly-increasing  | one `XID_CRITICAL_ERROR` if xid |

The `xid.code` field is surfaced through the standard NVML event set
(`NVML_EVENT_TYPE_XID_CRITICAL_ERROR`) the first time
`nvmlEventSetWait_v1`/`nvmlEventSetWait_v2` is called after the device
trips. Combine it with
`mode: ecc_uncorrectable` to inject a specific Xid (for example `64` for
ECC double-bit, `79` for "GPU has fallen off the bus") without taking
the GPU off the API surface. Real NVML reports each critical Xid exactly
once per occurrence, so the mock delivers the configured code on the
first wait. Subsequent waits then match the rest of the mode: `lost` and
`fallen_off_bus` return `NVML_ERROR_GPU_IS_LOST` immediately, as real
NVML does after Xid 79; `ecc_uncorrectable` reports `NVML_ERROR_TIMEOUT`
(no event).

With no event pending and no lost device the wait blocks for the caller's
timeout, re-checking every 100 ms, as real NVML does. Clients
(device-plugin health monitor, dcgm-exporter) loop on the wait with no
sleep of their own, so an immediate `TIMEOUT` busy-spins their health
loop and burns a CPU core. `ERROR_GPU_IS_LOST` is the exception: real
NVML returns it promptly, and those same clients already back off on it.

A device the config declares *immediately* lost — a bare
`failure: { mode: lost }` or `fallen_off_bus` block, with no `after_calls`
or `probability` gate — fails the wait with `NVML_ERROR_GPU_IS_LOST` on its
own, without a guarded getter first tripping the injector. A client that only
loops on `nvmlEventSetWait` (the DRA driver's health monitor) therefore sees a
lost GPU the way real NVML surfaces one that fell off the bus, even though it
never calls a getter.

Everything else still needs a trip: the injector trips on a guarded **device**
call (`GetTemperature`, `GetEccErrors`, …), never on the wait itself. So
delivering the configured **Xid**, the `ecc_uncorrectable` event, and any
`after_calls` / `probability` gate only advance once something drives a device
getter (`nvidia-smi -q`, a dcgm-exporter scrape); a wait-only client sees a
plain `TIMEOUT` sleep until then (or, for an immediately-lost device,
`ERROR_GPU_IS_LOST`). `nvml-mock-ctl` only writes the override file, so it
configures the failure but cannot trip it on its own.

`Device.GetViolationStatus` deliberately does **not** carry the Xid
code; that field is reserved for cumulative throttle time in nanoseconds
per the NVML spec and was previously misinterpreted by monitoring
stacks (dcgm-exporter, the device-plugin health monitor) that read it
verbatim.

##### Verifying with `nvidia-smi`

Note: each `nvidia-smi` invocation is a fresh process whose call counter
starts at 0. To see the trigger fire from a single short query, set
`after_calls: 1` (or use a richer query that issues several guarded calls
per GPU, such as `nvidia-smi -q -d ECC,POWER,TEMPERATURE,UTILIZATION`).

```bash
# mode: lost / fallen_off_bus  ─  handle lookup itself fails once tripped.
# nvidia-smi prints "Unable to determine the device handle for GPU ..."
# and exits non-zero.
nvidia-smi -L
nvidia-smi --query-gpu=name,uuid --format=csv
nvidia-smi -q                                        # "GPU is lost" sections
echo "exit=$?"                                       # non-zero after trip

# mode: ecc_uncorrectable  ─  device stays addressable; counters grow and
# nvmlEventSetWait_v1/_v2 delivers the configured Xid once per trip.
nvidia-smi -q -d ECC                                 # uncorrectable counts
nvidia-smi --query-gpu=ecc.errors.uncorrected.aggregate.total --format=csv
nvidia-smi --query-gpu=ecc.errors.uncorrected.aggregate.dram  --format=csv

# Any mode  ─  watch the engine trip in real time.
MOCK_NVML_DEBUG=1 nvidia-smi -q -d ECC 2>&1 | grep -E 'failure|GPU_IS_LOST|Xid'
```

#### NVML Events and Recovery Action (optional)

A consumer that classifies an Xid, such as the DRA driver's health monitor,
reads three things: the Xid code, the MIG instance the event names, and the
recovery action NVML recommends for the GPU
(`NVML_FI_DEV_GET_GPU_RECOVERY_ACTION`, field 230). `events` sets the first two
on each event a device raises, and `recovery_action` sets the third. Neither
needs a failure mode.

```yaml
devices:
  - index: 0
    events:
      - id: mig-45                # unique in the list
        type: xid_critical_error  # the only type so far
        data: 45                  # the Xid code, nvmlEventData_t.eventData
        gpu_instance_id: 3        # optional; unset reports 0xFFFFFFFF
        compute_instance_id: 1    # optional; unset reports 0xFFFFFFFF
      - id: fatal-79
        type: xid_critical_error
        data: 79
    recovery_action: gpu_reset    # field 230; unset keeps NOT_SUPPORTED
```

Both fields work in `device_defaults` too, and at runtime through the override
document, for example with `nvml-mock-ctl set` (see
[docs/nvml-mock-ctl.md](../../../docs/nvml-mock-ctl.md#set--set-arbitrary-fields)).
An `events` list in an override replaces the device's list whole. A device
entry's `events` replaces the `device_defaults` list the same way, so
`events: []` gives that GPU no events.

Delivery:

- Each `nvmlEventSetWait` (unversioned, `_v1`, `_v2` or `_v3`) delivers at most
  one event. On each device the Xid of a tripped `failure.xid` goes first, then
  `events` in list order. Devices are visited in index order.
- Each `id` is delivered once per process. The record of delivered ids outlives
  `nvmlShutdown` and every rewrite of the list, so rewriting the list never
  replays an event the process already received. To raise the same Xid again,
  list it under a new `id`. A process that starts later receives every listed
  event again, so clear the list once the test has what it needs.
- Unlike `failure.xid`, a listed event needs no guarded call first: a client
  that only waits on events receives it within one override TTL.
- An unset instance id reports `0xFFFFFFFF`, which names the whole GPU. Set
  both to scope the event to one MIG device. The mock does not check them
  against the device's MIG layout, so a test can also name an instance that
  does not exist.
- The unversioned `nvmlEventSetWait` payload has no instance id fields, so it
  carries the code only. `nvmlEventSetWait_v3` reports both ids, in the same
  forms as an injected Xid (see [Supported NVML Functions](#supported-nvml-functions)).
- Listed events do not reach the node's kernel log. `nvml-mock-ctl fail --xid`
  does.

Field 230 is opt-in. While no profile, device entry or override sets
`recovery_action` for a GPU, `nvmlDeviceGetFieldValues` answers that GPU's
field 230 entry with `NOT_SUPPORTED`, as it did before the field was modeled,
and `nvidia-smi -q` prints `N/A`. Once set, the entry answers `SUCCESS` and an
unsigned int on every profile, whatever its driver version:

| `recovery_action`     | value | nvml.h name                                    |
| --------------------- | ----- | ---------------------------------------------- |
| `none`                | 0     | `NVML_GPU_RECOVERY_ACTION_NONE`                |
| `gpu_reset`           | 1     | `NVML_GPU_RECOVERY_ACTION_GPU_RESET`           |
| `node_reboot`         | 2     | `NVML_GPU_RECOVERY_ACTION_NODE_REBOOT`         |
| `drain_p2p`           | 3     | `NVML_GPU_RECOVERY_ACTION_DRAIN_P2P`           |
| `drain_and_reset`     | 4     | `NVML_GPU_RECOVERY_ACTION_DRAIN_AND_RESET`     |
| `recover_imex_domain` | 5     | `NVML_GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN` |
| `bus_reset`           | 6     | `NVML_GPU_RECOVERY_ACTION_BUS_RESET`           |
| `system_reboot`       | 7     | `NVML_GPU_RECOVERY_ACTION_SYSTEM_REBOOT`       |

To model a healthy GPU on a driver that reports the field, set `none`: every
GPU captured in the tree, on drivers 570 through 615, reports `None`.
`nvidia-smi -q` prints the action as `GPU Recovery Action`. The 580.65.06
binary the image ships for 580 profiles names values 0 to 4 and prints `N/A`
for 5 to 7; 615.71.09 names all eight. With an action set, the query is a
guarded call, so it advances `after_calls` and `probability`, and a tripped
`lost` or `fallen_off_bus` device answers it with `ERROR_GPU_IS_LOST`. Unset,
it is no guarded call. The action holds until the config changes, for example
on a reset (see [Reset semantics](../../../docs/nvml-mock-ctl.md#reset-semantics)).

`nvml-mock-ctl set` refuses a change, and writes nothing, when an event has an
unknown field, lacks `id`, `type` or `data`, has a type other than
`xid_critical_error`, has a `data` that does not fit in 32 bits (the Xid
field of `nvmlEventSetWait_v3`), or repeats an `id` in its list, or when
`recovery_action` is not one of the names above. The mock checks a
hand-written `overrides.yaml` the same way, one GPU at a time: a GPU whose
entries fail keeps the config it had and logs a `CONFIG-OVERRIDE` warning,
and the other GPUs apply theirs. A misspelled field fails loudly instead of
turning a MIG-scoped event into a whole-GPU one.

#### Runtime control (`nvml-mock-ctl`)

The `failure:` block above (and every other config field) is **boot-time**
state: it is baked into the profile / Helm values and takes effect when a
consumer process starts. To change simulated GPU state on a **running** node —
inject a failure, flip ECC, or tweak metrics mid-test — without a Helm upgrade or
pod restart, use `nvml-mock-ctl`. It writes a node-local `overrides.yaml` config override
that the engine deep-merges over the pristine config and re-reads on a short TTL.

See [docs/nvml-mock-ctl.md](../../../docs/nvml-mock-ctl.md) for the command
reference, reset semantics, worked examples, and v1 caveats.

### Debugging

Enable verbose logging to troubleshoot issues:

```bash
LD_LIBRARY_PATH=. MOCK_NVML_DEBUG=1 nvidia-smi

# Example output:
# [CONFIG] Loaded YAML config: 8 devices, driver 550.163.01
# [ENGINE] Creating devices from YAML config
# [DEVICE 0] Created: name=NVIDIA A100-SXM4-40GB uuid=GPU-12345678-...
# [NVML] nvmlDeviceGetHandleByIndex(0)
# [NVML] nvmlDeviceGetTemperature(sensor=0) -> 33
```

## Supported nvidia-smi Commands

| Command | Description |
|---------|-------------|
| `nvidia-smi` | Default display (GPU table) |
| `nvidia-smi -L` | List GPUs with UUIDs |
| `nvidia-smi -q` | Full query (all details) |
| `nvidia-smi -q -d MEMORY` | Memory details |
| `nvidia-smi -q -d TEMPERATURE` | Temperature details |
| `nvidia-smi -q -d POWER` | Power details |
| `nvidia-smi -q -d CLOCK` | Clock details |
| `nvidia-smi -q -d ECC` | ECC details |
| `nvidia-smi -q -d UTILIZATION` | Utilization details |
| `nvidia-smi -q -d PCIE` | PCIe details |
| `nvidia-smi -x -q` | XML output (full query) |
| `nvidia-smi --query-gpu=... --format=csv` | CSV output |
| `nvidia-smi -i <index>` | Query specific GPU |

Example CSV query:

```bash
nvidia-smi --query-gpu=index,name,uuid,memory.total,power.draw,temperature.gpu --format=csv
```

## Example Output

### With A100 Config

```
$ MOCK_NVML_CONFIG=configs/mock-nvml-config-a100.yaml LD_LIBRARY_PATH=. nvidia-smi
+-----------------------------------------------------------------------------------------+
| NVIDIA-SMI 550.163.01             Driver Version: 550.163.01     CUDA Version: 12.4     |
|-----------------------------------------+------------------------+----------------------+
| GPU  Name                 Persistence-M | Bus-Id          Disp.A | Volatile Uncorr. ECC |
|=========================================+========================+======================|
|   0  NVIDIA A100-SXM4-40GB          On  |   00000000:07:00.0 Off |                    0 |
| N/A   33C    P0             72W /  400W |       0MiB /  40960MiB |      0%      Default |
...
```

### With GB200 Config

```
$ MOCK_NVML_CONFIG=configs/mock-nvml-config-gb200.yaml LD_LIBRARY_PATH=. nvidia-smi
+-----------------------------------------------------------------------------------------+
| NVIDIA-SMI 560.35.03              Driver Version: 560.35.03      CUDA Version: 12.6     |
|-----------------------------------------+------------------------+----------------------+
| GPU  Name                 Persistence-M | Bus-Id          Disp.A | Volatile Uncorr. ECC |
|=========================================+========================+======================|
|   0  NVIDIA GB200 NVL               On  |   00000000:0A:00.0 Off |                    0 |
| N/A   36C    P0            145W / 1000W |       0MiB / 196608MiB |      0%      Default |
...
```

## Architecture

```
┌─────────────────────────────────────────┐
│         Your Application                 │
│    (e.g., k8s-device-plugin, nvidia-smi)│
└─────────────────┬───────────────────────┘
                  │ NVML C API
┌─────────────────▼───────────────────────┐
│      libnvidia-ml.so (Mock)             │
│                                          │
│  ┌────────────────────────────────────┐ │
│  │  Bridge Layer (CGo)                │ │
│  │  - Hand-written implementations    │ │
│  │  - Auto-generated stubs            │ │
│  │  - 400 C function exports          │ │
│  │  - Type conversions (C ↔ Go)       │ │
│  └────────────┬───────────────────────┘ │
│               │                          │
│  ┌────────────▼───────────────────────┐ │
│  │  Engine Layer (Go)                 │ │
│  │  - Singleton lifecycle mgmt        │ │
│  │  - Handle table (C ↔ Go mapping)   │ │
│  │  - YAML configuration loading      │ │
│  │  - MockServer delegation           │ │
│  └────────────┬───────────────────────┘ │
│               │                          │
│  ┌────────────▼───────────────────────┐ │
│  │  ConfigurableDevice                │ │
│  │  - YAML-driven GPU properties      │ │
│  │  - 89 NVML method implementations  │ │
│  │  - Wraps dgxa100.Device            │ │
│  └────────────┬───────────────────────┘ │
│               │                          │
│  ┌────────────▼───────────────────────┐ │
│  │  go-nvml Mock (dgxa100)            │ │
│  │  - DGX A100 simulation (8 GPUs)    │ │
│  │  - Base device properties          │ │
│  └────────────────────────────────────┘ │
└──────────────────────────────────────────┘
```

### Design Patterns

- **Singleton**: `Engine` uses singleton pattern for global state management
- **Decorator**: `ConfigurableDevice` extends `dgxa100.Device` with YAML config
- **Handle Table**: Maps C pointers to Go objects for CGo safety
- **Lazy Initialization**: Server created on first `Init()` call
- **Config Merging**: Device defaults + per-device overrides

## Project Structure

```
pkg/gpu/mocknvml/
├── bridge/                        # CGo bridge layer
│   ├── cgo_types.go               # Shared CGo type definitions
│   ├── helpers.go                 # Helper functions + main() + go:generate
│   ├── init.go                    # Init/shutdown functions
│   ├── device.go                  # Device handle functions
│   ├── events.go                  # Event set/wait functions
│   ├── system.go                  # System functions
│   ├── internal.go                # Internal export table (nvidia-smi)
│   ├── nvml_types.h               # C type definitions for CGo preamble
│   └── stubs_generated.go         # Auto-generated stubs (all non-hand-written NVML functions)
├── engine/
│   ├── config.go                  # Configuration loading
│   ├── config_types.go            # YAML struct definitions
│   ├── device.go                  # ConfigurableDevice implementation
│   ├── engine.go                  # Main engine singleton
│   ├── handles.go                 # C-compatible handle management
│   ├── invalid_device.go          # Invalid device handle sentinel
│   ├── utils.go                   # Debug logging utilities
│   ├── version.go                 # NVML version responses
│   └── *_test.go                  # Unit tests
├── configs/
│   ├── mock-nvml-config-a100.yaml
│   ├── mock-nvml-config-b200.yaml
│   ├── mock-nvml-config-gb200.yaml
│   ├── mock-nvml-config-gb300.yaml
│   ├── mock-nvml-config-h100.yaml
│   ├── mock-nvml-config-l40s.yaml
│   ├── mock-nvml-config-t4.yaml
│   └── mock-nvml-config-vrnvl72.yaml
├── Dockerfile                     # Docker build environment
├── Makefile                       # Build automation
└── README.md

cmd/generate-bridge/
├── main.go                        # Stub generator (--stats, --validate flags)
├── parser.go                      # nvml.h prototype parser
└── main_test.go                   # Generator tests

tests/mocknvml/
├── bridge_tests.go                # Bridge-level integration tests
├── main.go                        # Integration test (mini device plugin)
├── Dockerfile                     # Test container
├── Makefile                       # Test automation
└── README.md                      # Test documentation
```

## Testing

### Unit Tests

```bash
cd pkg/gpu/mocknvml/engine
go test -v -race -coverprofile=coverage.out ./...
```

### Integration Test

```bash
cd tests/mocknvml
make test
```

This builds and runs a mini device plugin in Docker that exercises the mock
NVML library.

## Supported NVML Functions

The mock library hand-implements 192 of the 420 NVML functions it exports,
covering the surfaces nvidia-smi and the GPU stack exercise:

- **Device enumeration**: `nvmlDeviceGetCount`, `nvmlDeviceGetHandleByIndex`
- **Device properties**: `nvmlDeviceGetName`, `nvmlDeviceGetUUID`, `nvmlDeviceGetMemoryInfo`
- **Thermal/Power**: `nvmlDeviceGetTemperature`, `nvmlDeviceGetPowerUsage`
- **Clocks**: `nvmlDeviceGetClockInfo`, `nvmlDeviceGetMaxClockInfo`
- **ECC**: `nvmlDeviceGetEccMode`, `nvmlDeviceGetTotalEccErrors`
- **PCIe**: `nvmlDeviceGetPciInfo`, `nvmlDeviceGetCurrPcieLinkGeneration`
- **MIG**: the partition lifecycle — `nvmlDeviceGetMigMode`/`nvmlDeviceSetMigMode`,
  `nvmlDeviceCreateGpuInstance`, `nvmlGpuInstanceCreateComputeInstance`, the
  `Destroy`, `GetInfo`, profile and placement calls behind them, and the MIG
  device handles `nvmlDeviceGetMigDeviceHandleByIndex` enumerates
- **Events**: `nvmlEventSetCreate`, `nvmlEventSetWait` and its `_v1`/`_v2` revisions (EventSetCreate returns `SUCCESS`; the waits deliver an injected or [configured](#nvml-events-and-recovery-action-optional) Xid, return `ERROR_GPU_IS_LOST` immediately once a lost/`fallen_off_bus` device has tripped, otherwise block for the caller's timeout and return `TIMEOUT`)
- **Structured GPU Operational Events** (driver 615+): `nvmlEventSetRegisterGpuOperationalEvents_v1`, `nvmlEventSetWait_v3`, `nvmlEventSetGetContextCount_v1`, `nvmlEventSetGetContextInfo_v1`, `nvmlEventSetGetContextData_v1`, `nvmlEventSetGetGpuOperationalEventContextLegacyXid_v1` (the same injected or configured Xid, as a structured event with one legacy-Xid context record for a subscribed GPU and as the classic event bit otherwise; see [Failure Injection](../../../docs/helm-chart.md#failure-injection))

The remaining 228 exports are generated stubs returning
`NVML_ERROR_NOT_SUPPORTED`, so the library links against any consumer.

## Regenerating Stubs

The stub generator creates stubs for NVML functions without hand-written implementations:

```bash
# From repo root; resolves go-nvml's nvml.go / nvml.h for the generator
make gen

# Or by hand, resolving the module cache path yourself
go mod download github.com/NVIDIA/go-nvml
export GO_NVML_DIR=$(go list -m -f '{{.Dir}}' github.com/NVIDIA/go-nvml)
cd pkg/gpu/mocknvml/bridge && go generate
```

When adding new NVML function implementations, add them to the appropriate
bridge file (e.g., `device.go`) and regenerate stubs.

## Limitations

- **Maximum 8 GPUs**: The mock library supports a maximum of 8 simulated GPUs
  (`MaxDevices = 8`). This limit is enforced by the underlying `dgxa100` mock
  implementation and handle table. If your YAML config defines more than 8
  devices, only the first 8 will be created. This matches the typical DGX A100
  system configuration.
- **Read-only simulation**: No actual GPU operations
- **Static device properties**: Device properties set at initialization
- **MIG repartitioning moves the NVML view only**: the partition lifecycle is
  implemented, but `/dev/nvidia-caps` and `/proc/driver/nvidia-caps/mig-minors`
  are staged once at pod start, so what a node can allocate stays the layout it
  booted with
- **Process list**: Always empty (configurable in YAML)

## Troubleshooting

### Library Not Found

```bash
# Verify library exists
ls -la pkg/gpu/mocknvml/libnvidia-ml.so*

# Check library dependencies
ldd pkg/gpu/mocknvml/libnvidia-ml.so

# Set library path
export LD_LIBRARY_PATH=$(pwd)/pkg/gpu/mocknvml:$LD_LIBRARY_PATH
```

### Symbol Not Found

```bash
# List exported symbols
nm -D pkg/gpu/mocknvml/libnvidia-ml.so | grep nvml
```

### Build Errors

```bash
# Clean and rebuild
make -C pkg/gpu/mocknvml clean
make -C pkg/gpu/mocknvml

# Regenerate bridge if needed
make gen
```

## Contributing

When adding new features:
1. Follow NVIDIA Go coding patterns (see `go-nvml` for reference)
2. Add unit tests for new functionality
3. Update this README with new configuration options
4. Ensure Docker build still works
5. Run tests with race detection: `go test -race ./...`
6. Run linter: `golangci-lint run ./pkg/gpu/mocknvml/engine/...`

## License

Apache License 2.0 - See LICENSE file in repository root.

## Related Projects

- [go-nvml](https://github.com/NVIDIA/go-nvml) - Official NVIDIA Go bindings
  for NVML
- [k8s-device-plugin](https://github.com/NVIDIA/k8s-device-plugin) - NVIDIA
  device plugin for Kubernetes
- [nvidia-container-toolkit](https://github.com/NVIDIA/nvidia-container-toolkit)
  - Container toolkit for GPU support
