# shachar/worker Specification Delta

## ADDED Requirements

### Requirement: Epic-drain children branch from and target `epic/<id>`

When the scheduler spawns a child bead admitted by an epic drain (`!focus.Bead`), it SHALL ensure the integration branch `epic/<id>` exists on the base ref's remote (creating it from `[worktree] base_ref` when absent), create the child's worktree off `<remote>/epic/<id>`, record `base_ref` and `target_branch` on `run.worktree_ready`, and pass `--target-branch epic/<id>` to `shachar worker` so the wrapper exports `SHACHAR_PR_BASE_BRANCH=epic/<id>` into the agent environment (including across revives). Single-bead drains (`focus.Bead`) and unfocused runs SHALL continue branching from `[worktree] base_ref` and targeting its branch (e.g. `main`).

#### Scenario: First child of a drained epic bootstraps `epic/<id>`
- **WHEN** the scheduler spawns child bead `lotan-abc.1` under epic drain `lotan-abc` and `origin/epic/lotan-abc` does not yet exist
- **THEN** the scheduler pushes `[worktree] base_ref` to `origin` as `refs/heads/epic/lotan-abc`, creates the worktree off `origin/epic/lotan-abc`, records `base_ref: "origin/epic/lotan-abc"` and `target_branch: "epic/lotan-abc"` on `run.worktree_ready`, and spawns the worker with `--target-branch epic/lotan-abc` exporting `SHACHAR_PR_BASE_BRANCH=epic/lotan-abc`

#### Scenario: Single-bead drain targets `main`
- **WHEN** the scheduler spawns a bead admitted by a single-bead drain (`focus.Bead == true`)
- **THEN** the scheduler creates the worktree off `[worktree] base_ref` (`origin/main`) without creating an `epic/<id>` branch, and targets `main`

#### Scenario: Checkout refresh rebases epic children onto `origin/epic/<id>`
- **WHEN** checkout refresh runs for an active worktree whose `run.worktree_ready` recorded `base_ref: "origin/epic/lotan-abc"`
- **THEN** refresh compares and rebases that worktree against `origin/epic/lotan-abc` and SHALL NOT rebase it onto `origin/main`

### Requirement: Epic close holds until its integration branch merges to `main`

When all child beads under a drained epic `<id>` are closed and `<remote>/epic/<id>` exists with commits ahead of `[worktree] base_ref`, the scheduler SHALL NOT close the epic until `epic/<id>` is merged into the default branch. It SHALL idempotently ensure a pull request from `epic/<id>` into the default branch exists (titled `feat(<slug>): <epic-title>`) and hold the epic open until that PR is merged or `<remote>/epic/<id>` is deleted.

#### Scenario: Finished epic with unmerged integration branch opens PR and holds
- **WHEN** all children of drained epic `lotan-abc` are closed, `origin/epic/lotan-abc` is ahead of `origin/main`, and no PR exists for `epic/lotan-abc`
- **THEN** the scheduler creates a PR from `epic/lotan-abc` to `main` titled `feat(abc): <title>` and holds `lotan-abc` open rather than calling `bd close`

#### Scenario: Merged integration PR releases the epic to close
- **WHEN** the integration PR for `epic/lotan-abc` is merged into `main`
- **THEN** the next tick closes `lotan-abc` cleanly
