// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION
"use strict";

const fs = require("node:fs");
const path = require("node:path");
const YAML = require("yaml");
const { loadConfig } = require("../../src/config.js");

const REPOSITORY_ROOT = path.resolve(__dirname, "../../../../..");

// Every path pattern that decides an area label, a required workflow, or a
// required workflow's pull_request trigger. Trigger patterns are included
// because the merge-ci contract test matches them with the same library to
// stand in for GitHub's path filter.
function configuredPatterns() {
  const config = loadConfig(REPOSITORY_ROOT);
  const patterns = new Set(config.areas.areas.flatMap((rule) => rule.paths));
  for (const workflow of config.policy.merge.requiredCI.workflows) {
    for (const pattern of workflow.files || []) patterns.add(pattern);
    const definition = YAML.parse(fs.readFileSync(path.join(REPOSITORY_ROOT, workflow.path), "utf8"));
    for (const pattern of definition.on.pull_request.paths || []) patterns.add(pattern);
  }
  return [...patterns].sort();
}

function flipCase(value) {
  return value.toUpperCase() === value ? value.toLowerCase() : value.toUpperCase();
}

// Expected results follow from the pattern text, not from the matcher: a
// pattern is anchored at the repository root and case-sensitive, `*` stays
// within one path segment and matches a leading dot, and `dir/**` covers every
// file below dir, dot entries included. A matcher change that moves any of
// these fails the callers' tests instead of silently relabeling pull requests
// or changing which workflows merge waits for. Returns [changedPath, matches]
// pairs, or null for a pattern shape that has no pinned expectations yet.
function probes(pattern) {
  const tree = /^([\w.-]+(?:\/[\w.-]+)*)\/\*\*$/.exec(pattern);
  if (tree) {
    const dir = tree[1];
    return [
      [`${dir}/file.txt`, true],
      [`${dir}/nested/deeper/file.txt`, true],
      [`${dir}/.hidden/.file`, true],
      [`${dir}-sibling/file.txt`, false],
      [`outer/${dir}/file.txt`, false],
      [`${flipCase(dir)}/file.txt`, false],
    ];
  }
  const rootSuffix = /^\*(\.\w+)$/.exec(pattern);
  if (rootSuffix) {
    const suffix = rootSuffix[1];
    return [
      [`README${suffix}`, true],
      [`.hidden${suffix}`, true],
      [`docs/README${suffix}`, false],
      [`README${flipCase(suffix)}`, false],
      [`README${suffix}.bak`, false],
    ];
  }
  if (/^[\w.-]+(?:\/[\w.-]+)*$/.test(pattern)) {
    const cases = [
      [pattern, true],
      [`${pattern}.bak`, false],
      [`outer/${pattern}`, false],
      [flipCase(pattern), false],
    ];
    const dot = pattern.lastIndexOf(".");
    if (dot > 0) cases.push([`${pattern.slice(0, dot)}x${pattern.slice(dot + 1)}`, false]);
    return cases;
  }
  return null;
}

module.exports = { configuredPatterns, probes };
