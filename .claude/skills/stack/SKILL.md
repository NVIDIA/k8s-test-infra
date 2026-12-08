---
name: stack
description: Split a large Mokka (NVIDIA/k8s-test-infra) branch into a stack of small pull requests that each build on the one before, and write the stack map. Use when a branch is over 500 changed lines, when pr-prep suggests a split, or when the user says "split this PR", "stack this", "break this branch up" or "make a stack".
---

# Split a branch into a stack

`docs/contributing/pull-requests.md` asks for pull requests under 500 changed
lines, and for big work as a stack with a map in the first pull request. One
reviewer owns the whole stack.

Never rewrite, force-push or delete the user's original branch. Build the stack
on new branches and leave the original as it is until the user says otherwise.

## 1. Plan the layers

Run `git fetch origin main`, then find where the branch started:
`base=$(git merge-base origin/main <original>)`. Read the whole diff
`git diff $base <original>`; that is the work to split, and nothing merged to
`main` since belongs to it. Propose layers that each:

- build and pass `make lint-fix` and `make test` on their own;
- do one thing a reviewer can judge alone, in this order where it applies:
  API and types, then the logic that uses them, then wiring (charts, CLI,
  docs), then e2e tests;
- stay under 500 changed lines, not counting generated files and fixtures;
- keep generated files in the same layer as the source change that generates
  them.

Show the plan as one line per layer, with its rough size, and wait for the user
to agree before creating anything.

## 2. Build the branches

Name them `<original-branch>-1`, `-2` and so on, unless the user picks names.
Build the stack on `$base`, the merge base from step 1, not on `origin/main`.
Whole files copied from `<original>` then carry no stale copy of anything that
merged to `main` later. For each layer, starting from `$base` and then from the
layer below:

1. Create the branch from its base.
2. Bring in that layer's changes with `git checkout <original> -- <paths>` or by
   applying hunks, then regenerate anything generated (`make gen`).
3. Run `make lint-fix` and `make test`, and `make helm-tests` if a chart
   changed. Fix or stop and report a failure; do not move on with a red layer.
4. Commit with a Conventional Commits message, signed and signed off:
   `git commit -S -s`.

When the last layer is built, `git diff <original> <last-layer>` must be empty:
both start from `$base`, so the stack holds exactly the original work. If it is
not empty, show the difference and stop.

Then bring the stack up to date with `main`: rebase the first layer onto
`origin/main` with the `rebase` skill, then each layer onto the one below it.
Run the gates on every layer again after the rebase.

## 3. Open the pull requests

Only when the user asks. Push each branch, then open each pull request against
the branch below it (`gh pr create --base <branch-below>`), using the `pr-prep`
skill for each description.

The first pull request's **Stack** section is the map, one line per layer in
merge order:

```markdown
1. #<n> feat(api): add the NIC link speed field  ← this PR
2. #<n> feat(node-agent): report link speed from the profile
3. #<n> docs: document link speed
```

Every later pull request's **Stack** section links back to the first one.

After a lower layer merges, rebase the next one onto `main` with the `rebase`
skill and change its base to `main`.
