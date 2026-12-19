---
name: lotan-drain
description: Adds an epic or a single bead to the scheduler's drain list, or removes one, when the requester asks the fleet to work or stop working it. Not for reporting drain progress, building the bead, or editing labels or the journal by hand.
---

# Drain work

<when-to-use>

Use when the requester asks the fleet to work an epic or one loose bead, or stop draining an entry. Nothing enters the drain list automatically except an accepted `planning-pr` Research epic (auto-drain on publish, unless the requester opted out at approval); any other entry needs an explicit request.

</when-to-use>

<workflow>

## Adding an epic

```sh
lotan drain add <epic-id> [--max-priority N] [--note TEXT]
```

The ceiling `N` (0..4) limits which descendants are admitted. The note is free text shown in `lotan drain list`. Every descendant is eligible except `no-auto` beads.

## Idempotent add (`--if-absent`)

```sh
lotan drain add <id> --if-absent [--note TEXT]
```

Use `--if-absent` from scripts and Research publish, where re-adding is normal.
It exits 0 and writes nothing when the target is already a drain (its ceiling,
note and allowances are kept, never updated), or is covered by an active parent
drain. An epic containing an active drain, or with no unfinished child beads, is
skipped with a `warning:` on stderr, also exit 0. `--json` adds `"skipped": true`
and `"skip_reason"` on a skip. Every other refusal still exits 2.

## Adding a loose bead

```sh
lotan drain add <bead-id> [--note TEXT]
```

On a non-epic bead this creates a one-bead drain. It takes no `--max-priority`: the CLI refuses a ceiling for a bead. Naming the bead is its consent and waives `no-auto` for that bead only. The drain ends when the bead closes. The CLI refuses a bead already under an active drain; relay the refusal, do not work around it.

## Priority

Each entry is ranked by its own bd priority, read fresh every tick. A lower-priority entry gets a slot only when every higher-priority entry has no workable candidate that tick; equal-priority entries split the fleet, fewest active runs first. To change an entry's rank, run `bd update <id> --priority N` only when the requester asks for it.

## Removing

Confirm the id with the requester first, then run:

```sh
lotan drain remove <id>
```

Removal stops new admissions under that entry; it does not stop runs already in flight.

## Checking

Run `lotan drain list` for the entries. Use the `lotan-drain-status` skill (which runs `lotan drain status`) for progress. Never read or edit the journal, compute drain state from bd yourself, or add or remove the `auto` label as a substitute for a drain entry.

</workflow>

<stop-conditions>

Relay a non-zero exit from `lotan drain ...` verbatim with its command. Never retry with different flags unprompted.

</stop-conditions>
