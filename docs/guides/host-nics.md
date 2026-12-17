# A node's own NICs in its NIC slots

A node that already has ConnectX NICs, real or emulated, can use them in
place of the profile's simulated ones. You name, per NIC slot, the host NIC
that backs it. Mokka then leaves each bound NIC exactly as the host shows it,
with its driver, netdevs and RDMA devices, and simulates only what the host
lacks around it: the GPUs, their PCIe tree and, on `gb300`, the Data Direct
functions that tie each NIC to its GPU. On `vrnvl72`, whose ConnectX-9 slots
have no Data Direct device, a bound slot keeps nothing simulated: the host NIC
and its slot's NUMA node are all there is. Software that pairs NICs with GPUs,
such as Topograph, or allocates them together, such as dranet with the NVIDIA
DRA driver, then sees the host's NICs next to Mokka's GPUs.

Typical hosts are a lab machine with ConnectX cards, a cloud VM with a
Mellanox VF, and a VM with emulated ConnectX NICs. Nodes that don't set
`nics.hostNICs` render exactly as before.

What you need:

- A profile with NIC slots, such as `gb300` or `vrnvl72`, and the
  `NodeNetworkSurfaces` [feature gate](../feature-gates.md) on (the default).
- One host NIC per slot you bind: a Mellanox network controller (vendor
  `15b3`, class `02xx`), with any number of functions. For GPU pairing on
  `gb300` it needs a readable `vpd` file, as ConnectX cards and their
  emulations have. `vrnvl72` pairs no NIC by `V3` and needs none.
- The NRI plugin, for consumers that read the merged `/sys`
  ([NRI injection](nri-injection.md)).

## Bind the NICs

Find each NIC's PCI device address on the node, `DDDD:BB:DD` without the
function:

```console
$ ls -l /sys/class/infiniband/
lrwxrwxrwx 1 root root 0 ... mlx5_0 -> ../../devices/pci0000:00/0000:00:1c.0/0000:05:00.0/infiniband/mlx5_0
lrwxrwxrwx 1 root root 0 ... mlx5_1 -> ../../devices/pci0000:00/0000:00:1c.0/0000:05:00.1/infiniband/mlx5_1
...
```

Here the first NIC is `0000:05:00`, and both of its functions go with it. Bind
one NIC per slot in the values:

```yaml
gpu:
  profile: gb300
nics:
  hostNICs:
    - {slot: nic0, address: "0000:05:00"}
    - {slot: nic1, address: "0000:06:00"}
    - {slot: nic2, address: "0000:07:00"}
    - {slot: nic3, address: "0000:08:00"}
nri:
  hostSys:
    # Consumers that read the merged /sys, such as dranet in the DRA guide.
    podSelectors:
      - matchLabels: {nvml-mock.nvidia.com/host-sys: "true"}
```

```bash
helm upgrade --install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
  --namespace mokka --create-namespace -f values.yaml
```

On `vrnvl72` the slots are `nic0` to `nic7`, one ConnectX-9 network function
each, on NUMA node 0 for `nic0`..`nic3` and 1 for `nic4`..`nic7`:

```yaml
gpu:
  profile: vrnvl72
nics:
  hostNICs:
    - {slot: nic0, address: "0000:05:00"}
    - {slot: nic1, address: "0000:06:00"}
    # ...
    - {slot: nic7, address: "0000:0c:00"}
```

The slot names come from the profile (`nics.slots`). The chart refuses a slot
the profile doesn't have. Both profiles also have a `frontend0` slot (a
BlueField NIC); leave it out unless the host has one to bind there. Slots you don't list render no NIC on a node that
binds any, so a host with two NICs and a four-slot profile shows two NICs.

## What a bound node shows

For each bound slot:

| Surface | What you see |
|---|---|
| The host NIC | Its PCI functions, driver, netdevs, RDMA devices (`mlx5_*`), verbs devices (`uverbs*`) and LLDP, as the host has them. Mokka renders no NIC of its own beside them |
| PCI domains | A domain only the bound NICs used isn't moved, so on `gb300` the host keeps `0000` |
| Data Direct functions (`gb300`) | Rendered in the GPUs' domains with the host NIC's VPD `V3`, or the slot's own when the host's is missing or shared, so a consumer that pairs by `V3` pairs the host NIC with the slot's GPU, crosswise as on the real tray. `vrnvl72` declares none, so nothing of a bound slot is simulated |
| VPD `V3` | The host's, when no other NIC of the host has it. On `gb300`, a NIC with no `V3`, or one it shares with another ConnectX NIC of the host, bound or not, pairs by its slot's `V3` instead (see below). On `vrnvl72` the host's stays as it is, shared or missing |
| NUMA node | Each host function's `numa_node` in the merged `/sys` and the PCI discovery view is the slot's declared NUMA node. The host's own file is unchanged |
| PCI root (`pcieRoot`) | The host's |

Pairing by `V3`, on `gb300`, needs a different value on each NIC. Some hosts
give every NIC the same one, for example emulated ConnectX NICs whose VPD is
one fixed image; every GPU would then match every NIC, including a NIC you
don't bind, which the merged `/sys` still shows. For such a NIC Mokka uses the
`V3` a simulated NIC in its slot would have: the slot's Data Direct functions
keep it, and each function's `vpd` in the merged `/sys` and the PCI discovery
view shows it. That file is the host's own VPD with only the `V3` value
replaced, so the part number, serial number and other keywords stay the
host's. The host's own file is unchanged. A consumer reads the `vpd` when its
container starts, so restart it after you change the bindings.

The NUMA node matters on a VM with one NUMA node, whose NICs read
`numa_node = -1`. DRA drivers publish no `resource.kubernetes.io/numaNode` for
such a NIC, so a claim that aligns a GPU and a NIC on it can never allocate.
With the slot's NUMA node, the
[GPU and nearest NIC claim](dra.md#optional-a-gpu-and-its-nearest-nic-in-one-claim)
works with the host's NICs: limit its NIC request to the bound functions'
addresses. A consumer reads the NUMA node when its container starts, so
restart it after you change the bindings.

## Check the binding

The node agent's `host-nics` `/readyz` component lists each bound slot, and
each binding it couldn't honor:

```console
$ kubectl get --raw "/api/v1/namespaces/mokka/pods/<nvml-mock pod>:<health port>/proxy/readyz" | jq -r '.components["host-nics"].reason'
bound nic0=0000:05:00 (mlx5_0,mlx5_1) numa_node 0; nic1=0000:06:00 (mlx5_2,mlx5_3) numa_node 0; nic2=0000:07:00 (mlx5_4,mlx5_5) numa_node 1; nic3=0000:08:00 (mlx5_6,mlx5_7) numa_node 1
```

On `vrnvl72` with eight single-function NICs:

```text
bound nic0=0000:05:00 (mlx5_0) numa_node 0; ...; nic3=0000:08:00 (mlx5_3) numa_node 0; nic4=0000:09:00 (mlx5_4) numa_node 1; ...; nic7=0000:0c:00 (mlx5_7) numa_node 1
```

Slots that pair by Mokka's `V3` are named after the bindings, for example
`...; Mokka V3 on nic0, nic1, nic2, nic3 (host V3 shared)`, and so is a NIC
without a `V3` (`(no host V3)`). The `HostNICBound` Event carries the same
text.

A binding that fails leaves its slot empty and the other slots bound. It never
fails the probe or blocks the GPUs. It shows on the component and as a Warning
Event on the node agent's pod:

```console
$ kubectl get events -n mokka --field-selector reason=HostNICBindingInvalid
... Warning   HostNICBindingInvalid   pod/nvml-mock-...   nic3: the host has no PCI device 0000:0f:00; the slot stays empty
```

| Message | Fix |
|---|---|
| `the node has no NIC slot <slot>` | Use a slot name from the profile |
| `the host has no PCI device <address>` | Check the address with `ls /sys/bus/pci/devices` |
| `<address> already fills <slot>` | Bind each device once |
| `... not a Mellanox network controller` | Bind a ConnectX network device, not another vendor's or a bridge |
| `... has no VPD V3 and no vpd file to show Mokka's in, so its GPUs pair with no NIC` | The slot is bound, but no GPU pairs with it. Expected on NICs without VPD |
| `... and the slot declares none, so ...` | The NIC's `V3` is missing or shared, and the profile gives the slot no `V3` to use instead. Pairing by `V3` doesn't work for it |

The node agent reads the host's PCI devices when it starts. After you add or
remove NICs on the node, restart the `nvml-mock` pod on it.

## Limits

- Every slot is either bound or absent on a node that binds any. Mixed nodes,
  with some slots simulated and some bound, and detecting the bindings
  automatically are tracked in
  [#1450](https://github.com/NVIDIA/k8s-test-infra/issues/1450).
- The slot's NUMA node shows only in the two views the NRI plugin stacks on a
  container's `/sys`: the merged `/sys` and the PCI discovery view. A GPU
  container served the rendered PCI tree lists and reads the bound NICs
  through a read-only mount of the node's `/sys/devices`, with the kernel's
  `numa_node`.
- A slot on a NUMA node the host doesn't have shows that node number for its
  NIC, with no CPUs or memory behind it.

## See also

- [Host NICs in NIC slots](../components/node-daemon.md#host-nics-in-nic-slots), how the node agent does it
- [Simulated NICs: what each consumer sees](nic-surfaces.md)
- [MEP-0017, Host NICs in NIC slots](https://github.com/NVIDIA/k8s-test-infra/blob/main/enhancements/meps/0017-gpu-nic-locality/README.md#host-nics-in-nic-slots), the design
