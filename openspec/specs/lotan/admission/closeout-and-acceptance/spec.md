# lotan/admission/closeout-and-acceptance Specification

## Purpose
Bottom-up finished-epic classification, drain/backlog epic closure, integration PR merge and release confirmation gates, post-merge two-phase closeout, and isolated epic acceptance verification.

## Requirements
### Requirement: Finished epics are classified bottom-up

The scheduler SHALL judge an epic finished when no unfinished bead other than finished sub-epics lies beneath it; an epic with nothing beneath it SHALL count as finished. Finished epics SHALL be ordered bottom-up, every sub-epic before its parent.

#### Scenario: Nested empty sub-epics close bottom-up

- **WHEN** epic E contains sub-epic S1, which contains sub-epic S2, and nothing else is unfinished beneath E
- **THEN** the classifier orders S2, then S1, then E as finished

#### Scenario: A childless epic is finished

- **WHEN** epic E has no children
- **THEN** E is finished

### Requirement: A molecule epic is never closed

An epic belonging to a molecule run SHALL never be closed by the scheduler and SHALL keep every ancestor unfinished; finished epics beneath it MAY still be closed.

#### Scenario: A molecule epic keeps its parent open

- **WHEN** epic E's only child is a molecule-owned epic M with nothing beneath it
- **THEN** neither M nor E is closed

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

### Requirement: A ceiling drain keeps its epic open while work above the ceiling remains

A drain with a priority ceiling SHALL close finished sub-epics as any drain does, and SHALL NOT close its epic while any bead above the ceiling is unfinished beneath it.

#### Scenario: A ceiling drain keeps its epic open

- **WHEN** drain E has ceiling 1, a finished sub-epic S, and an unfinished P3 task
- **THEN** S is closed and E stays open

### Requirement: Epic closes run on every tick

The scheduler SHALL run its epic closes on every tick, including a paused tick and a tick with no free pane, because closing a finished epic admits no work.

#### Scenario: A paused fleet still closes

- **WHEN** the fleet is paused and an admitted epic is finished
- **THEN** the tick closes it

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

### Requirement: An epic labelled no-auto is never closed by the scheduler

The scheduler SHALL never close an epic labelled `no-auto`, in a drain or in the backlog. Such an epic that would otherwise be finished, and every ancestor that would be finished but for it, SHALL be held open; an ancestor that also has other unfinished work beneath it SHALL be unfinished, not held.

#### Scenario: A no-auto sub-epic holds its parent

- **WHEN** epic E's only unfinished child is sub-epic S labelled `no-auto` with nothing beneath it
- **THEN** neither S nor E is finished, and both are reported as held

#### Scenario: A held epic stays open in the backlog

- **WHEN** an admitted epic's only child is a childless sub-epic labelled `no-auto`
- **THEN** neither is closed

### Requirement: A failing epic close is retried and then parked

When closing an epic fails, the scheduler SHALL report an error naming the epic, SHALL close no ancestor of it that tick, and SHALL retry on the next tick; a drain containing it SHALL stay active. A successful close SHALL reset the epic's consecutive-failure count, and the count MAY reset when the scheduler process restarts.

#### Scenario: A failed close blocks its parent

- **WHEN** a drain's sub-epic S fails to close
- **THEN** S's parent is not closed that tick and the drain stays active

### Requirement: The third consecutive close failure parks the epic

On the third consecutive failure to close the same epic the scheduler SHALL label it `needs-human` and SHALL end a drain containing it with the reason `closing epic <id> failed 3 consecutive times; labelled needs-human`. An epic labelled `needs-human` SHALL never be closed by the scheduler and SHALL be held like a `no-auto` one, keeping its ancestors open.

#### Scenario: A drain survives two failures and ends on the third

- **WHEN** drain E is on a childless epic whose close fails on every tick
- **THEN** the drain is still active after ticks one and two, each reporting the failure, and on tick three E is labelled `needs-human` and the drain is cleared with that reason

#### Scenario: A backlog close is parked after three failures

- **WHEN** a finished admitted epic's close fails on three consecutive ticks
- **THEN** it is labelled `needs-human`, and later ticks no longer try to close it

#### Scenario: A parked sub-epic is not retried

- **WHEN** an admitted epic A's only child is a sub-epic S whose close fails on three consecutive ticks
- **THEN** S is labelled `needs-human`, and later ticks try to close neither S nor A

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

- **WHEN** tag `lotan/0.4.0` exists on GitHub, but the `release-please` / `publish_release` workflow run on the release merge commit completes with `conclusion == "failure"`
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

### Requirement: Server-side epic closeout for hub-managed repositories
`lotan-server` SHALL execute epic closeout (integration PR creation/tracking, release-gate confirmation, OpenSpec active-change verification, and bottom-up Dolt epic closing) directly from server-managed git mirrors using configured forge credentials, eliminating multi-worker closeout races.

#### Scenario: Hub closes a finished drained epic once its integration PR and release gate pass
- **WHEN** all children of a hub-drained epic are closed and its integration PR has merged with release confirmation
- **THEN** `lotan-server` closes the epic in Dolt, removes the completed drain entry, and broadcasts the updated drain state

### Requirement: Post-merge epic children wait for `epic/<id>` integration and target `base_ref`

Within a drained epic `E`, unfinished beads or sub-epics carrying `post-merge` (or `phase:post-merge`, case-insensitive), descendants of `post-merge` sub-epics, and transitive `blocks` dependents inside `E` SHALL form `E`'s post-merge set. Selection and hub dispatch SHALL withhold post-merge beads until `E`'s closeout reaches durable stage `post-merge`, then SHALL dispatch all remaining children of `E` targeting `[worktree] base_ref`, never `epic/<id>`.

#### Scenario: Post-merge child and transitive dependent are withheld until `epic/<id>` merges, then target `main`

- **WHEN** epic `E` has an open pre-merge child `E.1`, a `post-merge` child `E.2` (with no `blocks` edge on `E.1`), and an unlabelled child `E.3` blocked by `E.2`
- **THEN** both `E.2` and `E.3` are in `E`'s post-merge set and withheld while `E.1` is open or `epic/E -> main` is unmerged; once `E.1` closes and `epic/E -> main` merges and enters closeout stage `post-merge`, `E.2` and then `E.3` are dispatched targeting `main` instead of `epic/E`

#### Scenario: Epic with only `post-merge` children and no `epic/<id>` branch transitions to `post-merge` and targets `main`

- **WHEN** drained epic `E` has zero pre-merge children, one ready `post-merge` child `E.1`, and no `epic/E` branch on the remote
- **THEN** the closeout loop transitions `E` directly to stage `post-merge` and `E.1` is admitted branching from and targeting `[worktree] base_ref`

### Requirement: Two-phase epic closeout integrates `epic/<id>` before closing post-merge children

When all non-post-merge children of epic `E` close while post-merge children remain, the scheduler and `lotan-server` SHALL run `closeout.Gate` to integrate `epic/E -> <default>`, confirm `[release]`, and verify OpenSpec archival. Once passed with post-merge children remaining, closeout SHALL enter stage `post-merge` (keeping `pr_number`, `merge_sha`, `release_tag`) without closing `E` or reopening PRs, and SHALL close `E` once all children finish.

#### Scenario: Pre-merge completion triggers integration PR and transitions to `post-merge` without closing the epic

- **WHEN** all pre-merge children of drained epic `E` close while `post-merge` child `E.15` remains open and `origin/epic/E` is ahead of `origin/main`
- **THEN** the closeout gate opens `epic/E -> main`; once that PR squash-merges and `[release]` confirms (and OpenSpec is archived on `main`), closeout transitions to stage `post-merge`, `E` remains open, `E.15` unlocks targeting `main`, and no duplicate PR is opened even if `origin/epic/E` is retained on the remote

#### Scenario: Final post-merge child completion closes the epic with integration facts

- **WHEN** drained epic `E` is in closeout stage `post-merge` (carrying `pr_number`, `merge_sha`, and `release_tag`) and its last remaining child closes
- **THEN** the scheduler or hub closes `E`, clears its closeout (`reason: "closed"`), records the integration facts on `epic.closed`, and removes `E` from the active drain list

### Requirement: Epic acceptance gate holds `openspec_change` epic merge until `head_sha` pass or waiver

For any finished epic whose metadata (or notes fallback) names an `openspec_change` and whose effective lifecycle `[acceptance] mode` resolves to `"required"` (the default), the scheduler and `lotan-server` SHALL hold epic integration PR merge and epic closure until epic bead metadata `acceptance_json` records either `status == "passed"` for the exact current `head_sha` of `epic/<id>` or an audited `RoleAdmin` waiver pinned to that exact `head_sha`. Any new commit advancing `epic/<id>` SHALL invalidate a prior `head_sha` pass or waiver. Epics without `openspec_change`, or repositories with `[acceptance] mode = "off"`, SHALL bypass the acceptance gate.

#### Scenario: Finished `openspec_change` epic waits for `head_sha`-pinned acceptance pass

- **WHEN** all implementation children under an `openspec_change` epic close and `origin/epic/<id>` is ahead of `origin/main` at commit `SHA1` with no `acceptance_json` pass or waiver for `SHA1`
- **THEN** the closeout gate holds the epic open and refuses to merge its integration PR until acceptance passes or is waived for `SHA1`

#### Scenario: Advancing `epic/<id>` invalidates a previous acceptance pass

- **WHEN** `acceptance_json` records `status == "passed"` for `SHA1` and a subsequent commit pushes `SHA2` to `epic/<id>`
- **THEN** `SHA1`'s attestation no longer satisfies the gate for `SHA2`, and merge remains blocked until `SHA2` passes acceptance or receives a `RoleAdmin` waiver

#### Scenario: Non-OpenSpec epic or `mode = "off"` bypasses acceptance gate

- **WHEN** a finished epic carries no `openspec_change` (or `[acceptance] mode = "off"` is configured)
- **THEN** closeout proceeds without requiring an acceptance run or waiver

### Requirement: Dispatched isolated acceptance worker with bounded remediation and guardrail escalation

When an `openspec_change` epic needs acceptance for the current `head_sha` of `epic/<id>`, `hubdispatch` (via `DispatchLease` with `workflow = "acceptance"` and `target_branch = "epic/<id>"`) or the standalone scheduler SHALL dispatch an isolated read-only acceptance worker running `lotan-epic-acceptance` (`plan-architect` + `sdet` + hermetic checks) on that exact `head_sha`. The worker SHALL emit a structured JSON report (`lotan.epic.acceptance.report/v1`); the hub or scheduler SHALL validate its schema, `head_sha` pin, round cap (`max_remediation_rounds`, default `2`), and guardrails (`never_unattended`, `needs-human`, `spec-contradiction`). On a remediable failure within the round cap, the hub or scheduler SHALL atomically file deduplicated child remediation beads under the epic so the active drain builds them onto `epic/<id>`; on guardrail violation, round-cap exhaustion, or a malformed/mismatched-SHA report, it SHALL fail closed to `status = "escalated"`, file zero remediation beads, and escalate to a human.

#### Scenario: Remediable acceptance gaps file child remediation beads within round cap

- **WHEN** an acceptance worker reports `verdict = "fail"` at round `1` of `2` with a blocking `missing-requirement` gap carrying no guarded labels
- **THEN** the hub or scheduler persists `status = "remediating"` and `rounds_used = 1` in `metadata.acceptance_json`, atomically creates the deduplicated child remediation bead under the epic, and releases the epic bead back to `open` so the active drain builds the fix onto `epic/<id>`

#### Scenario: Guardrail violation, round-cap exhaustion, or malformed report escalates fail-closed

- **WHEN** an acceptance worker reports a `spec-contradiction` or `needs-human` gap, carries a `never_unattended` label, exceeds `max_remediation_rounds`, or emits a malformed or wrong-`head_sha` report
- **THEN** the hub or scheduler persists `status = "escalated"` in `metadata.acceptance_json`, creates zero remediation beads, holds the epic PR merge, and alerts the operator or connected supervisors
