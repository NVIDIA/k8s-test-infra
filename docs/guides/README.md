# Guides

Runnable walkthroughs, each one a specific thing you can do with Mokka.

Every guide needs [Helm 3.8 or newer](https://helm.sh/docs/intro/install/) and
[kubectl](https://kubernetes.io/docs/reference/kubectl/). Most use
[Docker](https://docs.docker.com/get-started/get-docker/) and
[Kind](https://kind.sigs.k8s.io/) for a local cluster; the Amazon EKS guide can
use an existing compatible cluster or create one with Terraform. Each guide states its own target and
prerequisites before it installs anything.

## Scenarios

Standing Mokka up alongside a real consumer. Roughly in order of how much they
ask of you — start at the top if you are new.

| Guide | What it shows | Time |
|---|---|---|
| [NVIDIA Device Plugin](device-plugin.md) | Mock GPUs advertised as `nvidia.com/gpu`, and a workload scheduled against them | ~5 min |
| [Node Feature Discovery](nfd.md) | NFD turns Mokka's feature file into a GPU-presence node label | ~10 min |
| [Amazon EKS](install/aws/eks/README.md) | The device-plugin path on private, CPU-only managed workers running the standard AL2023 image | 20–30 min |
| [Google GKE (DRA + JobSet)](mokka-gke-gpu-demo.md) | Two 9-node GB200 cliques on GKE with the NVIDIA DRA driver and a 4-GPU JobSet | ~15 min |
| [NVIDIA GPU Operator](gpu-operator.md) | The real operator stack — device plugin, GFD, DCGM and the validator — against mock GPUs | ~15 min |
| [NVIDIA Dynamo](dynamo/README.md) | An OpenAI-compatible endpoint served by Dynamo, its worker scheduled onto a mock GPU through the GPU Operator | ~15 min |
| [Slinky (Slurm)](slinky/README.md) | A Slurm cluster whose `slurmd` discovers mock GPUs as GRES, and `srun --gres=gpu:N` jobs scheduled against them | ~20 min |
| [NVIDIA DRA Driver](dra.md) | Mock GPUs published as ResourceSlices, and a pod scheduled through a ResourceClaim | ~10 min |
| [HAMi (GPU sharing)](hami.md) | Two pods sharing one mock GPU through HAMi, each seeing only its own memory cap | ~10 min |
| [Run:ai fake-gpu-operator](runai-fgo/README.md) | Two node pools — Mokka serving one with a real NVML shim, FGO serving the other | ~10 min |
| [Topograph](topograph/README.md) | Topograph groups four simulated GB200 nodes into two NVLink domains and labels each node for topology-aware schedulers | ~10 min |
| [ComputeDomain](compute-domain/README.md) | NVLink fabric identity, with a real `nvidia-imex` forming a live domain over mock GPUs | 10–20 min |
| [NVSentinel](nv-sentinel/README.md) | The full health loop: detect a thermal-margin crossing, cordon and drain, then auto-recover on cooldown | ~30 min |

The last two are the most involved: ComputeDomain needs a four-worker cluster
with containerd NRI enabled, and NVSentinel pulls the GPU Operator,
cert-manager and NVSentinel before it can start.

## Network

Simulated NICs on profiles with NIC slots, such as `gb300` and `vrnvl72`.
These need Mokka 0.10.0 or later, or a build from main.

| Guide | What it shows |
|---|---|
| [Simulated NICs: what each consumer sees](nic-surfaces.md) | Which NIC surfaces NFD, the Network Operator, dranet and other consumers read, how they get them, and where each works. Start here |
| [A node's own NICs in its NIC slots](host-nics.md) | Bind a node's ConnectX NICs, real or emulated, to the profile's NIC slots with `nics.hostNICs`, so they pair with Mokka's GPUs and align with them on NUMA |
| [NIC nodes for the Network Operator](nfd.md#nic-nodes-for-the-nvidia-network-operator) | NFD labels the nodes with simulated NICs, and the Network Operator places its components on those nodes only |
| [A GPU and its nearest NIC in one claim](dra.md#optional-a-gpu-and-its-nearest-nic-in-one-claim) | One DRA claim for a GPU and an RDMA NIC on the same NUMA node, with dranet beside the NVIDIA DRA driver. Continues the DRA guide |

## Tasks

Things you do *with* Mokka, whichever consumer you are running.

| Guide | What it covers |
|---|---|
| [Set up NRI injection](nri-injection.md) | Check that pods holding a GPU allocation get the mock driver, and keep workloads out |
| [MIG partitioning](mig/README.md) | Carve a board into MIG slices, advertise each one, and schedule a pod onto a single slice |
| [vGPU host and guest](vgpu/README.md) | Make a node a vGPU host running vGPU instances, or a licensed vGPU guest, and read either side with `nvidia-smi` |
| [Failure injection](failure-injection/README.md) | Present a broken GPU — uncorrectable ECC, lost, fallen off the bus — and watch consumers react |
| [Use in CI/CD](ci-cd.md) | Run GPU-dependent tests on CPU runners |
| [Runtime control](../nvml-mock-ctl.md) | Change temperature, power, utilisation or health on a running node, with no redeploy |

## Observability (Prometheus + Grafana)

Not a standalone guide. It composes with the GPU Operator rather than replacing
it, so it lives in the Tilt environment instead of shipping its own cluster and
`run.sh`.

Prometheus scrapes the real, unmodified NVIDIA `dcgm-exporter` while it reads the
mock `libnvidia-ml.so`, and Grafana renders the result — on a cluster with no
GPUs. Two manual triggers then inject a temperature or Xid fault and fail if it
never reaches Prometheus, so the scrape path is asserted rather than eyeballed.

```bash
make cluster-create
tilt up -- --observability
```

See [Local Development](../contributing/local-development.md) for the Tilt
environment and every flag it takes.
