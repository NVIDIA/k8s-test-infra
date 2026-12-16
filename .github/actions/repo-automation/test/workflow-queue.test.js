// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

"use strict";

// actionlint 1.7.12 cannot check the concurrency `queue` key (rhysd/actionlint#654), and
// .github/actionlint.yaml ignores that one diagnostic in commands.yml and pr-metadata.yml.
// These checks stand in for it on the concurrency blocks of those two files. Remove the
// exception and keep these checks once a pinned actionlint release supports `queue`.

const assert = require("node:assert/strict");
const { spawnSync } = require("node:child_process");
const { isDeepStrictEqual } = require("node:util");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const YAML = require("yaml");

const repositoryRoot = path.resolve(__dirname, "../../../..");
const workflowRoot = path.join(repositoryRoot, ".github", "workflows");
const QUEUE_DIAGNOSTIC = 'unexpected key "queue" for "concurrency" section. expected one of "cancel-in-progress", "group"';

// The exact concurrency of every job in the two workflows covered by the lint exception. Each job
// that can rewrite a pull request's policy comment shares one per-PR group and keeps up to 100
// pending runs, so no run cancels a pending command; the scan, dispatch and label edit job keeps
// GitHub's default single pending run.
const SHARED = { "cancel-in-progress": false, queue: "max" };
const EXPECTED = {
  "commands.yml": {
    command: { group: "repository-automation-pr-${{ github.event.issue.number }}", ...SHARED },
  },
  "pr-metadata.yml": {
    metadata: {
      group: "${{ github.event_name == 'pull_request_target' && format('repository-automation-pr-{0}-label-edit', github.event.pull_request.number) || github.event_name == 'workflow_dispatch' && format('repository-automation-label-scan-{0}', inputs.request_id) || 'repository-automation-scan' }}",
      "cancel-in-progress": false,
    },
    "pull-request": { group: "repository-automation-pr-${{ github.event.pull_request.number }}", ...SHARED },
    "comment-repair": { group: "repository-automation-pr-${{ matrix.pr }}", ...SHARED },
  },
};

function read(file) {
  return YAML.parse(fs.readFileSync(path.join(workflowRoot, file), "utf8"));
}

// Returns every difference from the expected concurrency blocks of one excepted workflow.
function concurrencyProblems(file, workflow) {
  const problems = [];
  if (workflow.concurrency !== undefined) problems.push(`${file}: unexpected workflow concurrency`);
  const expected = EXPECTED[file];
  const jobs = Object.keys(workflow.jobs ?? {}).sort();
  if (!isDeepStrictEqual(jobs, Object.keys(expected).sort())) problems.push(`${file}: jobs are ${jobs.join(", ")}`);
  for (const [id, job] of Object.entries(workflow.jobs ?? {})) {
    if (expected[id] !== undefined && !isDeepStrictEqual(job.concurrency, expected[id])) {
      problems.push(`${file}#${id}: concurrency is ${JSON.stringify(job.concurrency)}`);
    }
  }
  return problems;
}

test("the excepted workflows use exactly the shared queue settings", () => {
  for (const file of Object.keys(EXPECTED)) assert.deepEqual(concurrencyProblems(file, read(file)), []);
});

for (const [name, change] of [
  ["an unknown queue value", (workflow) => { workflow.jobs.command.concurrency.queue = "maximum"; }],
  ["a queue expression", (workflow) => { workflow.jobs.command.concurrency.queue = "${{ 'max' }}"; }],
  ["queue single on the shared group", (workflow) => { workflow.jobs.command.concurrency.queue = "single"; }],
  ["a missing queue on the shared group", (workflow) => { delete workflow.jobs.command.concurrency.queue; }],
  ["cancel-in-progress true", (workflow) => { workflow.jobs.command.concurrency["cancel-in-progress"] = true; }],
  ["a cancel-in-progress expression", (workflow) => {
    workflow.jobs.command.concurrency["cancel-in-progress"] = "${{ false }}";
  }],
  ["a misspelled concurrency key", (workflow) => { workflow.jobs.command.concurrency.queues = "max"; }],
  ["a different group", (workflow) => {
    workflow.jobs.command.concurrency.group = "repository-automation-pr-${{ github.run_id }}";
  }],
  ["a string concurrency", (workflow) => {
    workflow.jobs.command.concurrency = "repository-automation-pr-${{ github.event.issue.number }}";
  }],
  ["a workflow-level concurrency", (workflow) => { workflow.concurrency = { group: "x", ...SHARED }; }],
]) {
  test(`concurrency validation rejects ${name}`, () => {
    const workflow = read("commands.yml");
    change(workflow);
    assert.notDeepEqual(concurrencyProblems("commands.yml", workflow), []);
  });
}

test("concurrency validation rejects queue on the label edit, dispatch and scan job", () => {
  const workflow = read("pr-metadata.yml");
  workflow.jobs.metadata.concurrency.queue = "single";
  assert.match(concurrencyProblems("pr-metadata.yml", workflow).join("\n"), /pr-metadata\.yml#metadata/);
});

test("the actionlint exception ignores only the queue diagnostic in the two shared queue workflows", () => {
  const config = YAML.parse(fs.readFileSync(path.join(repositoryRoot, ".github", "actionlint.yaml"), "utf8"));
  assert.deepEqual(Object.keys(config), ["paths"]);
  assert.deepEqual(Object.keys(config.paths).sort(), [".github/workflows/commands.yml", ".github/workflows/pr-metadata.yml"]);
  for (const entry of Object.values(config.paths)) {
    assert.deepEqual(Object.keys(entry), ["ignore"]);
    assert.equal(entry.ignore.length, 1);
    // actionlint matches these Go regular expressions against each diagnostic message.
    const pattern = new RegExp(entry.ignore[0]);
    assert.ok(pattern.test(QUEUE_DIAGNOSTIC));
    for (const message of [
      'unexpected key "queue" for "job" section. expected one of "concurrency", "if"',
      'unexpected key "queues" for "concurrency" section. expected one of "cancel-in-progress", "group"',
      'unexpected key "foo" for "concurrency" section. expected one of "cancel-in-progress", "group"',
      `${QUEUE_DIAGNOSTIC} [syntax-check] and more`,
      'property "comment-repair" is not defined in object type {comment-repairs: string}',
    ]) assert.equal(pattern.test(message), false, message);
  }
});

// Runs the pinned actionlint, when hack/actionlint.sh has cached it, on in-memory copies that
// keep the real file names so the path-scoped exception applies.
const actionlint = path.join(repositoryRoot, ".cache", "actionlint", "1.7.12", "actionlint");
function lint(file, source) {
  const result = spawnSync(actionlint, ["-no-color", "-stdin-filename", `.github/workflows/${file}`, "-"],
    { cwd: repositoryRoot, input: source, encoding: "utf8" });
  return { status: result.status, output: `${result.stdout}${result.stderr}` };
}

test("actionlint still reports unrelated errors in the excepted workflows", { skip: !fs.existsSync(actionlint)
  && "run make actionlint first to cache the pinned binary" }, () => {
  for (const file of ["commands.yml", "pr-metadata.yml"]) {
    const source = fs.readFileSync(path.join(workflowRoot, file), "utf8");
    assert.deepEqual(lint(file, source), { status: 0, output: "" });
    const broken = lint(file, source.replace("cancel-in-progress: false\n      queue: max",
      "cancel-in-progress: false\n      queue: max\n      queues: max"));
    assert.equal(broken.status, 1);
    assert.match(broken.output, /unexpected key "queues" for "concurrency" section/);
    assert.doesNotMatch(broken.output, /unexpected key "queue" /);
    const misplaced = lint(file, source.replace("timeout-minutes: 10", "timeout-minutes: 10\n    queue: max"));
    assert.equal(misplaced.status, 1);
    assert.match(misplaced.output, /unexpected key "queue" for "job" section/);
    const expression = lint(file, source.replace("timeout-minutes: 10", "timeout-minutes: ${{ fromJSON(1, 2) }}"));
    assert.equal(expression.status, 1);
    assert.match(expression.output, /number of arguments is wrong/);
  }
  const other = fs.readFileSync(path.join(workflowRoot, "label-sync.yml"), "utf8");
  const queued = lint("label-sync.yml", other.replace("cancel-in-progress: false", "cancel-in-progress: false\n      queue: max"));
  assert.equal(queued.status, 1);
  assert.match(queued.output, /unexpected key "queue" for "concurrency" section/);
});

test("every job that can write the policy comment ends within the head-proof writer window", () => {
  // Commands accept a policy comment as head proof only when no head reset falls within
  // WRITER_WINDOW_MS before its last write; a writer reads the head and writes within one job.
  const source = fs.readFileSync(path.join(__dirname, "../src/modes/command.js"), "utf8");
  assert.match(source, /^const WRITER_WINDOW_MS = 11 \* 60 \* 1000;$/m);
  const writers = { "commands.yml": ["command"], "pr-metadata.yml": ["metadata", "pull-request", "comment-repair"] };
  for (const [file, jobs] of Object.entries(writers)) {
    const workflow = YAML.parse(fs.readFileSync(path.join(workflowRoot, file), "utf8"));
    assert.deepEqual(Object.keys(workflow.jobs).sort(), [...jobs].sort(), file);
    for (const job of jobs) {
      const minutes = workflow.jobs[job]["timeout-minutes"];
      assert.ok(Number.isInteger(minutes) && minutes <= 10, `${file} ${job}: ${minutes}`);
    }
  }
  // No other workflow runs a mode that writes the policy comment.
  for (const file of fs.readdirSync(workflowRoot).filter((name) => /\.ya?ml$/.test(name) && !(name in writers))) {
    const text = fs.readFileSync(path.join(workflowRoot, file), "utf8");
    assert.doesNotMatch(text, /mode: (?:command|metadata|metadata-labels)\s*$/m, file);
  }
});
