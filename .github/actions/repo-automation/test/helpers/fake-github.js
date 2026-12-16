"use strict";

function copyLabel(label) {
  return {
    name: label.name,
    color: label.color,
    description: label.description,
  };
}

function clone(value) {
  return value === undefined ? undefined : JSON.parse(JSON.stringify(value));
}

function normalizedOptions(initialState) {
  if (Array.isArray(initialState)) {
    return { labels: initialState };
  }
  return initialState ?? {};
}

function createFakeGitHub(initialState = []) {
  const options = normalizedOptions(initialState);
  const labels = (options.labels ?? []).map((label) => (
    Object.hasOwn(label, "color") ? copyLabel(label) : { name: label.name ?? label }
  ));
  const comments = clone(options.comments ?? []);
  const issueComments = new Map(
    (options.issueComments ?? []).map((comment) => [comment.id, clone(comment)]),
  );
  const users = clone(options.users ?? {});
  const collaboratorAccess = clone(options.collaboratorAccess ?? {});
  const workflowRuns = clone(options.workflowRuns ?? []);
  // The latest head reset (see getLastHeadReset): null for none, or an Error to fail the lookup.
  // By default the live head was force-pushed long before any test comment.
  const headReset = options.headReset === undefined ? undefined : clone(options.headReset);
  // GitHub's edit history of each bot comment by id, oldest first. commentWrittenAt gives the time
  // of a seeded comment's only revision, and commentRevisions a full history; writes add a
  // revision at policyWriteTime.
  const actionsEditor = { type: "Bot", login: "github-actions" };
  const commentRevisions = new Map([
    ...Object.entries(options.commentWrittenAt ?? {}).map(([id, editedAt]) => [Number(id),
      [{ editedAt, body: comments.find((comment) => comment.id === Number(id))?.body ?? null, editor: actionsEditor }]]),
    ...Object.entries(clone(options.commentRevisions ?? {})).map(([id, revisions]) => [Number(id), revisions]),
  ]);
  let policyWriteTime = options.policyWriteTime ?? "2026-12-15T12:00:00Z";
  const addRevision = (id, body) => {
    commentRevisions.set(id, [...(commentRevisions.get(id) ?? []), { editedAt: policyWriteTime, body, editor: actionsEditor }]);
  };
  const evaluationWorkflowRuns = clone(options.evaluationWorkflowRuns ?? []);
  const mergeStates = clone(options.mergeStates ?? []);
  const branches = clone(options.branches ?? {});
  const automationLogin = options.automationLogin ?? "github-actions[bot]";
  for (const comment of comments) {
    if (comment.author === undefined) comment.author = automationLogin;
  }
  const pullRequests = clone(options.pullRequests ?? [options.pullRequest]);
  const requestedReviewers = [...(options.requestedReviewers ?? [])];
  const failureQueues = new Map(
    Object.entries(options.failures ?? {}).map(([operation, failures]) => [
      operation,
      Array.isArray(failures) ? [...failures] : [failures],
    ]),
  );
  const calls = {
    listLabels: [],
    createLabel: [],
    updateLabel: [],
    getPullRequest: [],
    listPullRequestFiles: [],
    listPullRequestCommits: [],
    listPullRequestReviews: [],
    getPullRequestReview: [],
    getIssueComment: [],
    getLastHeadReset: [],
    listIssueComments: [],
    getUserIdentity: [],
    getCollaboratorAccess: [],
    listRequestedReviewers: [],
    listIssueLabels: [],
    getContentAtDefaultBranch: [],
    getDefaultBranchRevision: [],
    getContentAtRevision: [],
    requestReviewers: [],
    addIssueLabel: [],
    removeIssueLabel: [],
    addPolicyLabel: [],
    removePolicyLabel: [],
    listWorkflowRunsForHead: [],
    getWorkflowRun: [],
    getEvaluationWorkflowRun: [],
    rerunFailedJobs: [],
    listOpenPullRequestNumbers: [],
    getMergeState: [],
    getCIState: [],
    getBranchProtection: [],
    getBranch: [],
    setMergePolicyCheck: [],
    enableAutoMerge: [],
    disableAutoMerge: [],
    getPolicyComment: [],
    getPolicyCommentNode: [],
    getCommentRevisionBefore: [],
    planPolicyComment: [],
    upsertPolicyComment: [],
  };
  const callOrder = [];

  function record(operation, parameters) {
    const copied = clone(parameters);
    calls[operation].push(copied);
    callOrder.push({ operation, parameters: copied });
    const failures = failureQueues.get(operation);
    if (failures?.length > 0) {
      const failure = failures.shift();
      if (failure !== null && failure !== undefined) {
        throw failure;
      }
    }
  }

  function commentMarkerCount(body, marker) {
    return body.split(marker).length - 1;
  }

  return {
    calls,
    callOrder,

    async listLabels() {
      record("listLabels", {});
      return clone(labels);
    },

    async createLabel(label) {
      const requested = copyLabel(label);
      record("createLabel", requested);
      labels.push(requested);
      return copyLabel(requested);
    },

    async updateLabel(label) {
      const requested = copyLabel(label);
      record("updateLabel", requested);
      const index = labels.findIndex(
        (existing) => existing.name.toLowerCase() === requested.name.toLowerCase(),
      );
      if (index === -1) {
        throw new Error(`cannot update missing label: ${requested.name}`);
      }
      labels[index] = requested;
      return copyLabel(requested);
    },

    async getPullRequest(prNumber) {
      record("getPullRequest", { prNumber });
      const index = Math.min(calls.getPullRequest.length - 1, pullRequests.length - 1);
      return clone(pullRequests[index]);
    },

    async listPullRequestFiles(prNumber) {
      record("listPullRequestFiles", { prNumber });
      return clone((options.filePages ?? [options.files ?? []]).flat());
    },

    async listPullRequestCommits(prNumber) {
      record("listPullRequestCommits", { prNumber });
      return clone((options.commitPages ?? [options.commits ?? []]).flat());
    },

    async listPullRequestReviews(prNumber) {
      record("listPullRequestReviews", { prNumber });
      return clone((options.reviewPages ?? [options.reviews ?? []]).flat());
    },

    async getPullRequestReview(prNumber, reviewId) {
      record("getPullRequestReview", { prNumber, reviewId });
      const review = (options.reviewPages ?? [options.reviews ?? []])
        .flat()
        .find((candidate) => candidate.id === reviewId);
      if (review === undefined) throw new Error(`missing pull request review: ${reviewId}`);
      return clone(review);
    },

    async getIssueComment(commentId) {
      record("getIssueComment", { commentId });
      const comment = issueComments.get(commentId);
      if (comment === undefined) throw new Error(`missing issue comment: ${commentId}`);
      return clone({ createdAt: "2026-01-01T00:00:00Z", ...comment });
    },

    async getLastHeadReset(prNumber) {
      record("getLastHeadReset", { prNumber });
      if (options.headReset instanceof Error) throw options.headReset;
      if (headReset !== undefined) return clone(headReset);
      const live = pullRequests[Math.max(0, Math.min(calls.getPullRequest.length - 1, pullRequests.length - 1))];
      return { type: "HeadRefForcePushedEvent", createdAt: "2000-01-01T00:00:00Z", afterOid: live.headOid };
    },

    async listIssueComments(prNumber) {
      record("listIssueComments", { prNumber });
      const human = [...issueComments.values()].filter((comment) => comment.issueNumber === prNumber);
      const bot = comments.map((comment) => ({
        id: comment.id,
        issueNumber: prNumber,
        body: comment.body,
        author: comment.author,
        authorType: "Bot",
        edited: false,
        createdAt: null,
      }));
      return clone([...human, ...bot].sort((left, right) => left.id - right.id));
    },

    async getUserIdentity(login) {
      record("getUserIdentity", { login });
      return clone(users[login] ?? {
        login,
        type: "User",
        resolved: true,
        deleted: false,
      });
    },

    async getCollaboratorAccess(login) {
      record("getCollaboratorAccess", { login });
      return clone(collaboratorAccess[login] ?? {
        liveCollaborator: false,
        permission: "none",
      });
    },

    async listRequestedReviewers(prNumber) {
      record("listRequestedReviewers", { prNumber });
      return [...requestedReviewers];
    },

    async listIssueLabels(prNumber) {
      record("listIssueLabels", { prNumber });
      return labels.map(({ name }) => name);
    },

    async getContentAtDefaultBranch(path) {
      record("getContentAtDefaultBranch", { path });
      if (!Object.hasOwn(options.contents ?? {}, path)) {
        throw new Error(`missing default-branch content: ${path}`);
      }
      return options.contents[path];
    },

    async getDefaultBranchRevision() {
      record("getDefaultBranchRevision", {});
      return options.defaultBranchRevision ?? "base-commit-oid-91ab";
    },

    async getContentAtRevision(path, revision) {
      record("getContentAtRevision", { path, revision });
      if (!Object.hasOwn(options.contents ?? {}, path)) {
        throw new Error(`missing revision content: ${path}`);
      }
      return options.contents[path];
    },

    async requestReviewers(prNumber, reviewers) {
      record("requestReviewers", { prNumber, reviewers: [...reviewers] });
      for (const reviewer of reviewers) {
        if (!requestedReviewers.includes(reviewer)) {
          requestedReviewers.push(reviewer);
        }
      }
    },

    async addIssueLabel(prNumber, label) {
      record("addIssueLabel", { prNumber, label });
      if (!labels.some((entry) => entry.name === label)) {
        labels.push({ name: label });
      }
    },

    async removeIssueLabel(prNumber, label) {
      record("removeIssueLabel", { prNumber, label });
      const index = labels.findIndex((entry) => entry.name === label);
      if (index !== -1) {
        labels.splice(index, 1);
      }
    },

    async addPolicyLabel(prNumber, label) {
      record("addPolicyLabel", { prNumber, label });
      if (!labels.some((entry) => entry.name === label)) labels.push({ name: label });
    },

    async removePolicyLabel(prNumber, label) {
      record("removePolicyLabel", { prNumber, label });
      const index = labels.findIndex((entry) => entry.name === label);
      if (index !== -1) labels.splice(index, 1);
    },

    async listWorkflowRunsForHead(headOid, prNumber) {
      record("listWorkflowRunsForHead", { headOid, prNumber });
      return clone(workflowRuns.filter((run) => run.headOid === headOid && run.prNumber === prNumber));
    },

    async getWorkflowRun(runId, headOid, prNumber) {
      record("getWorkflowRun", { runId, headOid, prNumber });
      const run = workflowRuns.find((candidate) => (
        candidate.id === runId && candidate.headOid === headOid && candidate.prNumber === prNumber
      ));
      if (run === undefined) throw new Error(`missing workflow run: ${runId}`);
      return clone(run);
    },

    async getEvaluationWorkflowRun(runId) {
      record("getEvaluationWorkflowRun", { runId });
      return clone(evaluationWorkflowRuns.find((candidate) => candidate.id === runId) ?? null);
    },

    async rerunFailedJobs(runId) {
      record("rerunFailedJobs", { runId });
    },

    async listOpenPullRequestNumbers() {
      record("listOpenPullRequestNumbers", {});
      return clone(options.openPullRequestNumbers ?? pullRequests
        .filter((pullRequest) => pullRequest?.state === "open")
        .map((pullRequest) => pullRequest.number));
    },

    async getMergeState(prNumber) {
      record("getMergeState", { prNumber });
      const index = Math.min(calls.getMergeState.length - 1, mergeStates.length - 1);
      if (index < 0) throw new Error("missing merge state");
      return clone(mergeStates[index]);
    },

    async getBranchProtection(branch) {
      record("getBranchProtection", { branch });
      return options.branchProtection?.[branch] ?? false;
    },

    async getCIState(parameters) {
      record("getCIState", parameters);
      const states = options.ciStates ?? ["SUCCESS"];
      const index = Math.min(calls.getCIState.length - 1, states.length - 1);
      return clone(states[index]);
    },

    async getBranch(branch) {
      record("getBranch", { branch });
      if (!Object.hasOwn(branches, branch)) return null;
      return { name: branch, oid: branches[branch] };
    },

    async setMergePolicyCheck(prNumber, headOid, conclusion, summary) {
      record("setMergePolicyCheck", { prNumber, headOid, conclusion, summary });
    },

    async enableAutoMerge(nodeId, mergeMethod, expectedHeadOid) {
      record("enableAutoMerge", { nodeId, mergeMethod, expectedHeadOid });
      if (calls.setMergePolicyCheck.at(-1)?.conclusion !== "action_required") {
        throw new Error("native enable requires a blocking policy check");
      }
      for (const state of mergeStates) {
        if (state.nodeId === nodeId && state.headOid === expectedHeadOid && state.autoMergeMethod === null) {
          state.autoMergeMethod = mergeMethod;
        }
      }
    },

    async disableAutoMerge(nodeId) {
      record("disableAutoMerge", { nodeId });
    },

    async getPolicyComment(prNumber, marker) {
      record("getPolicyComment", { prNumber, marker });
      const matches = comments.filter(
        (comment) => comment.author === automationLogin && comment.body.includes(marker),
      );
      if (matches.length > 1) throw new Error("duplicate policy comments");
      return matches.length === 1
        ? { action: "update", id: matches[0].id, body: matches[0].body }
        : { action: "create", id: null, body: null };
    },

    async getPolicyCommentNode(prNumber, marker) {
      record("getPolicyCommentNode", { prNumber, marker });
      const matches = comments.filter(
        (comment) => comment.author === automationLogin && comment.body.includes(marker),
      );
      if (matches.length > 1) throw new Error("duplicate policy comments");
      return matches.length === 1
        ? { action: "update", id: matches[0].id, body: matches[0].body, nodeId: `IC_${matches[0].id}` }
        : { action: "create", id: null, body: null, nodeId: null };
    },

    async getCommentRevisionBefore(nodeId, before) {
      record("getCommentRevisionBefore", { nodeId, before });
      if (options.revisionFailure instanceof Error) throw options.revisionFailure;
      const revisions = commentRevisions.get(Number(nodeId.replace(/^IC_/, ""))) ?? [];
      const earlier = revisions.filter(({ editedAt }) => Date.parse(editedAt) < Date.parse(before));
      return earlier.length === 0 ? null : clone(earlier.at(-1));
    },

    setPolicyWriteTime(value) {
      policyWriteTime = value;
    },

    async planPolicyComment(prNumber, marker) {
      record("planPolicyComment", { prNumber, marker });
      const matches = comments.filter(
        (comment) => comment.author === automationLogin && comment.body.includes(marker),
      );
      if (matches.length > 1) {
        throw new Error("duplicate policy comments");
      }
      return matches.length === 1
        ? { action: "update", id: matches[0].id }
        : { action: "create", id: null };
    },

    async upsertPolicyComment(prNumber, marker, body, plan) {
      record("upsertPolicyComment", { prNumber, marker, body });
      if (commentMarkerCount(body, marker) !== 1) {
        throw new Error("policy comment body must contain exactly one marker");
      }
      const matches = comments.filter(
        (comment) => comment.author === automationLogin && comment.body.includes(marker),
      );
      if (matches.length > 1) {
        throw new Error("duplicate policy comments");
      }
      if (plan?.action === "update" && !matches.some((comment) => comment.id === plan.id)) {
        throw new Error("planned policy comment is missing");
      }
      if (plan?.action === "create" && matches.length !== 0) {
        throw new Error("planned policy comment already exists");
      }
      if (matches.length === 1) {
        matches[0].body = body;
        addRevision(matches[0].id, body);
        return { action: "updated", id: matches[0].id };
      }
      const comment = { id: comments.length + 1, body, author: automationLogin };
      comments.push(comment);
      addRevision(comment.id, body);
      return { action: "created", id: comment.id };
    },

    snapshot() {
      return clone(labels);
    },

    metadataSnapshot() {
      return {
        labels: labels.map(({ name }) => name),
        requestedReviewers: [...requestedReviewers],
        comments: clone(comments),
      };
    },
  };
}

module.exports = { createFakeGitHub };
