---
name: docs-arch-audit
description: Audits ARCHITECTURE.md read-only against live code, and optionally a Miro frame, reporting drift, missing error-handling strategy, leaked internals and prose-rule violations. Not for editing repository files or changing any board.
---

# docs-arch-audit — find drift between architecture docs and code

<when-to-use>

Someone needs a verdict on whether the architecture document, and optionally its
board frame, still matches the repository. Do not load it to fix findings
([`docs-arch-update`](./docs-arch-update.md)), to write a first version
([`docs-arch-create`](./docs-arch-create.md)), or to publish diagrams
([`docs-arch-miro-sync`](./docs-arch-miro-sync.md)).

</when-to-use>

<inputs>

- Policy: `lotan --json status | jq .lifecycle.architecture`.
- Optional scope: a section name, or a request to include the Miro frame.

</inputs>

<workflow>

1. **Load the document** at `path.value`. If missing, report that as the single
   finding and stop.
2. **Check claims against code.** For each named path, binary, package,
   protocol, store, and dependency, confirm it exists and does what the text
   says. Also look for significant components the document omits.
3. **Check the blueprint.** All five sections from
   [writing-standard](./docs-arch-create/references/writing-standard.md) must
   be present, in that order, and the error-handling strategy must live in this
   document.
4. **Check altitude.** Flag line-level internals, copied code, and operational
   detail that belongs in `docs/` pages.
5. **Check prose rules.** Sample for passive voice, sentences over 25 words
   (20 for procedures), mixed terms for one concept, fluff, and headings that
   are not sentence case.
6. **Check the board, only if asked and enabled.** Read the repo's frame with
   the read-only calls `canvas_search` and `canvas_read_as_svg` (protocol in
   [docs-arch-miro-sync](./docs-arch-miro-sync.md)). Compare labels with the
   document's containers. If Miro MCP is unavailable, warn and skip this
   step; never fail the audit for it.
7. **Report findings** ordered by severity, each with a file path, a quoted
   claim, and the evidence that contradicts it.

</workflow>

<outputs>

- A findings list: severity, location, claim, evidence, suggested fix.
- A verdict: `current`, `drifted`, or `missing`.

</outputs>

<stop-conditions>

- Never edit files, and never call `canvas_create_from_svg` or
  `canvas_update_from_svg`; this skill is read-only.
- Do not guess: a claim you cannot verify in the tree is reported as
  unverified, not as wrong.
- Policy resolution failure stops the audit with the error reported.

</stop-conditions>

<references>

- [Writing standard](./docs-arch-create/references/writing-standard.md): the
  rules each finding is judged against.

</references>
