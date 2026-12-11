# shachar/cli Specification Delta

## MODIFIED Requirements

### Requirement: `drain status` is the CLI-owned drain measurement

`shachar drain status [<id>]` SHALL measure active drains in rank order and emit fixed-format text plus `--json` under schema `shachar.drain.status/v1`, including optional `closeout` (omitted when absent) alongside all existing fields. When an entry has an active `closeout`, `done` SHALL be `false`, text output SHALL omit `, done`, and text output SHALL print a `closeout:` line naming stage and PR/release URLs. No skill, formula, or script recomputes these fields.

#### Scenario: JSON is stable

- **WHEN** `shachar drain status --json` runs twice with two active drains and no tracker or journal change
- **THEN** both outputs are byte-identical and carry schema `shachar.drain.status/v1`

#### Scenario: Epic in closeout is not marked done

- **WHEN** epic drain E has 10/10 child beads closed and `Board.EpicCloseouts["E"]` is in stage `awaiting-release` with PR `#45` and release run URL
- **THEN** `shachar drain status --json` emits `done: false` and `closeout.stage: "awaiting-release"` with PR and release run URLs, and text output omits `, done` and prints a `closeout:` line naming stage and URLs

### Requirement: Tick report lists epic closes

The tick report SHALL carry `epic-closed` actions in close order, `epic-integration` when an integration PR is open or awaiting merge, and `epic-closeout` when held in release confirmation or `release-failed`. Each `focuses` entry in `tick --json` (and `reports.jsonl`) SHALL carry `closeout` when active. Failed closes SHALL appear in `errors` with their consecutive-failure count.

#### Scenario: A tick closes two epics

- **WHEN** a tick closes sub-epic S and then epic E
- **THEN** its actions include `epic-closed` for S followed by `epic-closed` for E

#### Scenario: A tick holding an epic in release confirmation reports closeout state

- **WHEN** drain E is in `awaiting-release` on a tick
- **THEN** the tick report includes an `epic-closeout` action for E and E's `focuses` entry carries its `closeout` object

#### Scenario: A failed close is an error

- **WHEN** closing epic E fails for the first time
- **THEN** the report's errors name E with `(1/3 consecutive)` and no `epic-closed` action names E

### Requirement: Worktree sweep removes merged trees

When a closed bead's clean tree is merged—tip is an ancestor of `refs/remotes/origin/main`, or `gh` reports its PR into `main` or `epic/*` as `MERGED` with `headRefOid` equal to the tip—the sweep SHALL remove the tree and delete the local branch (detached trees judged by tip alone). A merged PR for another tip SHALL NOT count, and a failed `gh` read SHALL keep both branch and tree.

#### Scenario: Branch advanced after its merge

- **WHEN** a closed bead's clean tree is on a branch whose merged PR's head commit is not the tree's tip, and the tip is not in origin/main
- **THEN** the sweep treats the work as unmerged and, past the grace, saves it under `refs/shachar/reaped/<branch>` before removing the tree

#### Scenario: Squash-merged branch

- **WHEN** a closed bead's clean tree is on a branch whose PR gh reports MERGED with that PR's head commit equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

#### Scenario: Squash-merged child branch into `epic/*`

- **WHEN** a closed child bead's clean tree is on a branch whose PR targeting `epic/lotan-ziz` gh reports MERGED with `headRefOid` equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

## ADDED Requirements

### Requirement: status surfaces active epic closeouts and lifecycle release policy

`shachar status` (text and `--json`) SHALL include active `closeout` state on each matching `drains[]` entry (omitted when absent) and resolved `release` under `lifecycle`. When an epic newly enters `release-failed` or human-gated `awaiting-release-pr`, the conductor SHALL emit one scrubbed WARN notice and, when `[compact].enabled` is true with a live home pane, type one scrubbed fixed-wording alert line once per episode without interpolating tracker or workflow text.

#### Scenario: Status JSON exposes lifecycle release policy and drain closeout

- **WHEN** `.agents/lifecycle.toml` configures `[release] mode = "release-please"` and active drain E has a folded `release-failed` closeout
- **THEN** `shachar --json status` includes `lifecycle.release.value == "release-please"` and `drains[0].closeout.stage == "release-failed"`, and text output renders both
