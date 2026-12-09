---
name: shachar-drain
description: add an epic or a single bead to the scheduler's drain list, or remove one.
---

# Drain work

<when-to-use>

Use when the requester asks the fleet to work an epic or one loose bead, or stop draining an entry. Nothing enters the drain list automatically; only an explicit request does.

</when-to-use>

<workflow>

## Adding an epic

```sh
shachar drain add <epic-id> [--max-priority N] [--note TEXT]
```

The ceiling `N` (0..4) limits which descendants are admitted. The note is free text shown in `shachar drain list`. Every descendant is eligible except `no-auto` beads.

## Adding a loose bead

```sh
shachar drain add <bead-id> [--note TEXT]
```

On a non-epic bead this creates a one-bead drain. It takes no `--max-priority`: the CLI refuses a ceiling for a bead. Naming the bead is its consent and waives `no-auto` for that bead only. The drain ends when the bead closes. The CLI refuses a bead already under an active drain; relay the refusal, do not work around it.

## Priority

Each entry is ranked by its own bd priority, read fresh every tick. A lower-priority entry gets a slot only when every higher-priority entry has no workable candidate that tick; equal-priority entries split the fleet, fewest active runs first. To change an entry's rank, run `bd update <id> --priority N` only when the requester asks for it.

## Removing

Confirm the id with the requester first, then run:

```sh
shachar drain remove <id>
```

Removal stops new admissions under that entry; it does not stop runs already in flight.

## Checking

Run `shachar drain list` for the entries. Use the `shachar-drain-status` skill (which runs `shachar drain status`) for progress. Never read or edit the journal, compute drain state from bd yourself, or add or remove the `auto` label as a substitute for a drain entry.

</workflow>

<stop-conditions>

Relay a non-zero exit from `shachar drain ...` verbatim with its command. Never retry with different flags unprompted.

</stop-conditions>
