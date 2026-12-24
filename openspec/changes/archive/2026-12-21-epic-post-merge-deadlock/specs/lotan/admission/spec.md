## ADDED Requirements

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

### Requirement: Active runs whose tracker bead becomes `blocked` are parked automatically

When `refreshBlockers` reads `bd` for a non-closed active run and observes `status == "blocked"` while `!run.Blocked`, the scheduler SHALL journal `run.blocked` (`reason: "bd status is blocked"`, empty `blocked_by`) so `parkRuns` culls the pane and frees the slot without changing `bd`'s status. If `bd` later reports a workable status with zero open `blocks` dependencies for a run carrying that status-derived block, `refreshBlockers` SHALL journal `run.unblocked`.

#### Scenario: Worker sets `bd` status to `blocked` and stops without calling `lotan blocked`

- **WHEN** an active run's bead transitions to `status == "blocked"` in `bd` with no open `blocks` dependencies and no worker-written `run.blocked`
- **THEN** `refreshBlockers` journals `run.blocked` (`reason: "bd status is blocked"`), `parkRuns` culls the pane freeing its slot (`HoldsSlot() == false`), `bd` retains `status == "blocked"`, and the run is not flagged `stalled`
