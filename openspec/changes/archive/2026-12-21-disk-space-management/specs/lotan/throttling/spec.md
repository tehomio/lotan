# lotan/throttling Specification Delta

## ADDED Requirements

### Requirement: Two-tier disk space and inode guardrails with hysteresis

When `[disk] enabled` is true, the scheduler loop SHALL run disk hygiene natively via deduplicated `statfs` probes for free bytes and free inodes (`total_inodes == 0` unmeasurable). Soft pressure SHALL trigger immediate reclaim; hard pressure SHALL run emergency reclaim before engaging `pressureHold` (blocking new spawns and hub leases, persisting `<stateDir>/disk-state.json`, journaling `disk.hold_entered`, alerting supervisor) while never killing running workers, clearing only past hysteresis.

#### Scenario: Soft pressure triggers immediate local reclaim without holding spawns

- **WHEN** a monitored mount's free bytes fall below `min(soft_min_free_gib, soft_min_free_percent)` or free inodes fall below `soft_min_free_inode_percent` while staying above the hard floor
- **THEN** the scheduler executes a local reclaim pass and continues admitting new spawns

#### Scenario: Hard pressure reclaims first, holds spawns if still low, and preserves running workers

- **WHEN** a monitored mount falls below `min(hard_min_free_gib, hard_min_free_percent)` or `hard_min_free_inode_percent` and remains below the hard floor after emergency reclaim
- **THEN** the scheduler engages `pressureHold` (blocking new spawns and hub-worker leases), persists `hold_active: true` to `<stateDir>/disk-state.json`, journals `disk.hold_entered`, alerts the supervisor, and leaves all in-flight workers running

#### Scenario: Hard hold clears only after recovery past hysteresis

- **WHEN** a disk hold is active at a `15 GiB` hard floor with `2 GiB` recovery hysteresis and free space rises to `16 GiB`, then later rises to `17.5 GiB`
- **THEN** the hold remains active at `16 GiB` and clears with `disk.hold_cleared` at `17.5 GiB`

#### Scenario: Zero-inode filesystems do not falsely trigger inode holds

- **WHEN** a monitored filesystem reports `total_inodes == 0`
- **THEN** inode threshold evaluation is skipped for that mount and does not trigger a soft reclaim or hard hold

### Requirement: Proactive ambient toolchain cache bounding and emergency escalation

Lotan SHALL keep ambient toolchain caches shared under the user's cache locations and serialize trimming host-wide via flock at `~/.lotan/disk-gc.lock`. Scheduled and soft passes SHALL trim over-cap or over-age caches (`GOCACHE`, `golangci-lint`, `uv`, `npm`) to a `75%` low watermark while leaving `~/.cargo` to Cargo RFC 3452 GC. Hard-floor emergency passes SHALL escalate to full cache cleans and aged `~/.cargo/registry/{cache,src}` trimming without touching credentials, config, or binaries.

#### Scenario: Over-cap `GOCACHE` trims to 75% low watermark preserving Go bookkeeping files

- **WHEN** `GOCACHE` exceeds `gocache_max_gib` with shard files under `00/`–`ff/` and bookkeeping files `trim.txt` and `testexpire.txt`
- **THEN** a scheduled reclaim evicts oldest-`mtime` regular files strictly inside `00/`–`ff/` until total size is at or below `75%` of `gocache_max_gib` while leaving `trim.txt`, `testexpire.txt`, and lock files intact

#### Scenario: Hard-floor emergency reclaim cleans caches without touching Cargo credentials

- **WHEN** emergency reclaim executes at the hard disk floor
- **THEN** `go clean -cache` (and `uv`/`npm` cache cleans when installed) runs and aged `>1h` entries under `~/.cargo/registry/{cache,src}` are trimmed while `~/.cargo/credentials*`, `~/.cargo/config.toml`, and `~/.cargo/bin/` remain untouched

### Requirement: Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors

Lotan SHALL bound secondary state safely across active multi-worktree hosts via serialized `git maintenance run --auto` (fallback `git gc --auto --cruft`, never `--prune=now`), worktree-safe archive pruning, active-run-safe `bench.sqlite` pruning with free-space-guarded `VACUUM`, unified `/tmp` dead-tree cleanup shared with `[supervisor.host_hygiene]`, and hourly `lotan-server` bare mirror GC and orphan eviction.

#### Scenario: Safe multi-worktree Git maintenance never prunes live objects

- **WHEN** the Git maintenance interval elapses on a repository with active linked worktrees
- **THEN** Lotan acquires the git common-dir lock and runs `git maintenance run --auto` (or `git gc --auto --cruft`), never `git gc --prune=now`

#### Scenario: Archive pruning preserves metadata for a worktree still on disk

- **WHEN** an archive directory under `~/.lotan/repos/<key>/archive/` is older than `archive_max_days` but its `summary.json` references a worktree path that still exists on disk
- **THEN** archive pruning skips that entry until the worktree is removed

#### Scenario: Benchmark DB pruning protects active runs and skips VACUUM under tight disk

- **WHEN** `bench.Store.Prune` runs with one `running` benchmark and completed runs exceeding `bench_max_runs`, while free disk is below `2*db_size + hard_floor`
- **THEN** the `running` benchmark is untouched, oldest completed runs are deleted and WAL-truncated, `SQLITE_BUSY` skips cleanly, and `VACUUM` is skipped

#### Scenario: `lotan-server` mirror GC preserves in-flight closeout worktrees

- **WHEN** `Mirrors.Maintain` runs while a closeout worker holds an active ephemeral `worktree-*` directory and an unrelated orphan `worktree-*` older than 1 hour exists
- **THEN** the active worktree is preserved, the aged orphan worktree is removed, and active bare mirrors run mutex-serialized `git worktree prune` and `git gc --auto --cruft`
