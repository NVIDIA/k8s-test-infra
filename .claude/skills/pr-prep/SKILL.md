---
name: pr-prep
description: Get a Mokka (NVIDIA/k8s-test-infra) change ready for review. Runs the gates, works out the review depth and size, adds the changelog fragment or names the skip-changelog label, and drafts the pull request description from the template using only evidence that actually ran. Use when the user says "prep the PR", "get this ready for review", "open a PR", "fill in the PR template", "write the PR description", or is about to request review on a Mokka branch.
---

# Prepare a Mokka pull request

The rules this skill applies live in `docs/contributing/pull-requests.md`. Read
it first; when it and this skill disagree, the doc wins.

The description is the contract with the reviewer. Every claim in it must come
from something that ran in this session or that the user told you. Never write
a test result, command output or behaviour you did not see.

## 1. Look at the change

- Base: `origin/main`, unless the branch is part of a stack, in which case the
  base is the branch below it. Run `git fetch origin main` first.
- `git diff --stat <base>...HEAD` and `git log --oneline <base>..HEAD`.
- Read the whole diff. You are the first reviewer. If a part is unclear to you,
  stop and ask the user before writing anything about it.

## 2. Work out the review depth

1. Read `.github/repo-automation/review-depth.yml`. For each changed path, find
   the highest floor whose globs match it. The highest floor across all paths
   is the floor for the pull request.
2. Pick the depth from the table in the doc by what the change does: Skim,
   Normal or Deep. Concurrency, security and behaviour changes that no path
   reveals raise it to Deep.
3. The depth to tick is the higher of the two. Supply chain is not a tick in the
   template: when the floor is supply-chain, tick Deep and say in **Risk** which
   supply-chain paths changed.
4. If the author is outside the Mokka team (not in `OWNERS`), say in **Risk**
   that the pull request needs two approvals.

## 3. Check the size

Count changed lines (additions plus deletions) without generated files and
fixtures: `zz_generated.*`, `pkg/generated/**`, `*_generated.go`, the CRD
templates under `deployments/mokka-crds/helm/mokka-crds/templates/`,
`docs/crd-reference.md`, `docs/helm-chart-values.md`,
`.github/actions/repo-automation/dist/**`, `tests/hardware-captures/**` and
`**/__snapshot__/**`.

- Under 500: fine.
- 500 to 1,000: suggest a split to the user, with the layers you would use.
- Over 1,000: the description needs a one-line reason or a MEP link. Offer the
  `stack` skill to split it.

## 4. Run the gates

Run each and keep the last lines of its output for **Evidence**:

```bash
make lint-fix
make test
make helm-tests      # only if a chart under deployments/ changed
make gen-check       # only if api/ or generated code changed
```

If `make lint-fix` changes files, show the user the diff before going on. If a
gate fails, stop and report it. Do not write a description for a branch that
fails its own gates. If a gate cannot run here (no Docker, no cluster), say so
in **Evidence** with the reason.

Check that every new file that `make license-header-check` covers has an SPDX
header.

## 5. Changelog

Read the Changelog section of `AGENTS.md`. A user-visible change gets a fragment
from `make changelog KIND=<kind> BODY="..."`. Refactors, tests, CI and docs get
none: tell the user the pull request needs the `skip-changelog` label, which a
maintainer applies.

## 6. Draft the description

Fill in `.github/PULL_REQUEST_TEMPLATE.md` section by section and write it to a
file outside the repository, for example in a temp or scratch directory.

- **What this PR does / Why**: one or two sentences each. Link the issue or MEP.
- **Review depth**: tick the depth from step 2.
- **Where to look first**: the two or three files or functions that hold the
  real logic, with a few words on each. Not the generated or mechanical files.
- **Review focus**: one or two questions a human should answer, about intent,
  design or failure. Not "please review".
- **Risk**: what could break and for whom. Name supply-chain paths here.
- **Evidence**: the commands from step 4 and what they showed. For generated
  files and fixtures, the command that regenerates them.
- **AI assistance**: the tool and model, and the files that are largely
  AI-generated. Ask the user if you do not know which parts they wrote.
- **Stack**: delete the section unless the branch is part of a stack.
- **Checklist**: tick only what is true.

Show the draft to the user. Open the pull request only when they ask, with
`gh pr create --draft --body-file <file>` unless they say it is ready for
review. Push and commit only when asked; commits are signed and signed off
(`git commit -S -s`).
