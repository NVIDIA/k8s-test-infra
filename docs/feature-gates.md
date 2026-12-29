# Feature Gates

Feature gates switch individual Mokka behaviors on or off, so a behavior can
ship before it becomes part of Mokka's default contract. They work like
[Kubernetes feature gates](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/):
same syntax, same stages. Mokka reads them once at startup, so a change takes
effect when the service restarts.

## Available gates

| Gate | Stage | Default | Since | Read by | Issue |
|------|-------|---------|-------|---------|-------|
| `IMEXDownload` | Beta | On | 0.6 | node agent | [#821](https://github.com/NVIDIA/k8s-test-infra/issues/821) |
| `NodeNetworkSurfaces` | Beta | On | 0.9 | node agent, NRI plugin | [#1313](https://github.com/NVIDIA/k8s-test-infra/issues/1313) |

`IMEXDownload` lets the node agent on a multi-node NVLink profile, such as
gb200, download the IMEX archive it pins from NVIDIA into a node cache under
`/var/lib/nvml-mock/cache/imex`, when neither `imex.binaries.image` nor that
cache provides it. Each attempt is limited by `imex.binaries.download.timeout`, a minute
by default. It retries for about a minute per node-agent start, then leaves
the node without IMEX, which fails ComputeDomain daemons there as on a
real node without the IMEX package. The download needs HTTPS access to
`developer.download.nvidia.com`; turn the gate off where nodes must not reach
the internet.
It is to be deprecated once Mokka publishes the IMEX binaries image.

`NodeNetworkSurfaces` shows the NICs a node's profile declares to the
software on that node, on every node whose profile declares NIC slots, such as
`gb300` and `vrnvl72`. With the gate on, the node agent renders each NIC's PCI
functions in the node's PCI tree, next to the GPUs, with the IDs, class,
driver and NUMA node the NIC declaration resolves, below the root and switch
ports it declares, with Data Direct functions and `vpd` files where it
declares them (`gb300`); a GPU that shares a NIC's switch moves below it (see
the `pcibus` row in
[Node daemon](components/node-daemon.md)). It also renders each PCI
domain the profile declares and the host already uses, such as `0000`, as a
free one, so the simulated functions don't hide the host's wherever a free
domain fits; where none does, the `pci-domains` component of `/readyz` reports
the clash. See
[PCI domains the host already uses](components/node-daemon.md#pci-domains-the-host-already-uses).
The node's RDMA devices then sit on their NICs' functions, with the ports and
interfaces the NIC declaration resolves, and the profile's `infiniband` block
is ignored; see
[RDMA devices on their NICs](components/node-daemon.md#rdma-devices-on-their-nics).
Each Ethernet port also gets a
[network interface](components/node-daemon.md#network-ports) in the node's
network namespace, with an
[LLDP neighbor](components/node-daemon.md#lldp-neighbors) on each scale-out
port.
On those nodes, it also gives each PCI function, GPUs included, the files the
kernel adds (`modalias`, `uevent`, and the `subsystem` and `driver` links) and
serves `/sys/bus/pci/drivers` to selected node daemons. A
GPU-only node renders the same with the gate on or off. Off, the PCI tree holds
only GPUs and NVSwitches without kernel files or driver links. Configured
[PCI discovery](components/nri-plugin.md#pci-discovery) still enables PCI
domain remapping independently of this gate.
Containers see the host's `/sys/bus/pci/drivers`, and
the agent removes what the gate rendered, creates no network interface and
runs no `lldpd`. It keeps
the run-time values software set on the RDMA devices in
`/var/lib/nvml-mock/state`, so they come back when the gate turns on again.
Every node reports where its RDMA devices come from under the `rdma-source`
component of `/readyz`: `nic-slots`, or `legacy` on a node without NIC slots
and on every node with the gate off. The other network components read
`off: <why>` there.

On nodes whose profile declares NIC slots, the gate also has the NRI plugin
merge the simulated PCI tree into each selected container's hostPath mount
of `/sys` and serve the simulated
GPUs at `/proc/driver/nvidia` for the containers it
[selects as node daemons](components/nri-plugin.md#node-daemons-that-read-the-node).
When the gate is off, newly created node daemons keep the original hostPath
mount and `/proc/driver`. Restart running daemons to refresh their mounts.
The separate PCI discovery selectors still apply to a container's own `/sys`.

On a host without Kubernetes, the node agent's `--mode=standalone` turns
`NodeNetworkSurfaces` off unless `--feature-gates` names it, as
`NodeNetworkSurfaces=true` does. `AllBeta=true` names no single gate, so the
gate stays off there. See the `--mode` row in
[node-agent flags](tools/node-agent.md#flags).

## Set gates

Set gates through the chart, which passes the same list to the node agent, the
NRI plugin, the control plane, and the KWOK data plane when enabled:

```yaml
featureGates:
  AllAlpha: true
```

Each of these services accepts every Mokka gate and ignores the ones it does
not read, so one list serves them all. Changing the list restarts all of
their pods, including the node agent on every node, even when only one service
reads the gate that changed.

Outside the chart, each service takes the same value as a flag,
`--feature-gates=AllAlpha=true,AllBeta=false`, or as the `MOKKA_FEATURE_GATES`
environment variable. The value is a comma-separated list of `Name=true` or
`Name=false`; if a name appears more than once, the last value wins. Unlike in
Kubernetes components, values do not merge: only the last `--feature-gates`
counts, and it replaces `MOKKA_FEATURE_GATES` entirely, so put every gate in one
value.

`AllAlpha=true` and `AllBeta=false` change the default of every
[alpha or beta](#stages) gate at once; an explicit entry for a single gate
overrides them.

The chart's values schema lists every gate this chart version accepts. Helm
therefore rejects an unknown gate, a value that is not a boolean, or an attempt
to change a gate that is [locked](#stages) to its default, and the install or
upgrade fails before any pod changes. Outside the chart, a service given such a
value refuses to start and logs the reason. When a service starts with gates
registered, it logs the state of every gate.

## Stages

| Stage | Default | Can be changed | What it means |
|-------|---------|----------------|---------------|
| Alpha | Off | Yes | Incomplete or experimental. May change or be removed in any release |
| Beta | On | Yes | Complete and tested. Disable it if it causes problems, and report them |
| GA (generally available) | On | No | Permanent behavior. The gate stays for compatibility; setting it logs a warning |
| Deprecated | Off | Until locked | Being removed. Setting it logs a warning |

A GA or deprecated gate is removed no earlier than three minor (Y) releases
after it is deprecated or reaches GA, the floor the
[support policy](support-policy.md#deprecation) sets. Once a gate is removed,
an upgrade that still sets it fails with an error naming the gate, so drop it
from `featureGates`, including values carried over by `--reuse-values`, before
upgrading. The
[changelog](https://github.com/NVIDIA/k8s-test-infra/blob/main/CHANGELOG.md)
records when each gate is added, changes stage, or is removed.

## See also

- [Installation](helm-chart.md) — every chart value
- [Command-line tools](tools/README.md) — service flags
- [Gating new behavior](contributing/feature-gates.md) — putting code behind a gate
