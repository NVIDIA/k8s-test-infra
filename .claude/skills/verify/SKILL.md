---
name: verify
description: Prove that a change to this repository (Mokka, NVIDIA/k8s-test-infra) works before calling it done. Picks the smallest set of checks that covers the changed files, from `make lint` and `make test` to the chart tests and the `e2e-*` targets, creates the Kind cluster an e2e target needs, and reports what passed, what failed and what was not checked. Use it after changing Go code, a shim, a GPU profile, a Helm chart, a CRD, an e2e scenario, a Dockerfile, a workflow or docs here, before a commit or a pull request, and whenever the user asks to verify, test or double-check a change or asks whether it is ready.
---

# Verify a change

CI runs its Go checks and more than 40 e2e jobs on every pull request, whatever
it changes. This skill picks the few that can catch a mistake in the change at
hand. It does not replace CI: the report says what was left to it.

## 1. Find what changed and what proves it

```bash
base=$(git merge-base HEAD upstream/main)   # origin/main without an upstream remote
{ git diff --name-only "$base"; git ls-files --others --exclude-standard; } | sort -u
```

For each behavior the change adds or fixes, name the test or spec that fails
without it. A regenerated snapshot is no such test: it pins any output, right or
wrong. If there is none, write it, or report the behavior as not checked. The
checks below run that test, and they show whether the change broke something
else. A check that is green with and without the change does only the second.

## 2. Run the checks that need no cluster

Add up every row that matches. Start with `make lint` and `make test`: most
failed CI runs fail there.

| Changed | Run |
|---|---|
| anything but Markdown and changelog fragments | `make lint` and `make test` |
| `deployments/nvml-mock/helm/**` | `make helm-tests`. It needs the `helm-unittest` plugin, which CI installs in `.github/workflows/helm.yaml` |
| `deployments/mokka-crds/**`, `api/**` | `make helm-crds-tests` |
| `pkg/gpu/**`, `internal/{gpuarch,identity}/**`, `tests/mocknvml/**`, except `_test.go` files | `make test-mocknvml-bridge`, then `make mokka-image nvidia-smi-smoke MOKKA_IMAGE=nvml-mock:verify`. Both read `pkg/gpu/mocknvml/configs` too |
| `deployments/nvml-mock/Dockerfile`, `hack/nvidia-smi-smoke.sh` | `make mokka-image nvidia-smi-smoke MOKKA_IMAGE=nvml-mock:verify` |
| `shims/libmockfs/**` | `make test-mockfs` |
| `shims/nvidia-imex-shim/**` | `make test-nvidia-imex-shim`, which CI doesn't run |
| a package listed by `make -s print-privileged-test-packages` | `make test-privileged` |
| `cmd/mokka-kwok/**`, `internal/kwok/**` | `make build-mokka-kwok` |
| `tests/e2e/go/framework/**` | `make test-e2e-framework` |
| `go.mod`, `go.sum` | `make deps-verify` |
| `docs/**`, `enhancements/**`, `mkdocs.yml` | `make docs-deps docs` |
| `enhancements/meps/0016-nic-declaration/**` | `go test ./tests/nic-conformance/...`, which reads the MEP |
| `.github/**`, `OWNERS*`, `hack/actionlint.sh` | `make repository-automation-ci` |
| `.github/security-insights.yml` | `make verify-security-insights` |
| `.greptile/**` | `make verify-greptile` |
| `Makefile` | the targets you changed |
| Markdown only | `./hack/check-doc-links.sh` |
| a new Go or shell file, Makefile or Dockerfile | `make license-header-check` |

- Run `make lint` with CI's Go:
  `GOTOOLCHAIN=go$(./hack/golang-version.sh) make lint`. With an older one,
  `govulncheck`, its last step, fails on findings in the standard library. That
  step reads a live database, so a finding that the merge base has too is not
  from this change.
- Run `make test` whole. Tests in `api/`, `internal/`, `pkg/` and `tests/` read
  the chart, its profiles, the CRDs, the hardware captures, the Dockerfiles and
  the Makefile, so a change without Go code can break them. It takes a minute or
  two on 16 CPUs. While you iterate, `GO_TEST_PACKAGES=./internal/nri/...`
  narrows it, and `make test-kwok-contract` is the part for the KWOK assets.
- `make test` skips the tests that need root or a built binary and still exits 0.
  `make test-privileged` and `make test-nvidia-imex-shim` run them.
- On macOS, `make lint` has [one known false alarm](../release/references/gotchas.md#local-gates-on-macos),
  `make test` skips the Linux-only tests, and `make test-mockfs` can't run. Run
  these three on a Linux machine with Docker, or report what is missing.

## 3. Pick the e2e targets

An e2e run is needed when the change reaches the chart, an image or an e2e
scenario. First leave out what reaches none of them: `tests/` and `_test.go`
files outside `tests/e2e`, `internal/capture`, `cmd/mokka-capture`,
`cmd/generate-bridge`, `pkg/diagnostics` and `pkg/gpu/mocknvml/configs`.

The control plane and KWOK have images of their own, which only `e2e-kwok` runs.
All other code is in the `nvml-mock` image. For a change to that image, its chart
or the Tilt setup:

1. Run `make e2e`, even if no spec names what you changed. It shows that the
   chart still installs and that the node still works.
2. Add the targets of every row that matches. For the chart, go by the topic of
   the row; a topic without a row, such as NVLink, needs only rule 1. Leave a
   target out only if the code shows that its specs can't see the change, and
   give that reason in the report. A commit message or a comment is no proof.

| Changed | Add |
|---|---|
| NRI injection: `internal/{nri,staginggate}`, `cmd/nri-plugin` | `e2e-nri`, `e2e-dra`, `e2e-gpu-operator` |
| driver root, CDI, container runtime: `internal/agent/{gpudriver,cri}`, `internal/cri` | `e2e-dra`, `e2e-gpu-operator` |
| what DCGM and GPU Feature Discovery read, Xid: `pkg/gpu/**`, `internal/agent/kernellog` | `e2e-gpu-operator` |
| MIG, vGPU, Confidential Computing: `mig*`, `vgpu*` and `coco*` in `pkg/gpu/mocknvml/engine`, `internal/migcaps`, `internal/agent/migcaps` | `e2e-mig`, `e2e-vgpu` or `e2e-cc` |
| PCI tree, NFD features: `internal/{pcisysfs,nfd}`, `internal/agent/{pcibus,pcidomain,sysoverlay}` | `e2e-nfd`, `e2e-gpu-operator` |
| InfiniBand: `internal/{ib,ibroot}`, `internal/agent/ib`, `shims/libibmock` | `e2e-nri` |
| NICs, the merged `/sys`: `internal/{nic,nicsysfs,rdmadev,liveports,syslayer}`, `internal/agent/{netdev,rdmasource,sysoverlay}` | `e2e-network-operator`, `e2e-gpu-nic`, `e2e-topograph` |
| NUMA: `internal/cpulist`, `internal/agent/{numa,numatopology,cpulocality,podevents}`. Start and stop of the node agent: `cmd/node-agent`, `internal/agent/*.go` | `e2e-numa`, the only target that restarts a node |
| IMEX, ComputeDomains: `internal/imex`, `internal/agent/imex`, `shims/nvidia-imex-shim`, `deployments/imex-binaries`, `local/compute-domain` | `e2e-compute-domain` |
| control plane, KWOK, CRDs: `cmd/{control-plane,mokka-kwok}`, `internal/{controlplane,sgpu,kwok}`, `pkg/generated`, `api`, `deployments/{control-plane,mokka-kwok,mokka-crds}`, `local/kwok`, the chart's `controlplane` and `kwok-data-plane` templates | `e2e-kwok`. Leave out `make e2e`, except for the NIC types in `api`, which the node agent uses too |
| Tilt setup: `Tiltfile`, `local/**` | the targets whose CI job uses the changed file or flag, installed with Tilt, because Helm runs no Tiltfile |
| `tests/e2e/go/**` | the targets of the scenarios that use the changed file. A scenario's `Label` is its target's filter |

This lists the specs of a target without a cluster:

```bash
make e2e-nfd GINKGO='go run github.com/onsi/ginkgo/v2/ginkgo --dry-run'
```

Then pick the GPU profiles. A change to a chart profile needs that profile only.
For any other change, these would have caught most of the past CI failures:

| Target | Profiles |
|---|---|
| `make e2e` | `a100` and `gb300`; also `vrnvl72` for NICs, the PCI tree or code that depends on the driver version |
| `e2e-nri` | `gb300` and `t4` |
| `e2e-gpu-operator`, `e2e-dra` | `a100` and `t4` |
| the others | the matrix of their CI job |

## 4. Run an e2e target

`make e2e*` attaches to a cluster that has the image loaded and the chart
installed. It creates none of these. The recipe for a target is its CI job in
[`nvml-mock-e2e-go.yaml`](../../../.github/workflows/nvml-mock-e2e-go.yaml): the
Helm values, the `tilt ci` flags and the variables of the step that runs
`make e2e*`. Give the run its own cluster and kubeconfig, because `kind` changes
the current context of the one in use:

```bash
export KUBECONFIG=$(mktemp) C=mokka-verify P=a100 E2E_IMAGE=nvml-mock:verify
make mokka-image MOKKA_IMAGE=$E2E_IMAGE
make cluster-create KIND_CLUSTER_NAME=$C
kind load docker-image $E2E_IMAGE --name $C
```

Install the chart with Tilt, as CI does:

```bash
cp -n tests/e2e/ci/nvml-mock.values.yaml local/nvml-mock.values.local.yaml
tilt ci -- --gpu-profile=$P --nvmlmock-image=$E2E_IMAGE
```

That values file is gitignored, and a developer may keep their own settings in
it. If it exists, run from a new worktree. If you made it, delete it afterwards,
or later Tilt runs apply it.

Without Tilt, Helm does the same for a job that passes no other flag:

```bash
helm upgrade --install nvml-mock deployments/nvml-mock/helm/nvml-mock \
  --namespace mokka --create-namespace --wait \
  --values local/nvml-mock.values.yaml --values tests/e2e/ci/nvml-mock.values.yaml \
  --set gpu.profile=$P,image.repository=${E2E_IMAGE%:*},image.tag=${E2E_IMAGE#*:}
```

Run the target, read the log, then delete what you made, after a failure too:

```bash
make e2e-nfd E2E_PROFILES=$P E2E_CLUSTER_NAME=$C E2E_KUBE_CONTEXT=kind-$C E2E_IMEX_DOWNLOAD=false
make cluster-delete KIND_CLUSTER_NAME=$C && docker rmi $E2E_IMAGE && rm "$KUBECONFIG"
```

- `E2E_PROFILES` must name the installed profile. The suite takes its
  expectations from that variable, and most targets don't install the profile.
- Before every further run on the cluster, install the chart again, also for the
  same profile. A run can leave settings behind that fail the next one. Two runs
  at a time need a cluster and a worktree each, because both write `e2e.log`.
- `make e2e` on `gb300` or `vrnvl72` needs a second image.
  `make e2e-tools-image KIND_CLUSTER_NAME=$C` builds and loads it as
  `mokka-e2e-tools:dev`. Delete that one too.
- `--dra` and `--gpu-operator` install one more chart. Its version, namespace and
  values are in `local/dra/` and `local/gpu-operator/`. If that directory has an
  `nvml-mock.values.yaml`, pass it between the two values files above.
- `e2e-compute-domain` and [`e2e-kwok`](../../../tests/e2e/README.md#kwok-rack-binding)
  need a cluster shape of their own.
- A cluster that never finishes "Joining worker nodes", or a kubelet that logs
  `inotify_init: too many open files`, has hit the host's
  `fs.inotify.max_user_instances`. CI raises it in `hack/e2e-ci-cluster.sh`. That
  script is for CI runners: it installs tools and changes the host with `sudo`.
  Ask the user before you do either.

## 5. Report

Give every check you picked one line: the command, its state, and the output that
shows it. Mark the ones that run the test from section 1. The others only show
that nothing else broke.

| State | Meaning |
|---|---|
| passed | It exited 0 and ran what you picked it for |
| failed | Quote the first error. Rerun on the merge base before you call it unrelated or flaky |
| skipped | It exited 0, but the test or spec you picked it for did not run |
| not run | Say why: no Docker, no Linux host, the time it takes, left to CI |

Never report a skipped or not run check as passed. The end of an e2e run lists
every spec that did not run, most of them left out by the label filter. This
prints the ones that skipped themselves, with the reason:

```bash
awk '/SKIPPED SPECS/ {p=1} p && /^ *- / {s=$0} p && /reason:/ && !/possibly excluded/ {print s; print}' e2e.log
```

End with what is not checked: behaviors without a test, the targets you left out
and why, and the profiles that only CI will run.
