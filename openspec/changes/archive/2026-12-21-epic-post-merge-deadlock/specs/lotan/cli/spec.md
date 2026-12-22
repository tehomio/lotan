## ADDED Requirements

### Requirement: `drain status` reports `post_merge` children, `post-merge` closeout stage, and `wedged` epic drains

`lotan drain status` (`lotan.drain.status/v1` JSON and text) SHALL surface `closeout.stage == "post-merge"` with `done: false`, additive `post_merge` (omitted when empty), and `wedged: true` plus `wedged_reason` (both omitted when false) on any non-done epic drain with zero non-withheld workable beads, zero `in_progress` scope beads, and no actively progressing closeout (`nil`, `release-failed`, or `post-merge`).

#### Scenario: Wedged epic drain reports `wedged: true` and `wedged_reason`

- **WHEN** an active epic drain `E` has `11/15` closed, `0` non-withheld workable beads, `0` `in_progress`, no active integration closeout in flight, and remaining beads held in `blocked` / `needs-human`
- **THEN** `lotan drain status --json` sets `wedged: true` and a concise `wedged_reason` naming the held beads, and text output prints a `wedged:` line

#### Scenario: Actively progressing or closed epic drain omits wedged fields

- **WHEN** an active epic drain has at least one non-withheld workable or `in_progress` bead, or an active `pr-open` / `awaiting-release` closeout
- **THEN** `lotan drain status --json` omits `wedged` and `wedged_reason`

### Requirement: Supervisor `unblock` flow emits `epic-wedged` escalation wakes

`supervisorflows.UnblockFlow` SHALL include `"epic-wedged"` in `LevelKinds()` and emit one deduplicated `escalate`-severity wake (`unblock|epic-wedged|<client_id>|<epic>`) per wedged epic drain reported by its `UnblockSource` (populated from `drainstatus.Measure` in `prodUnblockSource.local`), carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`.

#### Scenario: Wedged epic drain produces a single deduplicated `epic-wedged` wake

- **WHEN** `UnblockFlow.Tick` receives a client reporting wedged epic `E`
- **THEN** it emits one `WakeException` with `flow: "unblock"`, `kind: "epic-wedged"`, `severity: "escalate"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|<client_id>|E"`
