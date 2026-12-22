# Design: Disk Space Management

## Architecture Overview

Disk space management is split cleanly across six cooperating seams so every component remains testable in isolation without import cycles:

```
lotan loop / tick (internal/scheduler, Phase 10.6)
  │  ├── internal/worktreesweep  (Linux/macOS cwd probe, immediate clean reap,
  │  │                            bounded retired roots, recursive gitignored artifact strip)
  │  └── internal/disk           (statfs bytes+inodes, 2-tier hysteresis policy, host flock,
  │       │                       ambient cache trim, git maintenance, archive prune,
  │       │                       bench.Store.Prune, unified /tmp cleanup, disk-state.json)
  │       └── shared by:
  │             • internal/cli/disk_cmd.go        (`lotan disk`, `lotan disk gc [--apply]`)
  │             • internal/cli/board_cmd.go       (`lotan status` fast statfs + persisted state)
  │             • internal/cli/supervisor_status  (hard-floor anomaly wake)
  │             • internal/supervisorrun/loops.go (unified TmpFS backing for host_hygiene)
  ├── internal/sessiontrace/disk_metrics.go       (OTLP host disk gauges + reclaim counters)
  ├── internal/worker & internal/sandbox          (CARGO_TARGET_DIR baselineEnv + safe RW bind)
  └── internal/hubcloseout & internal/hubcmd      (lotan-server bare mirror GC & orphan eviction)
```

## 1. Configuration Schema & Trust Boundary (`internal/config/`)

### 1.1 `[worktree]` extensions (`internal/config/types.go`, `load.go`, `enterprise.go`)
- Lower default `Worktree.SweepGraceDays` from `7` to `1` (`sweep_ref_retention_days` remains `30`).
- Add committable keys (added to `committableKeys` in `internal/config/enterprise.go`):
  - `strip_artifacts_enabled` (`bool`, default `true`)
  - `artifact_dirs` (`StringList`, default `["target", "node_modules", ".venv", ".gradle", "dist", "build", ".next", ".nuxt", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache"]`)
- `validateWorktree` refuses any `artifact_dirs` entry that is empty, contains `/` or `\`, contains glob metacharacters (`*?[]`) or control characters, or equals `.`, `..`, or `.git`.

### 1.2 Local-only `[disk]` table (`internal/config/disk.go`, `internal/config/decode.go`)
All `disk.*` keys are **strictly local-only** (omitted from `committableKeys`, registered in `layerDestinations` in `internal/config/decode.go` as `{"disk", &cfg.Disk}`, registered in `internal/itaudit/manifests.go` `ConfigTables` as `"disk": TrustLocalOnly`, and refused before decode in `.agents/lotan.toml` with exit `2` without echoing values):

| Key | Type | Default | Constraint |
|---|---|---|---|
| `enabled` | `bool` | `true` | Gates automatic loop hygiene and disk pressure hold |
| `hygiene_interval_minutes` | `int` | `15` | `>= 1` when `enabled` |
| `soft_min_free_gib` | `float64` | `30.0` | Finite `>= 0` (`0` disables byte floor) |
| `soft_min_free_percent` | `float64` | `15.0` | `0..100` (`0` disables percent floor) |
| `soft_min_free_inode_percent` | `float64` | `10.0` | `0..100` (`0` disables inode floor) |
| `hard_min_free_gib` | `float64` | `15.0` | Finite `>= 0`; `<= soft_min_free_gib` when both `> 0` |
| `hard_min_free_percent` | `float64` | `5.0` | `0..100`; `<= soft_min_free_percent` when both `> 0` |
| `hard_min_free_inode_percent` | `float64` | `5.0` | `0..100`; `<= soft_min_free_inode_percent` when both `> 0` |
| `recovery_hysteresis_gib` | `float64` | `2.0` | Finite `>= 0` |
| `recovery_hysteresis_inode_percent` | `float64` | `1.0` | `0..50` |
| `cache_max_age_days` | `int` | `14` | `>= 0` (`0` disables age eviction) |
| `gocache_max_gib` | `float64` | `10.0` | Finite `>= 0` (`0` disables cap) |
| `golangci_lint_cache_max_gib` | `float64` | `2.0` | Finite `>= 0` |
| `uv_cache_max_gib` | `float64` | `5.0` | Finite `>= 0` |
| `npm_cache_max_gib` | `float64` | `2.0` | Finite `>= 0` |
| `archive_max_days` | `int` | `30` | `>= 0` |
| `archive_max_gib` | `float64` | `2.0` | Finite `>= 0` |
| `bench_max_runs` | `int` | `50` | `>= 0` |
| `bench_max_days` | `int` | `30` | `>= 0` |
| `bench_max_gib` | `float64` | `1.0` | Finite `>= 0` |
| `git_maintenance_enabled` | `bool` | `true` | Enables serialized `git maintenance run --auto` |
| `git_maintenance_interval_hours` | `int` | `24` | `>= 1` when enabled |
| `tmp_dir` | `string` | `""` | Empty (`os.TempDir()`) or absolute/`~/` without control chars |
| `tmp_min_age_minutes` | `int` | `120` | `0..10080` |

`lotan config --json` projects `[disk]` and the new `[worktree]` keys (rendering empty slices as `[]`).

## 2. Worker Env & Sandbox Binding (`internal/worker/`, `internal/sandbox/`)

- Add `"CARGO_TARGET_DIR"` to `baselineEnv` in `internal/worker/env_scrub.go`. Parallel Rust builds stay lock-free whenever `CARGO_TARGET_DIR` is unset.
- Export `ResolveSafeCargoTargetDir(raw string, spec sandbox.Spec) (string, bool)` in `internal/sandbox/sandbox.go` (reusing `sensitivePaths(spec)` and `specTokenPaths(spec)` directly without duplicating mask lists) and invoke it from `internal/worker/worker.go` (`wrapSandbox`):
  - Expand `~/`; require absolute, clean, control-free path; reject `/`, `HomeDir`, `~/.lotan`, `~/.shachar`, `sensitivePaths(spec)`, and `specTokenPaths(spec)`.
  - For safe paths, best-effort `os.MkdirAll(dir, 0o755)` and append to `spec.ExtraRW` so both Linux `bwrap` (`--bind`) and macOS `seatbelt` (`allow file-write*`) grant RW access. Unsafe paths are never auto-bound.

## 3. Worktree Sweeper Resilience, Retention & Artifact Stripping (`internal/worktreesweep/`)

### 3.1 Platform-aware process cwd probe
- Split `cwdprobe.go` into portable helpers plus `cwdprobe_linux.go`, `cwdprobe_darwin.go`, and `cwdprobe_other.go`.
- **Linux (`cwdprobe_linux.go`):**
  - When probing live `/proc`, first verify `readlink("/proc/<selfPid>/cwd")` succeeds; if even self-cwd fails, fail closed.
  - When `readlink("/proc/<pid>/cwd")` fails with `errors.Is(err, fs.ErrPermission)` on a same-UID process whose `/proc/<pid>/status` is readable and parses validly, skip that non-dumpable/confined process instead of poisoning the whole probe. Still skip exited (`ENOENT` on `status`), zombie (`State: Z`), and other-user PIDs (`realUID != self && effUID != self`). Still fail closed on unreadable/malformed `status` or non-`EACCES` `cwd` errors (e.g., `ENOENT` on `cwd` with live `status`).
- **macOS (`cwdprobe_darwin.go`):**
  - If `root != "/proc"` (test override), run the portable `/proc`-layout scanner.
  - Otherwise execute `lsof -a -w -n -P -d cwd -F pn -u <uid>` with a `5s` timeout (pure Go, no CGO) and parse `p<pid>` / `n<path>` records via `parseLsofCwd`. Exec error, timeout, or empty output fails closed.
- Quarantine-move + re-read safety, live-run checks, and readable cwd checks remain unchanged.

### 3.2 Immediate clean removal & bounded retired molecule roots
- Add `ReasonSavedClean = "saved-clean"`, `ReasonRetiredGracePending = "retired-grace-pending"`, and `ReasonRetiredAtUnknown = "retired-at-unknown"`.
- In `classify.go` (`judgeTree`):
  - Clean merged closed-bead trees -> `ReasonMerged` (immediate removal).
  - Clean unmerged closed-bead trees -> `ReasonSavedClean` (save HEAD to `refs/lotan/reaped/*`, comment bead, remove tree + branch immediately without waiting `sweep_grace_days`). Include `ReasonSavedClean` alongside `ReasonSavedAfterGrace` in both `classify.go`'s `saving[plannedRef(e)] = true` ref-expiry guard and `apply.go`'s `actOn` save arm.
  - Dirty closed-bead trees -> wait `sweep_grace_days` (default `1`) from `ClosedAt`, then `ReasonSavedAfterGrace` (commit, save to `refs/lotan/reaped/*` for 30 days, comment, remove).
- In `inventory.go`, `classify.go`, `apply.go`:
  - Populate `RetiredAt` from `board.RetiredMolecules`, `beads.RetiredRootEntry`, or archive `summary.json`/timestamp.
  - Retired molecule roots/trees/scratch: enforce `p.held(...)` first (live run / live cwd always wins). If `RetiredAt` is zero -> keep with `ReasonRetiredAtUnknown`. During `sweep_grace_days` -> keep with `ReasonRetiredGracePending`. Past grace -> reap via `ReasonSavedAfterGrace` (worktree), `judgeScratch` (scratch), or `ReasonEmptyDir` (empty gen dir).

### 3.3 Recursive gitignored build-artifact stripping (`internal/worktreesweep/artifacts.go`)
- `StripWorktreeArtifacts(ArtifactStripOptions) ArtifactStripResult`:
  - Refuses primary repo checkout and non-directory / symlink roots.
  - Walks with `filepath.WalkDir` (never follows symlinks, immediately skips `.git`).
  - On any real directory matching `ArtifactDirs`:
    1. Verify containment (`rel` has no `..`, zero symlink ancestors).
    2. Run `git -C <tree> check-ignore -q -- ./<slashRel>` (`GIT_OPTIONAL_LOCKS=0`): must exit `0`; otherwise keep descending (so non-ignored `build/` can still surface nested ignored `build/node_modules`).
    3. Run `git -C <tree> ls-files -z -- ./<slashRel>`: stdout MUST be empty (protects force-added tracked files inside ignored dirs); if non-empty, skip dir (`filepath.SkipDir`).
    4. Measure regular-file bytes; in non-dry-run mode, `chmodWritable` then `os.RemoveAll`, and return `filepath.SkipDir`.
- `EligibleArtifactWorktrees(cfg, st, runner, procRoot)` selects verified linked worktrees that are parked (`run.Parked`) or unowned (dead-worker / archived / grace-period) while strictly excluding primary checkout, active unparked runs, and any in-use cwd (failing closed if cwd probe errors).

## 4. Core Disk Hygiene Engine (`internal/disk/`)

### 4.1 Filesystem probing & two-tier hysteresis policy (`statfs*.go`, `policy.go`)
- `ProbePaths` inspects repo worktree parent, state dir, cache dir, and `tmp_dir`, deduplicating mounts by `Dev`.
- When `statfs.Files == 0` (tmpfs/FUSE/dynamic-inode FS), `InodesMeasured = false` so inode floors are skipped rather than treated as `0%`.
- Effective byte floor on each mount:
  - Soft byte floor = `minPositive(SoftMinFreeGiB * GiB, TotalBytes * SoftMinFreePercent / 100)`
  - Hard byte floor = `minPositive(HardMinFreeGiB * GiB, TotalBytes * HardMinFreePercent / 100)`
- Hysteresis (`Evaluate(mounts, cfg, prevHold)`):
  - Enter hard hold if any mount has `AvailBytes < hardByteFloor` OR (`InodesMeasured && freeInodePct < HardMinFreeInodePercent`).
  - While `prevHold == true`, clear hold ONLY when every mount satisfies `AvailBytes >= hardByteFloor + effHysteresisBytes` AND (`!InodesMeasured || freeInodePct >= HardMinFreeInodePercent + RecoveryHysteresisInodePercent`).
  - On tiny volumes where `hardByteFloor + RecoveryHysteresisGiB` would exceed `softByteFloor` or `TotalBytes`, clamp `effHysteresisBytes` to `min(RecoveryHysteresisGiB, max(0, softByteFloor - hardByteFloor))` (or `(TotalBytes - hardByteFloor)/2` if soft disabled).

### 4.2 Host lock, ambient cache trimming, and emergency escalation (`lock.go`, `cache.go`)
- Host-wide flock at `~/.lotan/disk-gc.lock` (`0600`): non-blocking (`LOCK_EX | LOCK_NB`) for scheduled passes so concurrent repo loops skip cleanly; blocking (`LOCK_EX`) for manual `lotan disk gc --apply` and hard-floor emergency reclaim.
- Dual-criteria proactive trimming (size cap + `cache_max_age_days`), trimming down to **75% low watermark** whenever a cache exceeds 100% of its cap:
  - `GOCACHE` (`$GOCACHE` or `~/.cache/go-build`, default `10 GiB`): evict oldest-`mtime` regular files strictly inside `00/`–`ff/` two-hex-digit shard directories. Never touch `trim.txt`, `testexpire.txt`, locks, or symlinks.
  - `golangci-lint` (`~/.cache/golangci-lint`, default `2 GiB`): oldest-`mtime` regular files inside `00/`–`ff/` shards.
  - `uv` (`$UV_CACHE_DIR` or `~/.cache/uv`, default `5 GiB`): run `uv cache prune` when `uv` is on `PATH`; if still over cap, evict oldest-`mtime` entries older than 1 hour under `archive-v*`/`wheels-v*`/`simple-v*` down to 75%.
  - `npm` (`$npm_config_cache` or `~/.npm`, default `2 GiB`): evict oldest-`mtime` entries older than 1 hour under `_cacache` down to 75%.
  - `~/.cargo`: untouched during scheduled/soft passes (delegated to Cargo RFC 3452 GC).
- **Hard-floor emergency escalation:** `go clean -cache`, `uv cache clean` (if on `PATH`), `npm cache clean --force` (if on `PATH`), and oldest-`mtime` trimming (>1h) of `~/.cargo/registry/{cache,src}` (never touching `~/.cargo/credentials*`, `config.toml`, or `bin/`).

### 4.3 Secondary state hygiene
- **Git maintenance (`internal/disk/gitmaint.go`):** Flocks `<git-common-dir>/lotan-git-maint.lock`, checks interval stamp `<git-common-dir>/lotan-git-maint.ts` (`git_maintenance_interval_hours`), runs `git -C <repoRoot> maintenance run --auto` (fallback `git -C <repoRoot> gc --auto --cruft`). Never runs `git gc --prune=now`.
- **Archive retention (`internal/disk/archive.go`):** Scans `~/.lotan/repos/<key>/archive/`, skips any entry whose `summary.json` names a `worktree` path still present on disk, and prunes oldest entries exceeding `archive_max_days` or `archive_max_gib` (down to 75%).
- **Bench SQLite (`internal/bench/store.go`):** `Store.Prune(ctx, PruneOptions)` relies on `openDB`'s existing `PRAGMA foreign_keys = ON` and `busy_timeout(5000)` (never lowering pooled `busy_timeout` globally), never deletes `status = 'running'`, deletes oldest completed runs exceeding `MaxRuns`/`MaxDays`/`MaxBytes`, runs `PRAGMA wal_checkpoint(TRUNCATE)`, and runs `VACUUM` only when `AllowVacuum` is true (`availBytes >= 2*dbSize + hardByteFloor`). `SQLITE_BUSY` returns `SkippedBusy: true, err: nil`.
- **Unified `/tmp` cleanup (`internal/disk/tmp.go` + `internal/supervisorrun/loops.go`):** Single `TmpFS` implementation enforcing same-device, same-UID, no-symlink, whole-tree `mtime < cutoff`, safe prefixes (`pytest-`, `tmp`, `go-build`, `lotan-sandbox-`, `lotan-`), serialized under `~/.lotan/disk-gc.lock`. `supervisorrun.TmpFS` delegates to it.
- **`lotan-server` bare mirrors (`internal/hubcloseout/mirror_gc.go`, `internal/hubcmd/hubcmd.go`):** Track active ephemeral closeout worktrees in `Mirrors.activeWorktrees`; periodic `1h` `Mirrors.Maintain` goroutine removes orphan `worktree-*` dirs (`> 1h` old and not active), evicts unreferenced `<hash>.git` mirrors (`> 24h` old, skipped fail-safe if `store.ListRepos` fails), and runs per-mirror mutex-serialized `git worktree prune` + `git gc --auto --cruft`.

## 5. Scheduler, CLI & Observability Integration

- **Scheduler Phase 10.6 (`internal/scheduler/disk.go`, `tick.go`, `spawn.go`, `hub_worker.go`, `internal/model/fold.go`):**
  - Wired by default in `internal/cli/fleet.go` (`buildScheduler`) and `internal/cli/conduct.go` (`directScheduler`); nil in synthetic scheduler tests so tests stay hermetic.
  - Runs after `sweepWorktrees` and before `spawn`/`startLeases`: calls `DiskHygiene.CheckAndReclaim(ctx)`, which probes `statfs`, runs scheduled/soft/emergency reclaim (order: worktree sweep -> idle artifact strip -> ambient caches -> archive -> bench -> `/tmp` -> git maintenance), re-probes `statfs`, evaluates hysteresis hold, and atomically writes `<stateDir>/disk-state.json` (`0600`).
  - If hold is active after reclaim, `memoryGate.reason` returns the disk hold reason as `pressureHold` (and `hub_worker.go` stops accepting new leases) without killing any running worker. Hold transitions journal `disk.hold_entered` / `disk.hold_cleared` on `_scheduler` (registered in `internal/model/fold.go` `deliberateNoOps` so `internal/model/coverage_test.go` remains satisfied). Keep `SetFleetWideGauges`'s signature unchanged and export a separate `SetDiskGauges` helper called from Phase 10.6.
- **Supervisor alerts (`internal/cli/supervisor_status.go`):** `prodStatusCollector` reads `<stateDir>/disk-state.json` and emits anomaly `status:disk:<repo>` once per hard-floor hold episode.
- **CLI (`internal/cli/disk_cmd.go`, `board_cmd.go`):**
  - `lotan disk [--json]` (`lotan.disk/v1`): read-only filesystem & category byte/item report.
  - `lotan disk gc [--apply] [--json]` (`lotan.disk.gc/v1`): dry-run plan by default; serialized reclaim with `--apply`.
  - `lotan status [--json]`: adds concise `disk:` line and `disk` JSON object from fast `statfs` + `disk-state.json` (no recursive walk), routed through a package-level `statusDiskProbe` seam so golden tests (`TestBoardReadCommandsGoldenOnPopulatedJournals`) remain deterministic across hosts.
- **Observability (`internal/telemetry/attrs.go`, `internal/sessiontrace/disk_metrics.go`):**
  - Observable gauges: `lotan.host.disk.available_bytes`, `lotan.host.disk.total_bytes`, `lotan.host.disk.free_inodes` (omitted if `TotalInodes == 0`), `lotan.host.disk.total_inodes` (omitted if `TotalInodes == 0`), `lotan.host.disk.hold` (`0`|`1`), keyed by bounded `lotan.disk.mount` (`repo`|`state`|`cache`|`tmp`), never `lotan.domain`.
  - Counters: `lotan.disk.reclaimed_bytes` (`lotan.disk.category`, `lotan.disk.tier`) and `lotan.disk.reclaim_runs` (`lotan.disk.tier`, `lotan.disk.outcome`).

## Failure Modes & Mitigations

| Failure Mode | Mitigation |
|---|---|
| Symlink escape during recursive artifact strip | `WalkDir` never follows symlinks; skip symlink entries and symlink ancestors; verify `filepath.Rel` containment; prefix git paths with `./` to block pathspec magic. |
| Force-added tracked file inside gitignored dir | Require BOTH `git check-ignore -q -- ./<rel>` (exit 0) AND empty `git ls-files -z -- ./<rel>` before deletion. |
| Read-only files inside Go/Cargo build dirs | `chmodWritable` on verified target tree before `os.RemoveAll`. |
| Restricted/container `/proc` on Linux | Require live `readlink("/proc/<selfPid>/cwd")` to succeed before skipping same-UID `EACCES` PIDs; fail closed otherwise. |
| Zero-inode filesystems (tmpfs, FUSE, APFS) | `InodesMeasured = (Files > 0)`; skip inode thresholds and omit inode gauges when false. |
| Small-volume hysteresis deadlock | Clamp recovery hysteresis delta to `min(cfgDelta, softFloor - hardFloor)` (or `(total - hardFloor)/2`). |
| Multi-repo concurrent cache trim | Host-wide flock `~/.lotan/disk-gc.lock` (non-blocking for scheduled passes, blocking for manual/hard-floor). |
| `bench.sqlite` `VACUUM` causing `ENOSPC` or lock failure | Guard `VACUUM` with `availBytes >= 2*dbSize + hardByteFloor`; non-fatal `SQLITE_BUSY` skip; never delete `running` runs. |
| Active `lotan-server` closeout vs mirror GC | Track `activeWorktrees` under `m.mu`, serialize per-repo GC under `m.lock(id)`, enforce `1h`/`24h` age floors, skip orphan mirror eviction if `ListRepos` fails. |
| Archive prune orphaning lingering worktree | Read `summary.json`; defer archive deletion if its `worktree` path still exists on disk. |

## Testing Strategy

Per [`docs/testing.md`](../../../docs/testing.md):
- **Unit tests (`mise run go:test:race`):** Cover config validation/trust boundary, Linux & Darwin cwd probe seams (`readlinkCwd` injection and `parseLsofCwd`), sweeper classification/retired roots, recursive artifact strip safety (symlinks, tracked files, nested dirs), hysteresis policy & small-volume clamp, shard-only `GOCACHE` trimming, host flock contention, archive/bench/mirror retention, OTLP metric registration, and scheduler Phase 10.6 transitions.
- **Static cross-platform check (`mise run go:lint`):** Verifies `GOOS=darwin GOARCH=arm64 go vet ./...` across build-tagged `statfs_*` and `cwdprobe_*` files.
- **Tier-1 integration journeys (`mise run go:test:it`, `mise run go:it:audit`):** Protect the real compiled `lotan` binary across CLI, config trust boundary, Git worktree artifact stripping, ambient cache trimming, and scheduler hard-hold + hysteresis recovery seams.

## IT Impact

Net change to Tier-1 integration suite (`internal/itest/`, currently 34 scenarios -> 36 scenarios, within the 25–45 target):

- **update `IT-TRUST-01`** (`internal/itest/seam_trust_test.go`): Add committed `.agents/lotan.toml` `[disk]` refusal check (exit `2`, names `disk.*` without value) and committable `[worktree] artifact_dirs` acceptance, satisfying `go:it:audit` for the `MODIFIED` `Local-only security trust boundary` requirement.
- **add `IT-THR-05`** (`internal/itest/seam_throttle_test.go`, Boundary: `"throttle"`): Real compiled `lotan` binary against isolated `HOME` + Git repo with a closed worktree containing nested gitignored `rust/target/` and tracked `build/keep.txt` plus an over-cap `GOCACHE` (`00/`..`ff/` + `trim.txt`). Verifies `lotan disk --json`, `lotan disk gc --json` (dry-run), `lotan disk gc --apply --json` (strips `rust/target/`, preserves `build/keep.txt` and `trim.txt`, trims `GOCACHE` to <= 75%), and `lotan status --json`.
- **add `IT-COND-07`** (`internal/itest/seam_conductor_test.go`, Boundary: `"conductor"`): Real compiled `lotan tick` with `[disk]` hard floor forced above disk size, verifying reclaim-before-hold, disk `pressureHold` rejecting new spawns while keeping an already-running worker alive, `disk-state.json` / `lotan status --json` hold reporting, and hold release after recovery above hysteresis.
