# node-agent

The process the nvml-mock DaemonSet runs. Its `start` command compiles a GPU
profile into on-host state, keeps the node converged as that profile changes,
and serves the two probes the kubelet reads. On a host without Kubernetes,
[`purge`](#purge) removes what a standalone install left.

[Node Daemon](../components/node-daemon.md) covers what it does on the node —
the simulators it drives, the reconcile waves and teardown. This page is the
command line.

## Flags

The flags in this table belong to the `start` subcommand; [`purge`](#purge)
has its own. Each also reads one environment variable; the flag wins when both
are set.

| Flag | Environment variable | Default | Description |
|------|----------------------|---------|-------------|
| `--feature-gates` | `MOKKA_FEATURE_GATES` | empty | Comma-separated `Name=true\|false` pairs. See [Feature Gates](../feature-gates.md) |
| `--config` | `MOKKA_AGENT_CONFIG` | none | Path to the mock NVML YAML profile. Required — an unset value fails startup with `--config is required` |
| `--topology` | `MOKKA_AGENT_TOPOLOGY` | empty | Path to the cluster ComputeDomain topology document |
| `--mode` | `MOKKA_AGENT_MODE` | `node` | Where the agent runs: `node`, in a pod on a Kubernetes node, or `standalone`, as a service on a host without Kubernetes. `standalone` changes defaults only: `--host-root` and `--host-fs` default to `/`, `--nfd-features` to `false`, `--api-socket` to `/run/mokka/api.sock`, and the `NodeNetworkSurfaces` feature gate to off. A flag or environment variable you set keeps its value, and so does a gate named in `--feature-gates`. `AllBeta=true` names no single gate, so it does not keep `NodeNetworkSurfaces` on. Any other value, empty included, fails startup with `unknown --mode "<value>" (node or standalone)` |
| `--host-root` | `MOKKA_AGENT_HOST_ROOT` | `/host` | Where the host filesystem is mounted in this process's namespace |
| `--payload-root` | `MOKKA_AGENT_PAYLOAD_ROOT` | `/` | Directory the image artifacts the agent stages resolve under, such as the mock libraries, the bundled nvidia-smi and the shims. `/` takes them from the node agent's image; a host without the image sets the directory a release tarball is unpacked into. Not rooted at `--host-root`. Must be absolute: any other value, empty included, fails startup with `--payload-root must be absolute, got "<value>"` |
| `--nfd-features` | `MOKKA_AGENT_NFD_FEATURES` | `true` | Write the NFD local-source feature file `<host-root>/etc/kubernetes/node-feature-discovery/features.d/nvml-mock.features`, from which NFD labels the node `feature.node.kubernetes.io/pci-10de.present=true`. See [Node Labels](../helm-chart.md#node-labels). `false` writes none, and the agent still removes the file when it stops. `--mode=standalone` defaults it to `false` |
| `--health-addr` | `MOKKA_AGENT_HEALTH_ADDR` | `:9090` | Address for `/healthz`, `/readyz`, `/stagedz` and `/startedz`; empty disables all four. `/stagedz` passes once the latest Stage wave has written the driver tree; the NRI plugin gates on it. `/startedz` also waits for the first Apply wave to return; the chart's startup probe reads it |
| `--api-socket` | `MOKKA_AGENT_API_SOCKET` | empty | Unix socket the fault API serves on, with mode 0660; its parent directory is created. Requests on it need no token: the socket's owner and group may change any simulated GPU. `--mode=standalone` defaults it to `/run/mokka/api.sock`; set it empty to serve none. A socket left by an agent that crashed is replaced. One another agent answers on fails startup with `another agent serves <path>`, and a file that is not a socket with `<path> exists and is not a socket`. Not rooted at `--host-root` |
| `--api-addr` | `MOKKA_AGENT_API_ADDR` | empty | TCP address the fault API also serves on, over TLS 1.2 or later. Each request needs `Authorization: Bearer <token>` with the token in `--api-token-file`, or gets 401. Needs `--api-tls-cert`, `--api-tls-key` and `--api-token-file`: without them startup fails with `--api-addr needs` and the flags missing, such as `--api-addr needs --api-token-file`. Empty serves none |
| `--api-tls-cert` | `MOKKA_AGENT_API_TLS_CERT` | empty | PEM certificate the fault API presents on `--api-addr`. A certificate and key that do not load fail startup |
| `--api-tls-key` | `MOKKA_AGENT_API_TLS_KEY` | empty | PEM private key of `--api-tls-cert` |
| `--api-token-file` | `MOKKA_AGENT_API_TOKEN_FILE` | empty | File holding the bearer token `--api-addr` requires. Surrounding whitespace is no part of the token, so a file written with `echo` works. A file with no token fails startup with `--api-token-file <path> is empty` |
| `--shutdown-timeout` | `MOKKA_AGENT_SHUTDOWN_TIMEOUT` | `30s` | Budget for teardown on SIGINT/SIGTERM |
| `--resync-interval` | `MOKKA_AGENT_RESYNC_INTERVAL` | `1m` | Re-read `--config` and `--topology` this often regardless of filesystem events; `0` relies on events alone |
| `--pci-discovery` | `MOKKA_AGENT_PCI_DISCOVERY` | `false` | Prepare the shared [PCI discovery](../components/nri-plugin.md#pci-discovery) tree and remap conflicting PCI domains across the node. The chart sets this flag only when NRI is enabled and `nri.hostSys.pciDiscovery.podSelectors` is nonempty. |
| `--staging-lock-path` | `MOKKA_AGENT_STAGING_LOCK_PATH` | empty | Lock file taken exclusively while staging or tearing down, which the NRI plugin shares while deciding each adjustment. Must be outside the injected overlay. At shutdown the agent waits at most half of `--shutdown-timeout` for it. Empty disables the gate; the chart sets it when `nri.enabled` |
| `--imex-download-timeout` | `MOKKA_IMEX_DOWNLOAD_TIMEOUT` | `1m` | Time limit of one download attempt of the pinned IMEX archive, while the `IMEXDownload` feature gate is on. The chart sets it from `imex.binaries.download.timeout` |
| `--imex-provided-dir` | `MOKKA_IMEX_PROVIDED_DIR` | `/opt/mokka/imex` | Directory holding the pinned IMEX archive under the file name NVIDIA publishes it with. On multi-node NVLink profiles the agent verifies it against the pinned SHA-256 and stages IMEX into the driver tree. Without a matching archive there or in the node cache, it downloads one while the `IMEXDownload` feature gate is on, and otherwise stages none and stays ready. The chart sets it when `imex.binaries.image` is set, and copies the archive there from that image |
| `--log-level` | `MOKKA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. `warning` is an alias of `warn`; empty falls back to `info` |
| `--log-format` | `MOKKA_LOG_FORMAT` | `json` | `json` or `plain`; empty falls back to `json` |
| `--ib-mode` | `MOCK_IB` | `off` | InfiniBand tier: `off`, `sysfs` (render only) or `full` (adds the mock-ib daemon). Empty reads as `off` |
| `--ib-fabric` | `MOCK_IB_PING_FABRIC` | `false` | Cross-pod fabric relay; required for multi-node `ibping` and `iblinkinfo` |
| `--ib-fabric-port` | `MOCK_IB_PING_PORT` | `18515` | TCP port for that relay |
| `--lldpd-socket` | `MOKKA_LLDPD_SOCKET` | `/run/nvml-mock/lldpd/lldpd.socket` | Control socket of the node's `lldpd`, which runs in the node's network namespace on the simulated Ethernet ports and lists each scale-out port's switch. Not rooted at `--host-root`: the chart mounts the host's `/run/nvml-mock/lldpd` at the same path. See [LLDP neighbors](../components/node-daemon.md#lldp-neighbors) |
| `--lldpd-socket-group` | `MOKKA_LLDPD_SOCKET_GROUP` | `0` | Numeric group the socket gets, with mode 0660. The chart sets it from `nodeAgent.lldp.socketGroup` |
| `--fabricmanager-init-delay` | `MOCK_FABRICMANAGER_INIT_DELAY` | `0` | Withhold fabric readiness for this long, simulating NVSwitch registration latency |
| `--kernel-log` | `MOCK_NVML_KMSG` | `/dev/kmsg` | Kernel log to announce injected Xids on, the way a driver's printk does. Empty announces nowhere, which is what the chart sets unless `nodeAgent.kernelLog.enabled` grants the device. Not rooted at `--host-root` |
| `--load-rdma-modules` | `MOKKA_LOAD_RDMA_MODULES` | `false` | Load `ib_core`, `ib_uverbs` and `ib_umad` with `modprobe` on a node whose kernel lacks `/sys/class/infiniband`, `infiniband_verbs` or `infiniband_mad`, so selected containers get the simulated RDMA classes. Needs the node's `/lib/modules` at the same path; the chart sets both unless `nodeAgent.rdmaModules.load` is false. See [the merged `/sys`](../components/nri-plugin.md#the-merged-sys) |
| `--stale-ports-path` | `MOKKA_STALE_PORTS_PATH` | empty | The NRI plugin's list of running selected containers whose ports were re-created since they started; each new list is a Warning Event `SysOverlayStalePorts` on the agent's pod. Empty watches none. The chart sets it on nodes that serve the [merged `/sys`](../components/nri-plugin.md#the-merged-sys) |
| `--rdma-placeholders-addr` | `MOKKA_AGENT_RDMA_PLACEHOLDERS_ADDR` | empty | Loopback address and port where the NRI plugin asks for [RDMA placeholders](../components/node-daemon.md#rdma-device-files); a peer off loopback gets 403. An address that isn't loopback, or a listener that fails, serves none: the agent logs why, reports it in `/readyz` as the `rdma-placeholders` component and keeps running. Empty serves none. The chart sets `127.0.0.1:9094` on nodes that serve the [merged `/sys`](../components/nri-plugin.md#the-merged-sys) |
| `--container-runtime` | `MOKKA_AGENT_CONTAINER_RUNTIME` | empty | The container runtime to set up: install the NVIDIA container runtime and make it the default `nvidia` handler, reverted when the agent stops. `containerd` is the only one so far; empty leaves the node's container runtime alone. See [Container runtime setup](../components/node-daemon.md#container-runtime-setup). The chart sets it |
| `--container-runtime-restart` | `MOKKA_AGENT_CONTAINER_RUNTIME_RESTART` | `systemd` | How the container runtime picks up a configuration change: `systemd`, or `none` to leave the restart to the operator. `systemd` needs the agent in the host's PID namespace, because the host's `systemctl` refuses to talk to a systemd it cannot see; the chart sets `hostPID` for it |
| `--container-runtime-config` | `MOKKA_AGENT_CONTAINER_RUNTIME_CONFIG` | empty | The runtime's main configuration file on the host; empty takes the runtime's default, `/etc/containerd/config.toml`. `nvidia-ctk` edits it at the same path in the agent's container, so the host's directory must be mounted there, as the chart does |
| `--container-runtime-config-dir` | `MOKKA_AGENT_CONTAINER_RUNTIME_CONFIG_DIR` | empty | The runtime's config dir on the host, which its configuration file imports and where Mokka's config file goes; must be under the configuration file's directory. Empty takes `/etc/containerd/conf.d` |
| `--container-runtime-systemd-unit` | `MOKKA_AGENT_CONTAINER_RUNTIME_SYSTEMD_UNIT` | empty | The systemd unit restarted on a change; empty takes `containerd` |
| `--container-runtime-nri-socket` | `MOKKA_AGENT_CONTAINER_RUNTIME_NRI_SOCKET` | empty | Turns NRI on in the container runtime at this socket on the host, where the NRI plugin connects; empty leaves NRI as the node has it |
| `--host-fs` | `MOKKA_AGENT_HOST_FS` | `/host` | The host's whole root filesystem, which the host's `systemctl` runs chrooted into to restart the container runtime. The chart mounts it read-only at `/host`, the same path as `--host-root` |

An unrecognized `--log-level`, `--log-format`, `--ib-mode` or
`--container-runtime-restart`, a relative container runtime path, or an
unsupported `--container-runtime` fails startup
rather than falling back silently, so a typo in a Helm value stops the pod
instead of running it in the wrong mode. Any error out of `start` prints as
`node-agent: <error>` on stderr and exits `1`.

### Inputs with no flag

`GPU_COUNT`, `DRIVER_VERSION`, `NODE_NAME`, `HOSTNAME`,
`MOCK_FABRICMANAGER_STATE_DIR`, `IMEX_CHANNEL_MAJOR` and `IMEX_CAPS_MAJOR`
(used only on multi-node NVLink profiles) are read where the profile is compiled into state rather than by any
simulator, so no flag shadows them. The chart sets them — see
[Configuration](../configuration.md).

## Behaviour the flag list does not show

- `--config` and `--topology` are re-read 100 ms after the last file event
  that names either document, the board's MIG profile table, or a `..` entry
  Kubernetes renames a ConfigMap through, or after a watch error. Events for
  other files in the same directories neither trigger nor delay a re-read.
  Both are also re-read every `--resync-interval`, whatever the events. State
  is emitted once at startup and then only when the bytes of either document
  or of the MIG profile table change.
- An unset `--topology`, or one naming a file that does not exist, reads as
  *this cluster declares no topology*. Any other read failure is an error,
  because a nil document would retract the topology already staged on the node.
- A read error on either document keeps the cached state, so a briefly
  unreadable ConfigMap does not tear the node's mock GPUs down.
- Before the first reconcile, the agent clears the runtime overrides
  `nvml-mock-ctl` writes at both locations the mock NVML engine resolves,
  `<host-root>/var/lib/nvml-mock/config/overrides.yaml` and
  `<host-root>/var/lib/nvml-mock/driver/config/overrides.yaml`, as often as its
  mode calls for:
    - `--mode=node` clears them on every start. Restarting the pod is
      therefore the way back to the pristine profile.
    - `--mode=standalone` keeps them across agent restarts, together with the
      Xids already announced on `--kernel-log`, which it records in
      `<host-root>/var/lib/nvml-mock/kernellog/announced.json` so a restarted
      agent does not print them again. It clears both after a host reboot (a
      new boot ID in `<host-root>/proc/sys/kernel/random/boot_id`) or a
      change to the `--config` profile. To tell, it records the boot ID and
      the profile's SHA-256 in
      `<host-root>/var/lib/nvml-mock/standalone/boot`. A boot ID it cannot
      read counts as a new boot.

## Usage

Against the source tree, with a profile from the repo:

```bash
go run ./cmd/node-agent start \
  --config ./deployments/nvml-mock/helm/nvml-mock/profiles/a100.yaml \
  --host-root /tmp/mokka-host \
  --health-addr :9091
```

The chart renders this command line into the nvml-mock DaemonSet. It drops
`--topology` when `topology.enabled` is false, and every flag from
`--container-runtime` on when `nodeAgent.containerRuntime.enabled` is false.
With `nri.enabled` it adds `--staging-lock-path`, and
`--container-runtime-nri-socket` set to `nri.socketPath`:

```text
/usr/local/bin/node-agent start \
  --config=/etc/nvml-mock/config.yaml \
  --topology=/etc/nvml-mock/topology/topology.yaml \
  --host-root=/host \
  --health-addr=:9091 \
  --log-level=info \
  --log-format=json \
  --shutdown-timeout=5s \
  --resync-interval=1m \
  --container-runtime=containerd \
  --container-runtime-restart=systemd \
  --container-runtime-config=/etc/containerd/config.toml \
  --container-runtime-config-dir=/etc/containerd/conf.d \
  --container-runtime-systemd-unit=containerd \
  --host-fs=/host
```

Three of those differ from the binary's own defaults in ways that matter, so a
chart install does not behave like a bare `node-agent start`: the probes listen
on `:9091`, teardown gets `nodeAgent.shutdownTimeout` — 5s by default — rather
than 30s, and the container runtime is set up.

The InfiniBand and fabricmanager flags are not templated. The chart drives those
simulators through `MOCK_IB`, `MOCK_IB_PING_FABRIC`, `MOCK_IB_PING_PORT` and
`MOCK_FABRICMANAGER_INIT_DELAY`, which reach the same fields.

The binary is installed in the nvml-mock image at `/usr/local/bin/node-agent`.

## purge

Removes what a standalone install, an agent run with `--mode=standalone`,
leaves on its host. It is the uninstall step: stop the agent, then run it as
root.

```bash
node-agent purge [--host-root=/] [--api-socket=/run/mokka/api.sock] [--force]
```

| Flag | Environment variable | Default | Description |
|------|----------------------|---------|-------------|
| `--host-root` | `MOKKA_AGENT_HOST_ROOT` | `/` | Where the host filesystem is mounted in this process's namespace. Must be absolute: any other value, empty included, fails with `refusing to purge: --host-root must be an absolute path` |
| `--api-socket` | `MOKKA_AGENT_API_SOCKET` | `/run/mokka/api.sock` | Unix socket a running agent serves the fault API on, read from the variable `start` reads. Not rooted at `--host-root`. Empty, as a blank variable sets it, fails with `cannot tell whether mokka-agent is running: dial unix: missing address` |
| `--force` | none | `false` | Purge even while VM attachments exist |

Below `--host-root`, purge removes:

- `var/lib/nvml-mock`, the staging area: the staged driver tree with its
  runtime overrides, and `standalone/boot` and `kernellog/announced.json`,
  which standalone mode keeps across agent restarts.
- `run/mokka`, the fault API's directory.
- `run/nvidia/driver`, once it has unmounted the agent's own bind mount of the
  driver tree there, and then `run/nvidia` if that left it empty.

It prints `removed <path>` for each of the first three that existed, so a
second run prints nothing. `/run/cdi` stays: the agent removes its CDI specs
when it stops.

Purge removes nothing, prints `node-agent: <error>` on stderr and exits `1`
when:

- An agent answers on `--api-socket`: `mokka-agent is running (fault API answers on <path>); stop it first`. A socket that is missing, or that refuses the connection as the one a crashed agent leaves does, means no agent runs. Any other failure to connect, such as `permission denied` for a user who may not use a root agent's socket, fails with `cannot tell whether mokka-agent is running: <error>`.
- A VM attachment exists, a `var/lib/nvml-mock/vms/<vm>/attachment.yaml`, and `--force` is not set: `VM attachments exist: <vm>, <vm>; detach them or pass --force`, with the VMs sorted.
- `<host-root>/proc/self/mountinfo` lists a mount point at or under a path purge removes, so removal would cross into another filesystem: `refusing to purge across mounts: <mount point>, <mount point>; unmount them first`, in the mount table's order. A foreign mount on `run/nvidia/driver` counts: purge unmounts only the agent's own. A path counts both as given and past its symlinks, so a mount behind a symlinked `/var` or `/run` blocks it too. This check runs after purge released the agent's own bind mount of the driver tree, so that mount is gone when it refuses; the agent mounts it again when it next starts.

Purge tells that the agent runs only from `--api-socket`: an agent started
with another socket, or with none, passes the first check.

## See also

- [Command-line tools](README.md)
- [Node Daemon](../components/node-daemon.md) — what it does on the node
- [Configuration](../configuration.md) — every profile field it compiles
- [Runtime Control](../nvml-mock-ctl.md) — changing state without a restart
