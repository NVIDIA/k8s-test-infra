# MEP-0019: One Name for the Project: Mokka

Author: [Carlos Eduardo Arango Gutierrez](https://github.com/ArangoGutierrez)

Status: draft. Scope: a roadmap. It sets the target names, the order in which
each surface moves, and how long each old name keeps working. Implementation
PRs reference `MEP-0019` and the phase they deliver.

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Name map](#name-map)
  - [Phases](#phases)
  - [User Stories](#user-stories)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Decision summary](#decision-summary)
  - [Deprecation window](#deprecation-window)
  - [Phase 0: prerequisites](#phase-0-prerequisites)
  - [Phase 1: repository, Go modules and docs site](#phase-1-repository-go-modules-and-docs-site)
  - [Phase 2: charts, node image and workflows](#phase-2-charts-node-image-and-workflows)
  - [Phase 3: binaries, pod-facing keys, environment and host paths](#phase-3-binaries-pod-facing-keys-environment-and-host-paths)
  - [Phase 4: removal](#phase-4-removal)
  - [Retired-name check](#retired-name-check)
  - [Migration guide and release notes](#migration-guide-and-release-notes)
  - [Test plan](#test-plan)
- [Open Questions](#open-questions)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

The project is called Mokka in its README, its docs site, its API group
(`mokka.nvidia.com`) and four of its binaries. Users still meet two older
names: `k8s-test-infra`, the repository and Go module, and `nvml-mock`, the
Helm chart, node image, pod annotation keys and host paths. Neither describes
what the project ships today: a GPU infrastructure simulator with a control
plane, a KWOK data plane, a node agent, an NRI plugin, NVML, CUDA, InfiniBand
and procfs shims, and NIC, IMEX and fabric manager simulation.

This MEP moves every user-facing surface to the Mokka name in four phases,
each complete before the next starts. The repository and Go module move first,
because GitHub redirects the repository and old Go versions stay fetchable.
Charts and images move next, then binaries and the keys users write in pod
specs. Every renamed surface a user configures keeps its old name working, with
a deprecation warning, for a fixed window. A last phase removes the old names.

## Motivation

The repository started in January 2024 as a home for CI artifacts, a Go
development image among them. In April 2026 the GPU mock it had grown was
renamed `gpu-mock` to `nvml-mock` in one PR (#275), and the chart and image
took that name. Since then the project added a control plane (MEP-0001), a node
agent (MEP-0003), automatic CDI setup (MEP-0006), vGPU (MEP-0007), FGO
integration (MEP-0008), network simulation (MEP-0014, MEP-0016, MEP-0017) and
KWOK nodes. The docs and README adopted the Mokka name along the way; the
artifacts did not.

The result is three names for one product, visible to every user:

- An install command pulls chart `nvml-mock` from
  `oci://ghcr.io/nvidia/k8s-test-infra/chart`, and the README calls the result
  Mokka.
- The `nvml-mock` chart deploys far more than an NVML mock: its templates and
  values cover the control plane, a KWOK data plane, InfiniBand, NIC, IMEX and
  fabric manager simulation, and the FGO integration.
- Downstream code shows the split. DataDog's end-to-end framework names its
  package `mokka`, configures chart `nvml-mock` from the `k8s-test-infra` path,
  and uses the `nvml-mock.nvidia.com/devices` annotation.
- A Go importer writes `github.com/NVIDIA/k8s-test-infra/...`, a name that says
  nothing about what the module contains.

A newcomer searching for the project by any one of these names finds only part
of it. A maintainer writing docs has to explain why the chart, image and
repository carry names the docs do not use.

### Goals

1. Every surface a user installs, imports, configures or reads carries the
   Mokka name: repository, Go modules, docs URL, Helm charts, node image,
   binaries, pod annotation keys, the CDI device kind, environment variables
   and host paths.
2. No upgrade breaks a user without warning. Each renamed surface a user
   configures keeps its old name working for the
   [deprecation window](#deprecation-window), and use of an old name produces
   a warning where the component can emit one.
3. After the window, use of a retired pod-facing name fails loudly, never
   silently.
4. Each phase completes before the next starts and carries a migration note,
   so a regression points at one phase.
5. A CI check keeps retired names from coming back.

Success: after phase 4, a search for each name on the
[retired-name list](#retired-name-check) finds only files on its allowlist.

### Non-Goals

- Renaming the parts that really are an NVML mock: the `libnvidia-ml.so` shim,
  `pkg/gpu/mocknvml`, `tests/mocknvml`, the `generate-bridge` stub generator,
  the `NVML_MOCK_PADDING_*` variables that shim reads, and the paths the shim
  reads inside containers: its config directory `/etc/nvml-mock` and the mock
  driver tree `/opt/nvml-mock` (`nri.mountPath`). Users who point GPU Feature
  Discovery at `/etc/nvml-mock/machine-type` change nothing.
- Changing the API group `mokka.nvidia.com`, CRD kinds, or the
  `mokka-control-plane` and `mokka-kwok` image names. They already carry the
  name.
- Rewriting git history, tags, `CHANGELOG.md` entries, or the artifacts of
  releases already published. Old chart and image versions stay where they
  are.
- Deciding the future of `deployments/devel` and the
  `ghcr.io/nvidia/k8s-test-infra:devel-go*` image from the repository's first
  purpose. That package keeps its name; no workflow on `main` publishes it.
- Choosing a release for a 1.0 version or changing the release cadence.

## Proposal

### Name map

| Surface | Today | After this MEP | During the window |
|---|---|---|---|
| Repository | `NVIDIA/k8s-test-infra` | `NVIDIA/mokka` | GitHub redirects git and web URLs |
| Go module | `github.com/NVIDIA/k8s-test-infra` | `github.com/NVIDIA/mokka` | old versions stay fetchable at the old path |
| Test module | `github.com/NVIDIA/k8s-test-infra/tests/mocknvml` | `github.com/NVIDIA/mokka/tests/mocknvml` | as above |
| Docs site | `nvidia.github.io/k8s-test-infra` | `nvidia.github.io/mokka` | none: GitHub does not redirect Pages |
| Main chart | `oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock` | `oci://ghcr.io/nvidia/mokka/chart/mokka` | old chart published from the same source, marked deprecated |
| CRD chart | `oci://ghcr.io/nvidia/k8s-test-infra/chart/mokka-crds` | `oci://ghcr.io/nvidia/mokka/chart/mokka-crds` | published to both paths |
| Node image | `ghcr.io/nvidia/nvml-mock` | `ghcr.io/nvidia/mokka-node` | same digest pushed and signed under both names |
| Binaries | `node-agent`, `nri-plugin`, `control-plane`, `check-fabric`, `nvml-mock-ctl` | `mokka-node-agent`, `mokka-nri-plugin`, `mokka-control-plane`, `mokka-check-fabric`, `mokka-ctl` | old names installed as symlinks that warn |
| Pod annotation keys | `nvml-mock.nvidia.com/{devices,host-sys,host-sys-ports,imex-channels,infiniband,inject}` | `mokka.nvidia.com/<same suffix>` | readers accept both; the new key wins |
| Chart values naming those keys | `nri.deviceAnnotation`, `nri.optOutAnnotation`, `nri.infinibandAnnotation`, `nri.imexChannelAnnotation` and the like default to the old keys | default to the new keys | a value equal to an old default reads both keys |
| Profile ConfigMap label | `nvml-mock/profile-name` | `mokka.nvidia.com/profile-name` | both labels emitted |
| CDI device kind | `nvml-mock.nvidia.com/gpu` | `mokka.nvidia.com/gpu` | both specs staged; the plugin recognizes both |
| Injected container env | `NVML_MOCK_DEVICE_SOURCE` | `MOKKA_DEVICE_SOURCE` | both injected |
| Developer and CI env | `NVML_MOCK_IMAGE` | `MOKKA_NODE_IMAGE` | scripts read both; the new one wins |
| Host paths | `/var/lib/nvml-mock`, `/run/nvml-mock`, `/usr/local/nvml-mock` | `/var/lib/mokka`, `/run/mokka`, `/usr/local/mokka` | old path is a symlink to the new one |
| `check-fabric` in the mock driver tree | `<driver root>/usr/bin/check-fabric` | `<driver root>/usr/bin/mokka-check-fabric` | both names staged |
| NRI plugin name | `nvml-mock` (`nri.pluginName`) | `mokka` | none: the runtime only logs it |
| NFD feature file | `nvml-mock.features` | `mokka.features` | none: labels come from its content; the old file is deleted |
| Chart source | `deployments/nvml-mock` | `deployments/mokka` | none: in-tree only |
| Workflows | `nvml-mock-publish.yaml`, `nvml-mock-e2e-go.yaml` | `mokka-node-publish.yaml`, `mokka-e2e-go.yaml` | none: in-tree only |

### Phases

| Phase | Earliest release | Moves |
|---|---|---|
| 0 | none | name approval, rename request, package visibility, announcement |
| 1 | R+1 | repository, Go modules, docs URL, CI and signing identity |
| 2 | R+2 | charts, node image, chart source directory, workflows |
| 3 | R+3 | binaries, annotation keys and labels, CDI kind, environment variables, host paths |
| 4 | per phase, after its window | removes the aliases of phases 2 and 3 |

R is the last minor release before the repository rename. Phase 1 is one PR.
Phases 2 and 3 take several PRs, and releases are cut every second week from
`main` with whatever has merged, so a release may ship part of a phase. That is
safe because every PR keeps every old name working: a PR that renames a
surface adds its alias in the same PR. A phase is complete at the release that
ships its last PR. The next phase starts only after that release passed `make
verify-release` and the end-to-end suites against its published artifacts.

### User Stories

#### A team that pins the chart

A team installs chart `0.7.0` from `oci://ghcr.io/nvidia/k8s-test-infra/chart`.
That version stays in the registry, so nothing changes until the team bumps.
From phase 2 until the window closes, new versions appear at both paths. The
old chart prints a deprecation warning on install and upgrade, and still
defaults to the `ghcr.io/nvidia/nvml-mock` image name. The team switches by
changing the repository URL and chart name. To upgrade the existing release in
place it sets `nameOverride: nvml-mock`, which keeps the release's resource
names and selector labels.

#### A Go importer

An end-to-end suite imports `github.com/NVIDIA/k8s-test-infra v0.3.0`. It keeps
building: the module proxy and the repository redirect still serve that
version. Moving to a release after R+1 means `go get
github.com/NVIDIA/mokka@vX.Y.Z` and rewriting the import paths. The migration
guide gives the commands.

#### A user whose pod specs carry the old keys

Pods request devices with `nvml-mock.nvidia.com/devices`. Through the window
they keep working, and the node daemon logs a warning naming the pod and the
key. After the window, the same pod gets an error log naming the retired key
and its replacement, and no devices. The migration guide says to upgrade the
cluster first and change pod specs after: an older cluster does not read the
new keys.

#### A release verifier

`make verify-release RELEASE_VERSION=X.Y.Z` works for releases before and
after the rename: the script picks the signing identity by tag.

### Notes/Constraints/Caveats

- **What GitHub redirects.** A repository rename redirects git clone, fetch
  and push, web URLs, and API calls. The redirect lasts until someone creates a
  new repository with the old name. It does not redirect GitHub Pages, GHCR
  package paths, or Go import paths.
- **What a rename keeps.** The repository ID (`733665780`), issues, pull
  requests, stars, security advisories, rulesets, secrets, environments, GitHub
  App installations and webhooks are keyed by ID or move with the repository.
- **GHCR packages keep their names.** A repository rename does not rename or
  move packages. The chart push path is hardcoded in `helm-publish.yaml`, so
  phase 1 does not move the chart.
- **Signing identity contains the repository name.** Keyless signatures and
  attestations made after the rename carry
  `https://github.com/NVIDIA/mokka/.github/workflows/...` as their identity.
  Signatures on earlier releases keep the old name.
- **Chart name drives resource names and selectors.** `_helpers.tpl` derives
  `app.kubernetes.io/name` and the fullname from `.Chart.Name`. A DaemonSet or
  StatefulSet selector is immutable, so `helm upgrade` of an `nvml-mock`
  release to the `mokka` chart fails unless `nameOverride: nvml-mock` keeps the
  old values.
- **Known downstream users.** NVIDIA/aicr installs the `nvml-mock` chart and
  image in its tests. NVIDIA/k8s-nim-operator imports the Go module.
  DataDog/datadog-agent pins the chart and uses the old annotation key and
  driver root. NVIDIA/go-nvlib references the repository URL and the devel
  image; NVIDIA/go-gpuallocator references the repository URL.
- **Release cadence.** Minor releases ship about every two weeks (v0.5.0 to
  v0.9.0, October to December 2026), so a window counted only in releases
  would be short. See [Deprecation window](#deprecation-window).
- **New registry packages.** The first push to `ghcr.io/nvidia/mokka-node`,
  `ghcr.io/nvidia/mokka/chart/mokka` and `ghcr.io/nvidia/mokka/chart/mokka-crds`
  creates each package. If a new package starts private, anonymous pulls fail
  until someone with package admin rights makes it public.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| A new repository named `NVIDIA/k8s-test-infra` ends the git redirect | Phase 0 records with the organization owners that the old name stays unused. |
| Links to `nvidia.github.io/k8s-test-infra` break at the rename | One release ahead, the docs carry a banner with the new URL. Phase 1 updates the links in the README, `mkdocs.yml` and security insights, and maintainers ask the known downstream repositories to update theirs. |
| `helm upgrade` from `nvml-mock` to `mokka` fails on immutable selectors | The `nvml-mock` chart keeps its names. The migration guide gives the `nameOverride` path and the reinstall path. CI runs the in-place upgrade. |
| A pod with a retired annotation key loses its devices silently | Warnings through the window. After it, readers keep a prefix check that logs an error. |
| Verifying a release from before the rename fails | `hack/verify-release.sh` maps tags to the repository name that signed them. The test plan verifies one tag from each side. |
| Open PRs conflict with the Go import rewrite | Phase 1 lands right after release R with notice to authors, and the migration guide includes a rebase recipe. |
| Renamed workflows drop required checks and block merges | The PR that renames a workflow updates `requiredCI` in `.github/repo-automation/policy.yml`. A maintainer updates the ruleset in the same window. |
| The host-path symlink breaks the GPU Operator's driver root | The GPU Operator guide end-to-end runs against the symlinked path before phase 3 merges. If it fails, the chart keeps the old default for the window and switches at removal. |
| A new package stays private and installs from the new path fail | Phase 0 confirms who sets package visibility. Phase 2 makes each new package public after its first push from `main`, before the release, and CI pulls each one anonymously. |
| Double publishing doubles registry use | The node image is one digest under two names, and charts are small. Cost is tags and signatures. |

## Design Details

### Decision summary

| Decision | Choice |
|---|---|
| Order | repository and Go modules first, then artifacts, then pod-facing names |
| Compatibility | old names keep working through a window, then are removed |
| One MEP or several | one roadmap MEP; each phase delivers through ordinary PRs |
| New repository name | `NVIDIA/mokka` |
| Node image name | `ghcr.io/nvidia/mokka-node`, beside `mokka-control-plane` and `mokka-kwok` |
| Binary names | `mokka-` prefix on every shipped binary |
| In-place chart migration | `nameOverride: nvml-mock`, documented; no automatic detection |
| Deprecated chart's default image | `ghcr.io/nvidia/nvml-mock`, the same digest |
| Window length | at least three minor releases and at least 90 days |
| Release cut mid-phase | allowed; every PR keeps old names working |
| Shim paths in containers | `/etc/nvml-mock` and `/opt/nvml-mock` keep their names |
| After removal | pod-facing readers log an error for the old prefix; the chart rejects an old default in its values |

### Deprecation window

An alias is announced in the `Deprecated` section of the release that
completes its phase, X. It is removed no earlier than the first minor release
that is at least three minor releases after X, the rule in
`docs/support-policy.md`, and at least 90 days after X's release date. At the
current cadence the 90 days decide: about six releases. The 90-day floor gives
consumers that bump monthly or quarterly at least one upgrade inside the
window.

The window applies to phases 2 and 3. Phase 1 surfaces have no alias to
remove: the repository redirect is GitHub's, and Go has no module path alias.

### Phase 0: prerequisites

1. NVIDIA's organization owners approve the name `NVIDIA/mokka` (free on
   2026-12-15) and agree to leave `NVIDIA/k8s-test-infra` unused after the
   rename.
2. The organization owners confirm that public container packages are allowed
   and name who can set a new package's visibility, so phase 2 can make
   `mokka-node` and the two charts under `mokka/chart` public.
3. Maintainers pick release R and announce the plan in a pinned issue, with
   the dates for phases 1 to 3.
4. One release before the rename, the docs site shows a banner with the new
   URL and the date it moves.
5. Maintainers open an issue in each known downstream repository listing the
   changes and dates.

### Phase 1: repository, Go modules and docs site

Land immediately after release R. The organization owners rename the
repository; one PR, prepared in advance, merges right after and changes:

- `go.mod` and `tests/mocknvml/go.mod`: the module paths, and every import in
  the tree (`go mod edit -module`, then a rewrite of import paths, then
  `goimports`, since the import grouping can change).
- `mkdocs.yml`: `site_url`, `repo_url` and `repo_name`.
- `.github/security-insights.yml`, the issue templates, `README.md` badges,
  `CONTRIBUTING.md`, `SECURITY.md`, `GOVERNANCE.md`, `.changie.yaml` and the
  `Makefile`.
- `.github/workflows/pr-metadata.yml`: the `github.repository` condition. The
  `repository_id` check stays. To avoid a gap, a PR before the rename makes the
  condition accept either name, and the phase 1 PR drops the old one.
- `.github/actions/repo-automation`: source and test fixtures that name the
  repository, and the rebuilt `dist/index.js`.
- `hack/verify-release.sh`, `hack/release-assets.sh` and the release docs: the
  signing identity. Tags up to and including R verify against
  `NVIDIA/k8s-test-infra`; later tags against `NVIDIA/mokka`.

Outside the tree, a maintainer updates the OpenSSF Best Practices entry and
the Scorecard badge to the new repository URL.

Phase 1 leaves the chart OCI path unchanged, so chart users see no change in
R+1.

### Phase 2: charts, node image and workflows

- Move `deployments/nvml-mock` to `deployments/mokka` and rename the chart to
  `mokka`. Template helpers change prefix from `nvml-mock.` to `mokka.`. The
  chart `description` and `keywords` describe the simulator, not a mock
  driver.
- `helm-publish.yaml` pushes `mokka` and `mokka-crds` to
  `oci://ghcr.io/nvidia/mokka/chart`. For the window it also packages the same
  source as `nvml-mock` (with `name: nvml-mock` and `deprecated: true` in its
  `Chart.yaml`, and a `NOTES.txt` line pointing at the migration guide) and
  pushes it and `mokka-crds` to the old path. Because the `nvml-mock` package
  keeps `.Chart.Name`, its resource names and selector labels do not change.
  Packaging also sets its default `image.repository` back to
  `ghcr.io/nvidia/nvml-mock`, so a user who mirrors or allowlists the old image
  name sees no change.
- After the first push from `main` creates each new package, a maintainer makes
  it public and links it to the repository, before the next release.
- The node image publish workflow becomes `mokka-node-publish.yaml` with
  `IMAGE_NAME: nvidia/mokka-node`. It also tags the same digest as
  `ghcr.io/nvidia/nvml-mock:<tag>`, and signs and attests both names.
- The chart's default image repository becomes `ghcr.io/nvidia/mokka-node`.
- Workflows whose names carry `nvml-mock` are renamed, with `requiredCI` and
  path filters in `.github/repo-automation/policy.yml` updated in the same PR.
- Docs, guides and examples switch to the new chart and image.

### Phase 3: binaries, pod-facing keys, environment and host paths

- **Binaries.** `cmd/` directories and `dist/` outputs take the new names.
  Images install the old names as symlinks for the window. A binary started
  under an old name logs one deprecation line to stderr naming the new one.
  The chart and Dockerfiles call the new names. The node daemon stages
  `check-fabric` into the mock driver tree under both names, since workload
  containers see that tree and not the image's symlinks.
- **Annotation keys.** Readers in `internal/agent/cri`, `internal/nri/inject`
  and any other reader look up `mokka.nvidia.com/<suffix>` first, then
  `nvml-mock.nvidia.com/<suffix>`. When both are set the new key wins and the
  reader warns if the values differ. Use of an old key logs a warning once per
  pod, naming the pod and both keys. Where the component already records
  Kubernetes Events, it also records one. In-tree writers (`mokka-capture`,
  docs, examples, end-to-end assets) switch to the new keys in the same PR
  that teaches the readers both.
- **Chart values naming keys.** `nri.deviceAnnotation`, `nri.optOutAnnotation`,
  `nri.infinibandAnnotation`, `nri.imexChannelAnnotation` and any other value
  that names an annotation key default to the new key. A configured value equal
  to an old default reads both keys, so a values file that pinned the old
  default keeps working. A custom key is read as given, with no alias.
- **Profile ConfigMap label.** The FGO integration emits
  `mokka.nvidia.com/profile-name` beside `nvml-mock/profile-name`.
- **NRI plugin name and NFD feature file.** `nri.pluginName` defaults to
  `mokka`. The node daemon writes `mokka.features` and deletes
  `nvml-mock.features`; the node labels come from the file's content and do not
  change.
- **CDI device kind.** The node daemon stages specs for both kinds through the
  window (`mokka-nri.yaml` and `nvml-mock-nri.yaml` under `cdiSpecDir`), and the
  NRI plugin recognizes both as Mokka allocations. The plugin emits the new
  kind.
- **Environment.** The CDI spec injects both `MOKKA_DEVICE_SOURCE` and
  `NVML_MOCK_DEVICE_SOURCE`. Scripts, Tiltfiles and tests read
  `MOKKA_NODE_IMAGE` and fall back to `NVML_MOCK_IMAGE`.
- **Host paths.** Chart defaults move to `/var/lib/mokka`, `/run/mokka` and
  `/usr/local/mokka`. `/run/mokka` already exists for other state, so the
  contents of `/run/nvml-mock` move into it. At startup the node daemon
  migrates a node whose old path is a real directory: it moves the contents to
  the new path and leaves a symlink at the old path. The node daemon rewrites
  the container runtime config it owns to point at `/usr/local/mokka/toolkit`.
  A user-set path in values is left alone. `/usr/local/libexec/nvml-mock`
  inside the image is internal and moves without an alias.

### Phase 4: removal

At the first release allowed by the [deprecation window](#deprecation-window)
for each phase:

- Phase 2: stop publishing to the old chart path and the old image name. The
  last `nvml-mock` chart and image versions stay in the registry.
- Phase 3: drop the symlinks, the old annotation keys, the old label, the old
  CDI spec, the old environment variables and the host-path symlinks.
  Annotation readers keep a prefix check that logs an error naming the retired
  key and its replacement. The chart fails to render, naming the new key, when
  a value that names an annotation key is set to an old default.

Each removal is a `Removed` changelog entry and a line in the migration guide.

### Retired-name check

A test in `tests/hack` fails when a tracked file outside an allowlist contains
a retired name. The test matches a list of retired names, not the bare string
`nvml-mock`, so the names this MEP keeps (`/etc/nvml-mock`, `/opt/nvml-mock`,
`mocknvml`) do not trip it. Phase 1 adds `k8s-test-infra`. Phases 2 and 3 add
each name they retire, such as `ghcr.io/nvidia/nvml-mock`, `chart/nvml-mock`,
`nvml-mock.nvidia.com/`, `/var/lib/nvml-mock` and `NVML_MOCK_IMAGE`, with their
alias code on the allowlist, and phase 4 removes the alias entries. The
allowlist keeps history: `CHANGELOG.md`, `.changes/`, the migration guide, this
MEP and the post-removal checks.

### Migration guide and release notes

`docs/migration/mokka-names.md` holds one section per phase: what moved, the
old and new names, the commands to switch, and the date each alias is removed.
Each phase release carries `Changed` and `Deprecated` changelog fragments that
link to its section; each removal carries a `Removed` fragment.

### Test plan

| Phase | Check |
|---|---|
| 1 | `make test`, `make lint` and the end-to-end suites pass on the renamed module. `go build` of a scratch module that requires the last pre-rename tag at `github.com/NVIDIA/k8s-test-infra` succeeds. `make verify-release` passes for release R and for R+1. |
| 2 | CI installs `mokka` from the new path, installs `nvml-mock` from the old path and checks that it defaults to the `ghcr.io/nvidia/nvml-mock` image, and upgrades a release installed from the last `nvml-mock` chart to `mokka` with `nameOverride: nvml-mock`. `cosign verify` passes for both image names. An anonymous pull of each new package succeeds. |
| 3 | Unit tests cover each reader with only the old key, only the new key, both keys with different values, and a configured value equal to an old default. An end-to-end pod with the old device key gets devices and the warning. The GPU Operator guide runs with the symlinked host paths on a node upgraded from the previous release. Each old binary name runs and warns, including `check-fabric` inside a workload container. |
| 4 | The end-to-end pod with the old key gets no devices and the error log. Rendering the chart with an old default in a key value fails. The retired-name check passes with the alias entries removed. |

## Open Questions

1. Does the name `NVIDIA/mokka` need a clearance beyond the organization
   owners' approval?
2. Which release is R? The earliest is the first release after the owners
   approve the rename.

## Drawbacks

- The Go import rewrite touches most Go files and conflicts with every open PR
  that edits Go code.
- Downstream users change install commands, imports and pod specs, even with a
  window.
- For about three months after each phase, CI publishes, signs and tests two
  names.
- `nvml-mock` stays in the tree for the NVML shim, so the old name does not
  disappear entirely.

## Alternatives

- **One coordinated release that renames everything.** It is one upgrade note
  instead of three. It makes one release carry every break, and a regression
  would not point at one surface. Rejected for that blast radius.
- **Rename each surface in one release with no aliases.** It is the least work
  to build. Every downstream user breaks on its next upgrade, and a pod with the
  old annotation key loses its devices with no error. Rejected because of the
  silent failure.
- **Rename the artifacts but keep the old pod-facing keys and host paths.**
  Cheapest for users. The old name would stay in every user's pod specs, which
  is the confusion this MEP exists to end. Rejected.
- **Create a new `NVIDIA/mokka` repository and archive this one.** It loses the
  redirects, and splits issues, pull requests, stars and advisories across two
  repositories. Rejected.
- **Keep the repository name and rename only the chart and image.** It removes
  the most visible mismatch but leaves the Go module and docs URL on a name that
  describes the repository's first purpose. Rejected as half the change.
- **One MEP per phase.** The phases share one name map and one window policy,
  and reviewing them apart would repeat both. Rejected in favor of one roadmap.
