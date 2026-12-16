"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const YAML = require("yaml");

function metadataWorkflow() {
  return YAML.parse(fs.readFileSync(path.resolve(__dirname, "../../../workflows/pr-metadata.yml"), "utf8"));
}

test("PR metadata repairs conflicts after PR changes, supported base pushes, and scheduled scans", () => {
  const workflow = metadataWorkflow();
  assert.deepEqual(workflow.on.pull_request_target.branches, ["main"]);
  for (const action of ["opened", "reopened", "synchronize", "edited", "ready_for_review", "converted_to_draft"]) {
    assert.ok(workflow.on.pull_request_target.types.includes(action));
  }
  assert.ok(workflow.on.push, "supported base pushes must trigger conflict repair");
  assert.deepEqual(workflow.on.push.branches, ["main"]);
  assert.deepEqual(workflow.on.schedule, [{ cron: "17 * * * *" }],
    "full scans must fit the hourly API budget and avoid the busy start of the hour");
  assert.equal(workflow.on.pull_request, undefined);
});

function checkTrustedCheckout(job) {
  const resolver = job.steps.find((step) => step.id === "trusted");
  assert.ok(resolver);
  assert.match(resolver.uses, /^actions\/github-script@[0-9a-f]{40}$/);
  assert.match(resolver.with.script, /context\.payload\.repository\.default_branch/);
  const checkout = job.steps.find((step) => /^actions\/checkout@[0-9a-f]{40}$/.test(step.uses ?? ""));
  assert.ok(checkout);
  assert.equal(checkout.with.ref, "${{ steps.trusted.outputs.result }}");
  assert.equal(checkout.with.path, "control");
  assert.equal(checkout.with["persist-credentials"], false);
  assert.equal(checkout.with.submodules, false);
  assert.equal(checkout.with.lfs, false);
  assert.ok(job.steps.indexOf(resolver) < job.steps.indexOf(checkout));
  for (const step of job.steps.filter((entry) => entry.with?.mode !== undefined)) {
    assert.equal(step.uses, "./control/.github/actions/repo-automation");
    assert.equal(step.with["control-directory"], "control");
    assert.equal(step.with["dry-run"], "false");
    assert.ok(job.steps.indexOf(checkout) < job.steps.indexOf(step));
  }
}

test("conflict scans use the trusted checkout, metadata flag, and per-concern write queue", () => {
  const workflow = metadataWorkflow();
  assert.deepEqual(workflow.permissions, {});
  assert.deepEqual(Object.keys(workflow.jobs).sort(), ["comment-repair", "metadata", "pull-request"]);
  for (const job of Object.values(workflow.jobs)) checkTrustedCheckout(job);
  const job = workflow.jobs.metadata;
  assert.match(job.if, /vars\.REPOSITORY_AUTOMATION_METADATA_ENABLED == 'true'/);
  assert.deepEqual(job.concurrency, {
    group: "${{ github.event_name == 'pull_request_target' && format('repository-automation-pr-{0}-label-edit', github.event.pull_request.number) || github.event_name == 'workflow_dispatch' && format('repository-automation-label-scan-{0}', inputs.request_id) || 'repository-automation-scan' }}",
    "cancel-in-progress": false,
  });
  const modes = (entry) => entry.steps.filter((step) => step.with?.mode !== undefined).map((step) => step.with.mode);
  assert.deepEqual(modes(job), ["conflict-labels", "metadata-labels"]);
  assert.equal(job.steps.find((step) => step.with?.mode === "conflict-labels").if, undefined,
    "every scan, dispatch and label edit run rechecks conflicts");

  const pullRequest = workflow.jobs["pull-request"];
  assert.equal(pullRequest.if, "${{ vars.REPOSITORY_AUTOMATION_METADATA_ENABLED == 'true' && "
    + "github.event_name == 'pull_request_target' && github.event.action != 'labeled' && github.event.action != 'unlabeled' }}",
  "base pushes, scheduled scans and label edits must not run ordinary metadata writes");
  assert.deepEqual(pullRequest.concurrency, {
    group: "repository-automation-pr-${{ github.event.pull_request.number }}",
    "cancel-in-progress": false,
    queue: "max",
  });
  assert.deepEqual(modes(pullRequest), ["conflict-labels", "metadata"]);
  assert.ok(pullRequest.steps.every((step) => step.if === undefined));
});

test("metadata label scan includes base pushes and schedules while ordinary metadata stays PR-only", () => {
  const workflow = metadataWorkflow();
  const job = workflow.jobs.metadata;
  const scan = job.steps.find((step) => step.with?.mode === "metadata-labels");
  assert.ok(scan, "the workflow must reconcile metadata labels for older open PRs");
  assert.equal(scan.if, "${{ (github.event_name == 'workflow_dispatch' && always()) || success() }}");
  assert.equal(scan.with["policy-revision"], "${{ steps.trusted.outputs.result }}");
  assert.equal(scan.with["pr-number"], undefined);
  assert.equal(job.steps.some((step) => step.with?.mode === "metadata"), false);
  assert.deepEqual(job.outputs, { "comment-repairs": "${{ steps.metadata_labels.outputs.comment-repairs }}" });
});

test("only scheduled and push scans start comment repairs, one job per listed PR in its shared group", () => {
  const workflow = metadataWorkflow();
  const repair = workflow.jobs["comment-repair"];
  assert.equal(repair.needs, "metadata");
  assert.equal(repair.if, "${{ !cancelled() && (github.event_name == 'schedule' || github.event_name == 'push') "
    + "&& needs.metadata.outputs.comment-repairs != '' && needs.metadata.outputs.comment-repairs != '[]' }}");
  assert.deepEqual(repair.strategy, { "fail-fast": false, "max-parallel": 4,
    matrix: { pr: "${{ fromJSON(needs.metadata.outputs.comment-repairs) }}" } });
  assert.deepEqual(repair.concurrency, {
    group: "repository-automation-pr-${{ matrix.pr }}",
    "cancel-in-progress": false,
    queue: "max",
  });
  assert.deepEqual(repair.permissions, { contents: "read", issues: "write", "pull-requests": "write" });
  assert.equal(repair["timeout-minutes"], 10);
  const steps = repair.steps.filter((step) => step.with?.mode !== undefined);
  assert.equal(steps.length, 1);
  assert.deepEqual(steps[0].with, { mode: "metadata-labels", "control-directory": "control",
    "policy-revision": "${{ steps.trusted.outputs.result }}", "pr-number": "${{ matrix.pr }}", "dry-run": "false" });
  assert.equal(steps[0].with["request-id"], undefined);
});

test("dispatch attempts both scan modes and uploads exactly their fixed report paths", () => {
  const workflow = metadataWorkflow();
  assert.deepEqual(Object.keys(workflow.on.workflow_dispatch.inputs).sort(), ["request_id", "workflow_commit_sha"]);
  const job = workflow.jobs.metadata;
  assert.match(job.if, /REPOSITORY_AUTOMATION_METADATA_ENABLED/);
  assert.match(job.if, /github\.ref == 'refs\/heads\/main'/);
  assert.match(job.if, /github\.sha == inputs\.workflow_commit_sha/);
  const conflict = job.steps.find((step) => step.with?.mode === "conflict-labels");
  const metadata = job.steps.find((step) => step.with?.mode === "metadata-labels");
  assert.equal(conflict.id, "conflict_labels");
  assert.equal(metadata.id, "metadata_labels");
  for (const step of [conflict, metadata]) {
    assert.equal(step["continue-on-error"], "${{ github.event_name == 'workflow_dispatch' }}");
    assert.equal(step.with["request-id"], "${{ inputs.request_id }}");
    assert.equal(step.with["workflow-commit-sha"], "${{ inputs.workflow_commit_sha }}");
  }
  assert.match(metadata.if, /always\(\)/);
  const upload = job.steps.find((step) => step.uses?.startsWith("actions/upload-artifact@"));
  assert.ok(upload);
  assert.match(upload.if, /always\(\)/);
  assert.equal(upload.with.name, "mokka-label-scan-${{ inputs.request_id }}");
  assert.equal(upload.with["if-no-files-found"], "error");
  assert.equal(upload.with["include-hidden-files"], true);
  assert.deepEqual(upload.with.path.trim().split("\n"), [
    "${{ github.workspace }}/.mokka-label-scan/${{ inputs.request_id }}/conflict-labels.json",
    "${{ github.workspace }}/.mokka-label-scan/${{ inputs.request_id }}/metadata-labels.json",
  ]);
  const gate = job.steps.find((step) => step.name === "Require both label scans to succeed");
  assert.ok(gate);
  assert.match(gate.if, /always\(\)/);
  assert.match(gate.if, /steps\.conflict_labels\.outcome/);
  assert.match(gate.if, /steps\.metadata_labels\.outcome/);
  assert.match(gate.run, /exit 1/);
  assert.ok(job.steps.indexOf(upload) < job.steps.indexOf(gate));
});

test("human label edits recheck only their PR, and the gate admits exactly the labels the action owns", () => {
  const { isManagedConflictLabel, isManagedMetadataLabel, isManagedPolicyLabel } = require("../src/managed-labels.js");
  const workflow = metadataWorkflow();
  assert.ok(workflow.on.pull_request_target.types.includes("labeled"));
  assert.ok(workflow.on.pull_request_target.types.includes("unlabeled"));
  const job = workflow.jobs.metadata;
  assert.match(job.if, /github\.event\.sender\.type == 'User' && !endsWith\(github\.event\.sender\.login, '\[bot\]'\)/);
  const prefixes = [...job.if.matchAll(/startsWith\(github\.event\.label\.name, '([^']+)'\)/g)].map((match) => match[1]);
  const names = [...job.if.matchAll(/github\.event\.label\.name == '([^']+)'/g)].map((match) => match[1]);
  assert.deepEqual(prefixes, ["kind/", "size/", "area/"]);
  assert.deepEqual(names, ["needs-rebase"]);
  for (const label of [...prefixes.map((prefix) => `${prefix}x`), ...names]) {
    assert.ok(isManagedMetadataLabel(label) || isManagedConflictLabel(label), label);
  }
  // A manual work-in-progress block survives label edits; draft transitions and the hourly scan own it.
  assert.doesNotMatch(job.if, /work-in-progress/i);
  assert.ok(!prefixes.some((prefix) => "do-not-merge/work-in-progress".startsWith(prefix)));
  for (const label of ["lgtm", "approved", "do-not-merge/hold", "do-not-merge/needs-approval"]) {
    assert.ok(isManagedPolicyLabel(label));
    assert.ok(!prefixes.some((prefix) => label.startsWith(prefix)) && !names.includes(label), label);
  }

  // The only pull_request_target runs of this job are label edits, gated above. They stay out of the
  // Commands queue and keep the default single pending run.
  assert.match(job.if, /\(github\.event_name != 'pull_request_target' \|\| \(\(github\.event\.action == 'labeled' \|\| github\.event\.action == 'unlabeled'\) && github\.event\.sender\.type == 'User'/);
  assert.match(job.concurrency.group, /^\$\{\{ github\.event_name == 'pull_request_target' && format\('repository-automation-pr-\{0\}-label-edit'/);
  assert.equal(job.concurrency.queue, undefined);
  assert.match(workflow["run-name"], /format\('PR metadata label edit on #\{0\}', github\.event\.pull_request\.number\)/);

  // A newer label edit replaces a pending one, so every label edit run repairs both label kinds.
  const step = (mode) => job.steps.find((entry) => entry.with?.mode === mode);
  assert.equal(step("conflict-labels").if, undefined);
  assert.doesNotMatch(step("metadata-labels").if, /label\.name/);
  assert.equal(step("metadata"), undefined);
  assert.match(workflow.jobs["pull-request"].if, /github\.event\.action != 'labeled' && github\.event\.action != 'unlabeled'/);
});
