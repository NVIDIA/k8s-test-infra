// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION

"use strict";

// Commands, PR metadata and scheduled comment repairs all rewrite one policy comment. GitHub runs
// them one at a time in the PR's shared concurrency group, and the scheduled scan itself writes
// no comment. These tests replay both orders of a command and a repair on one fake PR.

const assert = require("node:assert/strict");
const path = require("node:path");
const test = require("node:test");
const { createGitHubClient } = require("../src/github-client.js");
const { loadConfig } = require("../src/config.js");
const { parsePolicyState } = require("../src/commands/state.js");
const { runCommand } = require("../src/modes/command.js");
const { runMetadataLabels } = require("../src/modes/metadata-labels.js");
const { POLICY_COMMENT_MARKER, parseMetadataHeadEvidence } = require("../src/policy-comment.js");
const { createFakeGitHub } = require("./helpers/fake-github.js");

const config = loadConfig(path.resolve(__dirname, "../../../.."));
const HEAD = "a".repeat(40);
const POLICY = "b".repeat(40);
const OLD_HEAD = "c".repeat(40);
const forcePush = (afterOid, createdAt) => ({ type: "HeadRefForcePushedEvent", createdAt, afterOid });
const repository = { name: "k8s-test-infra", full_name: "NVIDIA/k8s-test-infra", owner: { login: "NVIDIA" } };
const schedule = { repository, schedule: "17 * * * *" };
const labels = ["area/docs", "kind/feature", "size/XS"];

function human(login) {
  return { login, type: "User", resolved: true, deleted: false };
}

function state(overrides = {}) {
  return {
    pullRequest: { number: 42, nodeId: "PR_42", state: "open", title: "feat: refresh metadata", body: "",
      draft: false, author: "contributor", headOid: HEAD, baseBranch: "main",
      baseRepository: { owner: "nvidia", repo: "k8s-test-infra" } },
    labels,
    branches: { main: POLICY },
    defaultBranchRevision: POLICY,
    files: [{ path: "docs/guide.md", additions: 1, deletions: 0, status: "modified" }],
    commits: [{ sha: HEAD, author: { login: "contributor" }, parents: [{ sha: POLICY }],
      commit: { author: { name: "Contributor", email: "contributor@example.com" },
        message: "feat: refresh metadata\n\nSigned-off-by: Contributor <contributor@example.com>" } }],
    contents: { "/OWNERS": "reviewers: [alice]\napprovers: [bob]\n", "/OWNERS_ALIASES": "aliases: {}\n" },
    users: { alice: human("alice"), bob: human("bob"), contributor: human("contributor") },
    collaboratorAccess: Object.fromEntries(["alice", "bob", "contributor"]
      .map((login) => [login, { liveCollaborator: false, permission: "none" }])),
    headReset: null,
    reviews: [],
    issueComments: [],
    comments: [],
    ...overrides,
  };
}

// A stale comment from an earlier head, as the hourly scan finds it after a missed PR event.
function staleComment() {
  return { id: 77, body: `${POLICY_COMMENT_MARKER}\n<!-- repo-automation-metadata-head:v1 {"headOid":"${OLD_HEAD}"} -->\n` };
}

const COMMANDS = [
  ["/approve", "bob", (value) => value.approvals.length === 1 && value.approvals[0].actor === "bob"],
  ["/lgtm", "alice", (value) => value.lgtms.length === 1 && value.lgtms[0].actor === "alice"],
  ["/hold", "alice", (value) => value.hold?.actor === "alice"],
];

// The command comment exists from the start; scans never read issue comments.
function commandComment(id, body, author) {
  return { id, issueNumber: 42, body, author, authorType: "User", edited: false, createdAt: "2026-12-15T11:59:00.000Z" };
}

function command(github, id, body, author) {
  return runCommand({ event: { action: "created", repository, issue: { number: 42, pull_request: { url: "x" } },
    comment: { id, body, user: { login: author } } }, github, config, dryRun: false,
  now: () => "2026-12-15T12:00:00.000Z" });
}

function scan(github, prNumber) {
  return runMetadataLabels({ event: schedule, eventName: "schedule", github, config, dryRun: false,
    policyRevision: POLICY, prNumber });
}

function policy(github) {
  const comments = github.metadataSnapshot().comments.filter((comment) => comment.body.includes(POLICY_COMMENT_MARKER));
  assert.equal(comments.length, 1);
  return { body: comments[0].body, state: parsePolicyState(comments[0].body) };
}

for (const [text, author, recorded] of COMMANDS) {
  test(`${text} before a comment repair keeps its command state and gains current evidence`, async () => {
    const github = createFakeGitHub(state({ comments: [staleComment()], issueComments: [commandComment(100, text, author)],
      headReset: forcePush(HEAD, "2026-12-15T11:30:00Z") }));
    const queued = await scan(github);
    assert.deepEqual(queued.commentRepairs, [42]);
    assert.equal(github.calls.upsertPolicyComment.length, 0, "the scan itself never writes the comment");
    const result = await command(github, 100, text, author);
    assert.equal(result.status, "complete");
    const afterCommand = policy(github).state;
    assert.ok(recorded(afterCommand));
    const repair = await scan(github, "42");
    assert.equal(repair.results[0].status, "applied");
    const after = policy(github);
    assert.equal(parseMetadataHeadEvidence(after.body), HEAD);
    assert.deepEqual(after.state, afterCommand);
  });

  test(`${text} after a comment repair keeps the repaired evidence`, async () => {
    const github = createFakeGitHub(state({ comments: [staleComment()], issueComments: [commandComment(100, text, author)] }));
    await scan(github);
    github.setPolicyWriteTime("2026-12-15T11:58:00Z");
    await scan(github, "42");
    github.setPolicyWriteTime("2026-12-15T12:00:00Z");
    assert.equal(parseMetadataHeadEvidence(policy(github).body), HEAD);
    const result = await command(github, 100, text, author);
    assert.equal(result.status, "complete");
    const after = policy(github);
    assert.ok(recorded(after.state));
    assert.equal(parseMetadataHeadEvidence(after.body), HEAD);
    // The command summary is not metadata evidence: a later hourly scan queues no repair, and a
    // repair job for this PR leaves the comment and its command summary alone.
    assert.deepEqual((await scan(github)).commentRepairs, []);
    const writes = github.calls.upsertPolicyComment.length;
    assert.equal((await scan(github, "42")).results[0].status, "unchanged");
    assert.equal(github.calls.upsertPolicyComment.length, writes);
    assert.equal(policy(github).body, after.body);
  });

  test(`${text} landing while the scheduled scan writes labels is never overwritten by the scan`, async () => {
    const github = createFakeGitHub(state({ labels: ["area/docs", "kind/feature"], comments: [staleComment()],
      headReset: forcePush(HEAD, "2026-12-15T11:30:00Z"), issueComments: [commandComment(100, text, author)] }));
    const add = github.addIssueLabel.bind(github);
    let injected;
    github.addIssueLabel = async (number, label) => {
      // The command runs in its own group after the scan planned this PR and before the label write.
      injected ??= await command(github, 100, text, author);
      return add(number, label);
    };
    const summary = await scan(github);
    assert.equal(injected.status, "complete");
    assert.deepEqual(summary.commentRepairs, [42]);
    assert.ok(recorded(policy(github).state), "the scan must not replace the command state");
    assert.equal(github.calls.upsertPolicyComment.length, 1, "only the command wrote the comment");
    await scan(github, "42");
    assert.ok(recorded(policy(github).state));
    assert.equal(parseMetadataHeadEvidence(policy(github).body), HEAD);
  });
}

for (const [text, author] of [["/approve", "bob"], ["/lgtm", "alice"]]) {
  for (const [order, written, proven] of [
    ["before", "2026-12-15T11:58:00Z", true],
    ["after", "2026-12-15T11:59:30Z", false],
  ]) {
    test(`a missing policy comment created ${order} ${text} ${proven ? "proves" : "cannot prove"} the head`, async () => {
      const github = createFakeGitHub(state({ issueComments: [commandComment(100, text, author)] }));
      assert.deepEqual((await scan(github)).commentRepairs, [42]);
      assert.equal(github.metadataSnapshot().comments.length, 0);
      github.setPolicyWriteTime(written);
      await scan(github, "42");
      assert.equal(parseMetadataHeadEvidence(policy(github).body), HEAD);
      github.setPolicyWriteTime("2026-12-15T12:00:00Z");
      const result = await command(github, 100, text, author);
      assert.deepEqual(rejected(result), proven ? [] : [[100, "stale-head-evidence"]]);
      assert.deepEqual(evidence(github), proven ? [[author, HEAD]] : []);
      assert.equal(parseMetadataHeadEvidence(policy(github).body), HEAD);
    });
  }
}

// With queue: max, GitHub keeps every pending command run (up to 100) and starts them in the order
// they began waiting, which it does not guarantee to match comment order.
// No head reset: the head is proven only by the policy comment that PR metadata wrote at 11:00.
// The first run rewrites the comment at 12:00, after both comments were written.
for (const [first, second] of [[["/approve", "bob"], ["/lgtm", "alice"]], [["/lgtm", "alice"], ["/approve", "bob"]]]) {
  test(`pending ${first[0]} and ${second[0]} runs that keep their queue order both apply`, async () => {
    const github = onHead(HEAD, { body: metadataBody(HEAD), updatedAt: "2026-12-15T11:00:00Z", reset: null,
      comments: [{ ...commandComment(100, ...first), createdAt: "2026-12-15T11:58:00Z" },
        { ...commandComment(101, ...second), createdAt: "2026-12-15T11:59:00Z" }] });
    assert.deepEqual(rejected(await command(github, 100, ...first)), []);
    assert.deepEqual(rejected(await command(github, 101, ...second)), []);
    assert.deepEqual(evidence(github).sort(), [["alice", HEAD], ["bob", HEAD]]);
  });
}

test("a policy comment write after the comment, by metadata or Commands, does not undo its proof", async () => {
  const github = onHead(HEAD, { body: metadataBody(HEAD), updatedAt: "2026-12-15T11:00:00Z", reset: null,
    comments: [{ ...commandComment(100, "/hold", "alice"), createdAt: "2026-12-15T11:58:00Z" },
      { ...commandComment(101, "/lgtm", "alice"), createdAt: "2026-12-15T11:58:30Z" }] });
  github.setPolicyWriteTime("2026-12-15T11:59:00Z");
  await scan(github, "42");
  github.setPolicyWriteTime("2026-12-15T11:59:30Z");
  await command(github, 100, "/hold", "alice");
  assert.deepEqual(rejected(await command(github, 101, "/lgtm", "alice")), []);
  assert.deepEqual(evidence(github), [["alice", HEAD]]);
});

for (const [text, author] of [["/approve", "bob"], ["/lgtm", "alice"]]) {
  test(`a newer run that starts before a pending ${text} run rejects it visibly, and the older run is a duplicate`, async () => {
    const github = createFakeGitHub(state({ issueComments: [commandComment(100, text, author),
      commandComment(101, "/hold", "alice")] }));
    const newer = await command(github, 101, "/hold", "alice");
    assert.equal(newer.status, "complete");
    assert.deepEqual(newer.processedCommentIds, [100, 101]);
    assert.deepEqual(newer.rejectedBacklogEvidence.map(({ commentId, code }) => [commentId, code]),
      [[100, "stale-backlog-evidence"]]);
    assert.match(policy(github).body, /Comment 100: <code>\/(?:approve|lgtm)<\/code> rejected/);
    const older = await command(github, 100, text, author);
    assert.equal(older.status, "duplicate");
    const { state: stored } = policy(github);
    assert.equal(stored.approvals.length + stored.lgtms.length, 0, "the author must re-issue the command");
    assert.equal(stored.hold?.actor, "alice");
  });

}

// Comments below are written at 11:59:00 on a PR whose live head is NEW_HEAD.
const NEW_HEAD = "d".repeat(40);

// A policy comment as the PR metadata writers leave it: no command summary, and a metadata head
// marker when the metadata is valid. This is the shape of every comment written before this change.
function metadataBody(head) {
  const body = `${POLICY_COMMENT_MARKER}\n<!-- repo-automation-metadata-head:v2 {"headOid":"${head}","valid":true} -->\n`
    + `## PR metadata policy\n\nHead: <code>${head}</code>\n`;
  assert.equal(parseMetadataHeadEvidence(body), head);
  return body;
}

// The comment that Commands leave after a /hold on a PR whose live head was `head`, written over `body`.
async function commandsBody(head, body) {
  const github = onHead(head, { body, updatedAt: "2026-12-15T09:00:00Z", reset: null,
    comments: [commandComment(90, "/hold", "alice")] });
  await command(github, 90, "/hold", "alice");
  return policy(github).body;
}

function onHead(head, { body = null, updatedAt = null, reset = null, comments = [], pullRequest = {}, revisions, revisionFailure } = {}) {
  return createFakeGitHub(state({
    issueComments: comments,
    pullRequest: { ...state().pullRequest, headOid: head, ...pullRequest },
    commits: [{ ...state().commits[0], sha: head }],
    comments: body === null ? [] : [{ id: 77, body }],
    commentWrittenAt: body === null || updatedAt === null ? {} : { 77: updatedAt },
    headReset: reset,
    ...(revisions === undefined ? {} : { commentRevisions: { 77: revisions } }),
    revisionFailure,
  }));
}
function evidence(github) {
  const { state: stored } = policy(github);
  return [...stored.approvals, ...stored.lgtms].map(({ actor, headOid }) => [actor, headOid]);
}
function rejected(result) {
  return result.rejectedBacklogEvidence.map(({ commentId, code }) => [commentId, code]);
}

for (const [text, author] of [["/approve", "bob"], ["/lgtm", "alice"]]) {
  // #1551, fork #1643 and stacked #1552 each have such a comment for their live head and no head reset.
  for (const [kind, pullRequest] of [
    ["a main PR", {}],
    ["a fork PR", { headRepository: { owner: "contributor", repo: "k8s-test-infra" } }],
    ["a stacked PR", { baseBranch: "docs/pr-template-review-contract" }],
  ]) {
    test(`${text} on ${kind} counts when its existing metadata comment shows the live head before the comment`, async () => {
      const github = onHead(NEW_HEAD, { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:00:00Z",
        reset: null, comments: [commandComment(100, text, author)], pullRequest });
      const result = await command(github, 100, text, author);
      assert.equal(result.status, "complete");
      assert.deepEqual(rejected(result), []);
      assert.deepEqual(evidence(github), [[author, NEW_HEAD]]);
      assert.equal(github.calls.getLastHeadReset.length, 1);
    });
  }

  test(`${text} counts when the latest head reset is a force push to the live head before the comment`, async () => {
    const github = onHead(NEW_HEAD, { body: metadataBody(OLD_HEAD), updatedAt: "2026-12-15T11:00:00Z",
      reset: forcePush(NEW_HEAD, "2026-12-15T11:30:00Z"), comments: [commandComment(100, text, author)] });
    await command(github, 100, text, author);
    assert.deepEqual(evidence(github), [[author, NEW_HEAD]]);
  });

  test(`${text} counts when Commands last wrote the comment with the live head`, async () => {
    const body = await commandsBody(NEW_HEAD, metadataBody(OLD_HEAD));
    const github = onHead(NEW_HEAD, { body, updatedAt: "2026-12-15T11:00:00Z", reset: null,
      comments: [commandComment(100, text, author)] });
    await command(github, 100, text, author);
    assert.deepEqual(evidence(github), [[author, NEW_HEAD]]);
  });

  test(`${text} pushed past before the metadata run asks for a re-issue, and the re-issue counts`, async () => {
    // The head moved to NEW_HEAD by a fast-forward push; its metadata run has not written yet.
    const github = onHead(NEW_HEAD, { body: metadataBody(OLD_HEAD), updatedAt: "2026-12-15T11:00:00Z",
      reset: null, comments: [commandComment(100, text, author),
        { ...commandComment(101, text, author), createdAt: "2026-12-15T12:05:00Z" }] });
    const result = await command(github, 100, text, author);
    assert.equal(result.status, "complete");
    assert.deepEqual(result.processedCommentIds, [100]);
    assert.deepEqual(rejected(result), [[100, "stale-head-evidence"]]);
    assert.deepEqual(evidence(github), []);
    assert.match(policy(github).body,
      /Comment 100: <code>\/(?:approve|lgtm)<\/code> rejected \(<code>stale-head-evidence<\/code>\); the current head could not be shown to be the head when this comment was written, so re-issue it on the current head\./);
    assert.equal((await command(github, 100, text, author)).status, "duplicate");
    // The rejection, written at 12:00 by Commands, records the live head; the re-issue follows it.
    const reissued = await command(github, 101, text, author);
    assert.deepEqual(rejected(reissued), []);
    assert.deepEqual(evidence(github), [[author, NEW_HEAD]]);
  });

  for (const [name, setup] of [
    // A-B-A: the head was NEW_HEAD at 11:00, was reset to OLD_HEAD at 11:30 where the reviewer saw
    // it, and came back to NEW_HEAD after the comment by a fast-forward push.
    ["a force push away from the observed head before the comment",
      { body: metadataBody(NEW_HEAD), reset: forcePush(OLD_HEAD, "2026-12-15T11:30:00Z") }],
    ["a force push back to the live head after the comment",
      { body: metadataBody(NEW_HEAD), reset: forcePush(NEW_HEAD, "2026-12-15T11:59:30Z") }],
    ["a force push to the live head in the same second as the comment",
      { body: metadataBody(OLD_HEAD), reset: forcePush(NEW_HEAD, "2026-12-15T11:59:00Z") }],
    ["a force push whose new head GitHub no longer resolves",
      { body: metadataBody(OLD_HEAD), reset: forcePush(null, "2026-12-15T11:30:00Z") }],
    ["a PR reopened after the observation",
      { body: metadataBody(NEW_HEAD), reset: { type: "ReopenedEvent", createdAt: "2026-12-15T11:30:00Z", afterOid: null } }],
    ["a head reset within a writer job's length before the observation",
      { body: metadataBody(NEW_HEAD), reset: forcePush(OLD_HEAD, "2026-12-15T10:50:00Z") }],
    ["a head branch restored after the observation",
      { body: metadataBody(NEW_HEAD), reset: { type: "HeadRefRestoredEvent", createdAt: "2026-12-15T11:30:00Z", afterOid: null } }],
    ["a policy comment that records an older head", { body: metadataBody(OLD_HEAD) }],
    ["no policy comment", { body: null }],
    ["a policy comment without a metadata head marker",
      { body: `${POLICY_COMMENT_MARKER}\n## PR metadata policy\n\nHead: <code>${NEW_HEAD}</code>\n` }],
    ["a policy comment written in the same second as the comment",
      { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:59:00Z" }],
    ["a policy comment with no revision before the comment", { body: metadataBody(NEW_HEAD), updatedAt: null }],
    ["a policy comment revision that a person edited",
      { body: metadataBody(NEW_HEAD), revisions: [{ editedAt: "2026-12-15T11:00:00Z", body: metadataBody(NEW_HEAD), editor: { type: "User", login: "maintainer" } }] }],
    ["a policy comment revision that another app edited",
      { body: metadataBody(NEW_HEAD), revisions: [{ editedAt: "2026-12-15T11:00:00Z", body: metadataBody(NEW_HEAD), editor: { type: "Bot", login: "some-other-app" } }] }],
    ["a policy comment revision whose body GitHub no longer has",
      { body: metadataBody(NEW_HEAD), revisions: [{ editedAt: "2026-12-15T11:00:00Z", body: null, editor: { type: "Bot", login: "github-actions" } }] }],
    ["a policy comment that showed the live head only after the comment",
      { body: metadataBody(NEW_HEAD), revisions: [
        { editedAt: "2026-12-15T11:00:00Z", body: metadataBody(OLD_HEAD), editor: { type: "Bot", login: "github-actions" } },
        { editedAt: "2026-12-15T11:59:30Z", body: metadataBody(NEW_HEAD), editor: { type: "Bot", login: "github-actions" } }] }],
    ["a failed edit history lookup", { body: metadataBody(NEW_HEAD), revisionFailure: new Error("GraphQL unavailable") }],
    ["a comment without a creation time", { body: metadataBody(NEW_HEAD), comment: { createdAt: null } }],
    ["a failed head reset lookup", { body: metadataBody(NEW_HEAD), reset: new Error("GraphQL unavailable") }],
  ]) {
    test(`${text} with ${name} is not proof and asks for a re-issue`, async () => {
      const github = onHead(NEW_HEAD, { updatedAt: "2026-12-15T11:00:00Z", reset: null, ...setup,
        comments: [{ ...commandComment(100, text, author), ...setup.comment }] });
      const result = await command(github, 100, text, author);
      assert.equal(result.status, "complete");
      assert.deepEqual(rejected(result), [[100, "stale-head-evidence"]]);
      assert.deepEqual(evidence(github), []);
    });
  }
}

test("Commands that last wrote an older head are not proof even when the metadata marker shows the live head", async () => {
  // NEW_HEAD was observed by a metadata run, then Commands saw OLD_HEAD (after a reset whose event
  // is old), so the marker alone cannot show that NEW_HEAD was the head at the comment.
  const body = await commandsBody(OLD_HEAD, metadataBody(NEW_HEAD));
  assert.equal(parseMetadataHeadEvidence(body), NEW_HEAD);
  const github = onHead(NEW_HEAD, { body, updatedAt: "2026-12-15T11:00:00Z", reset: null,
    comments: [commandComment(100, "/approve", "bob")] });
  assert.deepEqual(rejected(await command(github, 100, "/approve", "bob")), [[100, "stale-head-evidence"]]);
  assert.deepEqual(evidence(github), []);
});

test("after a recent reset without a push, a re-issue counts once a policy comment write is past the writer window", async () => {
  // Reopened at 11:55 on the same head; its PR metadata run wrote the comment at 11:56.
  const reopen = { type: "ReopenedEvent", createdAt: "2026-12-15T11:55:00Z", afterOid: null };
  const at = (id, createdAt) => ({ ...commandComment(id, "/lgtm", "alice"), createdAt });
  const github = onHead(NEW_HEAD, { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:56:00Z", reset: reopen,
    comments: [at(100, "2026-12-15T11:59:00Z"), at(101, "2026-12-15T12:05:00Z"), at(102, "2026-12-15T12:30:00Z"),
      at(103, "2026-12-15T12:35:00Z")] });
  github.setPolicyWriteTime("2026-12-15T12:00:00Z");
  assert.deepEqual(rejected(await command(github, 100, "/lgtm", "alice")), [[100, "stale-head-evidence"]]);
  // The rejection was written at 12:00, within 11 minutes of the reopen, so an early re-issue fails again.
  github.setPolicyWriteTime("2026-12-15T12:06:00Z");
  assert.deepEqual(rejected(await command(github, 101, "/lgtm", "alice")), [[101, "stale-head-evidence"]]);
  // Waiting alone does not help: the newest write before 12:30 is still the 12:06 rejection.
  github.setPolicyWriteTime("2026-12-15T12:31:00Z");
  assert.deepEqual(rejected(await command(github, 102, "/lgtm", "alice")), [[102, "stale-head-evidence"]]);
  // That rejection, written at 12:31, is past the window, so the next re-issue counts.
  assert.deepEqual(rejected(await command(github, 103, "/lgtm", "alice")), []);
  assert.deepEqual(evidence(github), [["alice", NEW_HEAD]]);
});

test("an older head reset or reopen does not block an observation made after it", async () => {
  for (const reset of [forcePush(OLD_HEAD, "2026-12-15T10:48:59Z"), { type: "ReopenedEvent", createdAt: "2026-12-15T09:00:00Z", afterOid: null }]) {
    const github = onHead(NEW_HEAD, { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:00:00Z", reset,
      comments: [commandComment(100, "/approve", "bob")] });
    await command(github, 100, "/approve", "bob");
    assert.deepEqual(evidence(github), [["bob", NEW_HEAD]], JSON.stringify(reset));
  }
});

test("an unproven head rejects only the evidence: a /hold in the same comment still applies", async () => {
  for (const reset of [forcePush(OLD_HEAD, "2026-12-15T11:30:00Z"), new Error("GraphQL unavailable")]) {
    const github = onHead(NEW_HEAD, { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:00:00Z", reset,
      comments: [commandComment(100, "/lgtm\n/hold", "alice")] });
    const result = await command(github, 100, "/lgtm\n/hold", "alice");
    assert.equal(result.status, "complete");
    assert.deepEqual(rejected(result), [[100, "stale-head-evidence"]]);
    const { state: stored } = policy(github);
    assert.equal(stored.hold?.actor, "alice");
    assert.deepEqual(stored.lgtms, []);
  }
});

test("/hold, /unhold and /retest need no head proof", async () => {
  const github = onHead(NEW_HEAD, { reset: new Error("GraphQL unavailable"), comments: [commandComment(100, "/hold", "alice")] });
  await command(github, 100, "/hold", "alice");
  assert.equal(policy(github).state.hold?.actor, "alice");
  assert.equal(github.calls.getLastHeadReset.length, 0);
});

test("an /approve from someone who may not give it keeps its normal rejection", async () => {
  const github = onHead(NEW_HEAD, { reset: null, comments: [commandComment(100, "/approve", "alice")] });
  const result = await command(github, 100, "/approve", "alice");
  assert.deepEqual(result.rejectedBacklogEvidence, []);
  assert.ok(result.commands.some(({ name, status }) => name === "approve" && status !== "applied"));
  assert.deepEqual(evidence(github), []);
});

test("an out-of-order newer run still rejects an older pending /approve when the head is proven", async () => {
  const github = onHead(NEW_HEAD, { body: metadataBody(NEW_HEAD), updatedAt: "2026-12-15T11:00:00Z", reset: null,
    comments: [commandComment(100, "/approve", "bob"), commandComment(101, "/hold", "alice")] });
  const newer = await command(github, 101, "/hold", "alice");
  assert.deepEqual(newer.rejectedBacklogEvidence.map(({ commentId, code }) => [commentId, code]),
    [[100, "stale-backlog-evidence"]]);
  assert.equal((await command(github, 100, "/approve", "bob")).status, "duplicate");
  assert.deepEqual(evidence(github), []);
});

for (const method of ["getLastHeadReset", "getCommentRevisionBefore"]) {
  for (const exhausted of [false, true]) {
    test(`${method} ${exhausted ? "fails closed after bounded retries" : "recovers from a transient failure"}`, async () => {
      const body = metadataBody(HEAD);
      const updatedAt = "2026-12-15T11:00:00Z";
      const text = "/approve\n/hold";
      const github = onHead(HEAD, { body, updatedAt, reset: null, comments: [commandComment(100, text, "bob")] });
      let attempts = 0;
      const client = createGitHubClient({
        async graphql() {
          attempts += 1;
          if (exhausted || attempts === 1) throw Object.assign(new Error("unavailable"), { status: 503 });
          if (method === "getLastHeadReset") {
            return { repository: { pullRequest: { timelineItems: { filteredCount: 0, nodes: [] } } } };
          }
          return { node: { body, createdAt: updatedAt, author: { __typename: "Bot", login: "github-actions" },
            userContentEdits: { totalCount: 0, nodes: [], pageInfo: { hasNextPage: false } } } };
        },
      }, "NVIDIA", "k8s-test-infra", { sleep: async () => {} });
      github[method] = client[method];
      const result = await command(github, 100, text, "bob");
      assert.equal(attempts, exhausted ? 3 : 2);
      assert.deepEqual(rejected(result), exhausted ? [[100, "stale-head-evidence"]] : []);
      assert.deepEqual(evidence(github), exhausted ? [] : [["bob", HEAD]]);
      assert.equal(policy(github).state.hold?.actor, "bob");
    });
  }
}
