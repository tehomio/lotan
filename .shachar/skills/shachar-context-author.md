---
name: shachar-context-author
description: Load when creating, revising, auditing, testing or evaluating agent context files (AGENTS.md, CLAUDE.md, GEMINI.md, .cursorrules, .agents/docs/), including deciding whether guidance belongs in always-loaded context at all. Not for authoring skills or personas or for human-facing docs/ pages.
---

<when-to-use>

Any request to add, trim, restructure, review, test or measure repository agent
context; not to follow the guidance those files already carry.

</when-to-use>

<workflow>

1. **Placement gate first.** Every always-loaded line is paid on every session and
   dilutes attention. Place each instruction on exactly one surface: an invariant,
   command or pointer needed by every task goes in `AGENTS.md`; a procedure used on
   demand is a skill; a role boundary is a persona; a durable gotcha or deep
   explanation is an `.agents/docs/` page; human-facing prose is `docs/`. If nothing
   needs to be always-loaded, say so and stop.
2. **Dispatch** and load exactly one sibling:
   - write, trim or restructure context: [create](./shachar-context-create.md);
   - judge it against the standards: [audit](./shachar-context-audit.md);
   - prove it is well formed, offline: [test](./shachar-context-test.md);
   - measure whether an edit earns its cost: [eval](./shachar-context-eval.md).
3. **Edit sources, never generated files:** a harness entrypoint that the checkout
   renders or symlinks from `AGENTS.md` is changed at `AGENTS.md`.
4. **Close the loop:** `shachar context audit <path>` and `shachar context test
   <path>` must exit 0.

</workflow>

<stop-conditions>

- The need is a procedure or a role, not context: route to the skill or persona
  lifecycle and stop.
- A linked sibling is missing: run `shachar verify`, then `shachar update
  --assets-only` (`--user` for a home install).

</stop-conditions>
