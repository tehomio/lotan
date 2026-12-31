# lotan/cli/release Specification

## Purpose
Release, self-update, rollback, defect-management, DevOps velocity, and host-reclaim CLI commands: `lotan release`, `update`, `defects`, `devops`, `worktrees`, and `disk`.

## Requirements
### Requirement: Worktree sweep scope and mapping

The worktree sweep SHALL inventory scheduler sibling trees (under [worktree] root, named by name_template), workflow trees under `.worktrees/<goal>/`, empty and leftover dirs, shared scratch such as `.worktrees/_briefs`, and hidden refs under `refs/lotan/reaped/`. A sibling tree SHALL map to its bead through live and archived run records that name it, a workflow tree through its `<goal>` dir name; a tree with no mapping is unmapped. An unmapped empty dir SHALL be removed. An unmapped non-empty dir is only reported.

#### Scenario: Unmapped non-empty dir

- **WHEN** a dir under the sibling root matches name_template, has entries and no run record names it
- **THEN** the sweep reports it with reason `unmapped` and changes nothing

### Requirement: Worktree sweep never touches owned or open work

A tree SHALL never be touched while a live run owns it, its bead is open or unreadable, or a running process sits inside it. Linux cwd probing SHALL skip exited, zombie, other-user, and same-UID `EACCES` non-dumpable PIDs with valid `status` once self-cwd succeeds, failing closed otherwise; macOS SHALL probe same-UID cwds via bounded `lsof` and fail closed on error. Before removal, the sweep SHALL re-check state via quarantine, never force-remove, and never touch remotes.

#### Scenario: Change between classification and removal

- **WHEN** a closed bead's tree gains a commit or an uncommitted change after the sweep classified it
- **THEN** the sweep keeps the tree this pass

#### Scenario: Process inside the tree

- **WHEN** a closed bead's merged tree is the working directory of a running process
- **THEN** the sweep keeps it with reason `in-use`

#### Scenario: Same-UID non-dumpable process does not paralyze Linux worktree sweep

- **WHEN** a Linux host runs a same-UID non-dumpable process (such as `kscreenlocker_greet` or `ssh-agent`) whose `/proc/<pid>/cwd` returns `EACCES` while `/proc/<pid>/status` parses validly and the sweep's own `/proc/<self>/cwd` is readable
- **THEN** the sweep skips that PID and classifies eligible closed-bead worktrees normally rather than keeping all trees as `in-use`

#### Scenario: Broken `/proc` or unreadable self-cwd still fails closed

- **WHEN** `/proc` is unavailable or the sweep cannot read its own `/proc/<self>/cwd`
- **THEN** the sweep keeps every tree with reason `in-use`

#### Scenario: macOS process inside tree is detected natively

- **WHEN** the sweep runs on macOS and a running same-UID process has its working directory inside a closed bead's worktree
- **THEN** the native macOS `lsof` cwd probe detects it and keeps that tree with reason `in-use`

### Requirement: Worktree sweep removes merged trees

When a closed bead's clean tree is merged—tip is an ancestor of `refs/remotes/origin/main`, or `gh` reports its PR into `main` or `epic/*` as `MERGED` with `headRefOid` equal to the tip—the sweep SHALL remove the tree and delete the local branch (detached trees judged by tip alone). A merged PR for another tip SHALL NOT count, and a failed `gh` read SHALL keep both branch and tree.

#### Scenario: Branch advanced after its merge

- **WHEN** a closed bead's clean tree is on a branch whose merged PR's head commit is not the tree's tip, and the tip is not in origin/main
- **THEN** the sweep treats the work as unmerged and, past the grace, saves it under `refs/lotan/reaped/<branch>` before removing the tree

#### Scenario: Squash-merged branch

- **WHEN** a closed bead's clean tree is on a branch whose PR gh reports MERGED with that PR's head commit equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

#### Scenario: Squash-merged child branch into `epic/*`

- **WHEN** a closed child bead's clean tree is on a branch whose PR targeting `epic/lotan-ziz` gh reports MERGED with `headRefOid` equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

### Requirement: Worktree sweep saves unmerged or dirty work

Clean unmerged closed-bead trees SHALL be saved under `refs/lotan/reaped/<branch>`, commented on the bead, and removed immediately without waiting `sweep_grace_days`. Dirty closed-bead trees and retired molecule roots (after `sweep_grace_days`, default `1`, from `closed_at` or `retired_at`; kept if no timestamp is readable) SHALL commit non-ignored changes, save to `refs/lotan/reaped/<branch>`, comment the bead, and delete branch and tree; failures keep the tree.

#### Scenario: Dirty tree past its grace

- **WHEN** a closed bead's tree has an untracked file and `sweep_grace_days` (default `1`) has passed
- **THEN** the file is committed, the commit is saved under `refs/lotan/reaped/<branch>`, the bead gets a comment naming the hash and ref, and the branch and tree are deleted

#### Scenario: Clean unmerged closed-bead tree is saved and removed immediately

- **WHEN** a closed bead's worktree has unmerged commits and a clean working tree within `sweep_grace_days`
- **THEN** the sweep saves the commit under `refs/lotan/reaped/<branch>`, comments the hash and ref on the bead, and removes the branch and tree immediately

#### Scenario: Retired molecule root is reaped after grace

- **WHEN** a retired molecule generation worktree is no longer owned by a live run or in-use process and `sweep_grace_days` has passed since its `retired_at` timestamp
- **THEN** the sweep saves its state under `refs/lotan/reaped/*` and removes the retired worktree

### Requirement: Worktree sweep ages hidden refs and scratch

The sweep SHALL remove aged leftovers as follows. Hidden refs older than 30 days are deleted, where 30 is the default of `sweep_ref_retention_days`, which sets the age. The age SHALL restart whenever the sweep saves to the ref again, and a ref whose commit is still a tree's HEAD or a local branch tip SHALL NOT be deleted. A closed goal's scratch goes with its dir. Scratch that holds a checkout of any repository at any depth SHALL be kept, and so SHALL its goal dir. A goal dir SHALL be removed only after every worktree under it is gone; a child worktree that was kept or failed keeps the dir. Non-goal scratch older than the grace period (`sweep_grace_days`) is removed by mtime.

#### Scenario: Expired hidden ref

- **WHEN** a ref under refs/lotan/reaped/ was written longer ago than sweep_ref_retention_days
- **THEN** the sweep deletes it

### Requirement: Worktree sweep plan and apply share one classification

The sweep SHALL expose a plan that classifies every entry as reap, keep or report with a reason and has no side effect, and an apply that runs the same classification and acts on every reap verdict, recording each entry's outcome as removed, kept or failed. One entry's failure SHALL NOT stop the others. Concurrent apply passes SHALL be serialized so that work is never saved twice and a tree already removed is not a failure.

#### Scenario: Two passes at once

- **WHEN** the loop and `lotan worktrees --apply` apply the sweep at the same time
- **THEN** each saved work appears under one hidden ref with one bead comment and no entry fails

### Requirement: Loop worktree sweep reports every removal and keep

The scheduler loop SHALL run the worktree sweep (the same sweep `lotan worktrees --apply` runs) inside the tick, after reap, only while `[worktree] sweep_enabled` is true, and at most once per fixed interval per scheduler process. A sweep pass that cannot run SHALL add an error to the tick report and SHALL NOT fail the tick. Each pass SHALL add one tick-report action per tree, directory, scratch path or hidden ref it handles: `worktree-removed` for every removal, and `worktree-kept` for every keep, naming the path and the keep reason; an entry the sweep only reports SHALL appear as `worktree-kept` marked reported only, and an entry whose removal failed SHALL appear as a tick-report error. The sweep adds no action kind and no journal event kind. A tree left in place when a run was archived without reap (a dead worker or a throttle handoff) SHALL be removed by a later pass once its bead is closed, under the sweep rule.

#### Scenario: Merged tree of an archived run is removed by the loop

- **WHEN** `sweep_enabled` is true and a run archived by the dead-worker path left a clean tree whose branch is merged and whose bead is now closed
- **THEN** the next sweep pass removes the tree and the tick report carries a `worktree-removed` action naming its path

#### Scenario: Sweep disabled

- **WHEN** `sweep_enabled` is false
- **THEN** no tick runs the sweep and no tick report carries a sweep action, while `lotan worktrees --apply` still runs it

#### Scenario: Sweep cannot run

- **WHEN** a sweep pass cannot run at all
- **THEN** the tick report carries one error for it and the tick still completes

### Requirement: lotan worktrees lists and applies the worktree sweep

The `lotan worktrees` subcommand SHALL list every worktree the sweep inventories with its verdict, and `lotan worktrees --apply` SHALL run the same sweep the scheduler loop runs, now. Without `--apply` the command SHALL change nothing: it prints each entry with its verdict (reap, or keep plus its reason; an entry that is only reported is shown as reported). With `--apply` it SHALL act on every reap verdict and print each entry with its outcome (removed, kept or failed, naming any hidden ref and commit that saved work). The command SHALL take no flag beyond `--apply` and the global options, SHALL run whether or not `[worktree] sweep_enabled` is true, and SHALL need no multiplexer session. With the global `--json` option it SHALL print the entries as one JSON document. It exits 0 when the sweep ran and no entry failed, and exits non-zero when the sweep could not run or any entry failed.

#### Scenario: listing changes nothing

- **WHEN** an operator runs `lotan worktrees`
- **THEN** every tree is printed with its verdict and no tree, branch, ref or bead is changed

#### Scenario: apply runs the sweep now

- **WHEN** an operator runs `lotan worktrees --apply`
- **THEN** the same sweep the loop runs acts on every reap verdict and every entry is printed with its outcome

#### Scenario: sweep disabled in config

- **WHEN** `[worktree] sweep_enabled` is false and an operator runs `lotan worktrees --apply`
- **THEN** the sweep still runs

#### Scenario: a failed entry

- **WHEN** any entry's outcome is failed, or the sweep cannot run at all
- **THEN** the command exits non-zero

### Requirement: Canonical `lotan` binary and `vX.Y.Z` self-updater
The CLI executable SHALL be named `lotan` (with companion hub server `lotan-server`) and release tags SHALL use `vX.Y.Z`. The self-updater SHALL consider only `v*` tags and `lotan-*` / `lotan-server-*` assets; no `shachar` binary and no `shachar/*` tag or asset fallback SHALL exist.

#### Scenario: Updater ignores legacy `shachar/*` tags
- **WHEN** `lotan update` checks published releases containing both `shachar/0.9.9` and `v0.9.0`
- **THEN** the updater considers only `v*` tags and selects `v0.9.0`

### Requirement: `lotan supervisor unblock` read-only inspection and `lotan supervisor self-release run` explicit trigger
The CLI SHALL provide a read-only `lotan supervisor unblock [--json]` subcommand (`schema: "lotan.supervisor.unblock/v1"`) following the unified supervisor plugin scope rules, and SHALL provide an explicit `lotan supervisor self-release run [--json]` subcommand that executes the deterministic Go self-release runner (`RELEASE_HOLD` check, tag+push, `release.yml` wait, checksum-verified install, `lotan init --yes`, `lotan verify`, conductor re-exec check, and clearing waiting runs).

#### Scenario: `lotan supervisor unblock --json` reports effective local config read-only
- **WHEN** an operator runs `lotan supervisor unblock --json`
- **THEN** the command writes no files, exits `0`, and prints valid JSON with `schema: "lotan.supervisor.unblock/v1"` and `enabled: false` by default

#### Scenario: `lotan supervisor self-release run` fails closed on `RELEASE_HOLD`
- **WHEN** an operator invokes `lotan supervisor self-release run` while `RELEASE_HOLD` exists at the target commit on `origin/main`
- **THEN** the command creates no git tag, makes no install changes, and exits non-zero reporting `release-hold-active`

### Requirement: Durable approval decisions across `supervisor run`, `attach`, and `self-release run`
Approval decisions submitted via `lotan supervisor attach` or the Hub API SHALL be persisted atomically in `runtime-state.json` under `resolved_approvals` (capped at 256 newest entries) while clearing `pending_approvals`. `DeployFlow` and `SelfReleaseFlow` SHALL read and publish cards through this store, and `lotan supervisor attach` SHALL accept `/self-release`.

#### Scenario: Approved deploy or self-release card survives restart and resumes flow
- **WHEN** `DeployFlow` or `SelfReleaseFlow` (`require_approval = true`) publishes a pending approval card and an operator approves it via `lotan supervisor attach` or the Hub UI
- **THEN** `runtime-state.json` records the `"approved"` decision in `resolved_approvals`, removes the card from `pending_approvals`, and the flow observes the approval even after a supervisor restart

### Requirement: Auto-scoped multi-repo `lotan supervisor run` and `self-release` conductor rollout
In standalone mode (`[server] enabled = false`), `lotan supervisor run` SHALL scope to the current repository when invoked inside one (or with `--repo`/`--config`), and outside a repository SHALL scope to all `~/.lotan/repos.json` repositories (with per-repo layered plugin configs). In thin server-backed mode (`[server] enabled = true`), `lotan supervisor run` SHALL scope solely to connected live Hub clients without reading local repositories on disk. `localReleaseHost.Conductors()` SHALL discover live local conductors via `election.Probe` and collect their exhausted runs.

#### Scenario: Out-of-repo `lotan supervisor run` operates across registered local repos in standalone mode and Hub clients in thin mode
- **WHEN** `lotan supervisor run` is invoked outside any git repository with two repositories registered in `~/.lotan/repos.json` and a remote client registered on the Hub
- **THEN** in standalone mode (`[server] enabled = false`), `StatusCollector` and the enabled deterministic flows inspect both local repositories using their per-repository layered configs, and `LivePluginRegistry` tracks user-scope skills and plugins
- **AND** in thin server-backed mode (`[server] enabled = true`), `StatusCollector` inspects live Hub clients alone without reading local repositories from disk

### Requirement: `lotan disk` reports disk breakdown and runs manual reclaim

`lotan disk [--json]` SHALL report monitored filesystems, hold state, and category byte breakdowns read-only (`schema: "lotan.disk/v1"`). `lotan disk gc [--apply] [--json]` SHALL plan reclaim read-only without `--apply` and execute serialized reclaim via `~/.lotan/disk-gc.lock` (escalating at the hard floor) with `--apply` (`schema: "lotan.disk.gc/v1"`), exiting non-zero if any reclaim action fails.

#### Scenario: `lotan disk --json` reports read-only usage breakdown

- **WHEN** an operator runs `lotan disk --json`
- **THEN** the command exits `0`, emits a `lotan.disk/v1` document containing filesystem stats, hold state, and category byte breakdowns (worktrees, caches, state, `/tmp`, hub workspaces), and deletes nothing

#### Scenario: `lotan disk gc` plans without `--apply` and reclaims with `--apply`

- **WHEN** an operator runs `lotan disk gc --json` and then `lotan disk gc --apply --json` with eligible idle artifacts and an over-cap `GOCACHE`
- **THEN** the first invocation reports planned reclaim items without mutating disk, and the second removes eligible artifacts, trims `GOCACHE` to the 75% watermark, and reports reclaimed bytes in `lotan.disk.gc/v1`

### Requirement: `lotan disk` and `lotan disk gc` include the `handoff_archive` category

`lotan disk [--json]` SHALL report the read-only `handoff_archive` category measuring archived session handoff `.md` files under `~/.lotan/handoffs/*/archive/`. `lotan disk gc [--apply] [--json]` SHALL plan (without `--apply`) and execute (with `--apply`, under `~/.lotan/disk-gc.lock`) TTL pruning of aged archived `.md` files per `[disk] handoff_archive_max_days` while never modifying active unarchived handoffs.

#### Scenario: `lotan disk` measures and `lotan disk gc --apply` prunes aged archived handoffs

- **WHEN** `~/.lotan/handoffs/proj/archive/old.md` exceeds `[disk] handoff_archive_max_days` and `~/.lotan/handoffs/proj/active.md` is unarchived
- **THEN** `lotan disk --json` reports `handoff_archive` bytes without deleting anything, `lotan disk gc --json` plans 1 item without deleting anything, and `lotan disk gc --apply --json` deletes `archive/old.md` while preserving `active.md`

### Requirement: `status` surfaces disk pressure state and warnings

`lotan status` SHALL print a concise `disk:` summary line showing monitored free bytes/inodes and highlighting soft warnings or an active hard-floor hold, and `lotan status --json` SHALL include a `disk` object populated from fast `statfs` probes and persisted `<stateDir>/disk-state.json` without running recursive directory walks.

#### Scenario: `lotan status --json` reflects active disk hold

- **WHEN** `<stateDir>/disk-state.json` records `hold_active: true`
- **THEN** `lotan status` displays the hard-hold warning on its `disk:` line and `lotan status --json` reports `.disk.hold_active == true`

### Requirement: `update` and the release watch reconcile the user core and every registered consumer render

`lotan update`, `update --assets-only` and the release watch SHALL migrate user layers, reconcile only the user scope (installing it fresh when empty on a host with a legacy core, record or registered repository), re-render every registered repository, and retire untracked checkout Lotan files when no run is live. They SHALL never reconcile any checkout, commit, push or call `gh`. A release-build loop SHALL do this before its first dispatch, warning on failure.

#### Scenario: An asset update writes no branch or pull request

- **WHEN** `lotan update --assets-only` runs in a consumer repository whose user core is behind the binary's payload
- **THEN** the user core and the repository's rendered root match the payload, the checkout is unchanged, and no `git push` or `gh` command runs

#### Scenario: The source checkout is never reconciled

- **WHEN** the release watch runs in `tehomio/lotan`
- **THEN** it reconciles only the user scope and leaves the checkout's `.lotan/` and `.beads/formulas/` untouched

#### Scenario: A host with only the legacy layout is upgraded

- **WHEN** `~/.lotan/skills/` holds an older `--user` install, `~/.lotan/user-assets/` does not exist, and `lotan update --assets-only` runs
- **THEN** `~/.lotan/user-assets/` is created and filled, the user layers are migrated, and the legacy files equal to a recorded payload are retired

#### Scenario: Stale checkout formulas stop shadowing the user formulas

- **WHEN** a consumer checkout holds an untracked `.beads/formulas/lotan-build.formula.toml`
- **THEN** update removes it when no run of the repository is live, and reports it as deferred while one is

#### Scenario: An old binary's scoped child calls succeed in the user scope

- **WHEN** an older release swaps in this binary, inside or outside a repository, and runs `--repo R update --assets-only --user`, then `verify --user` as its health probe
- **THEN** both exit `0` in the user scope, the swap stands, and no rollback or hold is recorded

### Requirement: `lotan release owner` shows and changes release ownership

`lotan release owner` SHALL show the repository's release owner, and its `take` and `return` forms SHALL change it with an admin token, with `--json` output `lotan.release.owner/v1`. The existing `lotan release --run` form SHALL keep its behavior.

#### Scenario: Taking over a release

- **WHEN** a person runs `lotan release owner take --hub-repo tehomio/lotan --epic lotan-lgw5 --pr 510 --json`
- **THEN** the output names them as owner with that epic and pull request and a new `generation`

### Requirement: Operator defect inspection, ingest, retro, and breaker resume CLI

`lotan` SHALL expose `lotan defect list|show|ingest|retro|resume [--hub-repo R | --local] [--json]` (`lotan.defect.cli/v1`), `lotan supervisor defects [--json]` (`lotan.supervisor.defects/v1`), `defects` in `lotan supervisor plugins --json`, `--caused-by` on `lotan supervisor bead create`, `--dep ID:caused-by` on `lotan supervisor bead update`, and effective `[qa]` rendering in `lotan status`.

#### Scenario: Operator inspects defects and supervisor plugin status in JSON
- **WHEN** an operator runs `lotan defect list --local --json` and `lotan supervisor defects --json`
- **THEN** `lotan` emits valid `lotan.defect.cli/v1` and `lotan.supervisor.defects/v1` documents and exits `0`

#### Scenario: Status prints resolved [qa] lifecycle policy
- **WHEN** `lotan status` runs in a repository with `.agents/lifecycle.toml` declaring `[qa]`
- **THEN** both text and `--json` outputs include the resolved `qa` fields and their layer sources

### Requirement: Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI

Before swapping binaries, `lotan update` and `SelfReleaseFlow` SHALL snapshot prior `lotan`/`lotan-server` binaries and reconcile records under `$XDG_STATE_HOME/lotan/rollback/` with SHA-256 manifests. On failed post-update health or soak checks, Lotan SHALL auto-restore, re-reconcile assets, and write a bad-version hold blocking re-upgrade loops. `lotan rollback status|list|apply|clear-hold [--hub-repo R --adapter A | --host] [--json]` SHALL control rollbacks.

#### Scenario: Failed post-update healthcheck auto-restores binary, assets, and pins bad version
- **WHEN** `lotan update` swaps a newer binary whose post-swap healthcheck fails
- **THEN** Lotan verifies and atomically restores the pre-upgrade XDG snapshot, re-reconciles user assets back to the prior version, and writes `hold.json` blocking that broken version from re-installing on subsequent `ReleaseWatch` checks

#### Scenario: Operator clears host rollback hold or triggers target repo rollback
- **WHEN** an operator runs `lotan rollback clear-hold --host --json` or `lotan rollback apply --hub-repo R --adapter prod --json`
- **THEN** host hold removal clears `hold.json` cleanly and repo rollback calls `POST /api/v1/repos/{repoId}/rollback` returning `lotan.rollback/v1`

### Requirement: Release pipeline CLI subcommands preserving legacy run teardown

`lotan release` SHALL dispatch the sub-verbs `plan`, `qualify`, `status`, `promote`, `waive`, and `golden` (`validate|scaffold|run|graduate`), emitting versioned `lotan.release.*/v1` JSON documents under `--json`, while preserving existing `lotan release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]` run-teardown behavior when invoked with flags or no arguments.

#### Scenario: Legacy run teardown coexists with release pipeline subcommands

- **WHEN** an operator invokes `lotan release --run bead-1` alongside `lotan release plan --local --json` and `lotan release golden validate --json`
- **THEN** `lotan release --run bead-1` executes existing run teardown cleanly with exit `0`
- **AND** `lotan release plan --local --json` emits `lotan.release.plan/v1` with deterministic risk score and migration collision diagnostics, while `lotan release golden validate --json` validates `.agents/benchmarks/release-regression/` offline

### Requirement: Two-tier Golden Bug-Bead Regression CLI execution and cost gating

`lotan release golden run --tier deterministic` SHALL execute all active Tier A deterministic bug replays with zero model calls under a `<=5m` wall-clock cap without requiring `--approve-model-run`. `lotan release golden run --tier agentic` SHALL refuse with exit code `2` without `--approve-model-run`, select at most `--max-tasks` (default `8` on RC) tasks deterministically by risk, component match, and recency, and enforce fail-closed `--max-cost-usd`.

#### Scenario: Tier A runs offline while Tier B enforces model-run approval and USD cap

- **WHEN** an operator runs `lotan release golden run --tier deterministic` against a compiled RC binary, and then runs `lotan release golden run --tier agentic` without `--approve-model-run`
- **THEN** Tier A executes all active deterministic replays with zero model calls and fails closed on any non-zero replay/grader exit
- **AND** Tier B exits with code `2` without starting any trial until `--approve-model-run` is passed and halts unstarted trials if `--max-cost-usd` is reached

### Requirement: `lotan release run` shows and steers release runs

`lotan release run` SHALL provide `status`, `attach`, `soak`, `review`, `resume`, `cancel` and `confirm`, with `--json` output `lotan.release.run/v1`. `attach --plan ID --control-file PATH|-` SHALL send a plan's `lotan.release.control/v1` document to the hub and print its run; a supervisor token may attach. `resume`, `cancel` and `confirm` SHALL need an admin token. `status --json` SHALL hold what a new supervisor session needs: step, attempt, open requests, soak signals and lagging hosts.

#### Scenario: A new supervisor session picks up a release

- **WHEN** the supervisor restarts during a soak and runs `lotan release run status --hub-repo tehomio/lotan --json`
- **THEN** the output names the run, attempt, soak end and any review or diagnosis still waiting

#### Scenario: The supervisor attaches a plan's contents

- **WHEN** the supervisor runs `lotan release run attach --plan plan-1 --control-file contents.json --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the document for `plan-1` and the output is the plan's run; when a person already approved the run's contents, the command exits non-zero and says that a person cancels the run before the document is attached again

### Requirement: `lotan release run unfreeze` undoes a finished run's freeze

`lotan release run unfreeze [--reason TEXT]` SHALL need an admin token and SHALL ask the hub to undo the freeze of a cancelled or released run, printing the run like the other verbs.

#### Scenario: An admin unfreezes a cancelled run

- **WHEN** an admin runs `lotan release run unfreeze --run run-2 --reason "cancelled after the incident" --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the unfreeze of `run-2` with the reason and the output is the run

### Requirement: Local self-release refuses hub-controlled repositories

`lotan supervisor self-release run` SHALL exit non-zero without creating a tag when the hub controls the repository's releases.

#### Scenario: No second release path

- **WHEN** release control is enabled for `tehomio/lotan` and an operator runs `lotan supervisor self-release run`
- **THEN** the command creates no tag and names the hub's release run as the way to release

### Requirement: DevOps velocity record, check, status, and report subcommands

`lotan` SHALL expose `devops record|check|status|report`, read-only `supervisor devops [--json]` (`lotan.supervisor.devops/v1`), and the built-in `devops` entry in `supervisor plugins --json`. `devops record` SHALL parse JUnit XML, `go test -json`, or `lotan.devops.report/v1` JSON with optional `--store` and `--push` (exit `0`/`1`/`2`). `devops check` SHALL evaluate resolved `[devops]` SLOs and regressions (exit `0` pass/disabled, `1` breach, `2` error).

#### Scenario: `lotan devops record` and `check` gate a suite from `go test -json`

- **WHEN** `lotan devops record --format go-test-json --suite tier1-integration` parses a test run exceeding `[devops.suites.tier1-integration] max_duration_seconds` and feeds it to `lotan devops check`
- **THEN** `lotan devops record` writes valid `lotan.devops.report/v1` JSON and exits `0`
- **AND** `lotan devops check` reports the suite SLO breach and exits `1`

#### Scenario: `lotan supervisor plugins --json` and `lotan status` surface DevOps plugin and lifecycle SLOs

- **WHEN** `[supervisor.devops]` is configured locally and `.agents/lifecycle.toml` defines `[devops]`
- **THEN** `lotan supervisor plugins --json` includes the `devops` built-in plugin, `lotan supervisor devops --json` emits `lotan.supervisor.devops/v1`, and `lotan status` renders the resolved lifecycle `[devops]` policy
