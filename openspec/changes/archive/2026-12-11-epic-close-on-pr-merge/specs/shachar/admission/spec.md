# shachar/admission Specification Delta

## MODIFIED Requirements

### Requirement: A drain closes the epics it finishes

On every tick, for each active drain, the scheduler SHALL close every finished sub-epic beneath the drain's epic bottom-up and then the drain's epic itself once it passes its closeout gate, with close reason `nothing unfinished is left under it`. An epic held in closeout SHALL remain open and its drain SHALL remain active until closeout completes. An epic closed earlier in a tick SHALL count as finished for the rest of that tick and SHALL never be closed twice.

#### Scenario: A drain closes its sub-epics and then its epic

- **WHEN** drain E's only unfinished beads are sub-epic S1 (childless) and sub-epic S2 (every child closed), and no `epic/E` remote branch or active closeout exists
- **THEN** one tick closes S1 and S2 before E, and then clears the drain as drained

#### Scenario: A childless focused epic is closed

- **WHEN** drain E is set on an epic with no children and no `epic/E` remote branch
- **THEN** the next tick closes E and clears the drain

#### Scenario: A drain with an unmerged integration branch stays active

- **WHEN** all children of drain E are closed and `origin/epic/E` has commits ahead of `[worktree] base_ref`
- **THEN** E stays open with closeout stage `pr-open`, and drain E remains active until the integration PR merges and configured release confirmation succeeds

### Requirement: The backlog closes the finished epics this fleet admits

On every tick the scheduler SHALL close, bottom-up as a drain does, every finished epic outside every active drain's subtree that this fleet's epic admission admits (with its finished sub-epics, childless epics included), subject to the same closeout gate as a drain epic. It SHALL never close from the backlog an epic this fleet does not admit, one inside a drain, or one whose `epic/<id>` branch or release closeout is still pending.

#### Scenario: An admitted finished epic is closed

- **WHEN** no drain is active and an `auto` epic of a domain the fleet serves has every child closed and no `epic/<id>` remote branch
- **THEN** the tick closes it

#### Scenario: Removing a drain does not bypass the closeout gate

- **WHEN** drain E is removed while `origin/epic/E` still has unmerged commits ahead of `[worktree] base_ref` (or while E has an active closeout awaiting release confirmation)
- **THEN** the backlog pass holds E open under the closeout gate and SHALL NOT close E over unmerged or unreleased work

#### Scenario: Another fleet's epic is untouched

- **WHEN** a finished `auto` epic carries a domain this fleet does not serve, or carries no `auto`
- **THEN** the tick does not close it

#### Scenario: A finished sub-epic of an open epic

- **WHEN** an admitted epic has an unfinished task and a finished sub-epic
- **THEN** the sub-epic is closed and the epic stays open

### Requirement: An epic whose OpenSpec change is still active is never closed

The scheduler SHALL never close a finished epic whose `metadata.openspec_change` (or `notes` fallback `openspec=<change>`) names an active `openspec/changes/<change>/` directory on its base ref, or is unreadable/invalid, unless `terminal_gate` is `commit`, `draft-pr`, or `ready-pr`. With an active `epic/<id>` branch or closeout, an active change on the base ref SHALL NOT retire the drain or block integration PR creation; the scheduler SHALL re-check fetched `base_ref` after merge and release.

#### Scenario: A capability epic waits for its archive

- **WHEN** an admitted epic's children are all closed, no `epic/<id>` branch exists, and its `openspec_change` directory still exists on the base ref
- **THEN** the tick does not close it

#### Scenario: The archive releases the epic

- **WHEN** the same epic's change directory is absent from the base ref on a later tick
- **THEN** that tick closes it

#### Scenario: An archive on `epic/<id>` does not deadlock integration PR creation

- **WHEN** all children of drain E are closed, E names an active `openspec_change` archived on `epic/E` (still on `origin/main`), and `origin/epic/E` is ahead of `origin/main`
- **THEN** the scheduler keeps drain E active, opens/tracks `epic/E -> main` as `pr-open`, and closes E after merge and release confirmation once fetched `origin/main` lacks `openspec/changes/<change>/`

#### Scenario: An unarchived change still blocks close after integration merge

- **WHEN** `epic/E` merges into `main` without archiving E's `openspec_change`
- **THEN** fetched `origin/main` still contains `openspec/changes/<change>/` and the scheduler holds E open rather than closing it

#### Scenario: An unreadable change holds

- **WHEN** reading the change from the base ref fails
- **THEN** the epic stays open and the report carries one error naming the change

## ADDED Requirements

### Requirement: Epic closeout gates closure on integration PR merge and release confirmation

When all children under epic `<id>` are closed and `<remote>/epic/<id>` is ahead of `base_ref` (or closeout is active), the scheduler SHALL hold the epic open until its integration PR merges AND resolved `[release]` confirmation succeeds. It SHALL never call `gh pr merge`, SHALL open missing PRs idempotently, SHALL mark closed-unmerged PRs `release-failed`, and SHALL close branchless/0-ahead epics immediately.

#### Scenario: Integration PR merged under release mode `none`

- **WHEN** lifecycle `[release] mode` resolves to `none` and `epic/lotan-abc`'s integration PR merges into `main`
- **THEN** the next tick clears closeout state, closes `lotan-abc`, and retires its drain

#### Scenario: Release Please mode confirms workflow success on merged release PR

- **WHEN** `[release] mode` is `release-please`, `epic/lotan-abc` merges to `main` at `merge_sha`, `release-please` succeeds on `merge_sha`, a Release Please PR whose merge commit is a descendant of `merge_sha` merges, and `release-please` on that merge commit finishes with `conclusion == "success"`
- **THEN** the scheduler confirms the release, closes `lotan-abc`, and retires its drain

#### Scenario: Release Please mode auto-skips non-releasing epic commits

- **WHEN** `[release] mode` is `release-please`, `epic/lotan-abc` merges at `merge_sha` with only non-releasing commits (`docs:`/`chore:`), `release-please` finishes `success` on `merge_sha`, and no open or merged Release Please PR covers `merge_sha`
- **THEN** the scheduler confirms no release was triggered, closes `lotan-abc`, and retires its drain without hanging

#### Scenario: Batched Release Please PR releases multiple epics

- **WHEN** epics `lotan-a` (`merge_sha` A) and `lotan-b` (`merge_sha` B) are in `awaiting-release-pr` and one Release Please PR merges at commit R that is a descendant of both A and B
- **THEN** both advance to `awaiting-release` watching R and close once the release workflow on R completes `success`

#### Scenario: Failed publish workflow holds epic open and recovers on re-run

- **WHEN** tag `shachar/0.4.0` exists on GitHub, but the `release-please` / `publish_release` workflow run on the release merge commit completes with `conclusion == "failure"`
- **THEN** the scheduler transitions the epic to `release-failed`, keeps the epic and its drain open without re-running the workflow, and automatically closes the epic on a later tick once a newer run on that commit completes `success`

#### Scenario: Workflow and command release modes

- **WHEN** `[release] mode` resolves to `workflow` naming `["publish"]` (or `command` running a read-only probe)
- **THEN** the scheduler holds the epic in `awaiting-release` until all named workflows complete `success` (or the probe exits `0`; exit `75` stays pending; any other non-zero exit enters `release-failed`)

#### Scenario: Closed-unmerged integration PR does not loop PR creation

- **WHEN** `origin/epic/lotan-abc` is ahead of `origin/main` and its most recent PR was closed without merging
- **THEN** the scheduler transitions closeout to `release-failed` naming the closed PR and SHALL NOT create a duplicate PR

### Requirement: Epic integration PR title derives its Conventional Commit type

When opening an integration PR for `epic/<id>`, the scheduler SHALL derive the Conventional Commit type from commits in `<base>..<remote>/epic/<id>` using precedence `feat > fix > hotfix > perf > refactor > build > ci > test > docs > chore` (preserving `!` for breaking commits and defaulting to `feat` when unrecognized), formatting `<type>(<slug>): <epic-title>` instead of hardcoding `feat`.

#### Scenario: Docs-only epic opens a `docs` integration PR

- **WHEN** all commits in `origin/main..origin/epic/lotan-doc` have `docs:` or `chore:` subjects
- **THEN** the scheduler creates the integration PR titled `docs(doc): <epic-title>`

#### Scenario: Mixed fix and chore epic opens a `fix` integration PR

- **WHEN** commits in `origin/main..origin/epic/lotan-bug` include `fix(api): ...` and `chore: ...`
- **THEN** the scheduler creates the integration PR titled `fix(bug): <epic-title>`
