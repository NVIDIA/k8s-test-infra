# Releasing Mokka

This page explains how Mokka is versioned and released, what a release
publishes, and how to verify what you install. It is an overview. A maintainer
cutting a release works through the checklist in the release's tracking issue,
and the maintainers' [release runbook](.claude/skills/release/SKILL.md) gives
the exact commands for each step, with the
[failures seen in earlier releases](.claude/skills/release/references/gotchas.md).

## Versions and cadence

A Mokka version is `X.Y.Z`. The
[support policy](docs/support-policy.md#versioning) defines when each part goes
up, which releases receive fixes, and how long a deprecated feature stays. In
short, a scheduled release is cut from `main` every second week, ships whatever
has merged by then, and increases Y. An
[out-of-cycle release](#out-of-cycle-and-security-releases) increases Z when
every change since the last tag is a fix, security, dependency, docs, chore, CI
or test change, and Y otherwise.

Every release is cut from `main`, out-of-cycle and security releases included.
There are no release branches and no backports. Only a stable
`vMAJOR.MINOR.PATCH` tag publishes, and every publish workflow refuses any other
`v*` tag, so there are no release candidates. The tag carries a `v` (`v0.8.0`);
the images and charts it publishes do not (`0.8.0`).

## Who cuts a release

Cutting releases is a maintainer responsibility ([GOVERNANCE.md](GOVERNANCE.md));
the maintainers are listed in [MAINTAINERS.md](MAINTAINERS.md). The release-prep
pull request is reviewed and approved like any other pull request. Release tags
are protected by a repository ruleset, so the tag is pushed by a maintainer
whose repository role can bypass it.

## How a release is made

Each release has a tracking issue, opened from one of two templates. The issue
is the record of the release: no checklist item is removed, and an item that
does not apply is checked with a note saying why. The template is the source of
truth for the checklist.

| Release | Template |
|---|---|
| Scheduled minor (`vX.Y.0`) or major (`vX.0.0`) | [Release](.github/ISSUE_TEMPLATE/release.yml) |
| Out-of-cycle security or bug fix | [Out-of-cycle release](.github/ISSUE_TEMPLATE/patch_release.yml) |

The steps, in order:

1. **Plan.** Choose the version, record the `main` commit the release is cut
   from (the base commit), and open the tracking issue.
2. **Release-prep pull request.** Contributors record each user-facing change
   as a [changie](https://changie.dev) fragment in `.changes/unreleased/` with
   `make changelog` (see
   [Changelog entries](docs/contributing/pull-requests.md#changelog-entries)).
   The prep pull request against `main` reviews those fragments, previews the
   new section with `make changelog-preview RELEASE_VERSION=X.Y.Z`, and folds
   the fragments into `CHANGELOG.md` with
   `make changelog-release RELEASE_VERSION=X.Y.Z`. It adds the compare link for
   the new version, shows that the new section has one entry per fragment the
   fold removed, and carries the `skip-changelog` label. It does not edit any
   `Chart.yaml` version: the tag sets the version the charts publish under.
3. **Merge and tag.** After the prep pull request merges, the `CI Pipeline`
   workflow, which runs the end-to-end tests, must be green on its merge
   commit. Fragments that merged after the base commit ship in the tag but are
   missing from its changelog section, so they are listed in the issue. A
   maintainer then creates a signed, annotated tag on that merge commit
   (`git tag -s`), with a message that gives the headline change and any
   breaking changes, and pushes it.
4. **Publish.** The tag push starts the publish workflows listed under
   [What a release publishes](#what-a-release-publishes). They build, push and
   sign every artifact, and attach SBOM attestations to the images.
5. **Verify.** `make verify-release RELEASE_VERSION=X.Y.Z` runs
   [`hack/verify-release.sh`](hack/verify-release.sh) against what was actually
   published, and its output goes into the issue. See
   [Verification by maintainers](#verification-by-maintainers).
6. **GitHub release.** If fragments were listed in step 3, a follow-up pull
   request first moves them into the release's section of `CHANGELOG.md`. The
   [GitHub release](https://github.com/NVIDIA/k8s-test-infra/releases) is then
   created from that section, with the digest of every image and chart, the
   `helm` install command and a `cosign verify` command, and marked as the
   latest release. Publishing it starts the `Release Assets` workflow, which
   attaches the files listed under [Release assets](#release-assets); the
   maintainer checks that run and the attached files.
7. **After the release.** For a Y release, a pull request moves both charts'
   `version` and `appVersion` to the next minor's `-dev` version (`0.9.0-dev`
   after `v0.8.0`), so that what `main` publishes sorts after the release. The
   tracking issue gets the tag, the release link and the changelog section, and
   is closed.

## Out-of-cycle and security releases

Fixes merge to `main` and ship in the next scheduled release. When a fix cannot
wait, maintainers cut an out-of-cycle release from `main`, tracked with the
[Out-of-cycle release](.github/ISSUE_TEMPLATE/patch_release.yml) template. It
follows the same steps, with these differences:

- **Version.** The commits since the last tag decide it. The release is the
  next Z only when every one is a fix, security, dependency, docs, chore, CI or
  test change. Otherwise it is the next Y, and its release notes say it shipped
  ahead of the schedule.
- **Charts.** A Z release skips the chart bump in step 7. Before it is cut,
  confirm that the charts on `main` are at the next minor's `-dev` version, so
  they sort after the release. If the bump pull request from the last Y release
  is still open, merge it first.

A security release is an out-of-cycle release whose reason is security. It also:

- runs `govulncheck` (the command `make lint` runs) on a checkout of the last
  tag and of the base commit, and the base commit must report none of the
  advisories the release fixes;
- names each fix and its advisory ID (`GO-`, `GHSA-` or `CVE-`) in the tag
  message and the release notes, and tells users to upgrade, since older
  releases get no fix;
- states the new minimum Go version in the release notes if the `go` directive
  in `go.mod` rose since the last tag;
- keeps a privately reported vulnerability out of issues, pull requests,
  commits and tag messages until its advisory is published.

To report a vulnerability, follow the [security policy](SECURITY.md).

## What a release publishes

A release tag publishes these artifacts to the GitHub Container Registry. Every
image is built for `linux/amd64` and `linux/arm64`. Every artifact is signed with
[cosign](https://docs.sigstore.dev/cosign/) keyless signing, whose certificate
names the workflow that published it at the release tag.

| Artifact | Reference | Tags set by the release | SBOM attestation | Workflow |
|---|---|---|---|---|
| nvml-mock image | `ghcr.io/nvidia/nvml-mock` | `X.Y.Z`, `X.Y`, `latest` | SPDX, on the multi-arch image | [`nvml-mock-publish.yaml`](.github/workflows/nvml-mock-publish.yaml) |
| Control plane image | `ghcr.io/nvidia/mokka-control-plane` | `X.Y.Z`, `X.Y` | SPDX, on each platform image | [`mokka-control-plane-publish.yaml`](.github/workflows/mokka-control-plane-publish.yaml) |
| KWOK image | `ghcr.io/nvidia/mokka-kwok` | `X.Y.Z` | SPDX, on the multi-arch image | [`mokka-kwok-publish.yaml`](.github/workflows/mokka-kwok-publish.yaml) |
| nvml-mock chart | `oci://ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock` | version and appVersion `X.Y.Z` | none | [`helm-publish.yaml`](.github/workflows/helm-publish.yaml) |
| CRD chart | `oci://ghcr.io/nvidia/k8s-test-infra/chart/mokka-crds` | version and appVersion `X.Y.Z` | none | [`helm-publish.yaml`](.github/workflows/helm-publish.yaml) |

`nvml-mock:latest` moves with each release. `mokka-control-plane:latest` and
`mokka-kwok:latest` follow `main` builds instead. Merges to `main` also publish
development images and `-dev` charts; those are not releases. Releases up to
`v0.8.0` predate the KWOK image and do not include it.

### Release assets

Publishing a GitHub release starts the `Release Assets` workflow
([`release-assets.yaml`](.github/workflows/release-assets.yaml)). It builds
nothing: [`hack/release-assets.sh`](hack/release-assets.sh) takes the SPDX SBOM
of each image from the attestation its publish workflow signed at the release
tag, after `cosign` verifies that signature. The workflow then attaches these
files to the release:

| File | Content |
|---|---|
| `nvml-mock-X.Y.Z.sbom.spdx.json` | SBOM of the nvml-mock multi-arch image |
| `mokka-control-plane-X.Y.Z-linux-<arch>.sbom.spdx.json` | SBOM of each control plane platform image, `amd64` and `arm64` |
| `mokka-kwok-X.Y.Z.sbom.spdx.json` | SBOM of the KWOK multi-arch image, for releases that publish it |
| `checksums.txt` | SHA-256 of each SBOM file |
| `provenance.intoto.jsonl` | Signed SLSA build provenance for the SBOMs and `checksums.txt` |

If an image the tag publishes is missing or its attestation does not verify,
the run fails and attaches nothing, so a release never carries a partial set.
The workflow first ran for `v0.9.0`, from `main` after that release was
published. Earlier releases have no assets.

## Verifying a release

The GitHub release lists the digest of each image and chart it shipped. Check
that what you pull resolves to that digest, then verify its signature against
the workflow that published it. For the nvml-mock image of `v0.9.0`:

```bash
VERSION=0.9.0
cosign verify "ghcr.io/nvidia/nvml-mock:${VERSION}" \
  --certificate-identity "https://github.com/NVIDIA/k8s-test-infra/.github/workflows/nvml-mock-publish.yaml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

For another artifact, change the reference and the workflow file name to those
in the table above. A chart is verified by its OCI reference without the
`oci://` prefix, for example `ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock:${VERSION}`
with `helm-publish.yaml`.

To verify an image's SBOM attestation, use `cosign verify-attestation` with the
same identity and issuer:

```bash
cosign verify-attestation --type spdxjson "ghcr.io/nvidia/nvml-mock:${VERSION}" \
  --certificate-identity "https://github.com/NVIDIA/k8s-test-infra/.github/workflows/nvml-mock-publish.yaml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The control plane image carries its SBOM on each platform image rather than on
the multi-arch image. List the platform digests with
`docker buildx imagetools inspect ghcr.io/nvidia/mokka-control-plane:${VERSION}`
and verify `ghcr.io/nvidia/mokka-control-plane@<platform digest>`.

To check the [release assets](#release-assets), download them, check each SBOM
against `checksums.txt`, and verify the provenance that the `Release Assets`
workflow signed for `checksums.txt`:

```bash
gh release download "v${VERSION}" --repo NVIDIA/k8s-test-infra --dir "mokka-v${VERSION}"
cd "mokka-v${VERSION}"
sha256sum -c checksums.txt
gh attestation verify checksums.txt --repo NVIDIA/k8s-test-infra \
  --signer-workflow NVIDIA/k8s-test-infra/.github/workflows/release-assets.yaml
```

On macOS, use `shasum -a 256 -c checksums.txt`. The same `gh attestation verify`
command checks any single SBOM file.

### Verification by maintainers

`make verify-release RELEASE_VERSION=X.Y.Z` runs the checks above and more for
a published release. It checks that the publish runs for the tag succeeded, that
the nvml-mock and control plane images list both platforms, that their `X.Y` tags
and `nvml-mock:latest` carry the release digest, that both charts have the
release's `version` and `appVersion`, and every signature and SBOM attestation
of those images and charts. When the tag's tree has `mokka-kwok-publish.yaml`,
it also checks that workflow's publish run and that `mokka-kwok:X.Y.Z` lists
both platforms, and verifies its signature and SBOM attestation. It reads the
tag's workflow list from GitHub, so `v0.8.0` and earlier, which publish no KWOK
image, skip those checks. It prints one `ok:` or `FAIL:` line per check and
exits non-zero if any check failed. It only reads, and needs `gh` (signed in),
`docker buildx`, `helm`, `cosign` and `jq`. It does not check the release
assets, which are attached after it runs.
