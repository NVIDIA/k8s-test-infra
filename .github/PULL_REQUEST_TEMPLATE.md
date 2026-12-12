## What this PR does

<!-- One or two sentences. Link the issue or MEP it implements. -->

## Why

<!-- The problem or motivation. -->

## Review depth

<!-- Tick one. A reviewer may raise it. -->
- [ ] Skim: docs, tests, fixtures, generated code or a routine dependency bump
- [ ] Normal
- [ ] Deep: API or CRD fields, Helm values, concurrency, security, CI or release

## Where to look first

<!-- The 2–3 files or functions that hold the real logic. The rest follows from them. -->

## Review focus

<!-- 1–2 questions you want a human to answer, for example "is the controller the right owner for this state?" -->

## Risk

<!-- What could break, and for whom. -->

## Evidence

<!-- Commands you ran and what they showed: unit, integration or e2e output, kubectl or nvidia-smi output.
     Say what you could not run and why. For generated or fixture files, give the command that regenerates them. -->

## AI assistance

<!-- "None", or the tool and model, and any files that are largely AI-generated. -->

## Stack

<!-- Delete if this PR is not part of a stack.
     First PR: one line per layer, in merge order. Later PRs: link the first PR. -->

## Checklist

- [ ] I read and ran this change myself, including any AI-generated parts
- [ ] Greptile findings are resolved or answered
- [ ] Commits are signed off (`git commit -s`)
- [ ] `make lint-fix` and `make test` pass, plus `make helm-tests` if a chart changed
- [ ] New files carry an SPDX header
- [ ] Documentation is updated, or no update is needed
- [ ] A changelog fragment is added with `make changelog`, or `skip-changelog` applies
