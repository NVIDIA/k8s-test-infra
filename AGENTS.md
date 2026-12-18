# Mokka

Mokka helps simulate expensive GPU infrastructure on CPU nodes by
simulating the presence of GPU and network devices at the driver level.

The idea is to simulate the driver footprint at a low level,
so all consumers and applications up the stack work without modifications.

## Principles

- Simple and minimal code
- Strive for high cohesion and low coupling
- Write idiomatic Golang code and project structure
- Red-green test-driven development
- Code should communicate your intent
- Code should be composable and testable
- Errors should not be ignored. Bubble them up with more context, log or handle. If it doesn't make sense to handle an error, you must leave an concise explanation why.

## Use cases

- The system should work well for clusters up to 100k nodes.
- Also, the system should be convenient to use in local, low-scale clusters

## Tech Stack

- Modern Golang 1.27
- Kubernetes as a main deployment target
- Tilt for local development and CI E2E test environment setup

## Testing

- Use testify/require for test assertions
- When changing Golang codebase, make sure `make lint-fix` works without violations. Run `make test` to run changes against existing test suite.
- When modify helm chart, make sure to run `make helm-tests` in order to ensure that the Helm chart is not broken.
- Add only meaningful tests
- Use t.Parallel() where possible to speed up test execution
- A tool an e2e spec runs on a node, such as rdma-core's `rdma_topo`, comes from the e2e tools image: add it to the `e2e-tools` stage of `deployments/nvml-mock/Dockerfile`, pinned by version and checksum, and run it in a pod from `E2E_TOOLS_IMAGE`. Never download a tool while the tests run or rely on one installed on the test host beyond docker, kind, kubectl, helm, tilt and Go; a `depguard` rule rejects `net/http` in `tests/e2e/go`. A product the suite tests, such as a consumer's Helm chart, installs the way its users install it.

## Changelog

- Entries are [changie](https://changie.dev) fragments. Never edit `CHANGELOG.md` — it holds released versions only and is written at release time.
- Add one with `make changelog KIND=<kind> BODY="..." [ISSUE=<number>]`. Valid kinds: `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, `Security`.
- Add a fragment on every PR that changes behavior (feature, bug fix, API change, security bump). Skip refactors, docs, tests and CI, and apply the `skip-changelog` label instead — CI fails a PR with neither.
- Commit the fragment with the code. Fragments never conflict between PRs, so no coordination is needed.

### Writing the entry

An entry tells a user what changed for them, not how or why it was built. The PR and the docs hold the detail; the entry points to it.

- One or two sentences, at most ~300 characters. If it needs more, the extra belongs in the docs — link to the page instead.
- Prefix the component the user touches: `nvml-mock:`, `node-agent:`, `helm:`, `profiles:`.
- Lead with the observable behavior: what a user can now do, or what was broken and now works. For a fix, name the symptom a user would have hit.
- Leave out the root cause, implementation, alternatives considered, and test coverage.
- Put the issue or PR number in `ISSUE`, not in the body.
- Mark an incompatible change with a leading `**Breaking:**` and state the action a user must take.
- One entry per user-visible change. A PR with several unrelated changes gets several fragments.

```yaml
# Good: what changed for the user, then at most one clause of context
body: |-
  <component>: <what a user can now do, or the symptom that no longer occurs>;
    <the one detail a user needs to act on it, or a link to the docs>.

# Too long: reads like the PR description
body: |-
  <component>: <behavior>. <why it was broken>. <how the fix works>.
    <alternatives considered>. <what the tests cover>.
```

## Pull requests

Follow `docs/contributing/pull-requests.md`. In particular:

- Fill in every section of `.github/PULL_REQUEST_TEMPLATE.md`. Write **Evidence** only from commands that actually ran in this session, with what they showed. Name anything you could not run, and why.
- Tick the review depth by the table in that doc. When unsure between two depths, pick the higher one.
- Fill in **AI assistance** with the tool and model, and list the files that are largely AI-generated.
- Keep a pull request under 500 changed lines. Split bigger work into a stack, and put the stack map in the first pull request.

## Agent skill

`skills/mokka/SKILL.md` covers how to use Mokka: installing it, running consumers on it, injecting failures and troubleshooting. Read it directly when a task involves running Mokka on a cluster. It is plain Markdown and needs no particular tool. Claude Code loads it through the `.claude/skills/mokka` link. The skill is written for users and installs published artifacts; when changing Mokka itself, use the Tilt environment in `docs/contributing/local-development.md` instead.

When a change alters a fact the skill states directly, update the skill in the same PR. `skills/mokka/README.md` lists those facts.

## CI/CD

- Github Actions must be used for CI/CD
- Use Makefile commands in Github Action pipelines to keep pipeline logic lean and be able to reproduce the same commands locally

## Logging

- use a globally registered instance of zap.L() logger
- Ensure sufficient and meaningful logging in the new or modified codebase.
- Use log level appropriately. Debug level is or diagnosing or understanding internal execution; normally disabled in production and enabled during development. Info level is for meaningful, expected lifecycle or business events. Warning is for something unexpected, but the operation or service can continue. Error level is for The current operation failed and could not recover at this layer.

## Comments

- When leaving a comment in code, it should explain intent where it's not obvious — why we are doing something, not what we are doing, in most cases. Don't write comments based on the current conversation context; they should generally be valuable long-term for readers.

## Docs

- Write high-quality technical documentation for this project using **MkDocs with the Material theme**.
- First, inspect the project structure, source code, configuration, existing documentation, examples, and tests. Build an accurate mental model before writing. 
- Do not invent behavior or capabilities that are not supported by the repository.

### Writing style

* Be concise, direct, and technically precise.
* Explain concepts in plain language before introducing specialized terminology.
* Focus on what the system does, why it exists, how its parts fit together, and how users interact with it.
* Describe implementation at the architectural level: summarize the approach, important components, data flow, lifecycle, and design decisions.
* Do not walk through source code line by line or document trivial implementation details.
* Use concrete examples where they improve understanding.
* Avoid marketing language, filler, repetition, and generic introductions.
* Define acronyms and project-specific terms on first use.

### Structure

The site has three top-level spaces. Place a page by who is reading it, not by
what it is about.

* **General** — someone learning or operating Mokka. Overview, Getting Started,
  Architecture, Reference, Troubleshooting, FAQ.
* **Guides** — someone with a specific goal. How-to scenarios and Tasks.
* **Contributing** — someone changing Mokka. Local development, testing,
  enhancement proposals, pull requests.

Within General, order pages so each builds progressively on the last: Overview → Getting
started → Concepts → Architecture → Reference → Troubleshooting.

Placement rules:

* Assume the reader is running Mokka in Kubernetes. The local `LD_LIBRARY_PATH`
  build is the contributor workflow and belongs under Contributing.
* Every fact has exactly one home. Link to it; never restate it. A fact written
  twice is a fact that will disagree with itself.
* The landing page says what Mokka is, shows one install, and routes. No
  reference tables — it is the most-read and least-maintained page.
* Architecture pages describe the moving parts, how they connect, and how the
  system behaves. Each component gets its own page under Architecture, covering
  what it does and how it behaves.
* A guide is customer-facing and self-contained: it runs without a repository
  clone, installs published artifacts, and keeps its assets beside it. A guide
  that needs the repo is a test script, not a guide.
* Create only pages the project justifies. Do not add a section to complete an
  outline.

Create only pages justified by the project. Do not add empty or generic sections merely to follow this outline.

### MkDocs Material features

Use Material features when they materially improve comprehension:

* admonitions such as `note`, `tip`, `warning`, and `example`;
* content tabs for meaningful alternatives;
* Mermaid diagrams for architecture, workflows, state transitions, or resource relationships;
* code annotations for non-obvious parts of short examples;
* tables for exact comparisons, field definitions, states, and mappings;
* collapsible sections for optional or advanced details;
* footnotes, abbreviations, tooltips, and glossary entries where useful;
* clearly labeled code blocks with appropriate language identifiers;
* page metadata and navigation where supported by the existing configuration.

Do not overuse these features. Prefer ordinary prose when it communicates the idea more clearly.

### Cross-references

Treat the documentation as a connected system rather than isolated pages.

* Cross-reference related concepts, guides, and reference pages.
* Link a term to its canonical explanation instead of redefining it everywhere.
* Use stable relative links compatible with MkDocs.
* Use descriptive link text—not “here” or raw filenames.
* Avoid duplicate explanations; keep one authoritative explanation and link to it.
* Verify that every internal link and heading anchor resolves correctly.

### Level of detail

Choose detail according to the reader’s needs:

* Explain public behavior, user-visible resources, configuration, workflows, invariants, and operational consequences.
* Explain internal components only when they help readers understand behavior, operate the system, troubleshoot it, or contribute effectively.
* Summarize algorithms and controller logic as inputs → decisions → outputs.
* Mention important edge cases and failure modes.
* Omit private helper functions, routine plumbing, and line-by-line implementation commentary.
* Link to relevant source files only when a contributor genuinely benefits from seeing the implementation.

### Accuracy requirements

* Derive all technical claims from the repository.
* Keep terminology consistent with the code and APIs.
* Clearly distinguish current behavior from planned or proposed behavior.
* Do not assume defaults—verify them.
* Ensure commands and examples are runnable and internally consistent.
* Identify uncertainty or missing information instead of guessing.
* Preserve useful existing documentation, improving or reorganizing it where necessary.

Produce or update the Markdown pages, `mkdocs.yml` navigation, and required Material extensions. Finish by checking:

* navigation and page hierarchy;
* internal links and anchors;
* terminology consistency;
* code examples and commands;
* duplicated or unnecessarily detailed content;
* compatibility with the project’s MkDocs configuration.

The final result should let a technically competent newcomer understand the project, get it running, 
form the correct mental model, and find deeper reference information without being overwhelmed by implementation details.
