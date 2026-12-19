---
name: lotan-ux-research
description: Maps user tasks, runs a heuristic evaluation, inventories friction and defines success metrics for an interface before design starts. Invoke through lotan-ux; not for visual design, building or verifying.
disable-model-invocation: true
---

# UX research — understand the task before shaping the screen

<when-to-use>

[`lotan-ux`](./lotan-ux.md) routed a request to find out what people are
trying to do and where the current interface fails them, on any surface.

</when-to-use>

<inputs>

- The surface and policy from [`lotan-ux`](./lotan-ux.md).
- The interface under study: running app, screenshots, source, or only a
  description.

</inputs>

<workflow>

1. **Name the users and jobs.** List each user role and the tasks they come to
   do, ordered by frequency and cost of failure. Prefer observed evidence
   (logs, tickets, the code's own flows) over assumption; mark the rest as
   assumption.
2. **Map each flow** from trigger to done: steps, decisions, waiting, error
   exits. Count steps, context switches and places where the user must
   remember rather than recognize.
3. **Evaluate against the heuristics** in
   [industry principles](./lotan-ux/references/industry-principles.md), and
   the accessibility baseline in
   [accessibility and ergonomics](./lotan-ux/references/accessibility-and-ergonomics.md).
   Record each friction point with the heuristic it breaks, where it occurs
   and how often it bites.
4. **Define success metrics** with the HEART framing from the principles leaf:
   pick the one or two dimensions that matter, with a measurable signal each
   (task completion, time on task, error rate), plus a baseline when one
   exists.
5. **Return** a ranked friction inventory, the proposed metrics and the open
   questions that only a user or owner can answer. Do not propose visual
   solutions; that is [design](./lotan-ux-design.md).

</workflow>

<outputs>

A ranked friction list (heuristic, location, impact), flow maps, success
metrics with signals, and assumptions marked as such.

</outputs>

<stop-conditions>

- No interface, flow or description to study: ask for one; do not invent users.
- A finding would need data you cannot reach: record it as an open question,
  not as a conclusion.

</stop-conditions>
