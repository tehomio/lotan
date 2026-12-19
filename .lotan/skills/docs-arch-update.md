---
name: docs-arch-update
description: Revises an existing ARCHITECTURE.md on a branch before PR when a diff changes components, boundaries, dependencies or error handling; exits fast on trivial diffs. Not for creating a missing file, read-only audits, or Miro diagrams.
---

# docs-arch-update — keep ARCHITECTURE.md current with a branch diff

<when-to-use>

A branch changes how the system is built or wired and the architecture document
exists. Do not load it to create a missing file
([`docs-arch-create`](./docs-arch-create.md)), to report drift without editing
([`docs-arch-audit`](./docs-arch-audit.md)), or to publish diagrams
([`docs-arch-miro-sync`](./docs-arch-miro-sync.md)).

</when-to-use>

<inputs>

- Policy: `lotan --json status | jq .lifecycle.architecture` (`path.value`,
  `guidance.value`).
- Diff: `git diff --name-status origin/${LOTAN_PR_BASE_BRANCH:-main}...HEAD`.

</inputs>

<workflow>

1. **Run the scope check.** A diff is architecturally significant only if it
   adds, removes, or rewires one of: binaries, services, deployable units, or
   sub-runtimes; top-level packages or cross-domain interfaces; external
   dependencies, protocols, storage schemas, or RPC/API surfaces; trust
   boundaries or error-handling strategy.
2. **Exit fast when it fails.** Bug fixes inside one package, test-only changes,
   formatting, comments, non-architecture prose, and dependency bumps without a
   boundary change are non-architectural. Report `arch_changed=false` and stop
   with no edit.
3. **Read the current document** and map each significant change to the section
   that describes it. Use the blueprint and prose rules in
   [writing-standard](./docs-arch-create/references/writing-standard.md) and the
   emphasis in `guidance.value`; consult
   [repo-archetypes](./docs-arch-create/references/repo-archetypes.md) when a
   change moves the repository toward another pattern.
4. **Edit in place.** Change only the affected sections. Keep surrounding text,
   terminology, and structure stable so the review diff stays small.
5. **Update the error-handling section** whenever a failure boundary moves:
   fail-closed versus warn-and-continue, retry limits, durability invariants.
6. **Remove stale claims.** Delete or correct any statement the diff made false,
   including paths that no longer exist.
7. **Verify.** Every path and symbol you name exists on this branch and every
   link resolves.
8. **Report** `arch_changed=true` with the sections edited. Commit only when the
   task asks for it.

</workflow>

<outputs>

- An edited architecture document, or no change.
- A one-line result: `arch_changed=true|false`, plus sections touched.

</outputs>

<stop-conditions>

- The target file is missing: stop and hand off to `docs-arch-create`.
- The diff is trivial: exit with `arch_changed=false`; do not pad the file.
- The diff reveals a code or contract defect: report it for `architect` or the
  pane; never fix source.
- Never touch a Miro board; board sync runs only after merge.

</stop-conditions>

<references>

- [Writing standard](./docs-arch-create/references/writing-standard.md): prose
  rules and blueprint.
- [Repository archetypes](./docs-arch-create/references/repo-archetypes.md):
  patterns for re-framing a changed repository.

</references>
