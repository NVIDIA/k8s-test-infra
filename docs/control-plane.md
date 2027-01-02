<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION -->

# Mokka control plane

!!! warning "In development"

    The control plane is in development and not ready for use. Its API, its
    behavior and the Node metadata it writes can change in any release,
    without migration.

The Stage 1 control plane turns `SGPURackProfile` and `SGPUInventory` resources
into control-plane-owned `SGPURack` resources, assigns eligible Kubernetes Nodes
to logical rack Nodes, and projects the assignment onto those Nodes. It also
decides which [`SGPURuntimePolicy` overrides](#override-runtime-state) apply to
each simulated GPU. It models capacity, topology, and runtime state; it does not
provide GPUs to workloads by itself.

## Install

With `controlPlane.enabled=true`, the node DaemonSet runs only on Nodes
labeled `mokka.nvidia.com/sgpu-node=true` that also match the top-level
`nodeSelector`. The chart rejects a conflicting value for this label.
The daemon can start before a rack binds the Node.

Before upgrading an existing release, label each Node that should keep
its daemon. Kubernetes removes the daemon from unlabeled Nodes.

```bash
kubectl label node NODE mokka.nvidia.com/sgpu-node=true
```

Install the CRDs, then enable the control plane in the existing chart:

```bash
helm upgrade --install mokka-crds deployments/mokka-crds/helm/mokka-crds
helm upgrade --install nvml-mock deployments/nvml-mock/helm/nvml-mock \
  --namespace mokka --create-namespace \
  --set controlPlane.enabled=true \
  --set controlPlane.image.tag=latest
```

By default the control plane runs `ghcr.io/nvidia/mokka-control-plane` tagged
with the chart `appVersion`, which in a released chart is the image published
for the same release. On `main` the `appVersion` is the next `-dev` version,
but `main` builds of the control-plane image are published only as `latest`,
so the command above sets `controlPlane.image.tag=latest`; drop it when
installing a released chart. The controller is cluster-privileged, so pin it
by digest in production: set `controlPlane.image.digest` to the `sha256:...`
digest published for the control-plane image. A digest takes precedence over
`controlPlane.image.tag`.

The control-plane pods are scheduled and labelled independently of the node
DaemonSet, through `controlPlane.nodeSelector`, `controlPlane.tolerations`,
`controlPlane.affinity`, `controlPlane.topologySpreadConstraints`,
`controlPlane.priorityClassName`, `controlPlane.podLabels` and
`controlPlane.podAnnotations`. They take the same forms as their
[node DaemonSet counterparts](helm-chart.md#values) and the Kubernetes pod
spec. With `controlPlane.replicas` above 1, pod anti-affinity on
`kubernetes.io/hostname` keeps the standby replica off the leader's node, and a
spread constraint on `topology.kubernetes.io/zone` keeps it in another zone:

```yaml
controlPlane:
  replicas: 2
  affinity:
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          podAffinityTerm:
            topologyKey: kubernetes.io/hostname
            labelSelector:
              matchLabels:
                app.kubernetes.io/name: nvml-mock-control-plane
  topologySpreadConstraints:
    - maxSkew: 1
      topologyKey: topology.kubernetes.io/zone
      whenUnsatisfiable: ScheduleAnyway
      labelSelector:
        matchLabels:
          app.kubernetes.io/name: nvml-mock-control-plane
```

`controlPlane.pdb.enabled` adds a
[PodDisruptionBudget](https://kubernetes.io/docs/concepts/workloads/pods/disruptions/)
(PDB) that bounds how many replicas a node drain or cluster upgrade may evict
at once. The PDB is rendered only when `controlPlane.replicas` is above 1: over
a single replica it would either block every drain or protect nothing. Set
`minAvailable` or `maxUnavailable` as a count or a percentage;
`maxUnavailable` wins if both are set, and with neither `minAvailable` is 1. A
`minAvailable` equal to `controlPlane.replicas` blocks every drain of a node
that runs a replica.

Uninstalling the `mokka-crds` release retains the CRDs and existing Mokka
resources. Removing the Mokka API and its resources requires deleting the CRDs
explicitly.

Only one Helm release may enable the cluster-wide control plane in a cluster.
Its fixed `control-plane.mokka.nvidia.com` ClusterRoleBinding is owned by
that release and acts as the singleton guard: another release must wait until
the owner is uninstalled. Upgrades and rollbacks of the owning release keep
using the same guard.

## Disable or uninstall safely

Do not disable `controlPlane.enabled`, uninstall its `nvml-mock` release, or
delete the Mokka CRDs while an `SGPUInventory` exists. Disabling or uninstalling
removes the control-plane Deployment and RBAC; deleting the CRDs removes its API
objects. Either order prevents the control plane from releasing the
`mokka.nvidia.com/inventory-cleanup` and `mokka.nvidia.com/rack-cleanup`
finalizers or removing its Node projection metadata. The CRD chart retains
every CRD on uninstall, so removing either Helm release is not a cleanup
mechanism.

Drain the control plane before removing it. All Mokka custom resources and Nodes
are cluster-scoped; the commands intentionally omit `--namespace` for them and
discover the namespace of the one owning Helm release from its singleton
ClusterRoleBinding.

```bash
MOKKA_RELEASE="$(kubectl get clusterrolebinding \
  control-plane.mokka.nvidia.com \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}')"
MOKKA_NAMESPACE="$(kubectl get clusterrolebinding \
  control-plane.mokka.nvidia.com \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-namespace}')"
test -n "$MOKKA_RELEASE"
test -n "$MOKKA_NAMESPACE"

kubectl --namespace "$MOKKA_NAMESPACE" rollout status deployment \
  --selector="app.kubernetes.io/component=control-plane,app.kubernetes.io/instance=$MOKKA_RELEASE" \
  --timeout=2m

kubectl delete sgpuinventories.mokka.nvidia.com \
  --all --wait=true --timeout=15m
```

The delete must complete successfully. It waits for the inventory finalizers;
those finalizers wait for every control-plane-owned rack and exact Node projection
to drain. If it times out, keep the control plane running with its RBAC permissions,
inspect the remaining finalizers and control-plane logs, and resolve the reported
cleanup conflict. Do not force-remove finalizers.

Verify the drain before changing the Helm release. The first command must
produce no objects. The second must produce no Node names: it lists the Nodes
the control plane still assigns. A released Node is not listed: its release
removes the `mokka.nvidia.com/sgpu-assigned` label and leaves an unassigned
`mokka.nvidia.com/sgpu-assignment` [tombstone](#declare-capacity) and the
`mokka.nvidia.com/sgpu-assignment-recorded` label, which you remove after the
control plane is gone.

```bash
kubectl get \
  sgpuinventories.mokka.nvidia.com,sgpuracks.mokka.nvidia.com \
  --no-headers \
  -o 'custom-columns=KIND:.kind,NAME:.metadata.name,FINALIZERS:.metadata.finalizers'

kubectl get nodes --selector=mokka.nvidia.com/sgpu-assigned --no-headers -o name
```

Only after both checks are empty may the control plane be disabled or its
owning release uninstalled:

```bash
# Disable only the control plane; run from the repository root.
helm upgrade "$MOKKA_RELEASE" deployments/nvml-mock/helm/nvml-mock \
  --namespace "$MOKKA_NAMESPACE" --reuse-values \
  --set controlPlane.enabled=false

# Or uninstall the complete nvml-mock release instead.
helm uninstall "$MOKKA_RELEASE" --namespace "$MOKKA_NAMESPACE"
```

Then remove the tombstones and their recorded labels, which nothing reads once
the control plane is gone. The commands change only the Nodes that carry them.
A control plane installed after this step counts each Node's assignment
generation from 1 again.

```bash
kubectl get nodes \
  -o go-template='{{range .items}}{{$node := .metadata.name}}{{with .metadata.annotations}}{{if index . "mokka.nvidia.com/sgpu-assignment"}}{{printf "%s\n" $node}}{{end}}{{end}}{{end}}' |
  xargs -r -n 100 sh -c 'kubectl annotate nodes "$@" mokka.nvidia.com/sgpu-assignment-' sh

kubectl label nodes --selector=mokka.nvidia.com/sgpu-assignment-recorded \
  mokka.nvidia.com/sgpu-assignment-recorded-
```

Then check that the `mokka-controller` server-side apply manager owns no field
on any Node. The command must produce no Node names. After a complete drain,
that manager owns nothing but the tombstones and their recorded labels, so a
listed Node still has one of them; remove it with
`kubectl annotate nodes NODE mokka.nvidia.com/sgpu-assignment-` and
`kubectl label nodes NODE mokka.nvidia.com/sgpu-assignment-recorded-`. A
clique-only label owned by another manager is deliberately not treated as Mokka
projection state.

```bash
kubectl get nodes --show-managed-fields=true \
  -o go-template='{{range .items}}{{$node := .metadata.name}}{{range .metadata.managedFields}}{{if eq .manager "mokka-controller"}}{{printf "%s\n" $node}}{{end}}{{end}}{{end}}'
```

Profiles, runtime policies, and the retained CRDs may remain for a later
control-plane installation. To remove the API completely, uninstall the
`mokka-crds` Helm release and then explicitly delete the retained CRDs,
but only after the drain above:

```bash
# Use the namespace where this release was installed.
MOKKA_CRD_NAMESPACE=default
helm uninstall mokka-crds --namespace "$MOKKA_CRD_NAMESPACE"
kubectl delete customresourcedefinitions.apiextensions.k8s.io \
  sgpuinventories.mokka.nvidia.com \
  sgpuracks.mokka.nvidia.com \
  sgpurackallocations.mokka.nvidia.com \
  sgpurackprofiles.mokka.nvidia.com \
  sgpuruntimepolicies.mokka.nvidia.com \
  snicprofiles.mokka.nvidia.com
```

Build the image locally with:

```bash
docker build -f deployments/control-plane/Dockerfile \
  -t REGISTRY/mokka-control-plane:TAG .
```

For local Tilt development, pass `--control-plane`; the control plane and its
CRDs are otherwise disabled and existing Tilt defaults are unchanged.

## Enable the KWOK data plane

Install the Mokka CRDs and provide a running KWOK controller and virtual nodes.
Set both flags in the nvml-mock chart values for a new installation.

```yaml
controlPlane:
  enabled: true
kwok:
  enabled: true
```

Helm starts one [KWOK data-plane](components/mokka-kwok.md) Pod. The node daemon
excludes nodes labeled `mokka.nvidia.com/node-type=KWOK` from its placement.
The data plane watches rack assignments and bound Pods. GPU capacity
publication and per-Pod GPU allocation are future work.

### Placement with annotation-only KWOK nodes

Mokka recognizes the `kwok.x-k8s.io/node` annotation when it binds racks.
Kubernetes node affinity reads labels. If a virtual node has only this
annotation and no scheduling taint, the scheduler can place the data-plane
Pod on it. Its containers cannot start there.

Before you install the chart, label the real workers that can host Mokka.
For example, replace `REAL_WORKER` with a real node name and run:

```bash
kubectl label node REAL_WORKER example.com/mokka-host=true
```

Apply these Helm values to restrict the data plane and control plane to
those workers. The node daemon also requires the `mokka.nvidia.com/sgpu-node=true`
label on each worker where it should run.

```yaml
nodeSelector:
  example.com/mokka-host: "true"
controlPlane:
  enabled: true
  nodeSelector:
    example.com/mokka-host: "true"
kwok:
  enabled: true
  dataPlane:
    nodeSelector:
      example.com/mokka-host: "true"
```

## Declare capacity

Apply the [example profile](https://github.com/NVIDIA/k8s-test-infra/blob/main/examples/controlplane-crds/sgpu-rack-profile.yaml)
and [inventory](https://github.com/NVIDIA/k8s-test-infra/blob/main/examples/controlplane-crds/sgpu-inventory.yaml), then make a
Node eligible and match the example group selector:

```bash
kubectl apply -f examples/controlplane-crds/sgpu-rack-profile.yaml
kubectl apply -f examples/controlplane-crds/sgpu-inventory.yaml
kubectl label node NODE \
  mokka.nvidia.com/sgpu-node=true \
  mokka.nvidia.com/pool=example
```

Set `spec.rackGroups[].node.type` to `CPU` (the default) or `KWOK`.
Each generated rack records the value in `spec.nodeType`. To change the type,
create a group with a new ID. The API rejects `mokka.nvidia.com/node-type`
in placement selectors. The control plane applies the group selector and node type together.
A node with the `mokka.nvidia.com/node-type=KWOK` label or the
`kwok.x-k8s.io/node` annotation matches only KWOK groups. CPU groups also
accept nodes without a type label. The `mokka.nvidia.com/kwok-shard` label on each KWOK rack
identifies the data-plane replica responsible for it.

Only Nodes with `mokka.nvidia.com/sgpu-node=true` are placed. The control
plane's cache holds them, and the Nodes without that label that carry an
assignment, so every replica still reads a bound Node that loses the label until
its release ends. An empty placement selector matches every eligible Node of the
group's type. A nonempty selector also requires the Node to match its labels.
Placement selectors cannot reference `mokka.nvidia.com/sgpu-assigned`,
`mokka.nvidia.com/sgpu-assignment-recorded` or `nvidia.com/gpu.clique` because
those labels are derived from placement. Such an inventory is rejected without changing its
last materialized racks or bindings.

For KWOK rack groups, placement selectors also exclude GPU discovery labels,
including:

- `nvidia.com/gpu.product`
- `nvidia.com/gpu.count`
- `nvidia.com/gpu.memory`
- `nvidia.com/mig.strategy`
- `feature.node.kubernetes.io/pci-10de.present`

A rack group must select a Node before the data plane can publish GPU labels
on it. Use a label set when the Node is created, such as `mokka.nvidia.com/pool`,
for rack placement. Pods can use GPU discovery labels in their own Node selectors.

The supported topology envelope is 100,000 eligible Nodes, 100,000 generated
racks, and 64 declared rack groups across all `SGPUInventory` resources. A rack
group is a homogeneous declaration, not an individual rack: use its `count` to
expand one group into many racks. Inventories are admitted whole in creation
order while the aggregate limits fit. An inventory outside the envelope reports
`CapacityExceeded`; deleting or shrinking an older inventory allows the next
declaration to be admitted.

The durable assignment is `SGPURack.spec.nodes[].nodeRef`. Existing valid
bindings do not move when Nodes, racks, or profiles are added or edited. New
Nodes are ordered by creation time, name, then UID and fill logical Node
coordinates in rack/index order. GPU, serial, fabric, and rack identities derive from the
inventory UID and coordinate, so retries, restarts, and leader changes do not
change an unchanged coordinate.

For each successfully projected binding the control plane owns only:

- `mokka.nvidia.com/sgpu-assigned=true`;
- `mokka.nvidia.com/sgpu-assignment-recorded=true`, which marks a Node that
  carries the annotation below, because a watch can select Nodes by label but
  not by annotation;
- `nvidia.com/gpu.clique=<fabric UUID>.<clique ID>`;
- `mokka.nvidia.com/sgpu-assignment`, compact JSON containing the Node UID, its
  assignment generation, the exact rack and coordinate, and the lowest rack
  published generation a reader may serve with it.

Each binding records the Node's assignment generation in
`spec.nodes[].nodeRef.assignmentGeneration`, a counter that grows each time the
Node is bound, moved or released. The control plane writes the annotation only
after the rack's published state covers the binding, so a reader never pairs a
new binding with older rack state. A profile or runtime policy change advances
the rack's published state without writing the Node. When the control plane
releases a Node, it removes `mokka.nvidia.com/sgpu-assigned` and the clique
label, and replaces the annotation with an unassigned tombstone that keeps the
Node's latest assignment generation; the recorded label stays with it. If the
leader stops between the rack and Node writes, the next leader finishes the
change from what the rack and the Node store. An assignment generation never
repeats or goes down while the Node keeps the annotation;
[Disable or uninstall safely](#disable-or-uninstall-safely) removes it once the
control plane is gone.

## Override runtime state

An `SGPURuntimePolicy` overrides the simulated runtime state of some GPUs in one
inventory: their health, device modes, and telemetry. A profile's
`defaults.runtime` sets the starting state of every GPU the profile renders, and
a policy changes only the fields it sets. An omitted field keeps the value it
would otherwise have, and an explicit zero is a value: `drawMilliWatts: 0` sets
the power draw to zero. Stage 1 evaluates policies and reports whether each is
accepted, but it does not apply them to simulated GPUs yet.

The [example policy](https://github.com/NVIDIA/k8s-test-infra/blob/main/examples/controlplane-crds/sgpu-runtime-policy.yaml)
marks the GPU on logical Node 1 of the example rack as failed and drops its
power draw to zero:

```bash
kubectl apply -f examples/controlplane-crds/sgpu-runtime-policy.yaml
```

`spec.targetRef` names the inventory and can narrow the selection with
`rackGroups`, `rackIndexes`, `nodeIndexes`, and `gpuIndexes`; an omitted list
selects every index on that axis. The deepest list sets the policy's scope:

| Deepest list in `targetRef` | Scope |
| --- | --- |
| none | Inventory |
| `rackGroups` | Rack group |
| `rackIndexes` | Rack |
| `nodeIndexes` | Node |
| `gpuIndexes` | GPU |

A GPU's effective state starts from its profile defaults and applies the
accepted policies that select it from the broadest scope to the narrowest, so a
narrower scope overrides a broader one field by field.

Every listed rack group must be declared by the inventory. When a policy selects
rack groups of different shapes, each listed index must exist in at least one of
them, and each rack group applies only the indexes it has. Node and GPU indexes
come from a rack group's profile, so a rack group whose profile is missing has
none.

Two policies conflict when they have the same scope, select at least one common
GPU, and set a common field. The policy with the older `creationTimestamp` stays
in force, with the UID breaking ties, and the other is rejected as a whole.
Deleting the winner accepts the oldest remaining policy.

The `Accepted` condition reports the outcome:

| Reason | Status | Meaning |
| --- | --- | --- |
| `Accepted` | `True` | The policy applies to its target. |
| `TargetNotFound` | `False` | The target inventory does not exist. |
| `InvalidTarget` | `False` | A listed rack group is not declared, or a listed index selects no GPU. |
| `Conflicted` | `False` | An older policy of the same scope sets one of its fields for some of the same GPUs. |

`kubectl get sgpuruntimepolicies` shows each policy's target and acceptance, and
the condition message explains a rejection:

```bash
kubectl get sgpuruntimepolicies
kubectl get sgpuruntimepolicy example-node-1-failed \
  -o jsonpath='{.status.conditions[?(@.type=="Accepted")].message}'
```

## Read rack state

Every control-plane replica, the leader and each standby, serves the compiled
state of racks: for each GPU of a rack's Nodes, its identity, its placement and
its effective runtime state. It is there for the KWOK data plane, which reads
many racks per request
([MEP0008](../enhancements/meps/0008-fgo-integration/README.md#rack-state)); no
Mokka component calls it yet. To read a rack's state yourself, forward the
control plane's port in one terminal:

```bash
kubectl -n mokka port-forward service/nvml-mock-control-plane 8080:8080
```

Then ask for the first rack in another:

```bash
RACK=$(kubectl get sgpuracks -o jsonpath='{.items[0].metadata.name}')
RACK_UID=$(kubectl get sgpurack "$RACK" -o jsonpath='{.metadata.uid}')
curl -s --compressed -X POST http://localhost:8080/v1alpha1/racks/state:batchGet \
  -H 'Content-Type: application/json' \
  -d "{\"racks\": [{\"name\": \"$RACK\", \"uid\": \"$RACK_UID\"}]}"
```

A request names at least one rack, each by name and UID, and at most
`controlPlane.rackAPI.maxRacksPerBatch` racks, 100 by default; a reader
must not batch more. A rack may also carry
`minPublishedGeneration`, the lowest
[published generation](crd-reference.md#sgpurackpublication) the reader accepts,
usually the one it last saw on the rack. The response has one entry per
requested rack, in request order:

| Entry | When |
| --- | --- |
| The rack's state | The replica's caches hold the rack at or above `minPublishedGeneration`, with the inventory, profile and runtime policy versions its published state names. |
| `"status": "NotReady"` | The replica's caches lag what the rack's state needs. Retry, at this replica or at another one. |
| `"status": "NotFound"` | The replica caches no rack under this name and UID, for example after the rack was recreated, or before a new rack reaches its caches. |

When the whole request fails, the response is an error with the HTTP status
`code`, a `reason` that identifies the failure for code to act on, a `message`
for a person, and `details` when the reason has data of its own: a
`TooManyBatches` error says in `details.retryAfterSeconds` how long to wait
before a retry.

```json
{"code": 429, "reason": "TooManyBatches", "message": "this control plane replica serves its limit of concurrent rack state batches", "details": {"retryAfterSeconds": 1}}
```

| Status | Reason | When |
| --- | --- | --- |
| `400` | `UnreadableRequest` | The body isn't this API's JSON, has unknown fields or data after its JSON object, or doesn't arrive within 10 seconds. |
| `413` | `RequestTooLarge` | The body is larger than 1 KiB per rack the limit allows, 100 KiB by default. |
| `422` | `InvalidRequest` | The request names no rack, a rack without a name or UID, or a negative `minPublishedGeneration`. The message names each invalid field, such as `racks[2].uid`. |
| `422` | `TooManyRacks` | The request names more racks than `controlPlane.rackAPI.maxRacksPerBatch`, 100 by default. A client splits its batch. |
| `429` | `TooManyBatches` | The replica already serves `controlPlane.rackAPI.maxConcurrentBatches` batches, 8 by default. Retry after `details.retryAfterSeconds`, which `Retry-After` repeats. |
| `500` | `InternalError` | A rack failed for a reason other than a lagging cache. A retry doesn't fix it; the control-plane log names the rack. |
| `503` | `NotReady` | The replica isn't ready, as its `/readyz` probe reports. |

Any other path gets `404` with reason `UnknownPath`, and any other method
`405` with reason `MethodNotAllowed`. The probes keep their own format:
`/healthz` and `/readyz` answer `{"ok": true}`, or `{"ok": false}` with a
reason.

Responses are gzip-compressed for clients that accept it, as Go's HTTP client
and `curl --compressed` do. The endpoint is plain HTTP without authentication,
behind the control plane's Service, which is `ClusterIP` by default; it only
reads.

## Observe and troubleshoot

```bash
kubectl get sgpuinventories,sgpuracks,sgpuruntimepolicies
kubectl get sgpuinventory example -o yaml
kubectl get node NODE -o jsonpath='{.metadata.annotations.mokka\.nvidia\.com/sgpu-assignment}'
kubectl -n mokka logs -l app.kubernetes.io/component=control-plane
kubectl -n mokka get lease control-plane.mokka.nvidia.com -o yaml
```

Inventory conditions distinguish invalid input or profile references,
materialization failures, pending or conflicting placements, and projection
failures. A missing or invalid profile preserves the last materialized racks
but blocks new allocations for that group. Such a rack keeps its published
state until it re-renders with its rack group's profile. When an inventory
edit can't be materialized for another reason, such as an invalid Node
selector, the preserved racks still publish the new inventory generation and
the runtime policies decided against it. Selector overlaps leave an
unassigned Node in conflict. Foreign rack ownership and incompatible Node
metadata are reported and never overwritten. A runtime policy's `Accepted`
condition names the reason it does not apply.

Shrinking capacity, deleting an inventory or rack, losing eligibility, and
replacing a Node UID release the exact old projection before clearing a live
binding: the release removes the control-plane-owned labels and leaves the
tombstone. Cleanup releases only a projection whose assignment annotation still
names that binding or an older state of its Node; incompatible values are
preserved and retried. If the exact
Node UID no longer exists, cleanup may proceed without touching a same-name
replacement. The singleton ClusterRoleBinding ensures only the owning release
has cluster permissions. Within that release, its namespace-local Lease
prevents replicas from reconciling concurrently; cluster-wide Lease permissions
are unnecessary under the single-installation invariant. Every replica keeps a
synchronized informer view of profiles, inventories, racks, runtime policies,
eligible Nodes, Nodes that carry an assignment, and durable rack-slot assignments. Only the elected leader attaches reconciliation
handlers and runs workers. A standby reports ready after its caches synchronize
and it observes the elected leader; the leader additionally waits for its
handlers to replay the current caches and its workers to start. Upgrades use a
`RollingUpdate` Deployment strategy with `maxUnavailable: 0` and `maxSurge: 1`
to preserve serving overlap while leader election maintains single-writer mutation.

## Stage 1 exclusions

Stage 1 has no agent or driver, workload GPU injection, Redis,
heartbeat-based reclamation, Node lease, or cross-rack switch graph. The only
Lease is Kubernetes leader election, and the only HTTP API besides the probes is
the [rack state read](#read-rack-state). A rack's
[published state](crd-reference.md#sgpurackpublication) in `SGPURack.status.published`
advances when a Node is bound, moved or released, and when an inventory, profile
or runtime policy change alters the inputs the rack's state is built from.
