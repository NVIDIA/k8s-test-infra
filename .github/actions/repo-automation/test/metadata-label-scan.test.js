"use strict";

const assert = require("node:assert/strict");
const { Buffer } = require("node:buffer");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const { createEmptyState, serializePolicyState } = require("../src/commands/state.js");
const { loadConfig } = require("../src/config.js");
const { run } = require("../src/index.js");

const repositoryRoot = path.resolve(__dirname, "../../../..");
const HEAD = "a".repeat(40);
const BASE = "b".repeat(40);
const NEXT = "c".repeat(40);
const POLICY = "d".repeat(40);
const SCANNED = "e".repeat(40);
const NOW = Date.parse("2026-12-15T12:00:00Z");
const repository = { name: "k8s-test-infra", full_name: "NVIDIA/k8s-test-infra", owner: { login: "NVIDIA" } };
const schedule = { repository, schedule: "*/15 * * * *" };
const preserved = ["needs-rebase", "approved", "do-not-merge/hold", "maintainer/custom"];
const desired = ["area/docs", "kind/feature", "size/M"];
const files = [{ path: "docs/guide.md", additions: 100, deletions: 40, status: "modified" }];

function pullRequest(overrides = {}) {
  return {
    number: 42, nodeId: "PR_42", state: "open", title: "feat: classify old open PRs",
    body: "private-body-must-not-enter-the-summary", draft: false, author: "contributor",
    headOid: HEAD, baseBranch: "main", baseRepository: { owner: "nvidia", repo: "k8s-test-infra" },
    created_at: "2019-01-01T00:00:00Z", updated_at: "2019-01-01T00:00:00Z",
    ...overrides,
  };
}

function push(branch = "main") {
  return { repository, ref: `refs/heads/${branch}`, before: NEXT, after: BASE, deleted: false };
}

function fakeGitHub(options = {}) {
  const prs = options.pullRequests ?? [pullRequest()];
  const labels = new Map(prs.map((pr) => [pr.number, new Set(options.labelsByNumber?.[pr.number]
    ?? options.labels ?? [...preserved, "kind/bug", "area/ci", "size/S"])]));
  const calls = [];
  const order = [];
  const mutations = [];
  const forbidden = [];
  const injected = [];
  const counts = new Map();
  const comments = new Map();
  const commentWrites = [];
  const copy = (value) => JSON.parse(JSON.stringify(value));
  function read(operation, key, fallback) {
    calls.push({ operation, key });
    order.push({ operation, key });
    const countKey = `${operation}:${key}`;
    const count = (counts.get(countKey) ?? 0) + 1;
    counts.set(countKey, count);
    if (options.failure?.operation === operation
      && (options.failure.key === undefined || options.failure.key === key)
      && count === (options.failure.at ?? 1)) {
      const error = new Error(`${operation} read unavailable`);
      injected.push(error);
      throw error;
    }
    const snapshots = options.snapshots?.[operation];
    return copy(snapshots?.[count - 1] ?? fallback);
  }
  const github = {
    calls, order, mutations, labels, forbidden, injected, comments, commentWrites,
    async listOpenPullRequestNumbers() {
      return read("listOpenPullRequestNumbers", "all", options.numbers ?? prs.map((pr) => pr.number));
    },
    async getPullRequest(number) {
      const pr = prs.find((candidate) => candidate.number === number);
      assert.ok(pr, `unexpected PR ${number}`);
      return read("getPullRequest", number, pr);
    },
    async getBranch(branch) { return read("getBranch", branch, { name: branch, oid: BASE }); },
    async getDefaultBranchRevision() { return read("getDefaultBranchRevision", "policy", POLICY); },
    async listPullRequestFiles(number) { return read("listPullRequestFiles", number, options.files ?? files); },
    async listIssueLabels(number) { return read("listIssueLabels", number, [...labels.get(number)]); },
    async listPullRequestCommits(number) {
      return read("listPullRequestCommits", number, [{ sha: HEAD, author: { login: "contributor" },
        parents: [{ sha: BASE }], commit: { author: { name: "Contributor", email: "contributor@example.com" },
          message: "feat: test\n\nSigned-off-by: Contributor <contributor@example.com>" } }]);
    },
    async getContentAtRevision(filePath, revision) {
      assert.equal(revision, POLICY);
      return read("getContentAtRevision", filePath, filePath === "/OWNERS_ALIASES"
        ? "aliases: {}\n" : "reviewers: [alice]\napprovers: [bob]\n");
    },
    async getPolicyComment(number) {
      return read("getPolicyComment", number, comments.has(number)
        ? { action: "update", ...comments.get(number) } : { action: "create", id: null, body: null });
    },
    async upsertPolicyComment(number, marker, body, plan) {
      assert.ok(body.includes(marker));
      const id = plan.id ?? number;
      comments.set(number, { id, body });
      commentWrites.push({ number, id });
      order.push({ operation: "upsertPolicyComment", key: number });
      return { action: plan.action === "create" ? "created" : "updated", id };
    },
    async addIssueLabel(number, label) {
      mutations.push({ operation: "addIssueLabel", number, label });
      order.push({ operation: "addIssueLabel", key: number });
      if (options.mutationFailure === number) throw new Error("label mutation unavailable");
      if (!options.stalled) labels.get(number).add(label);
    },
    async removeIssueLabel(number, label) {
      mutations.push({ operation: "removeIssueLabel", number, label });
      order.push({ operation: "removeIssueLabel", key: number });
      if (!options.stalled) labels.get(number).delete(label);
    },
  };
  if (options.pushScope !== undefined) {
    const scope = options.pushScope;
    github.listSuccessfulWorkflowRuns = async (...args) => read("listSuccessfulWorkflowRuns", args.join(","),
      scope.runs ?? [{ event: "schedule", status: "completed", conclusion: "success", headBranch: "main",
        headSha: SCANNED, path: ".github/workflows/pr-metadata.yml", repository: "nvidia/k8s-test-infra",
        createdAt: new Date(NOW - 30 * 60_000).toISOString() }]);
    github.compareCommits = async (...args) => {
      if (scope.compareFailure) {
        calls.push({ operation: "compareCommits", key: args.join("...") });
        throw new Error("compare unavailable");
      }
      return read("compareCommits", args.join("..."), { status: "ahead", aheadBy: 2, behindBy: 0,
        files: (scope.files ?? ["pkg/a.go"]).map((path) => ({ path, previousPath: null, status: "modified" })) });
    };
  }
  for (const operation of [
    "requestReviewers", "listPullRequestReviews", "listRequestedReviewers", "getConflictState",
    "addPolicyLabel", "removePolicyLabel", "setMergePolicyCheck", "disableAutoMerge",
    "enableAutoMerge", "mergePullRequest", "rerunFailedJobs",
  ]) {
    github[operation] = async () => {
      forbidden.push(operation);
      throw new Error(`metadata label scans must not call ${operation}`);
    };
  }
  return github;
}

async function invoke(githubClient, options = {}) {
  const outputs = options.outputs ?? new Map();
  const core = {
    summary: options.jobSummary,
    getInput(name) {
      if (name === "mode") return "metadata-labels";
      if (name === "policy-revision") return options.policyRevision === undefined ? POLICY : options.policyRevision;
      if (name === "pr-number") return options.prNumber ?? "";
      return "";
    },
    getBooleanInput() { return options.dryRun ?? false; },
    setOutput(name, value) { outputs.set(name, value); },
    info(message) { options.info?.push(message); },
  };
  let summary;
  try {
    summary = await run({
      core, githubClient, owner: "NVIDIA", repo: "k8s-test-infra", workspace: repositoryRoot,
      eventName: options.eventName ?? "schedule", event: options.event ?? schedule,
      now: options.now ?? (() => 0),
    });
  } catch (error) {
    if (!options.captureFailure) throw error;
    assert.doesNotMatch(error.message, /Unsupported mode|is not a function|Cannot read|is not defined/i);
    assert.ok(error.summary, "partial failure must expose its operation summary");
    summary = error.summary;
  }
  const serialized = outputs.get("summary");
  assert.equal(typeof serialized, "string");
  assert.equal(outputs.get("comment-repairs"),
    Array.isArray(summary.commentRepairs) ? JSON.stringify(summary.commentRepairs) : undefined);
  assert.deepEqual(JSON.parse(serialized), summary);
  assert.ok(Buffer.byteLength(serialized, "utf8") <= 64 * 1024);
  assert.equal(serialized.includes("private-body-must-not-enter-the-summary"), false);
  assert.deepEqual(githubClient.forbidden, []);
  assert.ok(githubClient.mutations.every(({ label }) =>
    /^(?:kind\/|size\/|area\/)/i.test(label) || label.toLowerCase() === "do-not-merge/work-in-progress"),
  "scan writes must stay inside the metadata label allowlist");
  return summary;
}

// Runs a native scan and then, like the workflow's matrix job, one repair run per queued PR.
async function scanAndRepair(githubClient, options = {}) {
  const summary = await invoke(githubClient, options);
  const repairs = [];
  for (const number of summary.commentRepairs ?? []) {
    repairs.push(await invoke(githubClient, { ...options, prNumber: String(number) }));
  }
  return { summary, repairs };
}

function reports(summary, number, outcome) {
  function visit(value, keyPath) {
    if (value === null || typeof value !== "object") return false;
    if ((value.prNumber === number || value.number === number)
      && outcome.test(`${keyPath} ${JSON.stringify(value)}`)) return true;
    return Object.entries(value).some(([key, child]) => visit(child, `${keyPath}.${key}`));
  }
  return visit(summary, "summary");
}

async function noWrite(github, options = {}) {
  try {
    await invoke(github, options);
  } catch (error) {
    assert.doesNotMatch(error.message, /Unsupported mode|is not a function|Cannot read|is not defined|ENOENT/i);
    const deliberate = options.expectedFailure?.test(error.message) ?? false;
    const injected = github.injected.length > 0 && /metadata.*(?:initial|fresh).*read.*failed/i.test(error.message);
    assert.ok(deliberate || injected, `unexpected no-write failure: ${error.message}`);
  }
  assert.deepEqual(github.mutations, []);
  assert.deepEqual(github.forbidden, []);
}

test("successful metadata scan publishes the exact output JSON to the action log", async () => {
  const github = fakeGitHub({ labels: [] });
  const outputs = new Map();
  const info = [];
  const summary = await invoke(github, { outputs, info });
  assert.deepEqual([...github.labels.get(42)].sort(), desired);
  assert.ok(reports(summary, 42, /applied|updated/i));
  assert.deepEqual(info, [`Repository automation metadata-labels: ${outputs.get("summary")}`,
    `Repository automation metadata-labels metrics: {"durationMs":0,"apiRequests":null}`]);
});

test("scheduled metadata scan repairs all old open PRs and preserves other labels", async () => {
  const github = fakeGitHub({ pullRequests: [
    pullRequest(),
    pullRequest({ number: 43, nodeId: "PR_43", baseBranch: "release-1.2", draft: true }),
    pullRequest({ number: 44, nodeId: "PR_44", baseBranch: "feature/unrelated" }),
    pullRequest({ number: 45, nodeId: "PR_45", state: "closed" }),
  ] });
  const summary = await invoke(github);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired].sort());
  assert.deepEqual([...github.labels.get(43)].sort(), [...preserved, ...desired, "do-not-merge/work-in-progress"].sort());
  assert.deepEqual([...github.labels.get(44)].sort(), [...preserved, ...desired].sort());
  assert.deepEqual([...github.labels.get(45)].sort(), [...preserved, "kind/bug", "area/ci", "size/S"].sort());
  assert.ok(reports(summary, 42, /applied|updated/i));
  const firstWrite = github.order.findIndex((call) => /^(?:add|remove)IssueLabel$/.test(call.operation));
  assert.ok(firstWrite > 0);
  for (const operation of ["listOpenPullRequestNumbers", "getDefaultBranchRevision"]) {
    const readIndex = github.order.findIndex((call) => call.operation === operation);
    assert.ok(readIndex >= 0 && readIndex < firstWrite, `${operation} must complete before the first label write`);
  }
  for (const number of [42, 43, 44]) {
    for (const operation of ["getPullRequest", "listPullRequestFiles", "listIssueLabels"]) {
      const readIndex = github.order.findIndex((call) => call.operation === operation && call.key === number);
      assert.ok(readIndex >= 0 && readIndex < firstWrite,
        `${operation} for PR ${number} must complete before the first label write`);
    }
  }
  for (const branch of ["main", "release-1.2", "feature/unrelated"]) {
    const readIndex = github.order.findIndex((call) => call.operation === "getBranch" && call.key === branch);
    assert.ok(readIndex >= 0 && readIndex < firstWrite,
      `base ${branch} must be read before the first label write`);
  }
  for (const operation of ["getPullRequest", "getBranch", "listPullRequestFiles", "listIssueLabels", "getDefaultBranchRevision"]) {
    assert.ok(github.calls.some((call) => call.operation === operation), `${operation} must read live state`);
  }
});

test("scheduled metadata scans label PRs on each live stacked feature base", async () => {
  const branches = ["codex/nri-allocation-aware", "codex/nri-plugin-deployment", "roma/improve-ctl-plane-structure"];
  const github = fakeGitHub({ labels: [], pullRequests: branches.map((baseBranch, index) =>
    pullRequest({ number: 42 + index, nodeId: `PR_${42 + index}`, baseBranch })) });
  await invoke(github);
  for (let index = 0; index < branches.length; index += 1) {
    assert.deepEqual([...github.labels.get(42 + index)].sort(), desired);
    assert.ok(github.calls.some((call) => call.operation === "getBranch" && call.key === branches[index]));
  }
});

test("an old unlabeled PR with an invalid title receives size and area labels", async () => {
  const github = fakeGitHub({ labels: [], pullRequests: [pullRequest({ title: "unfinished change", baseBranch: "feature/stacked" })] });
  await invoke(github);
  assert.deepEqual([...github.labels.get(42)].sort(), ["area/docs", "size/M"]);
});

for (const [author, title, changedFiles, expected] of [
  ["dependabot[bot]", "chore(deps): bump automation dependencies",
    [{ path: ".github/actions/repo-automation/package-lock.json", additions: 100, deletions: 40 }],
    ["area/ci", "kind/dependencies", "size/M"]],
  ["github-actions[bot]", "docs: update generated guidance", files,
    ["area/docs", "kind/documentation", "size/M"]],
]) {
  test(`an old unlabeled PR by ${author} receives useful metadata labels`, async () => {
    const github = fakeGitHub({ labels: [], files: changedFiles, pullRequests: [pullRequest({ author, title })] });
    const summary = await invoke(github);
    assert.deepEqual([...github.labels.get(42)].sort(), expected);
    assert.ok(reports(summary, 42, /applied|updated/i));
  });
}

test("a changed bot author at the fresh metadata read prevents writes", async () => {
  const pr = pullRequest({ author: "dependabot[bot]" });
  const github = fakeGitHub({ pullRequests: [pr], snapshots: {
    getPullRequest: [pr, { ...pr, author: "github-actions[bot]" }],
  } });
  const summary = await invoke(github);
  assert.ok(github.calls.filter((entry) => entry.operation === "getPullRequest").length >= 2,
    "the valid initial bot author must reach the fresh identity check");
  assert.deepEqual(github.mutations, []);
  assert.ok(reports(summary, 42, /changed.*fresh|fresh.*changed/i));
});

for (const baseBranch of ["", "feature/../escape", "unsafe branch"]) {
  test(`scheduled metadata scan rejects unsafe base ${JSON.stringify(baseBranch)} before writes`, async () => {
    const github = fakeGitHub({ pullRequests: [pullRequest({ baseBranch })] });
    await noWrite(github, { expectedFailure: /branch|base|invalid|unsafe/i });
  });
}

test("a live default revision that differs from loaded policy prevents metadata writes", async () => {
  const github = fakeGitHub({ snapshots: { getDefaultBranchRevision: [NEXT] } });
  await noWrite(github, { expectedFailure: /policy|revision|changed|stale/i });
  assert.ok(github.calls.some((call) => call.operation === "getDefaultBranchRevision"));
});

for (const policyRevision of ["", "not-a-commit"]) {
  test(`invalid pinned policy revision ${JSON.stringify(policyRevision)} prevents metadata writes`, async () => {
    const github = fakeGitHub();
    await noWrite(github, { policyRevision, expectedFailure: /policy|revision|invalid|commit/i });
  });
}

test("a main push scans old PRs with unchanged heads and matching bases", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43", baseBranch: "release-1.2" })],
    pushScope: { files: [".github/repo-automation/areas.yml"] } });
  const summary = await invoke(github, { eventName: "push", event: push("main"), now: () => NOW });
  assert.equal(summary.scope.decision, "full");
  assert.ok(github.mutations.length > 0);
  assert.ok(github.mutations.every((entry) => entry.number === 42));
});

test("a release branch push makes no metadata label write for a PR on that base", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest({ baseBranch: "release-1.2" })] });
  await noWrite(github, {
    eventName: "push", event: push("release-1.2"), expectedFailure: /^conflict label event route is unsupported$/,
  });
});

test("metadata scan apply followed by replay performs no additional label writes", async () => {
  const github = fakeGitHub();
  await invoke(github);
  const firstWrites = [...github.mutations];
  assert.ok(firstWrites.length > 0);
  await invoke(github);
  assert.deepEqual(github.mutations, firstWrites);
});

test("initially correct metadata labels queue a comment repair that refreshes evidence after fresh input checks", async () => {
  const github = fakeGitHub({ labels: [...preserved, ...desired] });
  const { summary, repairs: [repair] } = await scanAndRepair(github);
  assert.deepEqual(summary.commentRepairs, [42]);
  assert.ok(reports(summary, 42, /unchanged/i));
  assert.ok(reports(repair, 42, /applied/i));
  assert.equal(repair.candidates, 1);
  assert.deepEqual(github.mutations, []);
  assert.equal(github.commentWrites.length, 1);
  for (const operation of ["getPullRequest", "getBranch", "getDefaultBranchRevision", "listPullRequestFiles", "listIssueLabels"]) {
    assert.ok(github.calls.filter((entry) => entry.operation === operation).length >= 3,
      `${operation} must verify the current evidence when labels are correct`);
  }
});

test("current labels with different case do not cause repeated writes", async () => {
  const github = fakeGitHub({ labels: [...preserved, "AREA/DOCS", "KIND/FEATURE", "SIZE/M"] });
  await invoke(github);
  assert.deepEqual(github.mutations, []);
});

test("fresh labels already applied by another actor prevent obsolete planned writes", async () => {
  const current = [...preserved, ...desired];
  const github = fakeGitHub({ labels: current, snapshots: { listIssueLabels: [[...preserved, "kind/bug", "size/S"]] } });
  await invoke(github);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual([...github.labels.get(42)], current);
  assert.ok(github.calls.filter((entry) => entry.operation === "listIssueLabels").length >= 2);
});

test("fresh labels introduced after planning are included in metadata reconciliation", async () => {
  const github = fakeGitHub({ labels: [...preserved, "area/ci"], snapshots: { listIssueLabels: [[...preserved]] } });
  await invoke(github);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired].sort());
  assert.ok(github.mutations.some((entry) => entry.operation === "removeIssueLabel" && entry.label === "area/ci"));
});

test("invalid title preserves current kind labels while size, area, and draft labels are repaired", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest({ title: "invalid title", draft: true })] });
  await invoke(github);
  assert.deepEqual([...github.labels.get(42)].sort(), [
    ...preserved, "kind/bug", "size/M", "area/docs", "do-not-merge/work-in-progress",
  ].sort());
});

test("DCO and ownership blocks do not gate useful metadata labels", async () => {
  const github = fakeGitHub({ labels: [...preserved, "do-not-merge/invalid-dco"] });
  await invoke(github);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, "do-not-merge/invalid-dco", ...desired].sort());
});

test("invalid configuration defers the scan and preserves every existing label", async (t) => {
  const readFileSync = fs.readFileSync;
  const invalidPath = path.join(repositoryRoot, ".github", "repo-automation", "areas.yml");
  t.mock.method(fs, "readFileSync", (filePath, ...options) =>
    String(filePath) === invalidPath ? "schemaVersion: [unterminated\n" : readFileSync(filePath, ...options));
  assert.throws(() => loadConfig(repositoryRoot), /configuration/);
  const github = fakeGitHub();
  const summary = await invoke(github);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, "kind/bug", "area/ci", "size/S"].sort());
  assert.match(JSON.stringify(summary), /defer|configuration.*invalid/i);
});

test("dry-run reads and plans old PR labels without writes", async () => {
  const github = fakeGitHub();
  const summary = await invoke(github, { dryRun: true });
  assert.deepEqual(github.mutations, []);
  assert.match(JSON.stringify(summary), /planned|dryRun/);
  assert.ok(github.calls.some((entry) => entry.operation === "listPullRequestFiles"));
});

for (const [name, numbers] of [
  ["overflow", Array.from({ length: 101 }, (_, index) => index + 1)],
  ["duplicate", [42, 42]], ["zero", [42, 0]], ["negative", [42, -1]],
  ["string", [42, "43"]], ["fraction", [42, 43.5]], ["non-array", { number: 42 }],
]) {
  test(`metadata scan rejects ${name} candidates before PR reads and writes`, async () => {
    const github = fakeGitHub({ numbers });
    await noWrite(github, { expectedFailure: /candidate|scan|100|array|number|duplicate/i });
    assert.ok(github.calls.some((entry) => entry.operation === "listOpenPullRequestNumbers"));
    assert.equal(github.calls.some((entry) => entry.operation === "getPullRequest"), false);
  });
}

test("metadata scan accepts exactly 100 candidates with a bounded dry-run summary", async () => {
  const github = fakeGitHub({ pullRequests: Array.from({ length: 100 }, (_, index) =>
    pullRequest({ number: index + 1, nodeId: `PR_${index + 1}` })) });
  await invoke(github, { dryRun: true });
  assert.equal(new Set(github.calls.filter((entry) => entry.operation === "getPullRequest").map((entry) => entry.key)).size, 100);
  assert.deepEqual(github.mutations, []);
});

for (const [name, file] of [
  ["negative additions", { ...files[0], additions: -1 }],
  ["fractional additions", { ...files[0], additions: 1.5 }],
  ["string additions", { ...files[0], additions: "60" }],
  ["missing additions", { path: "docs/guide.md", deletions: 20 }],
  ["unsafe additions", { ...files[0], additions: Number.MAX_SAFE_INTEGER + 1 }],
  ["negative deletions", { ...files[0], deletions: -1 }],
  ["empty path", { ...files[0], path: "" }],
  ["absolute path", { ...files[0], path: "/docs/guide.md" }],
  ["traversal path", { ...files[0], path: "docs/../guide.md" }],
  ["backslash path", { ...files[0], path: "docs\\guide.md" }],
  ["NUL path", { ...files[0], path: "docs/guide\0.md" }],
]) {
  test(`malformed changed file ${name} fails its initial read without writes`, async () => {
    const github = fakeGitHub({ files: [file] });
    const summary = await invoke(github, { captureFailure: true });
    assert.ok(reports(summary, 42, /initial read failed/i));
    assert.deepEqual(github.mutations, []);
    assert.ok(github.calls.some((entry) => entry.operation === "listPullRequestFiles" && entry.key === 42));
  });
}

for (const [name, liveLabels] of [
  ["non-array", { name: "size/M" }],
  ["non-string", ["size/M", null]],
  ["empty", [""]],
  ["control character", ["maintainer/custom\n"]],
  ["duplicate", ["size/M", "SIZE/M"]],
  ["overflow", Array.from({ length: 1001 }, (_, index) => `maintainer/custom-${index}`)],
]) {
  test(`invalid ${name} live labels fail their initial read without writes`, async () => {
    const github = fakeGitHub({ snapshots: { listIssueLabels: [liveLabels] } });
    const summary = await invoke(github, { captureFailure: true });
    assert.ok(reports(summary, 42, /initial read failed/i));
    assert.deepEqual(github.mutations, []);
    assert.ok(github.calls.some((entry) => entry.operation === "listIssueLabels" && entry.key === 42));
  });
}

test("more than 1000 changed files fails the initial read without writes", async () => {
  const github = fakeGitHub({ files: Array.from({ length: 1001 }, (_, index) =>
    ({ path: `docs/file-${index}.md`, additions: 0, deletions: 0 })) });
  const summary = await invoke(github, { captureFailure: true });
  assert.ok(reports(summary, 42, /initial read failed/i));
  assert.deepEqual(github.mutations, []);
});

test("unchanged fresh labels after a successful mutation fail without duplicate writes", async () => {
  const github = fakeGitHub({ stalled: true, labels: [...preserved, "kind/feature", "size/M"] });
  const summary = await invoke(github, { captureFailure: true });
  assert.equal(github.mutations.length, 1, "a stalled write must not be sent a second time");
  assert.deepEqual(github.mutations[0], { operation: "addIssueLabel", number: 42, label: "area/docs" });
  assert.ok(reports(summary, 42, /failed/i));
  assert.ok(reports(summary, 42, /stall|progress|unchanged|repeated/i));
  assert.deepEqual([...github.labels.get(42)], [...preserved, "kind/feature", "size/M"]);
});

const original = pullRequest();
for (const [name, snapshots] of [
  ["head", { getPullRequest: [original, pullRequest({ headOid: NEXT })] }],
  ["title", { getPullRequest: [original, pullRequest({ title: "fix: title changed" })] }],
  ["draft", { getPullRequest: [original, pullRequest({ draft: true })] }],
  ["author", { getPullRequest: [original, pullRequest({ author: "another-contributor" })] }],
  ["base branch", { getPullRequest: [original, pullRequest({ baseBranch: "release-1.2" })] }],
  ["base repository", { getPullRequest: [original, pullRequest({ baseRepository: { owner: "attacker", repo: "fork" } })] }],
  ["state", { getPullRequest: [original, pullRequest({ state: "closed" })] }],
  ["base tip", { getBranch: [{ name: "main", oid: BASE }, { name: "main", oid: NEXT }] }],
  ["trusted policy revision", { getDefaultBranchRevision: [POLICY, NEXT] }],
  ["desired labels", { listPullRequestFiles: [files, [{ path: "pkg/gpu/mocknvml/model.go", additions: 600, deletions: 1 }]] }],
]) {
  test(`changed ${name} at the fresh metadata check prevents all planned writes`, async () => {
    const github = fakeGitHub({ snapshots });
    await noWrite(github, { expectedFailure: /changed|fresh|invalid|identity|state|repository|branch|snapshot/i });
    const changedOperation = Object.keys(snapshots)[0];
    assert.ok(github.calls.filter((entry) => entry.operation === changedOperation).length >= 2);
  });
}

test("each mutation checks fresh identity again and stops when the head changes", async () => {
  const github = fakeGitHub({ snapshots: { getPullRequest: [original, original, pullRequest({ headOid: NEXT })] } });
  const summary = await invoke(github, { captureFailure: true });
  assert.equal(github.mutations.length, 1);
  assert.ok(reports(summary, 42, /applied|partial|changed|defer/i));
});

test("an initial read failure on candidate 2 leaves all labels unchanged", async () => {
  const github = fakeGitHub({
    pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" })],
    failure: { operation: "listPullRequestFiles", key: 43 },
  });
  await noWrite(github);
  assert.equal(github.injected.length, 1);
});

for (const [name, options] of [
  ["fresh read", { failure: { operation: "getPullRequest", key: 43, at: 2 } }],
  ["mutation", { mutationFailure: 43 }],
]) {
  test(`candidate 2 ${name} failure reports earlier applied labels without rollback`, async () => {
    const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" })], ...options });
    const summary = await invoke(github, { captureFailure: true });
    assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired].sort());
    assert.ok(reports(summary, 42, /applied|updated/i));
    assert.ok(reports(summary, 43, /failed|failure/i));
    assert.doesNotMatch(JSON.stringify(summary), /rolled.?back|rollback complete/i);
  });
}

for (const [name, options, expectedError] of [
  ["fresh read", { failure: { operation: "getPullRequest", key: 43, at: 2 } }, /metadata label fresh read failed for PR 43/],
  ["mutation", { mutationFailure: 43 }, /metadata label label mutation failed for PR 43/],
]) {
  test(`candidate 2 ${name} failure publishes exact partial JSON to the job summary and action log and still throws`, async () => {
    const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" })], ...options });
    const outputs = new Map();
    const info = [];
    const codeBlocks = [];
    const published = [];
    const jobSummary = {
      addHeading() { return this; },
      addCodeBlock(content, language) {
        codeBlocks.push({ content, language });
        published.push("codeBlock");
        return this;
      },
      async write() {
        published.push("write");
        return this;
      },
    };
    let failedSummary;
    await assert.rejects(() => invoke(github, { outputs, jobSummary, info }), (error) => {
      assert.match(error.message, expectedError);
      assert.ok(error.summary);
      failedSummary = error.summary;
      return true;
    });
    assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired].sort());
    assert.ok(reports(failedSummary, 42, /applied|updated/i));
    assert.ok(reports(failedSummary, 43, /failed|failure/i));
    const serialized = outputs.get("summary");
    assert.equal(typeof serialized, "string");
    assert.deepEqual(JSON.parse(serialized), failedSummary);
    assert.ok(Buffer.byteLength(serialized, "utf8") <= 64 * 1024);
    assert.deepEqual(codeBlocks, [{ content: serialized, language: "json" }]);
    assert.deepEqual(published, ["codeBlock", "write"]);
    assert.deepEqual(info, [`Repository automation metadata-labels: ${serialized}`,
      `Repository automation metadata-labels metrics: {"durationMs":0,"apiRequests":null}`]);
    assert.equal(serialized.includes("private-body-must-not-enter-the-summary"), false);
    assert.deepEqual(github.forbidden, []);
  });
}

for (const [eventName, event] of [
  ["pull_request_target", { repository, action: "synchronize", number: 42, pull_request: { number: 42 } }],
  ["workflow_dispatch", { repository }],
  ["schedule", { ...schedule, pull_request: { number: 42 } }],
  ["push", { ...push(), schedule: "*/15 * * * *" }],
  ["push", push("feature/unrelated")],
]) {
  test(`${eventName} with an unsupported or ambiguous form cannot run metadata labels`, async () => {
    const github = fakeGitHub();
    await noWrite(github, { eventName, event, expectedFailure: /event|route|ambiguous|unsupported|scan/i });
  });
}

function readsOf(github, operation) {
  return github.calls.filter((entry) => entry.operation === operation).length;
}

test("an ordinary main push skips the metadata scan without reading any pull request", async () => {
  const github = fakeGitHub({ labels: [], pushScope: { files: ["pkg/a.go", "docs/guide.md"] } });
  const summary = await invoke(github, { eventName: "push", event: push("main"), now: () => NOW });
  assert.deepEqual(summary, { mode: "metadata-labels", dryRun: false, status: "skipped", target: "all", results: [],
    commentRepairs: [], scope: { decision: "skipped",
      reason: "no shared policy, OWNERS, alias or automation input changed since the last full scan",
      baseline: SCANNED } });
  assert.deepEqual(github.calls.map(({ operation, key }) => [operation, key]), [
    ["listSuccessfulWorkflowRuns", "pr-metadata.yml,schedule,main"],
    ["compareCommits", `${SCANNED}...${POLICY}`],
  ]);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual(github.commentWrites, []);
});

for (const [name, files] of [
  ["policy", [".github/repo-automation/policy.yml"]],
  ["OWNERS", ["pkg/OWNERS"]],
  ["alias", ["OWNERS_ALIASES"]],
  ["automation", [".github/actions/repo-automation/dist/index.js"]],
]) {
  test(`a main push that changes a ${name} input repairs every main-based PR`, async () => {
    const github = fakeGitHub({ labels: [], pushScope: { files: ["pkg/a.go", ...files] } });
    const summary = await invoke(github, { eventName: "push", event: push("main"), now: () => NOW });
    assert.equal(summary.scope.decision, "full");
    assert.deepEqual(summary.scope.changedInputs, files);
    assert.equal(summary.candidates, 1);
    assert.deepEqual([...github.labels.get(42)].sort(), desired);
    assert.deepEqual(summary.commentRepairs, [42]);
    assert.deepEqual(github.commentWrites, []);
  });
}

test("a main push whose change information is unavailable scans everything", async () => {
  const github = fakeGitHub({ labels: [], pushScope: { compareFailure: true } });
  const summary = await invoke(github, { eventName: "push", event: push("main"), now: () => NOW });
  assert.deepEqual(summary.scope, { decision: "full",
    reason: "change information since the last full scan is unavailable" });
  assert.equal(summary.status, "complete");
  assert.deepEqual([...github.labels.get(42)].sort(), desired);
});

test("a main push after a stale scheduled baseline scans everything", async () => {
  const github = fakeGitHub({ labels: [], pushScope: { runs: [{ event: "schedule", status: "completed",
    conclusion: "success", headBranch: "main", headSha: SCANNED, path: ".github/workflows/pr-metadata.yml",
    repository: "nvidia/k8s-test-infra", createdAt: "2026-12-15T09:00:00Z" }] } });
  const summary = await invoke(github, { eventName: "push", event: push("main"), now: () => NOW });
  assert.equal(summary.scope.reason, "last successful scheduled full scan is older than 2 hours");
  assert.deepEqual([...github.labels.get(42)].sort(), desired);
});

test("schedules never consult push change information", async () => {
  const github = fakeGitHub({ pushScope: { files: ["pkg/a.go"] } });
  const summary = await invoke(github, { now: () => NOW });
  assert.equal(summary.scope, undefined);
  assert.equal(readsOf(github, "listSuccessfulWorkflowRuns") + readsOf(github, "compareCommits"), 0);
});

async function settled(options = {}) {
  const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" })], ...options });
  await scanAndRepair(github);
  github.calls.length = 0;
  github.commentWrites.length = 0;
  github.mutations.length = 0;
  return github;
}

test("a scheduled scan records already-current PRs as unchanged after a single read", async () => {
  const github = await settled();
  const summary = await invoke(github);
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "unchanged"], [43, "unchanged"]]);
  assert.equal(summary.status, "complete");
  assert.equal(readsOf(github, "getPullRequest"), 2);
  assert.equal(readsOf(github, "getPolicyComment"), 2);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual(github.commentWrites, []);
});

test("a stale policy comment with correct labels is refreshed by its repair job through the fenced write path", async () => {
  const github = await settled();
  const stale = github.comments.get(43);
  github.comments.set(43, { ...stale, body: stale.body.replace("Head:", "Head (stale):") });
  const summary = await invoke(github);
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "unchanged"], [43, "unchanged"]]);
  assert.deepEqual(summary.commentRepairs, [43]);
  assert.deepEqual(github.commentWrites, []);
  const repair = await invoke(github, { prNumber: "43" });
  assert.deepEqual(repair.results.map(({ prNumber, status }) => [prNumber, status]), [[43, "applied"]]);
  assert.deepEqual(github.commentWrites, [{ number: 43, id: stale.id }]);
  assert.equal(github.comments.get(43).body, stale.body);
  assert.deepEqual(github.mutations, []);
  assert.ok(github.calls.filter((entry) => entry.operation === "getPullRequest" && entry.key === 43).length >= 3,
    "a refresh must repeat the live input checks");
});

test("a removed managed label on a settled PR is repaired with fresh checks", async () => {
  const github = await settled();
  github.labels.get(42).delete("size/M");
  const summary = await invoke(github);
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"], [43, "unchanged"]]);
  assert.deepEqual(github.mutations, [{ operation: "addIssueLabel", number: 42, label: "size/M" }]);
  assert.ok(github.calls.filter((entry) => entry.operation === "getPullRequest" && entry.key === 42).length >= 3);
});

test("a settled scheduled scan of 60 PRs stays within its read budget", async () => {
  const pullRequests = Array.from({ length: 60 }, (_, index) => pullRequest({ number: 100 + index, nodeId: `PR_${100 + index}` }));
  const github = await settled({ pullRequests });
  const summary = await invoke(github);
  assert.equal(summary.results.filter(({ status }) => status === "unchanged").length, 60);
  // listOpenPullRequestNumbers plus at most 9 reads per already-current PR.
  assert.ok(github.calls.length <= 1 + 60 * 9, `scan used ${github.calls.length} reads`);
});

function markdownSummary() {
  const parts = [];
  return { parts,
    addHeading(text) { parts.push({ heading: text }); return this; },
    addRaw(text) { parts.push({ raw: text }); return this; },
    addCodeBlock(content) { parts.push({ code: content }); return this; },
    async write() { return this; } };
}

test("the job summary shows trigger, coverage, timing, requests and every deferral reason", async () => {
  const github = fakeGitHub({ labels: [], pullRequests: [
    pullRequest(),
    pullRequest({ number: 43, nodeId: "PR_43", baseBranch: "release-1.2" }),
    pullRequest({ number: 44, nodeId: "PR_44", baseBranch: "release-1.2" }),
  ], pushScope: { files: ["OWNERS"] } });
  github.requestCount = () => 37;
  const jobSummary = markdownSummary();
  let clock = NOW;
  await invoke(github, { eventName: "push", event: push("main"), jobSummary,
    now: () => { clock += 1_250; return clock; } });
  const raw = jobSummary.parts.find((part) => part.raw !== undefined).raw;
  assert.match(raw, /Status: \*\*deferred\*\*\. Trigger: push\. Coverage: full scan of 3 open PRs \(shared policy, OWNERS, alias or automation inputs changed since the last full scan\); baseline eeeeeeeeeeee\./);
  assert.match(raw, /API requests: 37\./);
  assert.match(raw, /Duration: \d+\.\d s\./);
  assert.match(raw, /\| 1 \| 0 \| 2 \| 0 \| 0 \|/);
  assert.match(raw, /Changed shared inputs: OWNERS\./);
  assert.match(raw, /\*\*Deferred\*\*\n\n- unsupported live PR identity or state: #43, #44/);
  assert.deepEqual(jobSummary.parts.map((part) => Object.keys(part)[0]), ["heading", "raw", "code"]);
});

test("the job summary says when a push skipped the metadata scan", async () => {
  const github = fakeGitHub({ pushScope: { files: ["pkg/a.go"] } });
  const jobSummary = markdownSummary();
  await invoke(github, { eventName: "push", event: push("main"), jobSummary, now: () => NOW });
  const raw = jobSummary.parts.find((part) => part.raw !== undefined).raw;
  assert.match(raw, /Status: \*\*skipped\*\*\. Trigger: push\. Coverage: skipped: no shared policy, OWNERS, alias or automation input changed since the last full scan; baseline eeeeeeeeeeee\./);
  assert.match(raw, /API requests: not measured\./);
  assert.match(raw, /\| 0 \| 0 \| 0 \| 0 \| 0 \|/);
});

for (const [name, options, coverage] of [
  ["a label edit", { eventName: "pull_request_target", event: { repository, action: "unlabeled", number: 42,
    label: { name: "size/M" }, sender: { login: "maintainer", type: "User" },
    pull_request: { number: 42, base: { ref: "main" } } } }, "label edit of #42 only"],
  ["a comment repair", { prNumber: "42" }, "policy comment repair of #42 only"],
]) {
  test(`the job summary of ${name} names its single PR instead of a full scan`, async () => {
    const github = fakeGitHub();
    const jobSummary = markdownSummary();
    await invoke(github, { ...options, jobSummary });
    const raw = jobSummary.parts.find((part) => part.raw !== undefined).raw;
    assert.ok(raw.includes(`Coverage: ${coverage}.`), raw);
    assert.doesNotMatch(raw, /full scan/);
  });
}

test("a failed scan's job summary counts unprocessed candidates instead of hiding them", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" }),
    pullRequest({ number: 44, nodeId: "PR_44" })], failure: { operation: "getPullRequest", key: 43 } });
  const jobSummary = markdownSummary();
  await invoke(github, { jobSummary, captureFailure: true });
  const raw = jobSummary.parts.find((part) => part.raw !== undefined).raw;
  assert.match(raw, /Status: \*\*failed\*\*/);
  assert.match(raw, /\| 0 \| 0 \| 0 \| 1 \| 2 \|/);
  assert.match(raw, /\*\*Failed\*\*\n\n- initial read failed: #43/);
});

function metadataLabelEdit(action, name, sender = { login: "maintainer", type: "User" }, base = "main") {
  return { repository, action, number: 42, label: { name }, sender,
    pull_request: { number: 42, base: { ref: base } } };
}

// A label edit may only add or remove single labels: every comment, evidence and reviewer
// operation fails the test if it is called.
function labelOnly(github) {
  for (const operation of ["getPolicyComment", "upsertPolicyComment", "listPullRequestCommits",
    "getContentAtRevision", "getUserIdentity", "listIssueComments", "requestReviewers"]) {
    github[operation] = async () => {
      github.forbidden.push(operation);
      throw new Error(`label edits must not call ${operation}`);
    };
  }
  return github;
}

async function settledLabelEditTarget() {
  const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43", baseBranch: "main" })] });
  await scanAndRepair(github);
  github.calls.length = 0;
  github.commentWrites.length = 0;
  github.mutations.length = 0;
  return labelOnly(github);
}

test("a human removing a derived metadata label gets it back without scanning other PRs", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"]]);
  assert.equal(summary.candidates, 1);
  assert.deepEqual(github.mutations, [{ operation: "addIssueLabel", number: 42, label: "size/M" }]);
  assert.equal(readsOf(github, "listOpenPullRequestNumbers"), 0);
  assert.ok(github.calls.every(({ key }) => !Number.isInteger(key) || key === 42));
  assert.ok(github.calls.filter((entry) => entry.operation === "getPullRequest").length >= 3,
    "a label edit write must repeat the live fence");
});

test("a human adding a metadata label that the PR does not derive has it removed", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).add("area/ci");
  await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("labeled", "area/ci") });
  assert.deepEqual(github.mutations, [{ operation: "removeIssueLabel", number: 42, label: "area/ci" }]);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired].sort());
});

test("a size repair on a ready PR keeps a manual work-in-progress block", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).add("Do-Not-Merge/Work-In-Progress");
  github.labels.get(42).delete("size/M");
  github.labels.get(42).add("size/XL");
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("labeled", "size/XL") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"]]);
  assert.deepEqual(github.mutations, [
    { operation: "addIssueLabel", number: 42, label: "size/M" },
    { operation: "removeIssueLabel", number: 42, label: "size/XL" },
  ]);
  assert.ok(github.labels.get(42).has("Do-Not-Merge/Work-In-Progress"));
});

test("a label edit on a draft PR without the work-in-progress label does not add it", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest({ draft: true })], labels: [...preserved, "kind/feature", "area/docs"] });
  await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(github.mutations, [{ operation: "addIssueLabel", number: 42, label: "size/M" }]);
  assert.equal(github.labels.get(42).has("do-not-merge/work-in-progress"), false);
});

test("the hourly scan still repairs the work-in-progress label in both directions", async () => {
  const github = fakeGitHub({ pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43", draft: true })],
    labelsByNumber: { 42: [...preserved, ...desired, "do-not-merge/work-in-progress"], 43: [...preserved, ...desired] } });
  await invoke(github);
  assert.deepEqual(github.mutations, [
    { operation: "removeIssueLabel", number: 42, label: "do-not-merge/work-in-progress" },
    { operation: "addIssueLabel", number: 43, label: "do-not-merge/work-in-progress" },
  ]);
});

test("a label edit that leaves derived labels intact writes nothing", async () => {
  const github = await settledLabelEditTarget();
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("labeled", "KIND/feature") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "unchanged"]]);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual(github.commentWrites, []);
});

for (const [name, prepare] of [
  ["missing", (github) => github.comments.delete(42)],
  ["stale", (github) => {
    const current = github.comments.get(42);
    github.comments.set(42, { ...current, body: current.body.replace("Head:", "Head (stale):") });
  }],
]) {
  test(`a label edit repairs labels and leaves a ${name} policy comment untouched`, async () => {
    const github = await settledLabelEditTarget();
    prepare(github);
    const before = JSON.stringify(github.comments.get(42) ?? null);
    github.labels.get(42).delete("kind/feature");
    const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "kind/feature") });
    assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"]]);
    assert.deepEqual(github.mutations, [{ operation: "addIssueLabel", number: 42, label: "kind/feature" }]);
    assert.deepEqual(github.commentWrites, []);
    assert.equal(JSON.stringify(github.comments.get(42) ?? null), before);
  });
}

test("a concurrent /approve between the label read and the mutation keeps its evidence and labels", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  github.labels.get(42).delete("area/docs");
  const state = serializePolicyState({ ...createEmptyState({ repository: "nvidia/k8s-test-infra", pullRequest: 42,
    policyDigest: "f".repeat(64), headOid: HEAD }), approvals: [] });
  const add = github.addIssueLabel.bind(github);
  let injected = false;
  github.addIssueLabel = async (number, label) => {
    if (!injected) {
      // The command and merge evaluator land after the fresh fence read and before this write.
      injected = true;
      const current = github.comments.get(42);
      github.comments.set(42, { ...current,
        body: current.body.replace("<!-- repo-automation-policy:v1 -->", `<!-- repo-automation-policy:v1 -->\n${state}`) });
      github.labels.get(42).add("approved");
      github.labels.get(42).add("lgtm");
    }
    return add(number, label);
  };
  const commentAfterApprove = () => JSON.stringify(github.comments.get(42));
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"]]);
  assert.deepEqual(github.mutations, [
    { operation: "addIssueLabel", number: 42, label: "area/docs" },
    { operation: "addIssueLabel", number: 42, label: "size/M" },
  ]);
  assert.ok(github.comments.get(42).body.includes(state), "command evidence must survive");
  assert.equal(commentAfterApprove(), JSON.stringify(github.comments.get(42)));
  assert.deepEqual(github.commentWrites, []);
  assert.deepEqual([...github.labels.get(42)].sort(), [...preserved, ...desired, "lgtm"].sort());
});

test("a label edit with matching labels reads the PR once and writes nothing", async () => {
  const github = await settledLabelEditTarget();
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "area/ci") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "unchanged"]]);
  assert.equal(readsOf(github, "getPullRequest"), 1);
  assert.deepEqual(github.mutations, []);
  assert.deepEqual(github.commentWrites, []);
});

test("a label edit after the trusted policy moved writes nothing", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M"),
    policyRevision: "9".repeat(40) });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "deferred"]]);
  assert.deepEqual(github.mutations, []);
});

test("a head change between the label read and the write defers without writes", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  const get = github.getPullRequest.bind(github);
  let reads = 0;
  github.getPullRequest = async (number) => {
    const value = await get(number);
    reads += 1;
    return reads > 1 ? { ...value, headOid: NEXT } : value;
  };
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "deferred"]]);
  assert.deepEqual(github.mutations, []);
});

test("a label edit defers without writes when the live base is no longer main", async () => {
  const github = labelOnly(fakeGitHub({ pullRequests: [pullRequest({ baseBranch: "release-1.2" })], labels: [...preserved] }));
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "deferred"]]);
  assert.deepEqual(github.mutations, []);
});

test("a label edit defers without writes when the base leaves main before the write", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  const get = github.getPullRequest.bind(github);
  let reads = 0;
  github.getPullRequest = async (number) => {
    const value = await get(number);
    reads += 1;
    return reads > 1 ? { ...value, baseBranch: "release-1.2" } : value;
  };
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "deferred"]]);
  assert.deepEqual(github.mutations, []);
});

// GitHub keeps one pending label edit run per PR, so a conflict label edit can replace a pending
// metadata label edit. Each run therefore repairs the metadata labels too.
test("a conflict label edit also repairs metadata labels, covering a replaced pending edit", async () => {
  const github = await settledLabelEditTarget();
  github.labels.get(42).delete("size/M");
  const summary = await invoke(github, { eventName: "pull_request_target", event: metadataLabelEdit("labeled", "Needs-Rebase") });
  assert.deepEqual(summary.results.map(({ prNumber, status }) => [prNumber, status]), [[42, "applied"]]);
  assert.deepEqual(github.mutations, [{ operation: "addIssueLabel", number: 42, label: "size/M" }]);
  assert.deepEqual(github.commentWrites, []);
});

test("a comment repair job is not a label edit route and a label edit cannot name another PR", async () => {
  const github = await settledLabelEditTarget();
  await noWrite(github, { eventName: "pull_request_target", event: metadataLabelEdit("unlabeled", "size/M"),
    prNumber: "43", expectedFailure: /comment repair pull request is invalid/ });
  assert.deepEqual(github.calls, []);
});

for (const [name, event] of [
  ["a bot", metadataLabelEdit("unlabeled", "size/M", { login: "dependabot[bot]", type: "Bot" })],
  ["an organization sender", metadataLabelEdit("unlabeled", "size/M", { login: "NVIDIA", type: "Organization" })],
  ["an approval label", metadataLabelEdit("unlabeled", "approved")],
  ["an LGTM label", metadataLabelEdit("labeled", "lgtm")],
  ["a hold label", metadataLabelEdit("labeled", "do-not-merge/hold")],
  ["a needs-approval label", metadataLabelEdit("unlabeled", "do-not-merge/needs-approval")],
  ["an added work-in-progress label", metadataLabelEdit("labeled", "do-not-merge/work-in-progress")],
  ["a removed work-in-progress label", metadataLabelEdit("unlabeled", "Do-Not-Merge/Work-In-Progress")],
  ["a custom label", metadataLabelEdit("labeled", "maintainer/custom")],
  ["a non-main base", metadataLabelEdit("unlabeled", "size/M", undefined, "release-1.2")],
]) {
  test(`a label edit by or for ${name} cannot run metadata labels`, async () => {
    const github = await settledLabelEditTarget();
    github.labels.get(42).delete("size/M");
    await noWrite(github, { eventName: "pull_request_target", event, expectedFailure: /event route/ });
    assert.deepEqual(github.calls, []);
  });
}

for (const [phase, options, repairs] of [
  ["initial read", { failure: { operation: "listPullRequestFiles", key: 43 } }, []],
  ["label mutation", { mutationFailure: 43 }, [42]],
]) {
  test(`a later ${phase} failure publishes only eligible comment repairs`, async () => {
    const github = fakeGitHub({
      pullRequests: [pullRequest(), pullRequest({ number: 43, nodeId: "PR_43" })],
      labelsByNumber: { 42: desired },
      ...options,
    });
    const outputs = new Map();
    await assert.rejects(invoke(github, { outputs }), new RegExp(`${phase} failed for PR 43`));
    assert.deepEqual(JSON.parse(outputs.get("comment-repairs")), repairs);
    const summary = JSON.parse(outputs.get("summary"));
    assert.deepEqual(summary.commentRepairs, repairs);
    assert.equal(summary.results[0].comment, repairs.length ? "repair queued" : undefined);
    assert.deepEqual(github.commentWrites, []);
    if (phase === "initial read") assert.deepEqual(github.mutations, []);
  });
}
