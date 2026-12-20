# Simulated NICs: what each consumer sees

On a profile with NIC slots, such as `gb300` or `vrnvl72`, Mokka simulates the
node's NICs as well as its GPUs. Software that discovers or allocates NICs,
such as NFD, the NVIDIA Network Operator and dranet, then runs unchanged against
them. This page says which NIC surfaces each of those consumers reads, how it
gets them, and on which hosts that works, so you know what to expect before you
install anything.

Use Mokka 0.10.0 or later, or a build from main. v0.9.0 already renders the
NIC functions, the Ethernet ports, the LLDP neighbours and the NIC columns of
`nvidia-smi topo -m`. It lacks the `class/net` device links, the tap ports,
the RDMA device files and the RDMA classes on Docker Desktop that dranet
needs. Every surface below needs the `NodeNetworkSurfaces`
[feature gate](../feature-gates.md), which is on by default.

## The surfaces

What a node with NIC slots renders, and how a consumer reaches each surface:

| Surface | What it holds | How a consumer gets it |
|---|---|---|
| PCI functions | Each NIC function in the node's PCI tree, next to the GPUs, with its IDs, class, NUMA node, driver and kernel files (`modalias`, `uevent`, `driver` link), and its VPD where the profile declares one | The merged `/sys` |
| `/sys/class/net` and device links | Each Ethernet port as `class/net/<port>`, linked into its NIC function as on a physical NIC | The merged `/sys` |
| `/sys/class/infiniband`, `infiniband_verbs`, `infiniband_mad` | Each RDMA device on its NIC function, its verbs device, and, where the profile loads `ib_umad` (`nics.rdma.umad`), its ports' `umadN` (`issmN` only on InfiniBand ports without planes) | The merged `/sys` |
| `/dev/infiniband` device files | `uverbsN`, `rdma_cm` and, with `ib_umad`, `umadN` and `issmN`, as character devices on major 120 that open no device | A hostPath `/dev/infiniband` in a selected container |
| Ethernet ports | Each Ethernet port as a tap link in the node's network namespace, with its declared name and MAC and operstate `up` | Netlink, from a pod on the host network; a DRA driver can move a port into a pod's network namespace and back |
| LLDP neighbours | A stand-in leaf switch on each scale-out Ethernet port, listed by an `lldpd` the node agent runs | `lldpcli -u /run/nvml-mock/lldpd/lldpd.socket show neighbors`, with that directory mounted from the host, as root or in the `nodeAgent.lldp.socketGroup` group, and with an `lldpcli` that speaks lldpd 1.0.18's protocol: another release can print no neighbours and exit 0. See [LLDP neighbors](../components/node-daemon.md#lldp-neighbors) |
| `nvidia-smi topo -m` NIC columns | One row and column per RDMA device, each cell from where the two functions sit in the PCI tree; on `gb300` and `vrnvl72` they match the captured trays | `nvidia-smi` in a container Mokka injects |

The RDMA rows are empty with `infiniband.mockTier=off`; the default keeps
them.

"The merged `/sys`" is what Mokka's NRI plugin gives a node daemon that mounts
the node's `/sys` through a hostPath and either carries the pod label
`nvml-mock.nvidia.com/host-sys: "true"` or matches one of the chart's
`nri.hostSys.podSelectors`. The simulated devices appear beside the node's
own. Pods in `kube-system`, in Mokka's release namespace (any pod there, not
only Mokka's) and in `nri.excludedNamespaces` are never selected. A container
that mounts the node's whole `/dev`, or its `/sys` with `Bidirectional`
propagation, keeps the node's own `/sys`. A
container gets the merged `/sys` when it is created, so restart it after Mokka
is installed, upgraded or uninstalled, after a node agent restart, and after a
change to `nri.hostSys.podSelectors` either way. A Warning Event
`SysOverlayStalePorts` names the containers that see stale ports. See
[Node daemons that read the node](../components/nri-plugin.md#node-daemons-that-read-the-node)
for the rule and [Node daemon](../components/node-daemon.md#network-ports) for
how the node agent renders each surface.

Not simulated yet:

- IPoIB interfaces. On InfiniBand, `nics.rdma.ipoib` gives each port an IPoIB
  entry under `/sys/class/net` (type 32) in sysfs only, with no network
  interface behind it
  ([#1441](https://github.com/NVIDIA/k8s-test-infra/issues/1441)).
- Port speed. A port reports the tap driver's default, not its declared speed
  ([#1602](https://github.com/NVIDIA/k8s-test-infra/issues/1602)).
- `portname`, `parentdev` and `altname` on the ports, which `ip -d link` shows
  for a real ConnectX port
  ([#1514](https://github.com/NVIDIA/k8s-test-infra/issues/1514)).
- Ports that survive a node agent restart. A port that a DRA driver moved into
  a pod leaves that pod for good when the node agent restarts: the new agent
  creates the port again in the node's network namespace
  ([#1167](https://github.com/NVIDIA/k8s-test-infra/issues/1167)).

## Consumers

| Consumer | Reads | Gets it through | Kind on a Mac | Linux | Isolated host | Try it |
|---|---|---|---|---|---|---|
| NFD | The PCI functions: its `pci.device` feature lists each one by vendor, class and device, so a NodeFeatureRule can label the node | The merged `/sys`, by selecting its worker with `nri.hostSys.podSelectors` | Yes | Yes | Yes | [NIC nodes for the Network Operator](nfd.md#nic-nodes-for-the-nvidia-network-operator) |
| NVIDIA Network Operator | The label `feature.node.kubernetes.io/pci-15b3.present`, which its own NFD's rule `nvidia-nics-rules` sets from those functions. It places its node components, such as the SR-IOV device plugin, on the nodes that carry it | Its NFD, as above. Its components read their own `/sys`, which Mokka does not serve, so they find no NIC to advertise: this shows placement, not use | Yes | Yes | Yes | [Place the operator's components](nfd.md#place-the-operators-components-on-nic-nodes) |
| dranet | The PCI functions with their NUMA node and `pcieRoot`, `class/net` and the live ports, the RDMA classes and the device files | The merged `/sys`, from its chart values (the host-sys pod label and a hostPath `/sys`), and Mokka's RDMA device files on the hostPath `/dev/infiniband` its chart already mounts. On Ethernet it moves the claimed port into the pod | Yes | Yes | Yes | [A GPU and its nearest NIC in one claim](dra.md#optional-a-gpu-and-its-nearest-nic-in-one-claim) |
| Topograph 1.3.0 and later | Its NIC-topology add-on maps each NIC to the GPU it serves and the switch it is cabled to: it reads the PCI tree, `/proc/driver`, the live ports and the LLDP neighbours, and publishes a `NodeNICTopology` per node | The merged `/sys` and `/proc/driver`, by selecting its broker with `nri.hostSys.podSelectors` (`app.kubernetes.io/name: node-data-broker`), since its chart doesn't put pod labels on the broker. The broker runs as non-root, and `nodeAgent.lldp.socketGroup` defaults to `0`, which lets only root use the `lldpd` socket: set it to a non-zero GID and add the same GID to Topograph's `nodeDataBroker.podSecurityContext.supplementalGroups` (the e2e uses `5000`). LLDP is its switch source, so only ports on Ethernet are mapped | Yes | Yes | Yes | The `e2e-topograph` scenario ([#1483](https://github.com/NVIDIA/k8s-test-infra/pull/1483)); the [Topograph guide](topograph/README.md) installs 1.1.0 and covers NVLink domains only |
| RDMA shared device plugin | Its own `/sys` and `/dev/infiniband`, which Mokka does not serve yet | Not yet ([#1443](https://github.com/NVIDIA/k8s-test-infra/issues/1443)); on InfiniBand it also needs IPoIB names ([#1441](https://github.com/NVIDIA/k8s-test-infra/issues/1441)) | No: it stops at its kernel RDMA check | Not yet ([#1562](https://github.com/NVIDIA/k8s-test-infra/issues/1562)) | Not yet | — |
| Node tools: `rdma_topo`, `lldpcli`, `nvidia-smi topo -m` | The PCI tree with its VPD, the LLDP neighbours, the `topo -m` NIC columns | The merged `/sys`, the `lldpd` socket, and `nvidia-smi` in a container Mokka injects | Yes | Yes | Yes | [RDMA devices on their NICs](../components/node-daemon.md#rdma-devices-on-their-nics) |

CI checks NFD and the Network Operator (`e2e-network-operator`), dranet
(`e2e-gpu-nic`), the ports, LLDP neighbours, `rdma_topo` and `topo -m`, on
`gb300` and `vrnvl72`, and Topograph 1.3.0's NIC mapping (`e2e-topograph`), on
`gb300` with its NICs on Ethernet, all on GitHub-hosted Linux runners. dranet
and Topograph were also run on Kind on Docker Desktop.

## Environments

| Environment | What differs |
|---|---|
| Kind on a Mac with Docker Desktop | The Docker Desktop kernel has no RDMA modules and can't load them, so the node has no `/sys/class/infiniband`. The NRI plugin then stacks the simulated RDMA classes over a selected container's whole `/sys/class` and binds the node's own classes back. Consumers see the same surfaces as on Linux |
| Linux host | The node agent loads `ib_core`, `ib_uverbs` and, where needed, `ib_umad` from the node's `/lib/modules`, and leaves them loaded; `nodeAgent.rdmaModules.load=false` turns that off. Each RDMA class then gets its own overlay |
| Isolated host | A host whose kernel no other tenant shares. Nothing on this page needs one: every surface works as on any Linux host |

A host with an NVIDIA NIC of its own, such as some cloud VMs and some
GitHub-hosted runners, is a Linux host with one more thing to know. Mokka
renders a PCI domain the host already uses as a free one, so the simulated
functions don't hide the host's
([PCI domains the host already uses](../components/node-daemon.md#pci-domains-the-host-already-uses)).
NFD then labels every node with `pci-15b3.present` from the host's own NIC, and
dranet publishes that NIC too: limit a claim's NIC request to the addresses
Mokka renders, as the
[claim section](dra.md#optional-a-gpu-and-its-nearest-nic-in-one-claim)
shows. To use the host's ConnectX NICs in place of simulated ones, bind them
to the profile's NIC slots with `nics.hostNICs`
([Host NICs in NIC slots](../components/node-daemon.md#host-nics-in-nic-slots)).

## Check what a node renders

Run these against any node agent pod:

```bash
# The Ethernet ports, the NIC function each is on and its switch
kubectl -n mokka exec ds/nvml-mock -- cat /var/lib/nvml-mock/network/ports

# The GPU-NIC matrix
kubectl -n mokka exec ds/nvml-mock -- nvidia-smi topo -m
```

The node agent runs `lldpd` only on a node with a scale-out Ethernet port,
such as `vrnvl72` or `gb300` with its NICs on Ethernet; see
[NIC slots](../helm-chart.md#nic-slots). `gb300`'s default NICs run
InfiniBand, and its only Ethernet ports are front-end ones, so there is no
`lldpd` and `lldpcli` fails to connect. On a node with one, list the switch
each scale-out port hears:

```bash
kubectl -n mokka exec ds/nvml-mock -- lldpcli -u /run/nvml-mock/lldpd/lldpd.socket show neighbors
```
