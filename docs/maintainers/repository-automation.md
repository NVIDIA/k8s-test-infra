# Repository automation

This repository uses one packaged JavaScript action for repository policy. The
workflows use trusted code and policy from the default branch. They do not run
code from a pull request head with a write token.

## Supported foundation

The foundation provides these functions:

1. Additive label synchronization from `.github/repo-automation/labels.yml`.
2. Pull request metadata and reviewer reconciliation.
3. Guarded `/lgtm`, `/approve`, `/hold`, `/unhold`, and `/retest` commands.
4. Review-change observation.
5. A stable `repository-automation/merge-policy` check, guarded GitHub native
   SQUASH auto-merge enablement, and unsafe auto-merge disarm.
6. Conflict labels and metadata label repair for all open pull requests,
   including older requests and requests based on another feature branch.
7. Labels-only policy evaluation for a merge controller outside this action.

The foundation does not install Prow or Tide. GitHub branch protection remains
the final merge authority. The automation publishes its policy check, enables
native SQUASH auto-merge for eligible pull requests, and disables unsafe native
auto-merge requests. It does not call a direct merge endpoint.

## Cherry-pick and backport

`/cherry-pick` and `/backport` are not commands. The project fixes forward
from `main` and keeps no release branches, so the action reports either one as
unsupported, like any other unknown command.

## Assignment, review request, state, and title commands

`/assign`, `/unassign`, `/cc`, `/uncc`, `/close`, `/reopen`, and `/retitle`
belong to the Mokka agent, not to this action. The action skips a line whose
command name is exactly one of these, followed by a space, a tab, or the end of
the line, whatever its arguments: it records no command, reports no diagnostic,
and makes no write, and a review body is evaluated as if the line were absent.
The parser's line checks run first, so such a line longer than 4096
characters, or with a control character other than tab, a format character, or
a line or paragraph separator, is still reported, and like any diagnostic it
keeps a review `/lgtm` beside it from counting.

The agent reads these comments on issues and pull requests, applies Prow's
rules for who may use each command, and dispatches
`.github/workflows/issue-commands.yml` from `main` with these five string
inputs, always all five, with an empty string for the ones a command does not
use:

| Input | Value |
|---|---|
| `command` | `assign`, `unassign`, `cc`, `uncc`, `close`, `reopen`, or `retitle` |
| `number` | The issue or pull request number |
| `users` | Comma-separated GitHub logins without `@`, at most 10. Required for `assign`, `unassign`, `cc`, and `uncc`; refused for the other commands |
| `title` | The new title, for `retitle` only: at most 256 characters, no control or format characters, and no keyword that closes an issue, such as `fixes #12` |
| `requester` | The commenter's login, shown in the run name |

The workflow decides nothing about who may use a command: anyone who can
dispatch it already has write access. It checks the inputs, then makes the
change with the calls Prow's GitHub client makes:

- `assign` and `unassign` add or remove assignees. GitHub silently skips a
  user it cannot assign, so the workflow compares the assignees GitHub returns.
- `cc` and `uncc` request or remove pull request reviews. GitHub refuses a
  whole review request for one reviewer it cannot request, so the workflow then
  requests each reviewer alone. Both are refused on an issue.
- `close` closes an issue as completed, or closes a pull request, and is
  refused on an item that is already closed. `reopen` reopens either, except a
  merged pull request, and does nothing on an item that is not closed.
- `retitle` sets the title.

After a successful `close` or `reopen`, the workflow posts the reply Prow's
lifecycle plugin posts, naming the requester, for example
`@alice: Closing this issue.` The other commands post nothing on success, as
in Prow.

When a command is refused, by one of the rules above or by GitHub with HTTP
403, 404, 410, or 422 or by leaving a user out, the workflow posts one comment
on the issue or pull request that names the command and the reason, and fails
the run. Inputs that fail validation get the same comment whenever `number` is
a positive integer: it names the rule, never repeats a title, and shows a
rejected login in a code span. An invalid `number`, or any other error, fails
the run without a comment.

The job runs only when `REPOSITORY_AUTOMATION_ISSUE_COMMANDS_ENABLED` is
`true`; until the agent dispatches the workflow, it does nothing. Each run is
its own concurrency group, because GitHub keeps one pending run per group and
a shared group would drop a dispatched command.

## Activation order

Write-capable jobs are disabled when they first land. Enable a stage by setting
its repository variable to the exact lowercase string `true`. An unset variable
or any other value keeps the job disabled.

Activate the functions in this order:

1. Run **Label synchronization** without `apply`. Review the plan. Run it again
   with `apply` only after the plan is correct.
2. Set `REPOSITORY_AUTOMATION_METADATA_ENABLED=true`. Confirm that **PR
   metadata** changes only managed metadata labels and reviewer requests.
3. Set `REPOSITORY_AUTOMATION_COMMANDS_ENABLED=true`. Confirm command
   authorization and duplicate-delivery behavior on a test pull request.
4. Set `REPOSITORY_AUTOMATION_REVIEWS_ENABLED=true`. Confirm that **Merge
   evaluation** receives only the expected completion events and keeps its job
   disabled.
5. Add `repository-automation/merge-policy` as a required branch-protection
   check. Only then set `REPOSITORY_AUTOMATION_MERGE_ENABLED=true` to publish
   policy checks, enable native SQUASH auto-merge for eligible pull requests,
   and disarm unsafe native auto-merge requests. This flag applies to all open
   requests selected by events, trusted dispatch completion, and the scheduled
   evaluator; it is not limited to a test PR. For strict SQUASH-only operation,
   repository settings
   must disable merge commits and rebase merges. The evaluator leaves an
   eligible SQUASH request armed and enables an eligible unarmed request. It
   disarms an unsafe method that it observes, but the method can change after
   its final read. If this flag is already enabled, installing this action
   also activates native enablement.

   If **Retire merge-policy check** has run, open heads carry a neutral
   `repository-automation/merge-policy` run, and GitHub counts neutral as
   passing a required check. When you return to this gate from another
   controller, keep that controller's check required next to this one until
   the latest `repository-automation/merge-policy` run on every open head is
   `success` or `action_required` (the evaluator never posts `neutral`).
   Dispatch **Merge evaluation** with an empty `pr_number` and `dry_run` off
   to post them, and only then remove the other controller's check.
6. Set `REPOSITORY_AUTOMATION_ISSUE_COMMANDS_ENABLED=true` once the Mokka
   agent dispatches **Issue commands**. Confirm an `/assign` and a `/retitle`
   on a test issue or pull request.

Keep each earlier step active while you validate the next step. Do not enable a
later write path when an earlier validation fails.

To hand the merge to another controller, follow the cutover in
[Labels-only policy evaluation](#labels-only-policy-evaluation).

## Labels for all open pull requests

With `REPOSITORY_AUTOMATION_METADATA_ENABLED=true`, **PR metadata** scans all
open pull requests hourly, at minute 17. GitHub can delay scheduled runs. There is
no creation-date or update-date filter. The scheduled scan covers every valid base branch in
this repository, including stacked pull requests and PRs created by bots. It is
the recovery path for every request that an earlier scan deferred.

A push to `main` always runs the conflict scan for requests based on `main`. It
runs the full metadata scan only when a shared input may have changed since the
last successful scheduled scan:

| Push range since the last scheduled scan | Metadata scan |
| --- | --- |
| Changes `.github/repo-automation/**`, any `OWNERS` file, `OWNERS_ALIASES`, `.github/actions/repo-automation/**`, or `.github/workflows/pr-metadata.yml` (by either path of a rename) | Full scan of requests based on `main` |
| Changes none of them | Skipped |
| No successful scheduled run in the last 2 hours, a compare that is not a fast-forward, 300 or more changed files, a rename or copy without its source path, or any API failure | Full scan |

The range runs from the commit of the newest successful scheduled run to the
trusted `main` tip, not from the push's `before` SHA. A pending push run that
GitHub cancels in the shared concurrency group therefore cannot hide a policy
change from the next push. A skipped push does not retry deferred requests;
the next scheduled scan does. The job needs `actions: read` to find that run.
Schedules and dispatches always scan everything.

The conflict scan adds `needs-rebase` only when GitHub reports `CONFLICTING` for
the current head and base tip. It removes that label only when GitHub reports
`MERGEABLE`. Unknown mergeability, a missing base, inconsistent identity, or a
changed head or base tip defers the request and preserves its labels.
PR branch updates (`synchronize`) also trigger this scan. The event's `before`
and `after` SHAs do not replace the live head, base tip, or mergeability checks.

The metadata scan repairs `kind/*`, `size/*`, `area/*`, and
`do-not-merge/work-in-progress`. It uses the same classifiers as PR metadata.
An invalid title preserves existing kind labels; size, area, and draft labels
can still be repaired. Invalid configuration preserves all existing labels.
The trusted policy comment is refreshed even when labels already match.
Validation covers configuration, title, DCO, and OWNERS before current-head
metadata evidence is emitted. Failed validation removes that evidence and records the
diagnostics. The scan does not request reviewers. It preserves conflict,
approval, hold, and other labels outside its metadata ownership.

A scheduled or push scan never writes the policy comment itself, because it
runs outside the per-PR concurrency group that **Commands** also use to rewrite
that comment. When a comment is missing or its metadata section is out of date,
the scan lists the pull request in its `comment-repairs` output and the summary
overview, and the `comment-repair` job starts one matrix job for each listed
pull request, at most 4 at a time. The scan publishes no repairs if an initial
read fails. A later label write failure leaves already queued repairs available
to run. Each repair job joins
`repository-automation-pr-<number>` with `queue: max`, so it runs between, never
during, the command and PR metadata runs for that pull request, and never cancels
a pending one. It resolves the trusted `main` commit again and repeats the full
label and comment reconciliation for that pull request with fresh reads,
including the fenced comment write described below. A command summary that
differs from the rendered comment is not metadata evidence, so it alone queues
no repair, and that summary stays in the comment until the next pull request
event, repair, or dispatch rewrites it. When nothing needs a repair, no repair job starts. Dispatched scans
still write comments directly, in their own group; see
[Dispatched label scan reports](#dispatched-label-scan-reports).

A human who adds or removes a managed label on a pull request into `main`
triggers the same reconciliation for that pull request only, while its live
base is still `main` at the first read and before every write. An edit of
`kind/*`, `size/*`, `area/*`, or `needs-rebase` runs both the conflict repair
and the metadata label repair, which restore those labels from live state.
GitHub keeps one pending run in the label edit group, so a newer edit replaces
a pending one; because every run repairs both kinds of label, the newer run
also covers the replaced edit, whichever label it changed. Neither one adds or removes `do-not-merge/work-in-progress`: a
manual edit of that label triggers nothing, and a repair of another label keeps
its current state, so a work-in-progress block set by hand on a ready pull
request survives until the next scheduled scan. Draft transitions and the
scheduled scan still keep it in step with the draft state. Edits by bots and
apps, and edits of any other label, including `lgtm`, `approved`, and
`do-not-merge/hold`, do nothing. A label edit is label-only: its only writes
add or remove a single `kind/*`, `size/*`, `area/*`, or `needs-rebase` label
on that pull request, and it never replaces the label set. It does not read,
create, update, or delete the policy comment, so it writes no metadata
evidence or command state and cannot race a command over the comment. It
requests no reviewers and does not rerun the metadata policy check. It still
checks the live head, title, draft state, base tip, and trusted policy revision
before each write, and defers when any of them changed. A stale or missing
policy comment stays as it is until the next scheduled scan or PR event. The
run is titled `PR metadata label edit on #<number>`. Its completion triggers
**Merge evaluation**, but both jobs skip it before entering their concurrency
groups, so it cannot replace a pending evaluation. Label edits use their own
per-PR concurrency group,
`repository-automation-pr-<number>-label-edit`, with the default single pending
run, so a burst of edits cannot delay or cancel a command run. Writes that the automation makes
with the workflow token do not trigger workflows, so a repair cannot loop.

The refresh preserves valid command state, including a hold, from the same
trusted bot comment. Duplicate comments, invalid state, or a changed comment
stop the refresh. The API has no atomic compare-and-swap for comments, so every
native writer of the comment runs in the pull request's shared concurrency
group, `repository-automation-pr-<number>`: **Commands**, the **PR metadata**
`pull-request` job for pull request events, and the `comment-repair` job. They
never rewrite the comment at the same time, in either order. All three use
`queue: max`, described in [Queued commands](#queued-commands).

Both scans fully read their candidate list before the first mutation and
reject a list above 100 requests instead of silently omitting requests. They
repeat live identity checks before each write. Metadata also checks the base
tip, derived labels, and the exact trusted policy revision. The job summary
starts with an overview: status, trigger, coverage (a full scan or a skipped
one, with the reason and baseline, or the single pull request of a label edit,
pull request event, or comment repair), duration, API request count, and the number of requests
applied, unchanged, deferred, failed, and not processed. It then lists the
deferred and failed requests by reason, followed by the exact JSON. Each scan also
logs that JSON with the prefix `Repository automation conflict-labels: `
or `Repository automation metadata-labels: `, and its duration and request count
with the prefix `Repository automation <mode> metrics: `. These lines can be read through
the job-log API. A later API failure reports earlier writes; it does not claim
that they were rolled back. Review both reports and the current open list before
declaring a sweep complete. Investigate every deferred, failed, or missing request.

A scheduled or push scan records a request as unchanged after its first read
when its managed labels already match. If its comment also matches, it writes
nothing and repeats no input checks; a later change reaches the request through
its own PR event or the next scan. Otherwise it queues the comment repair
without another read. The repair job takes the fenced write path: it verifies
the stored comment and final labels, then repeats its live input checks. If a successful label update is still absent at the next read, the scan stops and
reports the partial result instead of repeating the same update. Within one
run, OWNERS and alias content read at a full commit SHA is fetched once and
reused only after it passes the Git tree checks. The hourly
schedule limits routine API use; the workflow token's actual rate limit is
not assumed. A large first backfill can require another run after an API
failure. Check the per-PR results before retrying.

Approval labels remain part of the guarded merge evaluator. They require its
activation gates and current validated human review, command evidence, or
applicable approver-author authority from trusted OWNERS. A
metadata backfill does not directly grant approval or enable auto-merge.

Completion of a trusted **PR metadata** dispatch triggers the guarded merge
evaluator for the bounded open pull request set. The evaluator reads current
reviews, metadata, and source CI before it sets approval labels and the
merge-policy check. With the merge flag enabled, an eligible request can also
receive native SQUASH auto-merge.

The evaluator accepts only canonical v2 metadata evidence with an explicit
successful validation result. It rejects legacy or ambiguous evidence and
checks the live title and DCO against the checked-out policy. The exact trusted
checkout revision must match the live default branch before and after each
policy evaluation. A revision change blocks the merge policy and disarms native
auto-merge on the same head when possible. The final read of a confirmed
exact-head completed native merge needs no new policy evaluation and performs
no further writes.

A trusted **Review observer** completion normally evaluates its mapped pull
requests. If GitHub returns a valid empty PR mapping, the evaluator reads the
current open PR list, limited to 100 candidates. It checks each candidate's
current review and head before it changes approval labels or the merge-policy
check. Invalid workflow identity or malformed mappings do not start this scan.

A trusted **Commands** completion evaluates only the pull request it names.
`commands.yml` titles a run for a pull request comment `Commands on #<number>`,
and an `issue_comment` run always uses the default branch's workflow file, so a
pull request cannot change that title. A run whose command job was skipped
still evaluates the pull request it names, because an edited or deleted `/lgtm`
comment withdraws evidence without running a command. A skipped run for a
comment on a plain issue evaluates nothing. A Commands run that names no pull
request and was not skipped evaluates the bounded open pull request set.

### Native SQUASH auto-merge and source CI

The trusted evaluator job enables GitHub native auto-merge with SQUASH. Its
token has `contents: write` and `pull-requests: write` permissions for this
operation. It checks out only the trusted default-branch commit, with checkout
credentials disabled.

The evaluator reads the required source CI from `merge.requiredCI` in
`.github/repo-automation/policy.yml`. Each workflow entry names a workflow file
and, optionally, the changed-path globs that make it required; each check entry
names a check run and the GitHub App id that must publish it. The current list
requires successful current-head runs of **Basic checks** and
**Validate changelog**, plus a successful `DCO` check from the DCO app. It also
requires the action CI, Helm, dependency-integrity, documentation, and Security
Insights workflows when their tracked PR path filters match a changed or renamed
path. It uses the
latest run number and current attempt for each required workflow. Runs must
belong to this repository, use the `pull_request` event, and match the current
head and expected workflow path. A populated PR mapping must identify this PR.
An empty mapping can identify the PR through the exact
`@refs/pull/<number>/merge` suffix. An empty mapping with a plain workflow path
can instead match the live source repository, source branch, and head SHA;
its normalized `prNumber` remains `null`. An explicit mapping to another PR
or source ref cannot use this fallback.
Missing or running evidence blocks success. Failed, cancelled, skipped, or
malformed required evidence also blocks success. Incomplete or over-limit API
collections fail closed. The merge-policy check and metadata/review workflows
do not satisfy the source CI gate.

The `files` patterns use a portable subset of glob syntax so that the agent can
evaluate the same list without a minimatch implementation. Configuration
validation rejects anything else, including braces, brackets, `?`, extglob
groups, negation, and `**` inside a segment. Each `/`-separated segment is
either `**` or a run of letters, digits, `.`, `_`, and `-` in which `*` matches
any characters inside that segment, including a leading dot. `**` matches zero
or more whole segments, except as the last segment, where it matches one or
more: `docs/**` matches `docs/a.md` but not `docs`, and `**/OWNERS` matches
`OWNERS`. Matching is case-sensitive and applies to each changed path and to the
previous path of a rename. Source CI can pass only for pull requests into
`main`; any other base stays pending.

For an eligible request, the evaluator first publishes an `action_required`
policy check. It reads authority, metadata, PR identity, and CI again, then
enables native SQUASH auto-merge with `expectedHeadOid` when no request is armed.
It does not retry that mutation. It reads the same evidence again before it
publishes policy success and once more after success. Before success, failed
or revoked evidence keeps the check blocked. After success, the evaluator
attempts to restore a blocking check and disarm the request when it can confirm
the current PR and head identity. A base branch or source identity change for
the same head also triggers this repair. Failed reads or writes can prevent that
repair, and GitHub can already have completed the merge. An existing eligible
SQUASH request is preserved.

These reads and the success check are separate GitHub operations. Evidence can
change between them. The head guard does not pin reviews, labels, CI, or the
base revision. CI evidence is tied to the source head and can be reused across
PRs or base retargets when GitHub omits PR mappings. It does not prove that the
current base tip or a retargeted base branch was tested. With branch protection
`strict=false`, GitHub can merge without an up-to-date base. Required native
reviews and checks remain the final merge controls. A source CI gate in this
action does not make a separately required native CI check redundant.

### Labels-only policy evaluation

The **Merge evaluation** workflow has a second job, `policy-labels`, gated by
`REPOSITORY_AUTOMATION_POLICY_LABELS_ENABLED`. It runs on the same events as the
merge job and reads the same review, command, and approver-author authority from
the trusted default branch. It writes only the `lgtm`, `approved`,
`do-not-merge/hold`, and `do-not-merge/needs-approval` labels. It does not read
source CI, branch protection, or merge state, never publishes the merge-policy
check, and never enables or disables native auto-merge. Its token has
`actions: read`, `contents: read`, `issues: write`, and `pull-requests: write`,
and the job has its own concurrency group.

Before it writes, the job reads the policy comment, the labels, and the pull
request head again. If any of them changed since its evaluation read, it skips
the write and reports `inputs-changed`; the run that made the change triggers the
next evaluation. If the evaluation fails, the job writes nothing and the run
fails. Unlike the merge job, it does not apply a fail-closed label plan, because
that plan would remove an active `do-not-merge/hold`.

The job never removes `do-not-merge/hold`. Only an `/unhold` clears a hold, and
the **Commands** run that applies it removes the label. A hold label without hold
state stays, for example one that a maintainer added by hand or one that a
`/hold` run wrote before its state.

Use this job when another controller merges on these labels. Follow this order,
because the merge job enables native auto-merge again on eligible pull requests
for as long as it is enabled:

1. Set `REPOSITORY_AUTOMATION_POLICY_LABELS_ENABLED=true` and confirm that a
   **Merge evaluation** run applies labels from its `policy-labels` job.
2. Set `REPOSITORY_AUTOMATION_MERGE_ENABLED=false`. Wait until no **Merge
   evaluation** `evaluate` job is queued or running.
3. Disable native auto-merge on every open pull request that has it. This
   command lists them:

   ```shell
   gh pr list --repo NVIDIA/k8s-test-infra --state open --limit 200 \
     --json number,baseRefName,autoMergeRequest \
     --jq '.[] | select(.autoMergeRequest != null) | "\(.number) \(.baseRefName)"'
   ```

   Run `gh pr merge <number> --repo NVIDIA/k8s-test-infra --disable-auto` for
   each listed pull request. Repeat the list command until it prints nothing.
4. In branch protection for `main`, replace the required
   `repository-automation/merge-policy` check with the gate of the new
   controller.

While both variables are `true`, both jobs write the same labels from separate
concurrency groups. Keep that overlap short.

### Automatic approval for approver authors

A PR author who is a verified human approver in trusted base OWNERS implicitly
approves the changed files within that approver's authority. The evaluator adds
`approved` when those files and any independent approvals cover every changed
file. OWNERS aliases and active nested OWNERS rules apply; `no_parent_owners`
can exclude a root approver. The PR's proposed OWNERS changes cannot grant this
authority. Metadata also accepts those author-owned paths without requesting
a review from the author.

An independent authorized human must still provide `/lgtm` for the current
head. The author cannot give their own PR an LGTM. The evaluator reads author
identity and trusted OWNERS again before success; removed authority revokes
implicit approval. A new head invalidates old LGTM evidence and requires a
fresh coverage check. Holds, required checks, and GitHub's native review
requirements still apply. An `approved` label does not satisfy a required
GitHub approval review or enable auto-merge.

Conversation commands use the same current native approval and review LGTM
evidence as merge evaluation. Approval coverage can combine native reviews,
`/approve` commands, and approver-author authority across separate OWNERS
scopes. A `/hold` command preserves valid approval and LGTM labels. Commands
read trusted OWNERS and validated review evidence again before any write;
changed evidence stops the run. Native reviews remain live evidence and are
not copied into command state.

### Queued commands

The shared per-PR group uses `queue: max`: GitHub keeps up to 100 pending runs
in it instead of one, so a newer **Commands**, **PR metadata**, or comment repair
run no longer cancels a pending **Commands** run. When 100 runs are already
pending, GitHub cancels each further run. Pending runs start in the order they
began waiting for the group, not the order of their comments, and GitHub does
not guarantee that order. The label edit group, the dispatch groups, and the
global scan group keep the default single pending run. `queue: max` cannot be
combined with `cancel-in-progress: true`.

A run can still be cancelled by a full queue, a manual cancellation, or a job
that fails before it starts. Each **Commands** run therefore lists the pull request comments
and first applies the `/hold`, `/unhold`, and `/retest` commands from unprocessed
comments that are older than its own comment, in comment ID order, then its own.
A run started by a comment without commands also does this. Each comment must
come from a human account and must not be edited, and its author's live
identity and repository access are checked as for the comment that started the
run. A caught-up comment
is recorded as processed only when it changed something, or when it had an
`/lgtm` or `/approve` rejected that its author is allowed to give. Comments from
other commenters that change nothing therefore cannot fill the command history.
Processed comment IDs are stored in the policy comment, so a repeated delivery
changes nothing.

Only comments created in the last 24 hours, by GitHub's comment creation time,
are caught up, so a first run does not replay old history. Comments older than
the newest processed command are not applied later, because that would reorder
them after newer commands. Comments newer than the run's own comment are left to
their own run. A caught-up `/lgtm` or `/approve` from a reviewer or approver who
may give it is recorded as processed but grants no evidence, because it may have
been written before a push to the head; the reviewer must comment again. A
caught-up `/lgtm` or `/approve` from anyone else, including the pull request
author, is ignored and not shown. The command summary in the
policy comment names each such comment ID and asks for a re-issue on the
current head, for up to 20 comments plus a count of the rest. It also shows the
line results of the last processed comment, and the job summary lists every
processed comment ID. A comment whose run was cancelled stays unapplied until the next
**Commands** run for that pull request, and is dropped if that run starts more
than 24 hours later.

A run can start long after its comment, so a run's own `/lgtm` or `/approve`
counts only when a trusted record shows that the live head was already the head
when the comment was written. A head update that is not a fast-forward push
appears in the pull request timeline as a force push, a head branch deletion or
restore, or a reopen. Without such a head reset, a head seen before the comment
that is still live has been the head ever since. The run reads the latest head
reset from the timeline and accepts either of these records:

- The latest head reset is a force push to the live head, made before the
  comment.
- The policy comment as it stood when the comment was written recorded the live
  head. That revision is the newest one in GitHub's edit history for the comment
  edited before the comment was written, and `github-actions[bot]` must have
  made it. No head reset may fall within 11 minutes before that revision. This
  is longer than any job that writes the policy comment, so it covers the
  writer's read of the head. **Commands** always write the command summary and
  the metadata writers never do. The summary therefore tells which writer made
  the revision. That writer's head is the state marker's head for **Commands**
  and the metadata head marker's head for a metadata writer. Later writes do not
  change which revision counts. For example, an earlier queued command, or a
  metadata run between the comment and its run, does not change it.

Times are compared to the second, and ties are not proof. Otherwise, the
command grants no evidence. This includes a missing or invalid record and a
failed timeline or edit history lookup. The comment is recorded as processed,
and the command summary asks for a re-issue on the current head with the code
`stale-head-evidence`. `/hold`, `/unhold`, `/retest`, and other commands in the
same comment still apply. The proof concerns the time the comment was written.
The run does not read it again before writing, but it still stops if the head
changed.

Existing pull requests need no rollout. A policy comment that a metadata writer
left with a valid metadata head marker already counts, for forks and for
stacked pull requests into other branches alike. A pull request whose metadata
is invalid has no such marker until **Commands** write the comment.

A review written just after a push, before its **PR metadata** run updates the
comment, is asked to re-issue. The rejection writes the policy comment with the
live head, so a re-issue written after it counts. The exception is a recent
head reset that is not a force push to the live head, such as a reopen, a head
branch restore, or a force push followed by a fast-forward push. A re-issue
counts only once some policy comment write lands more than 11 minutes after
that reset. Waiting alone does not create such a write, but each processed
rejection is one. The safe recovery is to re-issue more than 11 minutes after
the reset, and to re-issue once more if that is rejected too.

The check assumes that GitHub shows a head reset in the timeline by the time
the run reads it. It also assumes that GitHub's edit history gives each
revision's full text and edit time. The edit history read stops after 1,000
revisions, and a longer history is not proof. Native review approvals and
review-body `/lgtm` are not affected.

If a newer comment's run starts before the pending run of an older `/lgtm` or
`/approve`, the newer run catches the older comment up as above: it is rejected
with a request to re-issue it, and its own run then finds it already processed
and changes nothing.

### Dispatched label scan reports

The **PR metadata** workflow also accepts a `workflow_dispatch` request on
`main`, with exactly two string inputs: `request_id` (a canonical lowercase
UUID) and `workflow_commit_sha` (the full lowercase main commit SHA). The
metadata flag must be enabled. The selected workflow commit, run commit,
and input commit must match in `NVIDIA/k8s-test-infra`. The workflow checks
out that exact trusted commit in `control`; it accepts no checkout path or
other caller input.

Dispatch runs `conflict-labels` and `metadata-labels` as two separate action
calls. The metadata scan runs even if the conflict scan fails. After both
calls, the workflow uploads `mokka-label-scan-<request_id>` with the fixed
members `conflict-labels.json` and `metadata-labels.json`, then fails the job
if either scan failed. A failure before a complete candidate list is known
cannot produce a report that claims an empty list.

Each version 1 report contains the request and repository identities, the
workflow commit, mode, dry-run state, complete sorted candidate numbers, and
one result for each candidate. Results use `applied`, `unchanged`, `deferred`,
or `failed`, with a fixed reason and SHA-256 hashes of the input fence and
managed labels. An unprocessed request is `failed` with `not_processed`.
Reports contain no raw titles, node IDs, branch names, or label names. Each
report is limited to 70 KiB and 100 candidates.

Dispatch success requires a fresh label read followed by a final PR fence,
including requests with initially correct labels. An acknowledged update that is still
absent at the next read fails the scan. Unknown mergeability, changed state,
or an invalid policy leaves coverage unresolved and has no output label hash.
The complete reports can thus be checked against a later live observation.
Native PR, push, and scheduled runs do not create these report files, and
only they may record an already-current request without the fresh and final reads.
A dispatched scan still refreshes policy comments itself, from its own
concurrency group, so its reports can attest the final comment. This is the
same race with a concurrent command on the same pull request that scheduled
scans had before they queued comment repairs: only the dispatch's final comment
read limits it, and a command written between that read and the write can be
overwritten. Dispatch label scans only when no command is expected. Keep the hourly recovery schedule until
the poll-driven dispatch path has passed its live activation checks.

## LGTM in pull request reviews

The merge evaluator accepts an explicit `/lgtm` line in the current body of an
`APPROVED` or `COMMENTED` review. The reviewer must be a verified human, a current
OWNERS reviewer or approver for the changed files, and not the pull request
author. The review must refer to the current pull request head. Human reviews
can grant evidence on a pull request authored by a bot.

Review LGTM is separate from native approval coverage. An approving review
without `/lgtm` does not grant LGTM. A `COMMENTED` review with `/lgtm` does not
grant approval. Other commands in review bodies are not executed. Quoted or
fenced commands do not count, and invalid command syntax does not grant review
LGTM. `/lgtm cancel` is not a supported command.

The latest submitted review from each actor replaces that actor's older review
LGTM. Submission time determines the order; the higher review ID breaks a tie.
A pending review does not replace submitted evidence. The evaluator reads the
current review body, state, author, commit, and submission time again after
label changes, before the success check, and after that check. Removing or
replacing `/lgtm`, dismissing the review, or changing the pull request head
removes that review evidence. Review commands are not stored as historical
authority in the policy comment. Stored
issue-comment LGTM remains separate and must pass its existing live checks.

Bot-authored pull requests can receive metadata labels and human reviewer
requests. Bot reviews are validated and then excluded from human approval
evidence. A bot cannot provide OWNERS, reviewer, approver, or LGTM authority.

Current metadata evidence does not require an earlier conversation command.
A trusted metadata comment can have no command-state record. Unknown,
malformed, duplicate, or wrong-context command-state records remain blocked.

## Security and operations

- Keep top-level workflow permissions empty. Grant permissions per job.
- Keep every external action pinned to a complete commit SHA.
- The pinned actionlint 1.7.12 does not know the concurrency `queue` key
  ([rhysd/actionlint#654](https://github.com/rhysd/actionlint/issues/654)).
  `.github/actionlint.yaml` ignores only that diagnostic, only in
  `commands.yml` and `pr-metadata.yml`, and
  `.github/actions/repo-automation/test/workflow-queue.test.js` checks the exact
  concurrency settings of those two files instead. Remove the exception when the pinned actionlint
  release supports `queue`.
- Keep the automation checkout separate from the target checkout.
- Resolve the default branch through GitHub and check out its exact commit SHA.
- Do not enable credentials, submodules, or LFS in the automation checkout.
- Treat comments and event payload text as hints. The action refetches live
  GitHub state before it writes.
- Review the action job summary for each invocation.
- Keep the scheduled evaluator because it repairs missed or delayed events.

To stop repository writes, set the applicable activation variable to `false`.
After merge evaluation is disabled, maintainers must disable native auto-merge
on every open pull request and confirm that none is still armed, because the
evaluator enables it again while it runs. Do not remove the required merge check
until maintainers select and document a replacement gate.
