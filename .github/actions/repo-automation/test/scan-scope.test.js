// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

"use strict";

const assert = require("node:assert/strict");
const test = require("node:test");
const { pushScanScope, sharedInput, MAX_BASELINE_AGE_MS } = require("../src/scan-scope.js");

const BASELINE = "b".repeat(40);
const TIP = "c".repeat(40);
const NOW = Date.parse("2026-12-15T12:00:00Z");
const identity = { owner: "nvidia", repo: "k8s-test-infra", numbers: null, branch: "main" };

function scheduledRun(overrides = {}) {
  return { id: 7, event: "schedule", status: "completed", conclusion: "success", headBranch: "main",
    headSha: BASELINE, path: ".github/workflows/pr-metadata.yml", repository: "nvidia/k8s-test-infra",
    createdAt: new Date(NOW - 20 * 60_000).toISOString(), ...overrides };
}

function github({ runs = [scheduledRun()], comparison = {}, files = [{ path: "pkg/a.go", status: "modified" }] } = {}) {
  const calls = [];
  return {
    calls,
    async listSuccessfulWorkflowRuns(...args) { calls.push(["runs", ...args]); return runs; },
    async compareCommits(...args) {
      calls.push(["compare", ...args]);
      return { status: "ahead", aheadBy: 3, behindBy: 0, files, ...comparison };
    },
  };
}

async function scope(client) {
  return pushScanScope({ github: client, identity, policyRevision: TIP, now: () => NOW });
}

test("an ordinary push since the last scheduled scan skips the metadata scan", async () => {
  const client = github({ files: [
    { path: "pkg/a.go", status: "modified" },
    { path: "docs/owners.md", status: "added" },
    { path: "deployments/OWNERS.md", status: "modified" },
  ] });
  assert.deepEqual(await scope(client), { decision: "skipped",
    reason: "no shared policy, OWNERS, alias or automation input changed since the last full scan",
    baseline: BASELINE });
  // The range starts at the last full scan, not at the push's before SHA, so every commit since is covered.
  assert.deepEqual(client.calls, [["runs", "pr-metadata.yml", "schedule", "main"], ["compare", BASELINE, TIP]]);
});

for (const path of [
  ".github/repo-automation/policy.yml",
  ".github/repo-automation/areas.yml",
  ".github/repo-automation/labels.yml",
  "OWNERS",
  "deployments/nvml-mock/OWNERS",
  "OWNERS_ALIASES",
  ".github/actions/repo-automation/src/modes/metadata-labels.js",
  ".github/actions/repo-automation/dist/index.js",
  ".github/workflows/pr-metadata.yml",
]) {
  test(`a change to ${path} since the last full scan requires a full scan`, async () => {
    const result = await scope(github({ files: [{ path: "pkg/a.go", status: "modified" }, { path, status: "modified" }] }));
    assert.equal(result.decision, "full");
    assert.match(result.reason, /shared .* changed/);
    assert.deepEqual(result.changedInputs, [path]);
    assert.equal(result.baseline, BASELINE);
  });
}

test("a rename away from a shared input requires a full scan", async () => {
  const result = await scope(github({ files: [
    { path: "docs/retired-policy.yml", previousPath: ".github/repo-automation/policy.yml", status: "renamed" },
  ] }));
  assert.equal(result.decision, "full");
  assert.deepEqual(result.changedInputs, [".github/repo-automation/policy.yml"]);
});

test("a rename into a shared input requires a full scan", async () => {
  const result = await scope(github({ files: [
    { path: "pkg/OWNERS", previousPath: "pkg/OWNERS.draft", status: "renamed" },
  ] }));
  assert.deepEqual(result.changedInputs, ["pkg/OWNERS"]);
});

for (const [name, options] of [
  ["a rename without its previous path", { files: [{ path: "pkg/b.go", status: "renamed" }] }],
  ["a copy without its source path", { files: [{ path: "pkg/b.go", status: "copied" }] }],
  ["a file without a path", { files: [{ path: null, status: "modified" }] }],
  ["a missing file list", { files: null }],
  ["a file list at the 300-file compare limit", {
    files: Array.from({ length: 300 }, (_, index) => ({ path: `pkg/f${index}.go`, status: "modified" })),
  }],
]) {
  test(`${name} falls back to a full scan`, async () => {
    const result = await scope(github(options));
    assert.equal(result.decision, "full");
    assert.equal(result.reason, "change list since the last full scan is incomplete");
  });
}

for (const comparison of [{ status: "diverged", behindBy: 2 }, { status: "behind", behindBy: 1 },
  { status: "ahead", behindBy: 1 }, { status: "ahead", behindBy: null }, { status: null }]) {
  test(`compare status ${JSON.stringify(comparison)} falls back to a full scan`, async () => {
    const result = await scope(github({ comparison }));
    assert.equal(result.decision, "full");
    assert.equal(result.reason, "trusted revision does not descend from the last full scan");
  });
}

test("an identical trusted revision skips the scan", async () => {
  const result = await scope(github({ comparison: { status: "identical", aheadBy: 0 }, files: [] }));
  assert.equal(result.decision, "skipped");
});

test("without a successful scheduled scan, a push scans everything", async () => {
  const client = github({ runs: [] });
  assert.deepEqual(await scope(client), { decision: "full", reason: "no successful scheduled full scan found" });
  assert.equal(client.calls.some(([name]) => name === "compare"), false);
});

for (const [name, createdAt] of [
  ["older than two hours", new Date(NOW - MAX_BASELINE_AGE_MS - 1).toISOString()],
  ["in the future", new Date(NOW + 60_000).toISOString()],
]) {
  test(`a scheduled scan ${name} is not a baseline`, async () => {
    const result = await scope(github({ runs: [scheduledRun({ createdAt })] }));
    assert.equal(result.decision, "full");
    assert.equal(result.reason, "last successful scheduled full scan is older than 2 hours");
  });
}

test("only a successful scheduled run of this workflow on this branch and repository is a baseline", async () => {
  const newer = new Date(NOW - 5 * 60_000).toISOString();
  const newest = "e".repeat(40);
  const client = github({ runs: [
    scheduledRun({ headSha: "1".repeat(40), createdAt: newer, event: "push" }),
    scheduledRun({ headSha: "2".repeat(40), createdAt: newer, conclusion: "failure" }),
    scheduledRun({ headSha: "3".repeat(40), createdAt: newer, status: "in_progress" }),
    scheduledRun({ headSha: "4".repeat(40), createdAt: newer, headBranch: "release" }),
    scheduledRun({ headSha: "5".repeat(40), createdAt: newer, path: ".github/workflows/other.yml" }),
    scheduledRun({ headSha: "6".repeat(40), createdAt: newer, repository: "fork/k8s-test-infra" }),
    scheduledRun({ headSha: "0".repeat(40), createdAt: newer }),
    scheduledRun({ headSha: "not-a-sha", createdAt: newer }),
    scheduledRun({ headSha: newest, createdAt: new Date(NOW - 10 * 60_000).toISOString(),
      path: ".github/workflows/pr-metadata.yml@refs/heads/main" }),
    scheduledRun(),
  ] });
  const result = await scope(client);
  assert.equal(result.baseline, newest);
  assert.deepEqual(client.calls.at(-1), ["compare", newest, TIP]);
});

test("shared inputs are exact paths or directories, not look-alikes", () => {
  for (const path of ["OWNERS", "a/b/OWNERS", "OWNERS_ALIASES", ".github/repo-automation/x.yml",
    ".github/actions/repo-automation/package.json", ".github/workflows/pr-metadata.yml"]) {
    assert.equal(sharedInput(path), true, path);
  }
  for (const path of ["OWNERS.md", "docs/OWNERS_GUIDE.md", "a/OWNERS_ALIASES", ".github/repo-automation",
    ".github/actions/repo-automation-old/x.js", ".github/workflows/merge-evaluate.yml", "xOWNERS"]) {
    assert.equal(sharedInput(path), false, path);
  }
});
