"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");

const YAML = require("yaml");

const repositoryRoot = path.resolve(__dirname, "../../../..");
const workflowRoot = path.join(repositoryRoot, ".github", "workflows");
const checkout = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1";
const githubScript = "actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3";
// GitHub keeps one pending run per concurrency group by default, so each concern gets its own group.
// The per-PR group shared by every policy comment writer keeps up to 100 pending runs instead.
const concurrency = {
  commands: {
    group: "repository-automation-pr-${{ github.event.issue.number }}",
    "cancel-in-progress": false,
    queue: "max",
  },
  metadata: {
    group: "${{ github.event_name == 'pull_request_target' && format('repository-automation-pr-{0}-label-edit', github.event.pull_request.number) || github.event_name == 'workflow_dispatch' && format('repository-automation-label-scan-{0}', inputs.request_id) || 'repository-automation-scan' }}",
    "cancel-in-progress": false,
  },
  pullRequest: {
    group: "repository-automation-pr-${{ github.event.pull_request.number }}",
    "cancel-in-progress": false,
    queue: "max",
  },
  commentRepair: {
    group: "repository-automation-pr-${{ matrix.pr }}",
    "cancel-in-progress": false,
    queue: "max",
  },
  merge: { group: "repository-automation-merge-evaluate", "cancel-in-progress": false },
  policyLabels: { group: "repository-automation-policy-labels", "cancel-in-progress": false },
  labelSync: { group: "repository-automation-label-sync", "cancel-in-progress": false },
};
const activationGates = {
  metadata:
    "${{ vars.REPOSITORY_AUTOMATION_METADATA_ENABLED == 'true' && (github.event_name != 'workflow_dispatch' || (github.repository == 'NVIDIA/k8s-test-infra' && github.repository_id == '733665780' && github.ref == 'refs/heads/main' && github.sha == inputs.workflow_commit_sha && github.workflow_sha == inputs.workflow_commit_sha)) && (github.event_name != 'pull_request_target' || ((github.event.action == 'labeled' || github.event.action == 'unlabeled') && github.event.sender.type == 'User' && !endsWith(github.event.sender.login, '[bot]') && (startsWith(github.event.label.name, 'kind/') || startsWith(github.event.label.name, 'size/') || startsWith(github.event.label.name, 'area/') || github.event.label.name == 'needs-rebase'))) }}",
  pullRequest:
    "${{ vars.REPOSITORY_AUTOMATION_METADATA_ENABLED == 'true' && github.event_name == 'pull_request_target' && github.event.action != 'labeled' && github.event.action != 'unlabeled' }}",
  commands:
    "${{ vars.REPOSITORY_AUTOMATION_COMMANDS_ENABLED == 'true' && github.event.issue.pull_request != null && github.event.action == 'created' && github.event.comment.user.type == 'User' && contains(github.event.comment.body, '/') }}",
  reviews: "${{ vars.REPOSITORY_AUTOMATION_REVIEWS_ENABLED == 'true' }}",
  merge:
    "${{ vars.REPOSITORY_AUTOMATION_MERGE_ENABLED == 'true' && (github.event_name != 'workflow_dispatch' || github.ref_name == github.event.repository.default_branch) && (github.event_name != 'workflow_run' || github.event.workflow_run.name != 'PR metadata' || !startsWith(github.event.workflow_run.display_title, 'PR metadata label edit on #')) }}",
  policyLabels:
    "${{ vars.REPOSITORY_AUTOMATION_POLICY_LABELS_ENABLED == 'true' && (github.event_name != 'workflow_dispatch' || github.ref_name == github.event.repository.default_branch) && (github.event_name != 'workflow_run' || github.event.workflow_run.name != 'PR metadata' || !startsWith(github.event.workflow_run.display_title, 'PR metadata label edit on #')) }}",
  issueCommands: "${{ vars.REPOSITORY_AUTOMATION_ISSUE_COMMANDS_ENABLED == 'true' && github.ref == 'refs/heads/main' }}",
};

function readWorkflow(name) {
  const source = fs.readFileSync(path.join(workflowRoot, name), "utf8");
  return { source, workflow: YAML.parse(source) };
}

function actionStep(job, mode) {
  return job.steps.find((step) => step.with?.mode === mode);
}

function assertTrustedCheckout(job, target = "control") {
  const resolver = job.steps.find((candidate) => candidate.id === "trusted");
  assert.ok(resolver, "trusted default-branch resolver is required");
  assert.equal(resolver.uses, githubScript);
  assert.equal(resolver.with["result-encoding"], "string");
  assert.match(resolver.with.script, /context\.payload\.repository\.default_branch/);
  assert.match(resolver.with.script, /github\.rest\.repos\.getBranch/);
  assert.match(resolver.with.script, /\^\[0-9a-f\]\{40\}\$/);
  const step = job.steps.find((candidate) => candidate.uses === checkout);
  assert.ok(step, "trusted checkout is required");
  assert.equal(step.with.ref, "${{ steps.trusted.outputs.result }}");
  assert.equal(step.with.path, target);
  assert.equal(step.with["persist-credentials"], false);
  assert.equal(step.with.submodules, false);
  assert.equal(step.with.lfs, false);
}

test("label synchronization is manual, additive, and trusted", () => {
  const { workflow } = readWorkflow("label-sync.yml");
  assert.equal(workflow.name, "Label synchronization");
  assert.deepEqual(workflow.on.workflow_dispatch.inputs, {
    apply: {
      description: "Create or update the declared labels",
      required: false,
      type: "boolean",
      default: false,
    },
  });
  assert.deepEqual(workflow.permissions, {});
  const job = workflow.jobs["label-sync"];
  assert.equal(job.if,
    "${{ github.ref_name == github.event.repository.default_branch }}");
  assert.deepEqual(job.permissions, { contents: "read", issues: "write" });
  assert.equal(job["timeout-minutes"], 10);
  assert.deepEqual(job.concurrency, concurrency.labelSync);
  assertTrustedCheckout(job);
  assert.deepEqual(actionStep(job, "label-sync").with, {
    mode: "label-sync",
    "control-directory": "control",
    "dry-run": "${{ !inputs.apply }}",
  });
});

test("metadata and command workflows use exact trusted code", () => {
  const metadata = readWorkflow("pr-metadata.yml").workflow;
  assert.deepEqual(metadata.on.pull_request_target, {
    types: ["opened", "reopened", "synchronize", "edited", "ready_for_review", "converted_to_draft",
      "labeled", "unlabeled"],
    branches: ["main"],
  });
  assert.deepEqual(metadata.permissions, {});
  assert.equal(metadata.jobs.metadata.if, activationGates.metadata);
  assert.deepEqual(metadata.jobs.metadata.permissions, {
    actions: "read", contents: "read", issues: "write", "pull-requests": "write",
  });
  assert.deepEqual(metadata.jobs.metadata.concurrency, concurrency.metadata);
  assertTrustedCheckout(metadata.jobs.metadata);
  assert.equal(actionStep(metadata.jobs.metadata, "metadata-labels").with["control-directory"], "control");
  const pullRequest = metadata.jobs["pull-request"];
  assert.equal(pullRequest.if, activationGates.pullRequest);
  assert.deepEqual(pullRequest.permissions, { contents: "read", issues: "write", "pull-requests": "write" });
  assert.equal(pullRequest["timeout-minutes"], 10);
  assert.deepEqual(pullRequest.concurrency, concurrency.pullRequest);
  assertTrustedCheckout(pullRequest);
  assert.equal(actionStep(pullRequest, "metadata").with["control-directory"], "control");
  const repair = metadata.jobs["comment-repair"];
  assert.deepEqual(repair.concurrency, concurrency.commentRepair);
  assertTrustedCheckout(repair);
  // Only the dispatch-validating resolver of the scan job accepts workflow_dispatch inputs.
  for (const job of [pullRequest, repair]) {
    assert.doesNotMatch(job.steps.find((step) => step.id === "trusted").with.script, /workflow_dispatch|inputs/);
  }

  const commands = readWorkflow("commands.yml").workflow;
  // Merge evaluation reads the pull request number from this title; a comment
  // on a plain issue names no pull request.
  assert.equal(
    commands["run-name"],
    "${{ github.event.issue.pull_request && format('Commands on #{0}', github.event.issue.number) || 'Commands' }}",
  );
  assert.deepEqual(commands.on, { issue_comment: { types: ["created", "edited", "deleted"] } });
  assert.deepEqual(commands.permissions, {});
  assert.equal(commands.jobs.command.if, activationGates.commands);
  assert.deepEqual(commands.jobs.command.permissions, {
    actions: "write", contents: "read", issues: "write", "pull-requests": "write",
  });
  assert.match(commands.jobs.command.if, /github\.event\.action == 'created'/);
  assert.deepEqual(commands.jobs.command.concurrency, concurrency.commands);
  assertTrustedCheckout(commands.jobs.command);
  assert.equal(actionStep(commands.jobs.command, "command").with["control-directory"], "control");
  // The command job is the only job: nothing in this workflow writes repository contents.
  assert.deepEqual(Object.keys(commands.jobs), ["command"]);
  assert.equal(commands.jobs.command.outputs, undefined);
});

test("review observation and native merge evaluation use bounded events and trusted code", () => {
  const observer = readWorkflow("review-observer.yml").workflow;
  assert.deepEqual(observer.on, {
    pull_request_review: { types: ["submitted", "edited", "dismissed"] },
  });
  assert.deepEqual(observer.permissions, {});
  assert.equal(observer.jobs.observe.if, activationGates.reviews);
  assert.deepEqual(observer.jobs.observe.permissions, {});
  assert.deepEqual(observer.jobs.observe.steps, [{ name: "Signal review change", run: ":" }]);

  const evaluator = readWorkflow("merge-evaluate.yml").workflow;
  assert.deepEqual(evaluator.on.workflow_run, {
    workflows: ["Review observer", "PR metadata", "Commands"],
    types: ["completed"],
  });
  assert.deepEqual(evaluator.on.schedule, [{ cron: "*/15 * * * *" }]);
  assert.deepEqual(evaluator.permissions, {});
  assert.equal(evaluator.jobs.evaluate.if, activationGates.merge);
  assert.deepEqual(evaluator.jobs.evaluate.permissions, {
    actions: "read", checks: "write", contents: "write", issues: "write", "pull-requests": "write",
  });
  assert.deepEqual(evaluator.jobs.evaluate.concurrency, concurrency.merge);
  assertTrustedCheckout(evaluator.jobs.evaluate);
  assert.deepEqual(evaluator.jobs.evaluate.steps.map((step) => step.uses), [
    githubScript, checkout, "./control/.github/actions/repo-automation",
  ]);
  const evaluation = actionStep(evaluator.jobs.evaluate, "merge-evaluate");
  assert.equal(evaluation.with["control-directory"], "control");
  assert.equal(evaluation.with["policy-revision"], "${{ steps.trusted.outputs.result }}");
  assert.deepEqual(evaluation.env, { GITHUB_TOKEN: "${{ github.token }}" });
});

test("labels-only policy evaluation is a separate job with label permissions and its own gate", () => {
  const evaluator = readWorkflow("merge-evaluate.yml").workflow;
  assert.deepEqual(Object.keys(evaluator.jobs), ["evaluate", "policy-labels"]);
  const job = evaluator.jobs["policy-labels"];
  assert.equal(job.if, activationGates.policyLabels);
  assert.deepEqual(job.permissions, {
    actions: "read", contents: "read", issues: "write", "pull-requests": "write",
  });
  assert.deepEqual(job.concurrency, concurrency.policyLabels);
  assert.equal(job["timeout-minutes"], 15);
  assertTrustedCheckout(job);
  assert.deepEqual(job.steps.map((step) => step.uses), [
    githubScript, checkout, "./control/.github/actions/repo-automation",
  ]);
  const labels = actionStep(job, "policy-labels");
  assert.deepEqual(labels.with, {
    mode: "policy-labels",
    "pr-number": "${{ inputs.pr_number || '' }}",
    "control-directory": "control",
    "policy-revision": "${{ steps.trusted.outputs.result }}",
    "dry-run": "${{ github.event_name == 'workflow_dispatch' && inputs.dry_run || false }}",
  });
  assert.deepEqual(labels.env, { GITHUB_TOKEN: "${{ github.token }}" });
  assert.equal(evaluator.jobs.evaluate.if, activationGates.merge);
});

test("no workflow queues behind the old repository-wide automation group", () => {
  const sharing = fs.readdirSync(workflowRoot)
    .filter((name) => readWorkflow(name).source.includes("repository-automation-state"));
  assert.deepEqual(sharing, []);
});

test("issue commands run only when enabled from main, and no dispatch waits behind another", () => {
  const { workflow } = readWorkflow("issue-commands.yml");
  assert.equal(workflow.name, "Issue commands");
  assert.equal(workflow["run-name"], "Issue command ${{ inputs.command }} #${{ inputs.number }} by ${{ inputs.requester }}");
  assert.deepEqual(Object.keys(workflow.on), ["workflow_dispatch"]);
  // The Mokka agent checks this interface: five string inputs, and it always
  // sends all five, with "" for the ones a command does not use.
  assert.deepEqual(workflow.on.workflow_dispatch.inputs, {
    command: {
      description: "Command to apply: assign, unassign, cc, uncc, close, reopen or retitle",
      type: "string",
      required: true,
    },
    number: { description: "Issue or pull request number", type: "string", required: true },
    users: {
      description: "Comma-separated GitHub logins, for assign, unassign, cc and uncc",
      type: "string",
      required: false,
    },
    title: { description: "New title, for retitle", type: "string", required: false },
    requester: { description: "Login of the user whose comment asked for the command", type: "string", required: true },
  });
  assert.deepEqual(workflow.permissions, {});
  assert.deepEqual(Object.keys(workflow.jobs), ["issue-command"]);
  const job = workflow.jobs["issue-command"];
  assert.equal(job.if, activationGates.issueCommands);
  assert.deepEqual(job.permissions, { contents: "read", issues: "write", "pull-requests": "write" });
  assert.equal(job["timeout-minutes"], 5);
  // GitHub keeps one pending run per group and cancels the older one, so any
  // group two dispatches can share would drop a command: each run is its own group.
  assert.deepEqual(job.concurrency, { group: "issue-commands-${{ github.run_id }}", "cancel-in-progress": false });
  assert.deepEqual(job.steps.map((step) => step.uses), [checkout, githubScript, githubScript]);
  assert.deepEqual(job.steps[0].with, { "persist-credentials": false });
  const [, validate, apply] = job.steps;
  assert.equal(validate.id, "inputs");
  assert.deepEqual(validate.env, {
    INPUT_COMMAND: "${{ inputs.command }}",
    INPUT_NUMBER: "${{ inputs.number }}",
    INPUT_USERS: "${{ inputs.users }}",
    INPUT_TITLE: "${{ inputs.title }}",
    INPUT_REQUESTER: "${{ inputs.requester }}",
  });
  // The glue is pinned whole: the request run.js acts on comes only from
  // validate(), which calls parseInputs and answers an invalid dispatch.
  assert.equal(validate.with.script, [
    "const { validate } = require('./.github/scripts/issue-commands/run.js');",
    "const request = await validate({",
    "  github,",
    "  context,",
    "  core,",
    "  inputs: {",
    "    command: process.env.INPUT_COMMAND,",
    "    number: process.env.INPUT_NUMBER,",
    "    users: process.env.INPUT_USERS,",
    "    title: process.env.INPUT_TITLE,",
    "    requester: process.env.INPUT_REQUESTER,",
    "  },",
    "});",
    "if (request !== null) core.setOutput('request', JSON.stringify(request));",
    "",
  ].join("\n"));
  assert.deepEqual(apply.env, { REQUEST_JSON: "${{ steps.inputs.outputs.request }}" });
  assert.equal(apply.with.script, [
    "const run = require('./.github/scripts/issue-commands/run.js');",
    "return await run({ github, context, core, request: JSON.parse(process.env.REQUEST_JSON) });",
    "",
  ].join("\n"));
  // Inputs reach the scripts only through the environment, never as script text.
  for (const step of [validate, apply]) assert.doesNotMatch(step.with.script, /\$\{\{/);
});
