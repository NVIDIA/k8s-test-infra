// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

"use strict";

// Decides whether a push to the scanned branch needs the full metadata label scan.
// Labels and the policy comment derive from each pull request plus these shared inputs
// at the trusted revision. A push that leaves them unchanged cannot change a result:
// head, title and draft changes arrive as PR events, and the hourly scan still covers
// everything else, including PRs that an earlier scan deferred.

const SCAN_WORKFLOW_FILE = "pr-metadata.yml";
const SCAN_WORKFLOW_PATH = `.github/workflows/${SCAN_WORKFLOW_FILE}`;
// The hourly scan is the baseline. Older evidence means scheduled scans stopped succeeding,
// so the push scans everything instead of relying on them.
const MAX_BASELINE_AGE_MS = 2 * 60 * 60 * 1000;
// GitHub's compare API lists at most 300 changed files; a list that reaches it may be incomplete.
const MAX_COMPARE_FILES = 300;
const MAX_REPORTED_INPUTS = 20;
const OID = /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/;

function sharedInput(path) {
  return path === "OWNERS" || path.endsWith("/OWNERS") || path === "OWNERS_ALIASES"
    || path.startsWith(".github/repo-automation/")
    || path.startsWith(".github/actions/repo-automation/")
    || path === SCAN_WORKFLOW_PATH;
}

function validOid(value) {
  return typeof value === "string" && OID.test(value) && !/^0+$/.test(value);
}

function full(reason, details = {}) {
  return { decision: "full", reason, ...details };
}

function latestBaseline(runs, branch, repository) {
  if (!Array.isArray(runs)) return null;
  const candidates = runs.filter((run) => run?.event === "schedule" && run.status === "completed"
    && run.conclusion === "success" && run.headBranch === branch && validOid(run.headSha)
    && typeof run.path === "string" && run.path.split("@")[0] === SCAN_WORKFLOW_PATH
    && run.repository === repository && Number.isFinite(Date.parse(run.createdAt)));
  candidates.sort((left, right) => Date.parse(right.createdAt) - Date.parse(left.createdAt));
  return candidates[0] ?? null;
}

async function pushScanScope({ github, identity, policyRevision, now = Date.now }) {
  const repository = `${identity.owner}/${identity.repo}`;
  const baseline = latestBaseline(
    await github.listSuccessfulWorkflowRuns(SCAN_WORKFLOW_FILE, "schedule", identity.branch),
    identity.branch, repository);
  if (baseline === null) return full("no successful scheduled full scan found");
  const ageMs = now() - Date.parse(baseline.createdAt);
  if (!(ageMs >= 0 && ageMs <= MAX_BASELINE_AGE_MS)) {
    return full("last successful scheduled full scan is older than 2 hours", { baseline: baseline.headSha });
  }
  const comparison = await github.compareCommits(baseline.headSha, policyRevision);
  const files = comparison?.files;
  if (!["ahead", "identical"].includes(comparison?.status) || comparison.behindBy !== 0) {
    return full("trusted revision does not descend from the last full scan", { baseline: baseline.headSha });
  }
  if (!Array.isArray(files) || files.length >= MAX_COMPARE_FILES
    || files.some((file) => typeof file?.path !== "string"
      || (["renamed", "copied"].includes(file.status) && typeof file.previousPath !== "string"))) {
    return full("change list since the last full scan is incomplete", { baseline: baseline.headSha });
  }
  const changed = [...new Set(files.flatMap((file) => [file.path, file.previousPath])
    .filter((path) => typeof path === "string" && sharedInput(path)))].sort();
  if (changed.length > 0) {
    return full("shared policy, OWNERS, alias or automation inputs changed since the last full scan", {
      baseline: baseline.headSha, changedInputs: changed.slice(0, MAX_REPORTED_INPUTS),
    });
  }
  return { decision: "skipped",
    reason: "no shared policy, OWNERS, alias or automation input changed since the last full scan",
    baseline: baseline.headSha };
}

module.exports = { pushScanScope, sharedInput, MAX_BASELINE_AGE_MS, SCAN_WORKFLOW_FILE };
