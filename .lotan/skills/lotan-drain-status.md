---
name: lotan-drain-status
description: Reports drain progress by running lotan drain status for one entry or all and relaying the output verbatim. Not for adding or removing drain entries, or for computing counts from bd or the journal.
---

# Drain status — report drain progress by running lotan drain status
*Canonical agent-neutral skill. Harness adapters must
point here rather than duplicating this content.*

A thin wrapper: the CLI owns the measurement, this skill only runs it and
relays the result. The repository policy for epic-close and OpenSpec
archive-hold is in [the lifecycle selection reference](../../docs/scheduler-lifecycle-selection.md#finished-epics-are-closed); reading it is not required to run this wrapper.

<when-to-use>

The requester asks how a drain, or every drain, is progressing. To add or remove an entry, use the lotan-drain skill ([`lotan-drain.md`](./lotan-drain.md)).

</when-to-use>

<workflow>

- `lotan drain status` reports every entry; `lotan drain status <id>`
  reports one. Relay the fixed-format text output verbatim in a fenced block.
- Use `lotan drain status [<id>] --json` only when the caller needs
  machine-readable output. Relay the JSON verbatim; do not re-derive or rename
  its fields, the CLI defines them once.

</workflow>

<stop-conditions>

A non-zero exit: relay the command, its stderr and its exit status verbatim. Do
not fall back to querying bd, the journal or the tracker to compute the numbers
yourself.

</stop-conditions>
