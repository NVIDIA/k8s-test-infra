# nri-plugin

The binary behind the NRI sidecar in Mokka's node DaemonSet. It
registers with containerd over the
[NRI](https://github.com/containerd/nri) socket, subscribes to
`CreateContainer` only, and edits containers as they are created so a workload
given GPUs the usual way, or opted in with the `nvml-mock.nvidia.com/devices`
annotation, sees mock GPUs.

[NRI Plugin](../components/nri-plugin.md) covers what it decides and why —
which containers are injected, how it recognises a device plugin or DRA
allocation, when a container is left alone, and why it fails open. This page is
the command line.

The chart runs it by default; `nri.enabled=false` removes the sidecar. The
sidecar runs as root with `allowPrivilegeEscalation: false` and no
service account token. It mounts the NRI socket directory read-write and shares
the node pod's overlay and CDI spec directories read-only. See [NRI pod
lifecycle](../helm-chart.md#nri-pod-lifecycle) for startup, shutdown, and
Kubernetes 1.28 compatibility behavior.

## Probes

A plugin that fails open fails invisibly, so `--health-addr` serves two probes.
An empty value disables them.

`GET /readyz` returns `503` while the plugin is not registered with the runtime,
which turns every window in which injection has silently stopped into a NotReady
pod. Registration is set when containerd calls `Configure` and cleared when the
runtime closes the connection. The `host-sys-pod-selectors` component reports
ignored entries from `--host-sys-pod-selectors` and `--pci-discovery-pod-selectors`
without failing the probe.

`GET /healthz` returns `503` only when a `CreateContainer` handler has been in
flight for longer than **twice** the request timeout the runtime reported at
registration. The multiplier buys one whole extra timeout before the kubelet is
asked to restart the plugin, so a single slow but completing request cannot
cause a restart. Where the runtime reports no timeout, the NRI client library's
2s fallback applies, putting the threshold at 4s.

Both write the failure reason as the response body, so it is legible in
`kubectl describe pod`.

## Flags

Every flag also reads an environment variable; the flag wins when both are set.

| Flag | Environment variable | Default | Description |
|------|----------------------|---------|-------------|
| `--feature-gates` | `MOKKA_FEATURE_GATES` | empty | Comma-separated `Name=true\|false` pairs. See [Feature Gates](../feature-gates.md) |
| `--log-level` | `MOKKA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. `warning` is an alias of `warn`; empty falls back to `info` |
| `--log-format` | `MOKKA_LOG_FORMAT` | `json` | `json` or `plain`; empty falls back to `json` |
| `--health-addr` | `MOKKA_NRI_HEALTH_ADDR` | `:8080` | Address for `/healthz` and `/readyz`; empty disables them |
| `--agent-staged-url` | `MOKKA_NRI_AGENT_STAGED_URL` | empty | Node agent's `/stagedz` URL. When set, containers are adjusted only while the agent reports its tree staged; otherwise they are left unmodified and each is logged as a warning. Set together with `--staging-lock-path` |
| `--staging-lock-path` | `MOKKA_NRI_STAGING_LOCK_PATH` | empty | Node agent's staging lock, held shared while each adjustment is decided. Must be outside the injected overlay. Set together with `--agent-staged-url` |
| `--agent-rdma-placeholders-url` | `MOKKA_NRI_AGENT_RDMA_PLACEHOLDERS_URL` | empty | Node agent's RDMA placeholder URL, on the pod's loopback. When set, a selected container whose spec lists files under its hostPath `/dev/infiniband` that the simulated ones lack, as a privileged container's does, gets a placeholder for each and the simulated files; otherwise it keeps the node's `/sys` and files (see [RDMA device files](../components/nri-plugin.md#rdma-device-files)). The chart sets it to `http://127.0.0.1:9094/rdma-placeholders` with `--node-sysfs-path` |
| `--socket-path` | `MOKKA_NRI_SOCKET_PATH` | `/var/run/nri/nri.sock` | NRI socket path |
| `--plugin-name` | `MOKKA_NRI_PLUGIN_NAME` | `mokka-nri-plugin` | Name this plugin registers with the runtime under |
| `--plugin-index` | `MOKKA_NRI_PLUGIN_INDEX` | `10` | Order against other registered plugins; later indices adjust a container after earlier ones |
| `--excluded-namespaces` | `MOKKA_NRI_EXCLUDED_NAMESPACES` | `kube-system` | Comma-separated namespaces to skip; empty excludes nothing |
| `--opt-out-annotation` | `MOKKA_NRI_OPT_OUT_ANNOTATION` | `nvml-mock.nvidia.com/inject` | Pod annotation key; value `false` disables injection |
| `--overlay-host-path` | `MOKKA_NRI_OVERLAY_HOST_PATH` | `/var/lib/nvml-mock` | Host path for the overlay |
| `--overlay-mount-path` | `MOKKA_NRI_OVERLAY_MOUNT_PATH` | `/opt/nvml-mock` | Container path for the overlay |
| `--ld-preload-shims` | `MOKKA_NRI_LD_PRELOAD_SHIMS` | `libibmockumad`, `libibmockverbs`, `libibmocksys` and `libmockfs` under `driver/usr/local/lib` | Comma-separated shim paths, relative to the overlay mount or absolute. Preload order is list order, so a symbol defined by more than one resolves to the first |
| `--node-name` | `NODE_NAME` | empty | Enables ComputeDomain topology injection when a topology document is staged in the overlay |
| `--topology-host-path` | `MOKKA_NRI_TOPOLOGY_HOST_PATH` | `<overlay-host-path>/topology/topology.yaml` | Host path checked for the staged topology document |
| `--topology-mount-path` | `MOKKA_NRI_TOPOLOGY_MOUNT_PATH` | `<overlay-mount-path>/topology/topology.yaml` | Container path injected as `MOCK_TOPOLOGY_CONFIG` |
| `--device-annotation` | `MOKKA_NRI_DEVICE_ANNOTATION` | `nvml-mock.nvidia.com/devices` | Pod annotation key; value `true` adds `/dev/nvidia*` nodes |
| `--device-host-path` | `MOKKA_NRI_DEVICE_HOST_PATH` | `<overlay-host-path>/driver/dev` | Host path containing the mock `/dev/nvidia*` nodes |
| `--device-injection-mode` | `MOKKA_NRI_DEVICE_INJECTION_MODE` | `raw` | `raw` (device nodes) or `cdi` (CDI reference). Any other value is rejected at startup |
| `--cdi-device-name` | `MOKKA_NRI_CDI_DEVICE_NAME` | `nvml-mock.nvidia.com/gpu=all` | Fully qualified CDI device injected in `cdi` mode |
| `--cdi-spec-host-path` | `MOKKA_NRI_CDI_SPEC_HOST_PATH` | `/var/run/cdi/nvml-mock-nri.yaml` | Spec checked before a CDI reference is emitted; a missing spec falls back to raw injection |
| `--infiniband-annotation` | `MOKKA_NRI_INFINIBAND_ANNOTATION` | `nvml-mock.nvidia.com/infiniband` | Pod annotation key; value `true` enables the mock InfiniBand tools and shims, independently of GPU access |
| `--imex-channel-annotation` | `MOKKA_NRI_IMEX_CHANNEL_ANNOTATION` | `nvml-mock.nvidia.com/imex-channels` | Pod annotation key; value `true` adds `/dev/nvidia-caps-imex-channels/*` nodes |
| `--host-sys-label` | `MOKKA_NRI_HOST_SYS_LABEL` | `nvml-mock.nvidia.com/host-sys` | Pod label key; value `true` selects a container that mounts the node's `/sys` for the [simulated node](../components/nri-plugin.md#node-daemons-that-read-the-node) |
| `--stale-ports-path` | `MOKKA_NRI_STALE_PORTS_PATH` | empty | File where the plugin lists, one `namespace/pod/container` per line, the running containers it gave per-port mounts whose ports were re-created since, for the node agent's `SysOverlayStalePorts` Event. Empty lists none. The chart sets it with `--node-sysfs-path` |
| `--node-sysfs-path` | `MOKKA_NRI_NODE_SYSFS_PATH` | empty | Where the plugin's container mounts the node's `/sys`, to check that a simulated port's interface exists before serving it in the [merged `/sys`](../components/nri-plugin.md#the-merged-sys). Empty serves no ports. The chart sets `/host/sys` where the `NodeNetworkSurfaces` gate is on and the profile declares NIC slots |
| `--host-sys-pod-selectors` | `MOKKA_NRI_HOST_SYS_POD_SELECTORS` | empty | JSON list of Kubernetes label selectors; a pod matching any of them is selected as if it carried the label, unless it sets the label to `false`. A selector that does not parse, has a field a label selector lacks, or has no `matchLabels` entry and no `In` or `Exists` expression is ignored with a Warn log and named in the `host-sys-pod-selectors` component of `/readyz`; the others and the label still apply |
| `--pci-discovery-pod-selectors` | `MOKKA_NRI_PCI_DISCOVERY_POD_SELECTORS` | empty | JSON list from `nri.hostSys.pciDiscovery.podSelectors`. Uses the same selector validation as `--host-sys-pod-selectors` for [PCI discovery](../components/nri-plugin.md#pci-discovery) in each eligible container's own `/sys`. |
| `--imex-channel-host-path` | `MOKKA_NRI_IMEX_CHANNEL_HOST_PATH` | `<overlay-host-path>/driver/dev/nvidia-caps-imex-channels` | Host path containing the mock IMEX channel nodes the node agent stages on multi-node NVLink profiles (`nvlink.multi_node`) |

The three `<overlay-...>` derivations resolve against whatever the overlay flags
ended up being, not against the packaged defaults. An error out of the plugin
prints as `nri-plugin: <error>` on stderr and exits `1`.

!!! note "The CDI vendor is deliberately not `nvidia.com`"

    `nvml-mock.nvidia.com` keeps our device references out of the namespace the
    device plugin and container toolkit own, which is what makes "exactly one
    component emits CDI device references for this container" something you can
    observe in the OCI spec rather than have to assume.

!!! note "The registered name is not the binary name"

    `--plugin-name` is what containerd knows the plugin as. The chart sets it
    from `nri.pluginName`, which is `nvml-mock`; the compiled-in
    `mokka-nri-plugin` applies only to a standalone run.

## Usage

The chart renders this command line, prepending the release namespace to the
excluded namespaces and supplying `NODE_NAME` through the downward API:

```text
/usr/local/bin/nri-plugin \
  --socket-path=/var/run/nri/nri.sock \
  --plugin-name=nvml-mock \
  --plugin-index=10 \
  --overlay-host-path=/var/lib/nvml-mock \
  --overlay-mount-path=/opt/nvml-mock \
  --device-host-path=/var/lib/nvml-mock/driver/dev \
  --opt-out-annotation=nvml-mock.nvidia.com/inject \
  --device-annotation=nvml-mock.nvidia.com/devices \
  --device-injection-mode=raw \
  --cdi-spec-host-path=/var/run/cdi/nvml-mock-nri.yaml \
  --imex-channel-annotation=nvml-mock.nvidia.com/imex-channels \
  --imex-channel-host-path=/var/lib/nvml-mock/driver/dev/nvidia-caps-imex-channels \
  --infiniband-annotation=nvml-mock.nvidia.com/infiniband \
  --excluded-namespaces=<release-namespace>,kube-system \
  --node-name=$(NODE_NAME) \
  --health-addr=:8080 \
  --log-level=info \
  --log-format=json
```

`--cdi-device-name`, the two topology flags and `--ld-preload-shims` are not
templated, so a deployed plugin runs them at their compiled-in defaults.

The opt-ins a workload author writes, each independent of the others:

```yaml
metadata:
  annotations:
    nvml-mock.nvidia.com/devices: "true"
    nvml-mock.nvidia.com/infiniband: "true"
    nvml-mock.nvidia.com/imex-channels: "true"
```

Probing it by hand from a debug pod:

```bash
curl -sS http://<pod-ip>:8080/readyz    # 503 plus a reason while unregistered
curl -sS http://<pod-ip>:8080/healthz   # 503 only when a handler is wedged
```

The binary is installed in the nvml-mock image at `/usr/local/bin/nri-plugin`.

## See also

- [Command-line tools](README.md)
- [NRI Plugin](../components/nri-plugin.md) — what it injects, and what it skips
- [Set up NRI injection](../guides/nri-injection.md) — check that the plugin injects
- [Installation](../helm-chart.md) — every `nri` chart value
