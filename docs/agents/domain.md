# Domain Docs

How the engineering skills should consume this repo's domain documentation when exploring the codebase.

## Before exploring, read these

- **`CONTEXT.md`** at the repo root
- **`enhancements/meps/`**: this repo's equivalent of ADRs. Mokka Enhancement Proposals record the design decisions; read the ones that touch the area you're about to work in (`enhancements/README.md` explains the format). There is no `docs/adr/`.

If `CONTEXT.md` doesn't exist, **proceed silently**. Don't flag its absence; don't suggest creating it upfront. The `/domain-modeling` skill (reached via `/grill-with-docs` and `/improve-codebase-architecture`) creates it lazily when terms actually get resolved.

## File structure

Single-context repo:

```
/
├── CONTEXT.md              ← glossary (created lazily)
└── enhancements/
    ├── template.md
    └── meps/               ← design decisions (replaces docs/adr/)
```

## Use the glossary's vocabulary

When your output names a domain concept (in an issue title, a refactor proposal, a hypothesis, a test name), use the term as defined in `CONTEXT.md`. Don't drift to synonyms the glossary explicitly avoids.

If the concept you need isn't in the glossary yet, that's a signal: either you're inventing language the project doesn't use (reconsider) or there's a real gap (note it for `/domain-modeling`).

## Flag MEP conflicts

If your output contradicts an existing MEP, surface it explicitly rather than silently overriding:

> _Contradicts MEP0008 (<title>), but worth reopening because…_

## Recording decisions

Where `/domain-modeling` or another skill would write a new ADR, write a MEP instead, using `enhancements/template.md` and the process in `docs/contributing/enhancements.md`. Do not create `docs/adr/`.
