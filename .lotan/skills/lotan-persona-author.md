---
name: lotan-persona-author
description: Load when creating, revising, auditing, testing or evaluating an agent persona (a subagent role prompt), including deciding whether work needs a new seat at all. Not for merely acting as a persona or for authoring skills or unrelated code changes.
---

<when-to-use>

Any request to add, restructure, retire, review, test or measure a persona; not to
follow a persona's own instructions.

</when-to-use>

<workflow>

1. **Seat check first.** Every seat adds a catalog entry and a hand-off to every
   delegating session. Prefer a skill, a brief or an existing persona unless one
   agent with this prompt could not do the work: different tool authority, tier or an
   independent reviewer. `lotan persona standards` shows any roster cap; at the
   cap, a new seat needs a retirement.
2. **Dispatch** and load exactly one sibling:
   - write or restructure a persona: [create](./lotan-persona-create.md);
   - judge it against the standards: [audit](./lotan-persona-audit.md);
   - prove it is well formed, offline: [test](./lotan-persona-test.md);
   - measure whether the seat earns its cost: [eval](./lotan-persona-eval.md).
3. **Edit sources, never adapters:** the neutral source and its manifest entry;
   re-render generated agents with the checkout's adapter render task.
4. **Close the loop:** `lotan persona audit <path>` and `lotan persona test
   <path>` must exit 0.

</workflow>

<stop-conditions>

- The need is a rule or procedure, not a role: say so and stop.
- A linked sibling is missing: run `lotan verify`, then `lotan update
  --assets-only` (`--user` for a home install).

</stop-conditions>
