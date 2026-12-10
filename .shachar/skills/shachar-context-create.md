---
name: shachar-context-create
description: Create, trim or restructure repository agent context (AGENTS.md, harness entrypoints, .agents/docs/ pages) from the active standards, keeping always-loaded text to invariants, commands and pointers. Invoke through shachar-context-author; not for auditing, testing or measuring.
disable-model-invocation: true
---

<when-to-use>

[`shachar-context-author`](./shachar-context-author.md) routed a request to write
or restructure context, and the placement gate kept it on a context surface.

</when-to-use>

<workflow>

1. **Read the standards:** `shachar context standards` prints limits and every
   rule. Write from that output, not from memory; it may carry a repository
   overlay (`--standards <file>`) and `.agents/instruction-budget.toml` caps.
2. **Measure before writing:** `shachar context audit <repo>` reports the
   session-start budget roll-up. Every byte added to an always-loaded file must
   displace something less useful or stay inside the limit.
3. **Write the entrypoint** as invariants, exact commands and one-hop pointers.
   Put critical constraints and prohibitions at the top or bottom, never in the
   middle. Leave out what the model already does, the repository tree and
   volatile state (dates, counters, status tables).
4. **Move depth out:** explanations and gotchas become `.agents/docs/` pages
   linked once from the entrypoint and indexed in `.agents/docs/README.md`;
   never copy a `docs/` page into `AGENTS.md`, link it.
5. **Keep harness entrypoints thin:** `CLAUDE.md`, `GEMINI.md` and `.cursorrules`
   point to or symlink `AGENTS.md` instead of diverging copies.
6. **Hand off:** run [`shachar-context-audit`](./shachar-context-audit.md) and
   [`shachar-context-test`](./shachar-context-test.md) until clean.

</workflow>

<stop-conditions>

- The standards command fails or the overlay is refused: report it; never write
  from memory.
- The content fails the placement gate: return to
  [`shachar-context-author`](./shachar-context-author.md).

</stop-conditions>
