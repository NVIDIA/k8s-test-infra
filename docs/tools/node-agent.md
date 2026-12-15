# node-agent

The process the nvml-mock DaemonSet runs. A single `start` command compiles a
GPU profile into on-host state, keeps the node converged as that profile
changes, and serves the two probes the kubelet reads.

[Node Daemon](../components/node-daemon.md) covers what it does on the node —
the simulators it drives, the reconcile waves and teardown. This page is the
command line.

## Flags

All flags belong to the `start` subcommand. Where an environment variable is
listed, the flag wins when both are set.

| Flag | Environment variable | Default | Description |
|------|----------------------|---------|-------------|
| `--feature-gates` | `MOKKA_FEATURE_GATES` | empty | Comma-separated `Name=true\|false` pairs. See [Feature Gates](../feature-gates.md) |
| `--config-source` | — | `file` | Read a local profile (`file`) or poll a configured HTTPS endpoint (`control-plane`). |
| `--config` | `MOKKA_AGENT_CONFIG` | none | Path to the mock NVML YAML profile. Required only in file mode. |
| `--control-plane-url` | — | none | Root HTTPS URL of the delivery server. |
| `--control-plane-ca` | — | system trust | Optional PEM trust bundle for that endpoint. |
| `--control-plane-token-file` | — | none | File containing the rotating delivery bearer token. |
| `--control-plane-checkpoint-dir` | — | none | Directory for the last applied snapshot. |
| `--control-plane-poll-interval` | — | `30s` | Time between successful polls, before jitter. |
| `--topology` | `MOKKA_AGENT_TOPOLOGY` | empty | Path to the cluster ComputeDomain topology document |
| `--host-root` | `MOKKA_AGENT_HOST_ROOT` | `/host` | Where the host filesystem is mounted in this process's namespace |
| `--health-addr` | `MOKKA_AGENT_HEALTH_ADDR` | `:9090` | Address for `/healthz`, `/readyz`, `/stagedz` and `/startedz`; empty disables all four. `/stagedz` passes once the latest Stage wave has written the driver tree; the NRI plugin gates on it. `/startedz` also waits for the first Apply wave to return; the chart's startup probe reads it |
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
| `--container-runtime-restart` | `MOKKA_AGENT_CONTAINER_RUNTIME_RESTART` | `systemd` | How the container runtime picks up a configuration change: `systemd`, or `none` to leave the restart to the operator. Control-plane delivery with agent-managed containerd requires `systemd`. `systemd` needs `hostPID: true` so the host's `systemctl` can see systemd |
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

- `--config` and `--topology` are re-read every 5s. State is emitted once at
  startup and then only when the bytes of either document change.
- An unset `--topology`, or one naming a file that does not exist, reads as
  *this cluster declares no topology*. Any other read failure is an error,
  because a nil document would retract the topology already staged on the node.
- A read error on either document keeps the cached state, so a briefly
  unreadable ConfigMap does not tear the node's mock GPUs down.
- In file mode, before the first reconcile, the runtime overrides
  `nvml-mock-ctl` writes are cleared at both locations the mock NVML engine resolves:
  `<host-root>/var/lib/nvml-mock/config/overrides.yaml` and
  `<host-root>/var/lib/nvml-mock/driver/config/overrides.yaml`. Restarting the
  pod is therefore the way back to the pristine profile.

### Control-plane source

The polling client is implemented. To use it, deploy the agent manually with
`--config-source=control-plane` and supply a server implementing the
[authenticated node-state endpoint](../../enhancements/meps/0001-mokka-control-plane/node-agent-delivery.md).
The in-tree control plane does not serve this endpoint, and the nvml-mock
chart has no switch for this mode. Follow
[#1285](https://github.com/NVIDIA/k8s-test-infra/issues/1285) and
[#1287](https://github.com/NVIDIA/k8s-test-infra/issues/1287) for the remaining work.

- Run the agent in a Kubernetes Pod with in-cluster service account credentials.
  Set `NODE_NAME` from `spec.nodeName` using the Downward API. To verify the
  Node's UID, grant the service account only `get` on the cluster-scoped
  `nodes` resource for this lookup; restrict it to that Node's name with
  `resourceNames` where practical. No Node list, watch, or write access is needed.
- Mount a separate bearer credential at `--control-plane-token-file`. The
  endpoint must authorize that token for this Node. Do not reuse the Kubernetes
  API token. The agent rereads the delivery token on each request.
- Set `--control-plane-url` to a root HTTPS URL, such as
  `https://delivery.example.com` (an optional trailing slash is allowed). Do
  not include a path prefix, credentials, query, or fragment.
- Point `--control-plane-checkpoint-dir` at an absolute path to an existing,
  writable, agent-owned `0700` directory on storage that survives agent Pod
  replacement. The directory must not be a symlink or be inside the injected
  driver tree.
- Set `--control-plane-poll-interval` to a duration greater than `0` and at most
  `5m`. The bounds apply to the configured interval, before jitter or retries.

#### Exclusive host assets

Use control-plane mode only on a dedicated simulation node with one node
agent. Do not run file mode, a real GPU driver/CDI publisher, or another
installer that uses the same host assets on the node. This reservation lasts
for the entire deployment, even while the node is unassigned. The checkpoint
lock prevents concurrent agents using the same directory; it cannot protect
against a second deployment using a different directory or external writers.

At first startup, the agent checks that `/var/lib/nvml-mock` is absent or
empty and that `/run/cdi/{nvidia.yaml,nvml-mock-nri.yaml}`,
`/run/nvidia/driver`, and the NFD `nvml-mock.features` file are absent. It also
checks the fabric readiness marker if configured and Mokka's toolkit directory
and containerd drop-in if the agent manages the runtime. These are host paths;
mount the actual node assets at the paths the agent checks. Existing files
(including dangling symlinks) block startup rather than being taken over.
Delivery startup does not reset node-local runtime overrides.

The agent persists its reservation alongside the checkpoint so a replacement
can clean up its own interrupted first apply. Keep that directory private and
node-local, with the same host assets and paths across Pod replacements. Do not
copy it between nodes, pre-create the reservation marker, or start with a draft
checkpoint that has no reservation. Resolve existing artifacts and receipts
with the previous owner offline before provisioning a fresh deployment; the
agent does not migrate them or delete them to make its check pass.

A node can start without an assignment. In that case `/startedz` waits for the
first staging and apply waves, which may never run while the node stays idle.
If the deployment must tolerate idle startup, use `/healthz` for the startup
probe instead. This does not signal readiness or replace the `/stagedz` gate
for device injection. If dependent containers rely on the `/startedz` startup
barrier, require an assignment within the startup probe budget.

#### Host mounts and publication

Run one privileged agent per dedicated node. Reserve the staging tree, driver
bind mount, CDI files and NFD feature file below for this agent. Do not run a
file-mode agent (including the nvml-mock chart's agent) on the same node, or
allow a real driver, toolkit or other component to write those assets or
publish the same CDI identities. Before switching modes, drain the node, stop
the old publisher and clean up its artifacts; do not point delivery at a live
installation. Managed host NUMA simulation is not supported in delivery mode;
leave `--numa-simulation` off (`MOKKA_NUMA_SIMULATION` unset or `false`).

Use host-backed volumes, not Pod-local volumes, for staging and publication.
With the default `--host-root=/host`, mount these host paths read-write:

| Node path | Agent mount path | Purpose |
| --- | --- | --- |
| `/var/lib/nvml-mock` | `/host/var/lib/nvml-mock` | Staged driver, device nodes, simulator state and sockets. Also mount the same volume at `/var/lib/nvml-mock` in containers in the agent Pod that use host-absolute staging paths. |
| `/run/nvidia` | `/host/run/nvidia` | The agent bind-mounts the staged tree at `driver` here. Set `mountPropagation: Bidirectional` so the bind and unmount reach the host. Kubernetes requires a privileged container for this propagation; staging also creates character devices. Consumers that mount this directory before publication and must see the later bind need `HostToContainer` propagation. |
| `/run/cdi` (often `/var/run/cdi`) | `/host/run/cdi` | The agent publishes `nvidia.yaml` and `nvml-mock-nri.yaml` here. The runtime must read the same host directory. |
| `/etc/kubernetes/node-feature-discovery/features.d` | `/host/etc/kubernetes/node-feature-discovery/features.d` | The agent writes `nvml-mock.features` for NFD's local source. |

If using the NRI plugin, enable NRI in the runtime and make the socket and the
host staging and CDI directories visible to the plugin. Point its
`--agent-staged-url` at `/stagedz` and set `--staging-lock-path` on both the
agent and plugin to a shared file outside the injected tree to gate device
injection.

#### Runtime prerequisites

- **Agent-managed containerd:** Use containerd 1.7 or later on the host's
  `PATH` and configure `--container-runtime=containerd`,
  `--container-runtime-restart=systemd` and `hostPID: true`. Mount the host root
  at `--host-fs` (normally `/host`, read-only with `HostToContainer`
  propagation) so the agent can chroot to run the host's `systemctl`. Provide
  writable host mounts for `/usr/bin`, `/usr/local/nvml-mock` and
  `/etc/nvidia-container-runtime` under `--host-root`. Mount the host directory
  holding the main containerd config file (normally `/etc/containerd`)
  read-write **at the same absolute path** in the agent container, not under
  `/host`; `nvidia-ctk` updates the main config and writes the drop-in there.
  `--container-runtime-restart=none` is rejected with managed containerd in
  delivery mode: the agent cannot verify a manual restart before committing
  the snapshot.
- **Operator-managed runtime:** Set `--container-runtime=` to leave runtime
  setup to the operator. The agent still writes CDI specs. Configure the
  runtime to consume them from the host CDI directory and make the hook used
  by the NVIDIA spec (`/usr/bin/nvidia-cdi-hook`) available on the host before
  enabling delivery. If another installer owns the toolkit, the agent can
  stand aside from runtime setup, so do not treat successful publication as
  proof that the runtime is configured to inject devices.

#### Apply and withdrawal

A successful reconcile persists the snapshot and its cursor together. On
restart, an error looking up the Node in the Kubernetes API blocks checkpoint
recovery and delivery polling for that attempt. A delivery endpoint outage is
different: if the API confirms the same Node UID and the delivery origin
matches, the agent can re-apply the last saved assignment locally.

- **Matching pending withdrawal:** Resume the withdrawal locally instead of
  replaying the old assignment, even if delivery is unreachable. Do not fetch
  another snapshot until the withdrawal completes and its cursor is saved.
- **Matching completed withdrawal (tombstone):** Stay idle without repeating
  cleanup unless the agent recorded ownership for a newer assignment but was
  interrupted before saving it as applied. In that case, clean up any partial
  publication before polling. In either case, report the tombstone cursor as
  `LastApplied` when polling. Any recorded newer assignment intent still sets
  the minimum cursor the agent will accept.
- **Stale known ownership:** If the API confirms that the Node is absent,
  being deleted, or replaced, or if the delivery origin changed, withdraw
  assets covered by the trusted ownership record instead of replaying the
  checkpoint. This cleanup does not require the delivery endpoint or a live
  Node. Do not fetch while the Node is absent or being deleted.
- **Unknown ownership:** If the agent cannot establish ownership, for example
  because an existing reservation has lost its receipt, it neither replays
  nor cleans up host state and does not poll delivery. Resolve ownership
  offline before proceeding.

The agent does not fall back to the chart during an outage.

A published withdrawal closes the staging gate and removes assignment-owned
publication; it does not evict workloads or revoke devices already injected
into running containers. Drain the Node before changing or withdrawing an
in-use assignment. Long-running NVML processes retain their loaded baseline;
do not assume rewriting the config updates those processes in place.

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

## See also

- [Command-line tools](README.md)
- [Node Daemon](../components/node-daemon.md) — what it does on the node
- [Configuration](../configuration.md) — every profile field it compiles
- [Runtime Control](../nvml-mock-ctl.md) — changing state without a restart
