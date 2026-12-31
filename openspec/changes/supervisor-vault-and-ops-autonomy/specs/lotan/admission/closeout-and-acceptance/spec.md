## MODIFIED Requirements

### Requirement: Post-merge epic children wait for `epic/<id>` integration and target `base_ref`

Within a drained epic `E`, unfinished beads or sub-epics carrying `post-merge` (or `phase:post-merge`, case-insensitive), descendants of `post-merge` sub-epics, and transitive `blocks` dependents inside `E` SHALL form `E`'s blocking post-merge set. Unfinished beads carrying `post-merge-chore` (or `phase:post-merge-chore`, case-insensitive) without a blocking `post-merge` label SHALL form `E`'s non-blocking post-merge chore set. Selection and hub dispatch SHALL withhold both blocking post-merge beads and post-merge chores until `E`'s integration branch merges to the default branch, then SHALL dispatch remaining work targeting `[worktree] base_ref`, never `epic/<id>`.

#### Scenario: Post-merge child and transitive dependent are withheld until `epic/<id>` merges, then target `main`

- **WHEN** epic `E` has an open pre-merge child `E.1`, a `post-merge` child `E.2` (with no `blocks` edge on `E.1`), and an unlabelled child `E.3` blocked by `E.2`
- **THEN** both `E.2` and `E.3` are in `E`'s blocking post-merge set and withheld while `E.1` is open or `epic/E -> main` is unmerged; once `E.1` closes and `epic/E -> main` merges and enters closeout stage `post-merge`, `E.2` and then `E.3` are dispatched targeting `main` instead of `epic/E`

#### Scenario: Epic with only `post-merge` children and no `epic/<id>` branch transitions to `post-merge` and targets `main`

- **WHEN** drained epic `E` has zero pre-merge children, one ready `post-merge` child `E.1`, and no `epic/E` branch on the remote
- **THEN** the closeout loop transitions `E` directly to stage `post-merge` and `E.1` is admitted branching from and targeting `[worktree] base_ref`

#### Scenario: Non-blocking `post-merge-chore` child is withheld before merge without blocking parent closure after merge

- **WHEN** epic `E` has pre-merge child `E.1` and `post-merge-chore` child `E.2` (such as a Miro diagram sync)
- **THEN** `E.2` is withheld while `E.1` builds on `epic/E`, never dispatched onto `epic/E`, and is excluded from the blocking post-merge set once `epic/E -> main` merges

### Requirement: Two-phase epic closeout integrates `epic/<id>` before closing post-merge children

When all non-post-merge children of epic `E` close while blocking `post-merge` children remain, the scheduler and `lotan-server` SHALL run `closeout.Gate` to integrate `epic/E -> <default>`, confirm `[release]`, and verify OpenSpec archival. Once passed with blocking post-merge children remaining, closeout SHALL enter stage `post-merge` (keeping `pr_number`, `merge_sha`, `release_tag`) without closing `E` or reopening PRs, and SHALL close `E` once all blocking post-merge children finish. When only non-blocking `post-merge-chore` children remain after integration passes, closeout SHALL detach each remaining chore as a `discovered-from` follow-up targeting `base_ref` and SHALL close `E` immediately with integration facts so downstream epics blocked on `E` unblock natively in Dolt. While a hub drain carries `hold_closeout = true`, `hubdispatch` SHALL continue building pre-merge children onto `epic/E` while suppressing acceptance dispatch, eval nudges, PR merge, and epic closure until the hold is released.

#### Scenario: Pre-merge completion triggers integration PR and transitions to `post-merge` without closing the epic

- **WHEN** all pre-merge children of drained epic `E` close while `post-merge` child `E.15` remains open and `origin/epic/E` is ahead of `origin/main`
- **THEN** the closeout gate opens `epic/E -> main`; once that PR squash-merges and `[release]` confirms (and OpenSpec is archived on `main`), closeout transitions to stage `post-merge`, `E` remains open, `E.15` unlocks targeting `main`, and no duplicate PR is opened even if `origin/epic/E` is retained on the remote

#### Scenario: Final post-merge child completion closes the epic with integration facts

- **WHEN** drained epic `E` is in closeout stage `post-merge` (carrying `pr_number`, `merge_sha`, and `release_tag`) and its last remaining blocking child closes
- **THEN** the scheduler or hub closes `E`, clears its closeout (`reason: "closed"`), records the integration facts on `epic.closed`, and removes `E` from the active drain list

#### Scenario: Chore-only remainder closes parent epic on merge and unblocks downstream epic

- **WHEN** epic `E` blocks downstream epic `E2`, all pre-merge children of `E` close, `epic/E -> main` merges, and only a `post-merge-chore` child `E.chore` remains
- **THEN** closeout detaches `E.chore` with a `discovered-from` link to `E`, closes `E` immediately, removes `E` from active drains, and `E2` becomes ready in Dolt

#### Scenario: Held drain builds children onto `epic/<id>` while suppressing acceptance and closeout

- **WHEN** drained epic `E` carries `hold_closeout = true`
- **THEN** `hubdispatch` leases ready pre-merge children onto `epic/E`, and once all pre-merge children finish, neither acceptance dispatch nor integration PR merge/closeout runs until a `RoleAdmin` clears the hold
