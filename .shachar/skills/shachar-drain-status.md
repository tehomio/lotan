# Drain status — report drain progress by running shachar drain status
*Canonical agent-neutral skill. Harness adapters must
point here rather than duplicating this content.*

A thin wrapper: the CLI owns the measurement, this skill only runs it and
relays the result. The repository policy for epic-close and OpenSpec
archive-hold is in [the lifecycle selection reference](../../docs/scheduler-lifecycle-selection.md#finished-epics-are-closed); reading it is not required to run this wrapper.

<when-to-use>

The requester asks how a drain, or every drain, is progressing. To add or remove an entry, use the shachar-drain skill ([`shachar-drain.md`](./shachar-drain.md)).

</when-to-use>

<workflow>

- `shachar drain status` reports every entry; `shachar drain status <id>`
  reports one. Relay the fixed-format text output verbatim in a fenced block.
- Use `shachar drain status [<id>] --json` only when the caller needs
  machine-readable output. Relay the JSON verbatim; do not re-derive or rename
  its fields, the CLI defines them once.

</workflow>

<stop-conditions>

A non-zero exit: relay the command, its stderr and its exit status verbatim. Do
not fall back to querying bd, the journal or the tracker to compute the numbers
yourself.

</stop-conditions>
