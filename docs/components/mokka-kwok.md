# KWOK data plane

The KWOK data plane runs on a real Kubernetes node. It reads the Mokka racks
assigned to its replica and watches Pods that have a node name. It keeps racks
in memory by UID and keeps Pods only for nodes bound to those racks. When a
node gains a slot, the data plane lists Pods already on that node. When the
node leaves its last assigned rack, it drops those Pods from memory.

By default, the replica connects to the Kubernetes API with its Pod service
account. To use a kubeconfig file, pass `--kubeconfig=/path/to/config`.

The process listens on `:8080` by default. Use `--listen-addr` to change the address. `/healthz` reports process
health. Before the first Pod list, the replica waits for a rack-state reply for
each initially owned rack with a published generation, or for that rack to
leave the shard. A rejected request also releases this startup wait. A per-rack `NotReady` or `NotFound` reply defers the rack.
When it becomes available, the replica lists Pods on its newly bound Nodes.
`/readyz` becomes healthy after the rack and Pod watches sync.

Use `--kube-api-qps` and `--kube-api-burst` to set the request rate and burst
limit for each Kubernetes client. The defaults are 50 requests per second and
a burst of 100 requests. In Helm, set `kwok.dataPlane.kubeAPIQPS` and
`kwok.dataPlane.kubeAPIBurst` to change these limits.

Use `--log-level` or `MOKKA_LOG_LEVEL` to set the log level (default `info`).
Use `--log-format` or `MOKKA_LOG_FORMAT` to select `json` (default) or `plain`.
Use `--feature-gates` or `MOKKA_FEATURE_GATES` to configure Mokka feature gates.
Run `mokka-kwok data-plane --help` to list the available gates.

## Rack state

The rack watch supplies the rack UID and its published generation. When a generation
advances, the replica requests the compiled state from the control-plane Service.

Enable the control plane and KWOK in the same Helm release. Helm uses the
control-plane Service address by default. To use a custom address, set
`kwok.dataPlane.controlPlane.url`.

Set the batch size, the maximum wait for a partial batch, and the maximum
number of concurrent requests per replica. Helm rejects a `maxBatchSize`
greater than `controlPlane.rackAPI.maxRacksPerBatch`.

```yaml
controlPlane:
  enabled: true
kwok:
  enabled: true
  dataPlane:
    controlPlane:
      url: ""
      maxBatchSize: 100
      maxBatchWait: 1s
      maxBatchInFlight: 2
```

When the server rejects a request as too large (HTTP 413) or invalid (HTTP 422),
the replica logs the reason and keeps the last accepted state. Each rack waits
for a newer published generation or a new ownership period. A replica restart
also clears this wait, for example after you correct the batch size.

The replica retries unavailable racks and HTTP 500 errors with backoff and keeps the last accepted
state. A new generation preserves the retry deadline. If a rack changes during
a successful request, the replica applies the reply that satisfies the requested
generation, then fetches the newer generation. A rack that leaves the shard loses its cached state. A late reply for
its previous ownership is discarded. For each Node UID, the assignment generation
takes precedence. Within one assignment generation, the published rack generation orders updates.

The replica tracks Node identities from the slots in its assigned racks. When
a slot loses its binding or names a replacement UID, the replica drops the old
Node and its cached Pods. It checks each batch reply against the current rack
bindings, so a late reply cannot restore a retired UID. If the reply is newer
than the latest rack event, the replica retries until the watch catches up.

If a read of a specific Node detects a deletion or replacement before the rack
watch reports it, the replica drops the old UID immediately.

When the control plane starts releasing a KWOK Node, it records the release
generation under the Node UID in `status.published.releasingNodes` on its rack.
The rack's published generation advances. The owning replica reads that Node
and verifies its UID and release annotation before it removes its GPU totals
and labels.
It can finish a pending release after a restart, even if the rack profile is
unavailable. The control plane holds the slot until the data plane finishes
cleanup. The data plane reads individual Nodes and patches their status.

The data plane applies the GPU totals, discovery labels, and
`mokka.nvidia.com/sgpu-published: "true"` in one request. Keep this marker
out of the Node template and the placement selector. Its removal tells the
control plane that the data plane has released its fields, even when the
Node source owns every discovery label.

## Disable KWOK safely

1. Delete the KWOK inventories while the control plane and data plane still run.
2. Wait for their racks to disappear. Check that the Nodes no longer list
   GPU totals and labels that only Mokka owned.
3. Set `kwok.enabled` to `false` and upgrade the Helm release.

If you disable KWOK first, the data plane cannot remove these fields from
the Nodes, even if you delete the inventories later.

## Optional Kubernetes APIs

The chart uses device-plugin mode by default. To select the APIs that the
KWOK data plane will use, set these values:

```yaml
kwok:
  enabled: true
  dataPlane:
    gpuPublishing: DRA
    gpuDriver: gpu.nvidia.com
    computeDomains:
      enabled: false
      driverNamespace: nvidia
    nodeResourceTopology:
      enabled: false
```

In DRA mode the replica checks for ResourceSlices, ResourceClaims, and
DeviceClasses. If its GPU DeviceClass does not map to `nvidia.com/gpu`, it
logs a warning and continues. A KWOK Node with positive GPU capacity gets
a warning Event. Mokka withdraws its own device-plugin capacity and leaves
capacity owned by another component in place.

ComputeDomains require the resource and NVIDIA ComputeDomain APIs.
NodeResourceTopology requires the NFD topology API. During startup the replica
serves `/healthz` and retries missing APIs before it starts its workers.
Its log and the response body from `/readyz` identify the missing API. In DRA mode, each bound KWOK Node owns one GPU ResourceSlice. The pool name
is the Node name. Each device is named `gpu-<minor>` and carries its UUID,
memory, PCI and NUMA placement, and the model and software attributes supplied
by the rack. Set `spec.node.gpus.model.addressingMode` on the rack profile
when known (`ATS`, `HMM`, or `None`). The optional `brand` defaults to
`Nvidia`. Changes to the devices advance the pool generation.

Release the KWOK rack slots in DRA mode before switching back to device-plugin
mode. Mokka waits for the slices to disappear before it clears the Node's
discovery fields. A Node that still carries its DRA pool marker will not
advertise device-plugin capacity.

For a bound Pod in DRA mode, Mokka reads the devices the scheduler selected
in the Pod's ResourceClaims. This includes named claims, claims from templates,
and the generated claim named in `status.extendedResourceClaimStatus` for an
`nvidia.com/gpu` request. Mokka looks up each selected device in the Node's rack
slot. It writes its UUID to the container entry in the `SGPURackAllocation`
and then to the Pod's `mokka.nvidia.com/gpu-allocation` annotation. A Pod that
uses only another driver's devices has an empty GPU annotation (`{}`) and
no GPU entry in the rack. The claims remain under Kubernetes control.

## ComputeDomain channels

Set `kwok.dataPlane.computeDomains.enabled: true` with NVIDIA's ComputeDomain
controller and DeviceClasses installed. This works in both GPU publishing modes.
For each bound KWOK Node in an NVLink rack, Mokka publishes a separate
`compute-domain.nvidia.com` ResourceSlice with two devices, `channel-0` for a
workload and `daemon-0` for the IMEX daemon.

When a bound Pod holds an allocated channel claim, Mokka sets
`resource.nvidia.com/computeDomain` on the Node to the domain UID. The domain
and claim must be in the same namespace. NVIDIA's controller uses the label
to place its daemon. Mokka removes its label after the last holder finishes
or leaves. During rack release it waits for slice deletion before it clears
the Node fields. Release the slots before disabling ComputeDomains.

## GPU capacity

Set `cpu`, `memory`, and `pods` in both resource maps when you create a KWOK
Node. The KWOK initialization stage supplies defaults only for an empty
map. If Mokka publishes GPUs first, the Node can have GPUs but no room for
Pods. For example, include these fields in the Node manifest.

```yaml
status:
  capacity: {cpu: "8", memory: 32Gi, pods: "32"}
  allocatable: {cpu: "8", memory: 32Gi, pods: "32"}
```

In device-plugin mode a bound KWOK node advertises the number of GPUs in its rack slot as
`nvidia.com/gpu` in both `status.capacity` and `status.allocatable`. A Pod
can request this resource through its container limits. Both totals stay
fixed as Pods bind and leave. The scheduler tracks the requests against that total.

The data plane patches only the GPU entries. If a node source supplies a
different GPU total, Mokka keeps the source values and emits a
`GPUCapacityConflict` Warning Event. On unbinding, it removes GPU entries
that it alone owns.

## Pod GPU allocations

Once the scheduler binds a whole-GPU Pod to a KWOK node, the data plane
selects GPU UUIDs from the node’s rack slot. It writes one
`SGPURackAllocation` per rack that needs a record. The record names each
Pod by namespace, name and UID and lists the UUIDs for each GPU-requesting
container. To inspect the assignments, run:

```sh
kubectl get sgpurackallocations
kubectl get sgpurackallocation "$RACK" -o yaml
```

All containers in a Pod must fit before the data plane saves its assignment.
A Pod that is already terminating keeps its saved reservation until release.
Mokka skips terminating Pods when it makes new assignments.
Sequential init containers can reuse GPUs within the same Pod. Restartable
init containers keep their GPUs while the application runs.

The data plane recovers saved assignments after restart. When a Pod reaches
`Succeeded` or `Failed`, or is deleted, its GPUs become available for other
Pods. The rack record can remain empty.

### Make Pods with GPU requests or resource claims wait for allocation

If you use `tilt up -- --kwok` or `make e2e-kwok-setup`, Tilt installs the
admission Stages. For a manual KWOK v0.8.0 installation, install `stage-fast.yaml`
and these Stages before you create test Pods.

```sh
kubectl apply -f deployments/mokka-kwok/stages/pod-admission.yaml
```

Mokka leaves KWOK's `pod-ready` Stage in place. Two higher-weight Stages
handle Pods that request whole GPUs or list `spec.resourceClaims`. Only
one can match a Pod at a time.

- `mokka-pod-prepare` keeps the Pod Pending until Mokka publishes a GPU
  allocation for the Pod's UID. KWOK sets the Pod IP if one is available.
- `mokka-pod-ready` keeps that IP and marks the Pod Ready. A host network
  Pod can become Ready even if the Node has no IP.

Other Pods use KWOK's default Stages. Use a cluster where Mokka manages
all KWOK nodes that receive these requests. On an unmanaged KWOK node,
a Pod with either type of request can stay Pending.

In device-plugin mode, a Pod with only a resource claim receives an empty
allocation annotation (`{}`) and reserves no whole GPU. If a Pod also requests
whole GPUs, the annotation lists their UUIDs for each requesting container.

If you tested an earlier version that replaced `pod-ready`, reapply KWOK's
`stage-fast.yaml` when you update the Mokka Stages.

After the rack write succeeds, Mokka writes both annotations in one patch.

```yaml
metadata:
  uid: 6640b954-60ae-4a2a-b2a5-b0a4aa645d44
  annotations:
    mokka.nvidia.com/gpu-allocation: '{"trainer":["GPU-0d9170ae-bf02-5d35-b505-d37a29ee1bae"]}'
    mokka.nvidia.com/gpu-allocation-pod-uid: 6640b954-60ae-4a2a-b2a5-b0a4aa645d44
```

Leave both annotations to the data plane. A new Pod has a new UID, so a
copied allocation cannot make it Ready.

If a saved GPU leaves the slot while its Pod is Pending, Mokka removes
both annotations and keeps the UUID reserved. If the slot contains all
the saved GPUs again, Mokka restores both annotations. Before failing a Pod
for a shortage, Mokka checks the live node binding and the current rack delivery.
If an already-bound Pod cannot fit on its node, Mokka sets its phase to `Failed` and its reason to
`UnexpectedAdmissionError`. An unbound Pod still waits for the scheduler.

If a saved GPU UUID is no longer in the Node’s rack slot, the data plane
emits a `GPUAllocationMismatch` Warning Event on the Pod. The UUID stays
reserved in the rack until the Pod finishes or is deleted. To see the
warning, run `kubectl describe pod -n <namespace> <pod>`.

## Hardware discovery labels

The data plane sets discovery labels on each bound KWOK Node. Paths in the
table start at the root of the `SGPURackProfile` resource.

| Node label | Source | Example |
| --- | --- | --- |
| `nvidia.com/gpu.product`, `nvidia.com/gpu.machine` | `.spec.node.gpus.model.productName`. GFD removes unsupported characters and joins words with hyphens. | `NVIDIA-A100-SXM4-40GB` |
| `nvidia.com/gpu.count` | Number of GPU devices in the assigned rack slot. The profile configures this count with `.spec.node.gpus.count`. | `8` |
| `nvidia.com/gpu.memory` | `.spec.node.gpus.memory.capacity` of one GPU, converted to MiB | `40960` for `40Gi` |
| `feature.node.kubernetes.io/pci-10de.present` | `.spec.node.gpus.pci.vendorID` identifies NVIDIA, or that ID is absent and `.spec.node.gpus.model.vendor` is NVIDIA | `true` |
| `nvidia.com/gpu.family` | Mokka uses `.spec.node.gpus.model.architecture` even when the compute capability is absent. If the architecture is missing or unknown, Mokka uses `.spec.node.gpus.model.computeCapability` when available. | `ampere` |
| `nvidia.com/gpu.compute.major`, `nvidia.com/gpu.compute.minor` | `.spec.node.gpus.model.computeCapability.major` and `.spec.node.gpus.model.computeCapability.minor` | `8`, `0` |
| `nvidia.com/gpu.mode`, `nvidia.com/gpu.replicas`, `nvidia.com/gpu.sharing-strategy` | Fixed whole-GPU settings | `compute`, `1`, `none` |
| `nvidia.com/mig.capable` | `.spec.node.gpus.capabilities.mig.supported`. Defaults to false when absent. | `true` |
| `nvidia.com/mps.capable`, `nvidia.com/vgpu.present` | Fixed whole-GPU settings | `false`, `false` |
| `nvidia.com/cuda.driver.{major,minor,rev}`, `nvidia.com/cuda.driver-version.{major,minor,revision,full}` | `.spec.software.driverVersion` | `580.65.06` |
| `nvidia.com/cuda.runtime.{major,minor}`, `nvidia.com/cuda.runtime-version.{major,minor,full}` | `.spec.software.cudaVersion` | `13.0` |

Each suffix in braces identifies a separate label. Mokka omits optional hardware
and software labels when the rack has no corresponding value. With the whole-GPU
strategy, GFD and Mokka both omit `nvidia.com/mig.strategy`, including on
MIG-capable hardware.

Use these labels in workload selectors. Use independent placement labels for
the rack group. An empty product name leaves the product label unset.

If the node source supplies a different value, Mokka keeps it, emits a
`DiscoveryLabelConflict` Warning Event, and publishes the other labels.
The data plane checks the Node again after one minute if a label conflicts
with the rack or the source supplies either GPU total. Matching GPU totals
cause no warning. If the source removes its values, Mokka publishes the
missing fields on the next check.

When the binding ends, Mokka gives up its fields. Kubernetes removes labels
that only Mokka owned.

### Clusters with the NVIDIA GPU Operator

The Operator can detect a KWOK node from the NVIDIA PCI label. Set the OS
release labels in the virtual Node template so the Operator can read the OS
identity. Use the values for the OS you simulate. This example uses Debian 12.
The first label keeps the Operator's node components off the virtual node.

```yaml
metadata:
  labels:
    nvidia.com/gpu.deploy.operands: "false"
    feature.node.kubernetes.io/system-os_release.ID: debian
    feature.node.kubernetes.io/system-os_release.VERSION_ID: "12"
```
