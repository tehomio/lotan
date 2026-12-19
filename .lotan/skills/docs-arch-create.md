---
name: docs-arch-create
description: Bootstraps a missing ARCHITECTURE.md from scratch for a repository, using a controlled-prose standard and a C4/arc42/matklad blueprint. Not for revising an existing file on a PR branch, auditing drift, or publishing Miro diagrams.
---

# docs-arch-create — bootstrap a repository's ARCHITECTURE.md

<when-to-use>

The configured architecture document does not exist and the task asks for a
first version. Do not load it when the file exists (use
[`docs-arch-update`](./docs-arch-update.md)), for a read-only drift check
([`docs-arch-audit`](./docs-arch-audit.md)), or for board diagrams
([`docs-arch-miro-sync`](./docs-arch-miro-sync.md)).

</when-to-use>

<inputs>

- The effective policy: `lotan --json status | jq .lifecycle.architecture`.
  `path.value` is the output file; `guidance.value` is repo-specific emphasis
  and may be null.
- The repository itself: entrypoints, build manifests, top-level directories,
  deployment files, existing `docs/` pages.

</inputs>

<workflow>

1. **Read the policy.** Resolve `path.value` and `guidance.value`. If the file
   already exists, stop; this skill never overwrites.
2. **Pick an archetype.** Match the repository to a pattern in
   [repo-archetypes](./docs-arch-create/references/repo-archetypes.md) and fold
   `guidance.value` into it. Guidance wins over the generic pattern.
3. **Survey the code.** Find binaries and entrypoints, top-level packages,
   external systems, protocols, stores, and trust boundaries. Read manifests and
   entrypoints before reading internals. Record only facts you verified in the
   tree; never copy a topology from another repository.
4. **Draft the five blueprint sections** in the order and form defined by
   [writing-standard](./docs-arch-create/references/writing-standard.md):
   purpose and system context, containers and boundaries, core components and
   code map, cross-cutting contracts with error-handling strategy, invariants
   and non-goals.
5. **Stay high level.** Name packages and the invariants they own. Omit
   line-level internals unless a cross-cutting constraint needs them.
6. **Apply the writing rules** from the same standard: active voice, short
   sentences, one term per concept, sentence-case headings, concrete paths.
7. **Verify references.** Every path, binary, and symbol named in the draft
   exists; every link resolves. Fix or remove anything unverified.
8. **Write the file** at `path.value` and report the sections written plus any
   archetype assumption the reviewer should confirm.

</workflow>

<outputs>

- One new Markdown file at the configured architecture path.
- A short report: archetype chosen, guidance applied, open assumptions.

</outputs>

<stop-conditions>

- The target file exists: stop and hand off to `docs-arch-update`.
- The repository has no discoverable entrypoint or component: report what is
  missing instead of inventing structure.
- Policy resolution fails or `path.value` is unsafe (absolute or `..`): stop and
  report; never write outside the repository.
- Never edit source, tests, OpenSpec archives, or `docs/` pages, and never touch
  a Miro board.

</stop-conditions>

<references>

- [Writing standard](./docs-arch-create/references/writing-standard.md): prose
  rules and the five-section blueprint.
- [Repository archetypes](./docs-arch-create/references/repo-archetypes.md):
  structural patterns and sample `guidance` strings.

</references>
