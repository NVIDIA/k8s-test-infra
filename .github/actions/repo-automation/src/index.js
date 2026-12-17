"use strict";

const { Buffer } = require("node:buffer");
const path = require("node:path");
const { loadConfig } = require("./config.js");
const { createGitHubClient } = require("./github-client.js");
const { validateScanDispatch, createScanReportCollector } = require("./label-scan-report.js");
const { runCommand } = require("./modes/command.js");
const { runConflictLabels } = require("./modes/conflict-labels.js");
const { syncLabels } = require("./modes/label-sync.js");
const { runMergeEvaluate } = require("./modes/merge-evaluate.js");
const { runMetadata } = require("./modes/metadata.js");
const { runMetadataLabels } = require("./modes/metadata-labels.js");
const { MAX_SUMMARY_BYTES } = require("./limits.js");

function serializeSummary(summary) {
  const serialized = JSON.stringify(summary);
  if (Buffer.byteLength(serialized, "utf8") > MAX_SUMMARY_BYTES) {
    throw new TypeError(`summary must not exceed ${MAX_SUMMARY_BYTES} bytes`);
  }
  return serialized;
}

function controlWorkspace(workspace, value) {
  if (typeof workspace !== "string" || !path.isAbsolute(workspace)) {
    throw new TypeError("invalid workspace for trusted control files");
  }
  if (value === "") return workspace;
  if (value !== "control") throw new TypeError("invalid trusted control directory");
  return path.join(workspace, "control");
}

const SCAN_MODES = new Set(["conflict-labels", "metadata-labels"]);
const FINAL_STATUSES = ["applied", "unchanged", "planned", "deferred", "failed"];
const MAX_LISTED_NUMBERS = 30;

function markdownText(value) {
  return String(value).replace(/[\\`*_[\]<>|]/g, (character) => `\\${character}`);
}

function numberList(numbers) {
  const shown = numbers.slice(0, MAX_LISTED_NUMBERS).map((number) => `#${number}`).join(", ");
  return numbers.length > MAX_LISTED_NUMBERS ? `${shown} and ${numbers.length - MAX_LISTED_NUMBERS} more` : shown;
}

function groupedReasons(results, status) {
  const groups = new Map();
  for (const result of results.filter((entry) => entry?.status === status)) {
    const reason = typeof result.reason === "string" ? result.reason : "no reason recorded";
    groups.set(reason, [...(groups.get(reason) ?? []), result.prNumber]);
  }
  return [...groups].map(([reason, numbers]) => `- ${markdownText(reason)}: ${numberList(numbers)}`);
}

// A short human overview for scans; the exact JSON stays below it as the machine-readable record.
function scanOverview(summary, { eventName, durationMs, requests }) {
  const results = Array.isArray(summary?.results) ? summary.results : [];
  const counts = Object.fromEntries(FINAL_STATUSES.map((status) => [status,
    results.filter((result) => result?.status === status).length]));
  // Outside a dry run, a planned or pending request was never written: the scan stopped first.
  const settled = FINAL_STATUSES.filter((status) => status !== "planned" || summary?.dryRun === true)
    .reduce((total, status) => total + counts[status], 0);
  const candidates = Number.isSafeInteger(summary?.candidates) ? summary.candidates : null;
  const scope = summary?.scope;
  const single = { "label-edit": "label edit of", "pull-request": "pull request event for",
    "comment-repair": "policy comment repair of" }[summary?.target];
  let coverage;
  if (single !== undefined) {
    coverage = `${single} ${results.map((result) => `#${result?.prNumber}`).join(", ") || "no PR"} only`;
  } else if (scope?.decision === "skipped") {
    coverage = `skipped: ${scope.reason}`;
  } else {
    coverage = candidates === null ? "full scan; candidate list not read" : `full scan of ${candidates} open PRs`;
    if (scope?.decision === "full") coverage += ` (${scope.reason})`;
  }
  if (typeof scope?.baseline === "string") coverage += `; baseline ${scope.baseline.slice(0, 12)}`;
  const lines = [
    `Status: **${markdownText(summary?.status ?? "unknown")}**. Trigger: ${markdownText(eventName ?? "unknown")}. `
      + `Coverage: ${markdownText(coverage)}.`,
    `Duration: ${(durationMs / 1000).toFixed(1)} s. API requests: ${requests ?? "not measured"}.`,
    "",
    "| Applied | Unchanged | Deferred | Failed | Not processed |",
    "| ---: | ---: | ---: | ---: | ---: |",
    `| ${counts.applied} | ${counts.unchanged} | ${counts.deferred} | ${counts.failed} | `
      + `${candidates === null ? results.length - settled : candidates - settled} |`,
  ];
  if (summary?.dryRun === true) lines.push("", `Planned without writes (dry run): ${counts.planned}.`);
  if (Array.isArray(summary?.commentRepairs) && summary.commentRepairs.length > 0) {
    lines.push("", `Policy comment repairs queued in per-PR jobs: ${numberList(summary.commentRepairs)}.`);
  }
  if (Array.isArray(scope?.changedInputs) && scope.changedInputs.length > 0) {
    lines.push("", `Changed shared inputs: ${scope.changedInputs.map(markdownText).join(", ")}.`);
  }
  for (const status of ["deferred", "failed"]) {
    const reasons = groupedReasons(results, status);
    if (reasons.length > 0) lines.push("", `**${status === "deferred" ? "Deferred" : "Failed"}**`, "", ...reasons);
  }
  return `${lines.join("\n")}\n`;
}

async function publishJobSummary(core, mode, summary, metrics) {
  const serialized = serializeSummary(summary);
  if (SCAN_MODES.has(mode)) {
    core.info?.(`Repository automation ${mode}: ${serialized}`);
    core.info?.(`Repository automation ${mode} metrics: ${JSON.stringify({
      durationMs: metrics.durationMs, apiRequests: metrics.requests,
    })}`);
  }
  if (core.summary?.addHeading === undefined) return;
  let builder = core.summary.addHeading(`Repository automation: ${mode}`, 2);
  if (SCAN_MODES.has(mode) && typeof builder.addRaw === "function") {
    builder = builder.addRaw(scanOverview(summary, metrics), true);
  }
  await builder.addCodeBlock(serialized, "json").write();
}

// The workflow starts one comment repair job per listed PR, even after a later scan failure.
function setCommentRepairs(core, summary) {
  if (Array.isArray(summary?.commentRepairs)) core.setOutput("comment-repairs", JSON.stringify(summary.commentRepairs));
}

async function run(dependencies) {
  const { core } = dependencies;
  const mode = core.getInput("mode", { required: true });
  if (!["label-sync", "metadata", "metadata-labels", "conflict-labels", "command", "merge-evaluate", "policy-labels"].includes(mode)) {
    throw new Error(`Unsupported mode: ${mode}`);
  }

  const {
    octokit,
    owner,
    repo,
    workspace = process.env.GITHUB_WORKSPACE,
  } = dependencies;
  const client = dependencies.githubClient ?? createGitHubClient(octokit, owner, repo);
  const now = dependencies.now ?? Date.now;
  const startedAt = now();
  const metrics = () => ({ eventName: dependencies.eventName, durationMs: now() - startedAt,
    requests: typeof client.requestCount === "function" ? client.requestCount() : null });
  const dryRun = core.getBooleanInput("dry-run");
  let reportCollector;
  if (mode === "conflict-labels" || mode === "metadata-labels") {
    const requestId = core.getInput("request-id");
    const workflowCommitSha = core.getInput("workflow-commit-sha");
    if (dependencies.eventName === "workflow_dispatch" || requestId !== "" || workflowCommitSha !== "") {
      const context = validateScanDispatch({ ...dependencies, requestId, workflowCommitSha });
      reportCollector = createScanReportCollector(context, mode, dryRun, workspace);
    }
  }
  const prNumber = core.getInput("pr-number");
  const controlDirectoryInput = core.getInput("control-directory");
  const trustedWorkspace = controlWorkspace(workspace, controlDirectoryInput);
  let config;
  if (mode === "conflict-labels") {
    config = undefined;
  } else if (mode === "metadata" || mode === "metadata-labels") {
    try {
      config = loadConfig(trustedWorkspace);
    } catch {
      config = undefined;
    }
  } else {
    config = loadConfig(trustedWorkspace);
  }
  let summary;
  try {
    switch (mode) {
      case "metadata-labels":
        summary = await runMetadataLabels({
          event: dependencies.event,
          eventName: dependencies.eventName,
          github: client,
          config,
          dryRun,
          policyRevision: core.getInput("policy-revision"),
          reportCollector,
          prNumber,
          now,
        });
        break;
      case "conflict-labels":
        summary = await runConflictLabels({
          event: dependencies.event,
          eventName: dependencies.eventName,
          github: client,
          dryRun,
          reportCollector,
        });
        break;
      case "label-sync":
        summary = await syncLabels({
          github: client,
          declaredLabels: config.labels.labels,
          dryRun,
        });
        break;
      case "metadata":
        summary = await runMetadata({
          event: dependencies.event,
          github: client,
          config,
          dryRun,
        });
        break;
      case "command":
        summary = await runCommand({
          event: dependencies.event,
          github: client,
          config,
          dryRun,
        });
        break;
      case "merge-evaluate":
      case "policy-labels":
        summary = await runMergeEvaluate({
          event: dependencies.event,
          eventName: dependencies.eventName,
          github: client,
          config,
          dryRun,
          prNumber,
          policyRevision: core.getInput("policy-revision"),
          labelsOnly: mode === "policy-labels",
        });
        break;
      default:
        throw new Error(`Unsupported mode: ${mode}`);
    }
  } catch (error) {
    await reportCollector?.write();
    if (error?.summary !== undefined) {
      setCommentRepairs(core, error.summary);
      core.setOutput("summary", serializeSummary(error.summary));
      await publishJobSummary(core, mode, error.summary, metrics());
    }
    throw error;
  }
  await reportCollector?.write();
  if (typeof summary?.warning === "string") core.warning?.(summary.warning);
  setCommentRepairs(core, summary);
  core.setOutput("summary", serializeSummary(summary));
  await publishJobSummary(core, mode, summary, metrics());
  return summary;
}

async function executeAction() {
  const [core, github] = await Promise.all([
    import(/* webpackMode: "eager" */ "@actions/core"),
    import(/* webpackMode: "eager" */ "@actions/github"),
  ]);

  try {
    const { owner, repo } = github.context.repo;
    const octokit = github.getOctokit(process.env.GITHUB_TOKEN);
    await run({
      core,
      octokit,
      owner,
      repo,
      event: github.context.payload,
      eventName: github.context.eventName,
      ref: github.context.ref,
      repositoryId: process.env.GITHUB_REPOSITORY_ID,
      workflowSha: process.env.GITHUB_WORKFLOW_SHA,
    });
  } catch (error) {
    core.setFailed(error instanceof Error ? error.message : String(error));
  }
}

if (require.main === module) {
  executeAction();
}

module.exports = { run, serializeSummary };
