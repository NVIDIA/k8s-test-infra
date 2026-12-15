# NVIDIA DRA Driver

Expose mock GPUs through Dynamic Resource Allocation, schedule a pod that
claims one, and run `nvidia-smi` in it.

DRA is how Kubernetes is moving beyond `nvidia.com/gpu` counters: a driver
publishes **ResourceSlices** describing the devices on each node, and a workload
asks for what it needs through a **ResourceClaim**. Mokka lets you exercise that
path without hardware.

To claim a GPU together with the NIC nearest to it, follow Steps 1 to 4, then
[a GPU and its nearest NIC in one claim](#optional-a-gpu-and-its-nearest-nic-in-one-claim).

## Prerequisites

- [Docker](https://docs.docker.com/get-started/get-docker/) and
  [Kind](https://kind.sigs.k8s.io/)
- [Helm 3.8 or newer](https://helm.sh/docs/intro/install/)
- [kubectl](https://kubernetes.io/docs/reference/kubectl/)
- [jq](https://jqlang.github.io/jq/) for the verification step

Takes about 10 minutes.

## Step 1 — Create a cluster with DRA enabled

DRA needs a feature gate and a non-default API version, which the cluster
config turns on. The claimed pod also needs CDI and containerd's Node Resource
Interface (NRI), which Mokka's NRI plugin uses to put the mock driver into it;
containerd 2.x, which Kind nodes run, turns both on by default:

```bash
cat > kind-dra.yaml <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
featureGates:
  DynamicResourceAllocation: true
nodes:
  - role: control-plane
    kubeadmConfigPatches:
      - |
        kind: ClusterConfiguration
        apiServer:
          extraArgs:
            runtime-config: "resource.k8s.io/v1beta1=true"
EOF

kind create cluster --name mokka-dra --config kind-dra.yaml
```

## Step 2 — Install Mokka

```bash
helm install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
  --namespace mokka --create-namespace \
  --wait --timeout 120s
kubectl -n mokka rollout status ds/nvml-mock --timeout=120s
```

Mokka's [NRI plugin](../components/nri-plugin.md), on by default, gives a
container that holds a GPU allocation the mock driver, so the pod in Step 5 can
run `nvidia-smi` without a Mokka-specific pod spec.

## Step 3 — Install the DRA driver

The kubelet plugin's node affinity requires a GPU-presence label. Node Feature
Discovery derives one from the feature file Mokka writes; without NFD in the
cluster, set it by hand:

```bash
kubectl label node --all nvidia.com/gpu.present=true

helm repo add nvidia https://helm.ngc.nvidia.com/nvidia && helm repo update

helm install nvidia-dra-driver nvidia/dra-driver-nvidia-gpu \
  --version 0.5.0 \
  --namespace nvidia --create-namespace \
  --set nvidiaDriverRoot=/var/lib/nvml-mock/driver \
  --set gpuResourcesEnabledOverride=true \
  --set resources.computeDomains.enabled=false \
  --wait --timeout 180s
```

| Setting | Why |
|---|---|
| `nvidiaDriverRoot` | Points the driver at Mokka's staged tree instead of a real driver root |
| `gpuResourcesEnabledOverride` | The driver otherwise gates GPU resource publishing on checks a mock node does not satisfy |
| `resources.computeDomains.enabled=false` | ComputeDomain support needs an NVLink fabric — see the [ComputeDomain guide](compute-domain/README.md) for that path |

## Step 4 — Check the ResourceSlices

```bash
kubectl -n nvidia wait --for=condition=ready pod --all --timeout=120s

kubectl get resourceslices -o json | jq '[.items[].spec.devices // [] | length] | add // 0'
# 4 — the gb300 default profile has four devices
```

Each device the driver publishes came from Mokka answering NVML on that node.

### Optional: PCIe roots and NUMA nodes (interim override)

With the install above, the GPUs publish no `resource.kubernetes.io/pcieRoot`
or `numaNode`. The GPU kubelet plugin reads both from its own `/sys`, which
lists the node's real devices and none of Mokka's. Mokka mirrors its PCI tree
into the driver root, at `/var/lib/nvml-mock/driver/sys`, as a node root holds
`/sys`, and the plugin's `NVIDIA_DRA_SYSFS_ROOT` variable can point it there.

A real node does not set this variable, so treat it as an interim override, to
drop once the plugin reads the tree at its own `/sys`. It needs Mokka 0.9.0 or
later, or a build from main.

```bash
helm upgrade nvidia-dra-driver nvidia/dra-driver-nvidia-gpu \
  --version 0.5.0 \
  --namespace nvidia \
  --reuse-values \
  --set 'kubeletPlugin.containers.gpus.env[0].name=NVIDIA_DRA_SYSFS_ROOT' \
  --set 'kubeletPlugin.containers.gpus.env[0].value=/driver-root/sys' \
  --wait --timeout 180s

kubectl get resourceslices -o json | jq -c '.items[].spec.devices[]
  | (.basic.attributes // .attributes)
  | {bus: ."resource.kubernetes.io/pciBusID".string,
     pcieRoot: ."resource.kubernetes.io/pcieRoot".string,
     numaNode: ."resource.kubernetes.io/numaNode".int}'
# {"bus":"0008:06:00.0","pcieRoot":"pci0008:00","numaNode":0} ... one line per GPU
```

## Step 5 — Schedule a pod that claims a GPU

```bash
kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1beta1
kind: ResourceClaimTemplate
metadata:
  name: gpu-claim
spec:
  spec:
    devices:
      requests:
        - name: gpu
          deviceClassName: gpu.nvidia.com
---
apiVersion: v1
kind: Pod
metadata:
  name: gpu-test-pod
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: debian:bookworm-slim
      command: ["sleep", "infinity"]
      resources:
        claims:
          - name: gpu
  resourceClaims:
    - name: gpu
      resourceClaimTemplateName: gpu-claim
EOF

kubectl wait --for=condition=ready pod/gpu-test-pod --timeout=120s
```

The pod reaching `Running` means the scheduler matched the claim to a
published device *and* the kubelet plugin's `NodePrepareResources` succeeded —
the step that would touch real hardware. The image is debian because the
injected `nvidia-smi` is a glibc binary, which `busybox` cannot run. The pod
sleeps until you delete it: once it exits, the claim generated for it is
deleted too, and Step 6 has nothing to read.

## Step 6 — Check the pod sees exactly its claimed GPU

Ask the claim which device the scheduler allocated, then look it up in the
ResourceSlices for its UUID:

```bash
claim=$(kubectl get pod gpu-test-pod -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}')
device=$(kubectl get resourceclaim "$claim" -o jsonpath='{.status.allocation.devices.results[0].device}')
pool=$(kubectl get resourceclaim "$claim" -o jsonpath='{.status.allocation.devices.results[0].pool}')

kubectl get resourceslices -o json | jq -r --arg d "$device" --arg p "$pool" \
  '.items[] | select(.spec.pool.name == $p) | .spec.devices[]
   | select(.name == $d) | (.basic.attributes // .attributes).uuid.string'
# GPU-…
```

Then ask the pod:

```bash
kubectl exec gpu-test-pod -- nvidia-smi -L
# GPU 0: NVIDIA GB300 NVL (UUID: GPU-…)
```

`nvidia-smi` lists one GPU, with the UUID the claim was allocated, not every
GPU on the node: the NRI plugin keeps a container to exactly the devices it
was allocated.

## Optional: a GPU and its nearest NIC in one claim

On the `gb300` and `vrnvl72` profiles Mokka also simulates the tray's NICs,
and [dranet](https://github.com/kubernetes-sigs/dranet) can allocate them. One
claim can then ask for a GPU and a NIC on the same NUMA node. It needs the
PCIe roots and NUMA nodes override above, Mokka 0.10.0 or later (or a build
from main), and Kubernetes 1.34 or later, which serves `resource.k8s.io/v1`.

dranet reads NICs from its own `/sys`. Install its released chart unchanged,
in a namespace of its own (Mokka never serves the merged `/sys` in
`kube-system`), with a label that asks Mokka's NRI plugin for the merged
`/sys` and a hostPath `/sys` for the plugin to put it on. The chart ships no
DeviceClass, so create one:

```bash
cat > dranet.values.yaml <<'EOF'
podLabels:
  nvml-mock.nvidia.com/host-sys: "true"
extraVolumes:
  - name: host-sys
    hostPath: {path: /sys}
extraVolumeMounts:
  - name: host-sys
    mountPath: /sys
EOF
helm install dranet oci://registry.k8s.io/networking/charts/dranet --version v1.5.0 \
  --namespace dranet --create-namespace -f dranet.values.yaml --wait

kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: dranet
spec:
  selectors:
    - cel:
        expression: device.driver == "dra.net"
EOF
```

Then claim one GPU and one RDMA-capable NIC, constrained to one NUMA node:

```bash
kubectl apply -f - <<'EOF'
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: gpu-nic
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly: {deviceClassName: gpu.nvidia.com, count: 1}
        - name: nic
          exactly:
            deviceClassName: dranet
            count: 1
            selectors:
              - cel: {expression: 'device.attributes["dra.net"].rdma'}
      constraints:
        - matchAttribute: resource.kubernetes.io/numaNode
---
apiVersion: v1
kind: Pod
metadata:
  name: gpu-nic
spec:
  containers:
    - name: app
      image: debian:bookworm-slim
      command: ["sleep", "infinity"]
      resources:
        claims: [{name: devices}]
  resourceClaims:
    - name: devices
      resourceClaimTemplateName: gpu-nic
EOF

kubectl wait --for=condition=ready pod/gpu-nic --timeout=120s
claim=$(kubectl get pod gpu-nic -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}')
kubectl get resourceclaim "$claim" -o jsonpath='{range .status.allocation.devices.results[*]}{.request} {.device}{"\n"}{end}'
# gpu gpu-0
# nic pci-0000-03-00-0
kubectl exec gpu-nic -- ls /dev/infiniband
# rdma_cm  umad0  uverbs0
```

That is `gb300` on InfiniBand: `gpu-0` and the HCA `mlx5_0` at `0000:03:00.0`
are both on NUMA node 0. Where Mokka moved a PCI domain the host uses, the
NIC's name carries the new domain.

On InfiniBand, `gb300`'s default, the pod gets the HCA's device files under
`/dev/infiniband`. `vrnvl72` runs InfiniBand with its NICs in the
`ib-xdr-4plane` configuration and `nics.rdma: {umad: true, ipoib: true}` (see
[NIC slots](../helm-chart.md#nic-slots)). With the NICs on Ethernet (`nics.configurations`, see
[NIC slots](../helm-chart.md#nic-slots)) dranet also moves the port into the
pod, and gives it back to the node when the pod goes. A claim that matches
`resource.kubernetes.io/pcieRoot` instead stays `Pending`: on the captured
GB300 and VR trays no GPU shares a PCIe root with a NIC.

dranet's container gets the merged `/sys` and Mokka's RDMA device files when
it is created, and keeps them until it restarts. After any Mokka upgrade,
such as switching `nics.configurations`, restart dranet once
`kubectl -n mokka rollout status ds/nvml-mock` returns;
otherwise it keeps the NICs from before the upgrade and an empty
`/dev/infiniband`, and its claims break. Restart it after uninstalling Mokka
too, so it stops publishing the simulated NICs:

```bash
kubectl -n dranet rollout restart daemonset/dranet
kubectl -n dranet rollout status daemonset/dranet
```

On a node with an NVIDIA NIC of its own, such as some cloud VMs, dranet
publishes that NIC too. Limit the `nic` request to Mokka's NICs, for example
with `device.attributes["dra.net"].pciAddress in [...]` listing the addresses
Mokka renders on the node. They can differ from the profile's: Mokka moves a
PCI domain the host already uses (see
[PCI domains the host already uses](../components/node-daemon.md#pci-domains-the-host-already-uses)).

## Troubleshooting

**No ResourceSlices appear.** The driver's kubelet plugin is not scheduled, most
often because `nvidia.com/gpu.present=true` is missing from the nodes.

**The pod stays `Pending`.** Describe it — an unschedulable claim names the
device class it could not satisfy. Check `deviceClassName` matches what the
driver registered:

```bash
kubectl get deviceclasses
```

**`nvidia-smi` is not found in the pod.** The NRI plugin did not inject it.
Check that the nvml-mock pods run an `nvml-mock-nri` container and are Ready,
and that containerd has NRI enabled. See
[A pod gets no mock GPUs even though NRI is enabled](../troubleshooting.md#a-pod-gets-no-mock-gpus-even-though-nri-is-enabled).
The plugin only injects a container as it is created, so delete and recreate
the pod after fixing it.

**The API rejects the manifest.** `resource.k8s.io/v1beta1` is not served. The
`runtime-config` line in the cluster config is what enables it, and it only
takes effect at cluster creation.

## Clean up

```bash
kind delete cluster --name mokka-dra
```

## Related

| To read about | See |
|---|---|
| Every chart value | [Installation](../helm-chart.md) |
| Which containers the NRI plugin injects | [NRI Plugin](../components/nri-plugin.md#which-containers-are-injected) |
| The operator stack instead of DRA | [NVIDIA GPU Operator](gpu-operator.md) |
| NVLink fabric identity for ComputeDomains | [ComputeDomain](compute-domain/README.md) |
| Driving this from CI | [Use in CI/CD](ci-cd.md) |
| Which NIC surfaces dranet and other consumers see | [Simulated NICs: what each consumer sees](nic-surfaces.md) |
