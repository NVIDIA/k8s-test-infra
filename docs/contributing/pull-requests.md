# Pull Requests

AI-written code is welcome in Mokka. A human verifies it, and the author stays
accountable for it. You are the first reviewer of your own change: understand it
well enough that the reviewer does not have to rebuild it from the diff.

The pull request description is the contract with the reviewer. If you cannot
fill it in, you do not understand the change yet, and it is not ready for
someone else's time.

## Commits

Mokka uses [Conventional Commits](https://www.conventionalcommits.org/):

```text
type(scope): imperative summary

Why the change is needed, and what it does about it. Wrap at 72 columns.
```

Types in use: `feat`, `fix`, `docs`, `refactor`, `test`, `chore`, `ci`. The
scope is the component you touched — `chart`, `mocknvml`, `node-agent`, `nri`,
`e2e`, `demo`, `helm`. Append `!` for a breaking change.

```text
feat(nri): mock IMEX channel injection over NRI
fix(chart): correct GPU Operator flags in NOTES.txt
docs(e2e): correct the harness lifecycle
chore!: remove vendor/ and resolve dependencies through the proxy
```

Write the body for someone reading `git log` in a year with no access to the
pull request. Explain the reason, not the diff.

### Sign off every commit

The project uses the Developer Certificate of Origin:

```bash
git commit -s
```

## Before you open the PR

Read and run the change yourself, including any part an agent wrote. Do not ask
for review on code you have not read and run.

```bash
make lint-fix
make test
make helm-tests     # if you touched a chart
```

See [Testing](testing.md) for the full list of gates and what each one checks.

Also confirm:

- **New files carry an SPDX header.** Match the surrounding files.
- **A changelog fragment is added** if the change is user-facing. See
  [Changelog entries](#changelog-entries).
- **Documentation is updated** alongside the behaviour it describes, not in a
  follow-up.

## Changelog entries

Each entry is a [changie](https://changie.dev) fragment: a small YAML file
under `.changes/unreleased/`, one per change. Do not edit `CHANGELOG.md`. It
holds released versions only and a maintainer writes it when cutting a release,
so two pull requests never conflict over it.

```bash
make changelog                                    # prompts for each field
make changelog KIND=Fixed BODY="..." ISSUE=637    # non-interactive
```

`KIND` is one of the [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
sections: `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed` or `Security`.
`ISSUE` is optional and renders as a trailing link to that issue or pull
request. Write the body the way it should read in `CHANGELOG.md`, without the
leading `- `. For a long entry, open the generated file and wrap the `body:`
block with continuation lines indented two spaces past the first, the way the
released entries are wrapped. To see how your entry renders:

```bash
make changelog-preview RELEASE_VERSION=0.0.0
```

Refactors, tests, CI and documentation-only changes do not get an entry. A
maintainer applies the `skip-changelog` label to those instead; CI fails a pull
request that has neither a fragment nor the label. Dependabot pull requests are
exempt through the `dependencies` label.

## Opening it

Fill in every section of the pull request template. Each one answers a question
the reviewer would otherwise ask in a comment:

| Section | What it gives the reviewer |
|---|---|
| What this PR does, Why | The change and the issue or MEP it implements |
| Review depth | How closely to read it. See [Review depth](#review-depth) |
| Where to look first | The two or three files or functions that hold the real logic |
| Review focus | One or two questions you want a human to answer |
| Risk | What could break, and for whom |
| Evidence | The commands you ran and what they showed, and what you could not run and why |
| AI assistance | The tool and model, and any files that are largely AI-generated |
| Stack | The layers of a stacked change, in merge order |

If a section is hard to fill in, the pull request is not ready. A reviewer may
send it back without reading the diff.

**Clear the automated review first.** Resolve or answer every finding from the
automated reviewer before you ask a human to review.

**Keep it under 500 changed lines.** That is where the `size/L` label starts. A
`size/XL` pull request, over 1,000 changed lines not counting fixtures or
generated files, needs a one-line reason in the description. A feature that big
starts with a [MEP](enhancements.md) or a one-page design.

**Stack big work.** Split it into pull requests that each build on the one
before. The first one lists every layer, one line each, in merge order. Later
ones link back to it. Ask one reviewer for the whole stack.

**Say how to regenerate what nobody reads line by line.** For generated code and
hardware-capture fixtures, give the command that regenerates them in
**Evidence**.

!!! note "E2E runs on a mirrored branch"
    Unit, lint and chart checks run on the pull request itself. The E2E suite
    runs from a `pull-request/N` branch that copy-pr-bot creates, so it appears
    under a separate run rather than on the PR event. Nothing is wrong if you do
    not see it immediately.

## Review depth

Every pull request needs at least one human approval. The review depth decides
how long that approval should take and when to ask for a second reviewer.

Depth is not size. The `size/S` to `size/XL` labels count changed lines; depth
is about how much could break. A 20-line CRD change is `size/S` but Deep. A
2,000-line fixture update is `size/XL` but Skim.

| Depth | Typical changes | The reviewer checks | Approvals |
|---|---|---|---|
| Skim | Docs, tests only, fixtures, generated code, routine dependency bumps | CI is green, the scope matches the title, nothing unexpected slipped in | 1 |
| Normal | Features and fixes inside one component | Behaviour, error handling, tests that fail on a regression | 1 |
| Deep | API or CRD fields, Helm values, concurrency, security | Compatibility, failure scenarios, the upgrade path | 1, and the reviewer adds `/hold` to ask for a second |
| Supply chain | `go.mod`, `.github/workflows/**`, `.github/actions/**`, Dockerfiles, release config, `CODEOWNERS`, `AGENTS.md`, `.claude/`, `.greptile/` | Deep, plus why the change is needed and that the source is the intended one | 1, and the reviewer adds `/hold` to ask for a second |
| External contributor | Any pull request from someone outside the Mokka team | The checks for the change's own depth | 2 |

The author ticks Skim, Normal or Deep in the template. Supply chain and external
contributor follow from the paths and the author, so nobody ticks them. A
reviewer who thinks the depth is too low raises it and says why.

Dependabot pull requests are Skim and still need one human approval.

## Review

Spend review time where only a human adds value: intent, design and how the
change fails. An approval is a human judgment. It means you know what the change
does and why, and you would defend it. Agent findings are input to that
judgment, not a substitute for it.

- **Start with the description.** Read **Where to look first** and **Review
  focus**, then the code they point to.
- **Send back an empty contract.** If the template is empty or the evidence is
  missing, ask for it before reading the diff.
- **Review at the depth asked for,** or raise it.
- **Skip what tools already catch.** Lint, formatting and test style belong to
  `golangci-lint` and the automated reviewer. Look for wrong behaviour, API and
  CRD shape, how the change fails, and whether the tests would fail if the
  behaviour regressed.
- **Mark non-blockers as nits and approve with nits.** Do not hold a pull
  request for something you would not stop a merge for.
- **One reviewer owns a stack.** Whoever has worked on that area, or a
  volunteer, takes the whole stack and reviews it in one sitting against the
  stack map. Suggest a 15-minute walkthrough with the author when async review
  goes past two rounds.

The automated reviewer is configured to stay out of territory the linters
already cover. Treat its findings as suggestions; it is not authoritative.

## Rebase only on a conflict

A pull request does not need to be up to date with its base branch to merge.
The merge agent merges an approved pull request that is behind `main`, so
other pull requests merging first is not a reason to update yours, and the
**Update branch** button no longer appears for that case.

Rebase only when the pull request carries the `needs-rebase` label. The
automation adds it when GitHub reports a merge conflict with the base branch and
removes it once the conflict is gone; see
[Repository automation](../maintainers/repository-automation.md).

Every push, a rebase included, dismisses existing approvals and removes the
`lgtm` evidence, so the pull request needs a fresh review. An update that was not
needed costs a review round and gains nothing.

## Related

| To read about | See |
|---|---|
| Running the checks | [Testing](testing.md) |
| Proposing a design first | [Enhancement Proposals](enhancements.md) |
| Using maintainer commands and merge policy | [Repository automation](../maintainers/repository-automation.md) |
| Getting a cluster up | [Local Development](local-development.md) |
