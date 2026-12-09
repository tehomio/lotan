---
name: shachar-persona-create
description: Create or restructure one agent persona from the active standards, with a justified seat, minimal body and eval cases. Invoke through shachar-persona-author; not for auditing, testing or measuring.
disable-model-invocation: true
---

<when-to-use>

[`shachar-persona-author`](./shachar-persona-author.md) routed a request to write
a new persona or restructure one, and the seat check approved it.

</when-to-use>

<workflow>

1. **Read the standards:** `shachar persona standards` prints limits, the canonical
   section tags and every rule. Scaffold from that output, not from memory; it may
   carry a repository overlay (`--standards <file>`).
2. **Justify the seat:** the work, tool authority, tier and hand-offs no sibling
   owns; each escalation target must exist in the roster.
3. **Write the description** as when to delegate: third person, triggers, one exclusion.
4. **Write a minimal body** with the declared XML section tags in canonical order,
   each alone on its line with blank lines around it. Never restate what adapter
   templates render (context brief, spawn protocol, tool binding) or a checklist a
   canonical page owns; link it. Leave the tier to the ladder; withhold tools by
   exclusion, not prose alone.
5. **Wire it:** an owned persona needs its source plus its manifest entry
   (description, role, tier binding), core or overlay. Keep evals in
   `evals/evals.json` beside it.
6. **Hand off:** render adapters, then run
   [`shachar-persona-audit`](./shachar-persona-audit.md) and
   [`shachar-persona-test`](./shachar-persona-test.md) until clean.

</workflow>

<stop-conditions>

- The standards command fails or the overlay is refused: report it; never scaffold
  from memory.
- The seat check fails or the roster is at its cap: return to
  [`shachar-persona-author`](./shachar-persona-author.md).

</stop-conditions>
