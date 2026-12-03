# Contributing to NVIDIA k8s-test-infra

Thank you for your interest in contributing! This guide covers everything you
need to get started.

## Code of Conduct

This project follows the [Contributor Covenant Code of Conduct](CODE_OF_CONDUCT.md).
By participating, you agree to uphold this code.

## Getting Started

### Prerequisites

- Go 1.27+
- Docker 20.10+
- Helm 3.x
- Kind (for E2E testing)
- Make

### Development Setup

```bash
# Clone the repository
git clone https://github.com/NVIDIA/k8s-test-infra.git
cd k8s-test-infra

# Verify Go version
go version  # must be >= 1.27

# Run unit tests
make test

# Run linter; also tidies go.mod and reports what it could not fix
make lint-fix
```

### Building the Mock NVML Library

```bash
cd pkg/gpu/mocknvml
make
# Produces libnvidia-ml.so.1, libnvidia-ml.so.1.550.163.01, and symlinks
```

### Running nvidia-smi Locally

```bash
cd pkg/gpu/mocknvml
LD_LIBRARY_PATH=. nvidia-smi
```

## How to Contribute

### Checking the Scope

Mokka simulates a GPU node; it does not emulate a GPU. Before you write a
change, check it against
[Simulation, not emulation](https://nvidia.github.io/k8s-test-infra/architecture/#simulation-not-emulation).
If you are unsure whether it is in scope, open a
[feature request](.github/ISSUE_TEMPLATE/feature_request.yml) before writing
the code.

### Reporting Bugs

Open an issue using the [bug report template](.github/ISSUE_TEMPLATE/bug_report.yml).
Include steps to reproduce, expected vs actual behavior, and your environment.

### Suggesting Features

Open an issue using the [feature request template](.github/ISSUE_TEMPLATE/feature_request.yml).

### Reporting Documentation Problems

Missing, outdated, or incorrect documentation has its own
[documentation template](.github/ISSUE_TEMPLATE/documentation.yml).

### Submitting Changes

1. Fork the repository
2. Create a feature branch from `main`
3. Make your changes with tests
4. Record a changelog entry with `make changelog` (see [Changelog](#changelog))
5. Ensure all checks pass (see Testing below)
6. Submit a pull request

## Pull Request Process

1. **One concern per PR** — keep PRs focused and reviewable
2. **Tests required** — new features need tests; bug fixes need regression tests
3. **CI must pass** — all checks (lint, unit tests, E2E) must be green
4. **Review required** — at least one maintainer approval from [OWNERS](OWNERS)
5. **Changes logged** — user-facing changes need a changelog fragment, or the
   `skip-changelog` label
6. **Rebase only on a conflict**: a pull request that is behind `main` still
   merges. Rebase only when it has the `needs-rebase` label, because every push
   dismisses approvals and `lgtm`. See
   [Pull Requests](https://nvidia.github.io/k8s-test-infra/contributing/pull-requests/#rebase-only-on-a-conflict)

## Changelog

Do not edit `CHANGELOG.md`. Record the entry as a fragment with
`make changelog` and commit it with your change; see
[Changelog entries](https://nvidia.github.io/k8s-test-infra/contributing/pull-requests/#changelog-entries).

## Releases

Maintainers fold the changelog fragments into `CHANGELOG.md` when they cut a
release. [RELEASE.md](RELEASE.md) describes how a release is made, what it
publishes, and how to verify it.

## Testing

### Unit Tests

```bash
go test -v -race ./...
```

### Helm Chart Tests

```bash
# Lint
ct lint --chart-dirs deployments/nvml-mock/helm --all

# Unit tests
helm unittest deployments/nvml-mock/helm/nvml-mock
```

### E2E Tests

E2E tests run on Kind clusters. See [tests/e2e/README.md](tests/e2e/README.md)
for the full guide.

## Coding Standards

- Follow existing code patterns in the repository
- Use `golangci-lint` for Go code
- Add SPDX license headers to new files:
  ```
  // SPDX-License-Identifier: Apache-2.0
  // SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION
  ```

## Sign Your Work (DCO)

All commits must be signed off per the
[Developer Certificate of Origin](http://developercertificate.org/).

Add a sign-off line to every git commit message:

    Signed-off-by: Your Name <your.email@example.com>

Merge commits, such as the one GitHub's **Update branch** button creates, are
exempt. Every other commit in the pull request still needs a sign-off.

Use your real name. If you set `user.name` and `user.email` in your git config,
you can sign automatically with:

```bash
git commit -s
```
