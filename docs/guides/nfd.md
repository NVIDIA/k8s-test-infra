<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION -->

# Node Feature Discovery

Install [Node Feature Discovery (NFD)](https://kubernetes-sigs.github.io/node-feature-discovery/)
next to Mokka and verify that NFD turns Mokka's feature file into the same
GPU-presence label that a real node would expose.

Mokka does not write Kubernetes node labels. Its node agent writes
`pci-10de.present=true` to the NFD local-source directory, and NFD owns the
resulting `feature.node.kubernetes.io/pci-10de.present=true` label. This keeps
the simulated path aligned with a real deployment.

## Prerequisites

- [Docker](https://docs.docker.com/get-started/get-docker/) and
  [Kind](https://kind.sigs.k8s.io/)
- [Helm 3.8 or newer](https://helm.sh/docs/intro/install/)
- [kubectl](https://kubernetes.io/docs/reference/kubectl/)

This guide takes about 10 minutes and does not require a GPU.

## Step 1 — Create a cluster and install Mokka

Kind's default cluster contains only a control-plane node. That node may be
tainted `NoSchedule`, so the NFD worker would never run there. Create one
worker explicitly for this guide:

```console
$ cat > mokka-nfd-kind.yaml <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
- role: worker
EOF
$ kind create cluster --name mokka-nfd --config mokka-nfd-kind.yaml
$ helm install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
    --namespace mokka --create-namespace \
    --wait --timeout 120s
$ kubectl -n mokka rollout status ds/nvml-mock --timeout=120s
$ kubectl label node --all mokka.nvidia.com/type=sgpu
$ rm mokka-nfd-kind.yaml
```

The chart's default `nodeLabels.featuresDir` is
`/etc/kubernetes/node-feature-discovery/features.d`. It is mounted from each
node so that NFD can read the file after the node agent writes it.

## Step 2 — Install NFD

The repository's NFD end-to-end scenario is pinned to version `0.19.0`. Use the
same version here so the local-source behavior is reproducible:

```console
$ helm repo add nfd https://kubernetes-sigs.github.io/node-feature-discovery/charts
$ helm repo update
$ helm upgrade --install nfd nfd/node-feature-discovery \
    --namespace node-feature-discovery --create-namespace \
    --version 0.19.0 \
    --wait --timeout 120s
```

Wait for NFD to become ready before checking the label:

```console
$ kubectl -n node-feature-discovery wait \
    --for=condition=ready pod \
    -l app.kubernetes.io/name=node-feature-discovery \
    --timeout=120s
```

## Step 3 — Verify the label and its provenance

NFD polls the local-source directory on every node its worker runs on and adds
the namespaced label where the feature file exists:

```console
$ kubectl get nodes \
    -o custom-columns='NODE:.metadata.name,NFD_GPU:.metadata.labels.feature\.node\.kubernetes\.io/pci-10de\.present'
```

The worker reports `true`:

```text
NODE                      NFD_GPU
mokka-nfd-control-plane   <none>
mokka-nfd-worker          true
```

The control plane stays unlabelled. Mokka writes the feature file there too,
but the NFD worker does not tolerate the control-plane taint, so nothing reads
the file on that node.

The input is a feature file, not a label written by Mokka. You can inspect it
from the node-agent container:

```console
$ kubectl -n mokka exec daemonset/nvml-mock -c node-agent -- \
    cat /host/etc/kubernetes/node-feature-discovery/features.d/nvml-mock.features
```

Expected output:

```text
pci-10de.present=true
```

NFD records labels that it owns in the
`nfd.node.kubernetes.io/feature-labels` node annotation. Check that annotation
when a workload or admission rule needs to distinguish NFD-owned labels from
labels written by another component:

```console
$ kubectl get node mokka-nfd-worker \
    -o jsonpath='{.metadata.annotations.nfd\.node\.kubernetes\.io/feature-labels}{"\n"}'
```

The annotation includes `pci-10de.present` without the
`feature.node.kubernetes.io/` prefix.

## Use the label in a workload

Select simulated nodes with the NFD label just as you would select a real GPU
node, then confirm that Kubernetes scheduled the pod on a labelled node:

```console
$ kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: nfd-labelled-workload
spec:
  nodeSelector:
    feature.node.kubernetes.io/pci-10de.present: "true"
  containers:
    - name: shell
      image: busybox:1.36
      command: ["sleep", "300"]
EOF
$ kubectl get pod nfd-labelled-workload -o wide
```

## NIC nodes for the NVIDIA Network Operator

The [NVIDIA Network Operator](https://github.com/Mellanox/network-operator)
deploys its own NFD and places its components on nodes labelled
`feature.node.kubernetes.io/pci-15b3.present=true`. That label does not come
from a feature file: the operator chart's NodeFeatureRule `nvidia-nics-rules`
sets it when NFD's PCI scan of the node's `/sys` finds a vendor `15b3`
function of the Ethernet (`0200`) or InfiniBand (`0207`) class.

This section needs Mokka 0.10.0 or later, or a build from main. It starts from
Step 1's cluster without Step 2's NFD, because the operator deploys its own. If
you installed it, remove it first:

```console
$ helm uninstall nfd --namespace node-feature-discovery
```

On a profile with NIC slots, such as `gb300` or `vrnvl72`, Mokka serves the
simulated PCI tree to a selected node daemon in the `/sys` it mounts; see
[the merged `/sys`](../components/nri-plugin.md#the-merged-sys). Select the
operator's NFD worker by the labels its chart already gives the pod. This is
the one Mokka value it takes, and the operator chart stays at its defaults.
The list replaces any `nri.hostSys.podSelectors` you already set, so add those
to it. Save it as `network-operator-nfd.values.yaml`:

```yaml
nri:
  hostSys:
    podSelectors:
      - matchLabels:
          app.kubernetes.io/instance: network-operator
          app.kubernetes.io/name: node-feature-discovery
          role: worker
```

Install Mokka with it before the operator, so the NFD worker starts on a node
that already serves the merged `/sys`:

```console
$ helm upgrade --install nvml-mock oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
    --namespace mokka --create-namespace \
    --set gpu.profile=gb300 -f network-operator-nfd.values.yaml \
    --wait --timeout 120s
$ kubectl -n mokka rollout status daemonset/nvml-mock --timeout=120s
$ helm repo add nvidia https://helm.ngc.nvidia.com/nvidia
$ helm install network-operator nvidia/network-operator --version 26.10.0 \
    --namespace nvidia-network-operator --create-namespace \
    --wait
$ kubectl get nodes -L feature.node.kubernetes.io/pci-15b3.present
```

Each node whose profile has NIC slots reports `true`. NFD keeps the labels it gave the node from the node's own `/sys`, and lists
`pci-15b3.present` in the `nfd.node.kubernetes.io/feature-labels` annotation.
If the operator was installed first, restart its NFD worker once Mokka is
ready:

```console
$ kubectl -n nvidia-network-operator rollout restart \
    daemonset/network-operator-node-feature-discovery-worker
```

Restart the worker the same way after a node switches to a profile with NIC
slots: a container reads the merged `/sys` only if its node served it when the
container was created. See the
[limitations of the merged `/sys`](../components/nri-plugin.md#the-merged-sys).
Restart it after changing `nri.hostSys.podSelectors` either way: a worker
dropped from the selectors keeps the merged `/sys`, and the node keeps
`pci-15b3.present`, until it restarts.

### Place the operator's components on NIC nodes

To see the operator choose between nodes, give nodes different profiles: one
Mokka release per node, each with its own `nodeSelector`, the selection value
above and its own `gpu.profile`. A node whose profile has no NIC slots, such as
`a100`, gets no `pci-15b3.present`. This needs two workers: recreate Step 1's
cluster with a second `- role: worker` in its Kind config, and Kind names them
`mokka-nfd-worker` and `mokka-nfd-worker2`. Here the first gets `gb300` and
the second `a100`, in place of Step 1's `nvml-mock` release, which runs on
every node:

```console
$ helm uninstall nvml-mock --namespace mokka --wait
$ helm upgrade --install nvml-mock-gb300 oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
    --namespace mokka --create-namespace -f network-operator-nfd.values.yaml \
    --set gpu.profile=gb300 --set 'nodeSelector.kubernetes\.io/hostname=mokka-nfd-worker' \
    --wait --timeout 120s
$ helm upgrade --install nvml-mock-a100 oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
    --namespace mokka -f network-operator-nfd.values.yaml \
    --set gpu.profile=a100 --set 'nodeSelector.kubernetes\.io/hostname=mokka-nfd-worker2' \
    --wait --timeout 120s
```

Then install the operator as above and apply a NicClusterPolicy. This one
deploys the SR-IOV device plugin and no driver container:

```console
$ kubectl apply -f - <<EOF
apiVersion: mellanox.com/v1alpha1
kind: NicClusterPolicy
metadata:
  name: nic-cluster-policy
spec:
  sriovDevicePlugin:
    image: sriov-network-device-plugin
    repository: nvcr.io/nvidia/mellanox
    version: network-operator-v26.10.0
    config: |
      {"resourceList":[{"resourcePrefix":"nvidia.com","resourceName":"hostdev","selectors":{"vendors":["15b3"]}}]}
EOF
$ kubectl get nodes -L feature.node.kubernetes.io/pci-15b3.present,network.nvidia.com/operator.mofed.wait
$ kubectl -n nvidia-network-operator get daemonset network-operator-sriov-device-plugin -o wide
```

With no driver container, the operator labels a node
`network.nvidia.com/operator.mofed.wait=false` only when it has
`pci-15b3.present`. The plugin's DaemonSet selects on both labels, so its pod
runs on `mokka-nfd-worker` only, and the policy reports `ready` within about a minute.
The plugin scans its own `/sys`, which Mokka does not serve it, and finds no
NVIDIA NIC there: it advertises no `nvidia.com/hostdev`. This shows where the
operator places its components, not that they can use the simulated NICs.

Switch `mokka-nfd-worker` to a profile without NIC slots, and the label,
`mofed.wait` and the plugin pod leave the node at NFD's next scan, within
about a minute, with no NFD restart:

```console
$ helm upgrade nvml-mock-gb300 oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock \
    --namespace mokka --reuse-values --set gpu.profile=a100 --wait --timeout 120s
```

The `e2e-network-operator` scenario
(`tests/e2e/go/scenario_network_operator_test.go`) checks the label, the
placement and the removal with the operator pinned to 26.10.0, on `gb300` and
on `vrnvl72`, against a node running `a100`. Where the host has an NVIDIA NIC
of its own, as some GitHub-hosted runners do, every node gets the label from
its own `/sys`, and the placement and removal checks are skipped.

## Troubleshooting

**The label is missing.** Check that the Mokka DaemonSet is ready and that the
feature file is present in the node-agent container. The NFD chart and Mokka
must use the same `featureFilesDir` and `nodeLabels.featuresDir` paths.

**The NFD pod is ready but no label appears.** Inspect the NFD worker logs:

```console
$ kubectl -n node-feature-discovery logs -l app.kubernetes.io/name=node-feature-discovery
```

**The node has a label but the workload is pending.** Confirm that the pod's
`nodeSelector` uses the complete namespaced key and the string value `"true"`.

## Clean up

```console
$ kind delete cluster --name mokka-nfd
```

## Related

| To read about | See |
|---|---|
| Mokka chart values | [Installation](../helm-chart.md) |
| GPU allocation through the NVIDIA device plugin | [NVIDIA Device Plugin](device-plugin.md) |
| NFD label behavior in the chart | [Helm chart reference](../helm-chart.md#node-labels) |
| Which NIC surfaces NFD and other consumers see | [Simulated NICs: what each consumer sees](nic-surfaces.md) |
