# lotan/cli Specification Delta

## MODIFIED Requirements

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

## ADDED Requirements

### Requirement: `lotan disk` reports disk breakdown and runs manual reclaim

`lotan disk [--json]` SHALL report monitored filesystems, hold state, and category byte breakdowns read-only (`schema: "lotan.disk/v1"`). `lotan disk gc [--apply] [--json]` SHALL plan reclaim read-only without `--apply` and execute serialized reclaim via `~/.lotan/disk-gc.lock` (escalating at the hard floor) with `--apply` (`schema: "lotan.disk.gc/v1"`), exiting non-zero if any reclaim action fails.

#### Scenario: `lotan disk --json` reports read-only usage breakdown

- **WHEN** an operator runs `lotan disk --json`
- **THEN** the command exits `0`, emits a `lotan.disk/v1` document containing filesystem stats, hold state, and category byte breakdowns (worktrees, caches, state, `/tmp`, hub workspaces), and deletes nothing

#### Scenario: `lotan disk gc` plans without `--apply` and reclaims with `--apply`

- **WHEN** an operator runs `lotan disk gc --json` and then `lotan disk gc --apply --json` with eligible idle artifacts and an over-cap `GOCACHE`
- **THEN** the first invocation reports planned reclaim items without mutating disk, and the second removes eligible artifacts, trims `GOCACHE` to the 75% watermark, and reports reclaimed bytes in `lotan.disk.gc/v1`

### Requirement: `status` surfaces disk pressure state and warnings

`lotan status` SHALL print a concise `disk:` summary line showing monitored free bytes/inodes and highlighting soft warnings or an active hard-floor hold, and `lotan status --json` SHALL include a `disk` object populated from fast `statfs` probes and persisted `<stateDir>/disk-state.json` without running recursive directory walks.

#### Scenario: `lotan status --json` reflects active disk hold

- **WHEN** `<stateDir>/disk-state.json` records `hold_active: true`
- **THEN** `lotan status` displays the hard-hold warning on its `disk:` line and `lotan status --json` reports `.disk.hold_active == true`
