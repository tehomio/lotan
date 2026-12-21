# Disk Space Management

## Problem

As a long-running multi-worktree software factory, Lotan currently lacks proactive disk-space management and accumulates tens to hundreds of gigabytes of dead worktrees, duplicated build directories, and unbounded toolchain caches until hosts approach `ENOSPC`:

1. **Paralyzed worktree sweeping on Linux and macOS (`internal/worktreesweep/cwdprobe.go`):** Any single same-UID non-dumpable process on Linux (such as `kscreenlocker_greet`, `ssh-agent`, `gpg-agent`, or `bwrap`) returns `EACCES` on `readlink /proc/<pid>/cwd`, aborting the entire `/proc` scan and causing `worktreesweep` to classify *every* worktree as `in-use`. On macOS, `/proc` does not exist, so sweeping fails 100% of the time.
2. **Slow worktree retention and permanent retired roots:** `sweep_grace_days` defaults to `7` days even though `refs/lotan/reaped/*` already preserves saved commits for `30` days; clean unmerged closed-bead trees still wait the full grace period; and retired molecule roots are kept permanently on disk.
3. **Unreclaimed per-worktree build artifacts (`target/`, `node_modules/`, etc.):** Idle, parked, dead-worker, and grace-period worktrees keep full nested gitignored build outputs (15–18 GiB per Rust `rust/target`, ~280 MiB per Node `node_modules`), and `CARGO_TARGET_DIR` is stripped by default `worker.env_policy` scrubbing.
4. **Unbounded ambient toolchain caches (`~/.cache/go-build`, etc.):** Concurrent builds across distinct worktree paths rapidly inflate ambient caches (35 GiB in `go-build` in a single day) because Go's native 5-day trim does not enforce a size ceiling.
5. **No disk-space guardrail or secondary state hygiene:** `internal/pressure` monitors memory and CPU only (never disk bytes or inodes); `[supervisor.host_hygiene]` is off by default and watches only `/tmp`; and secondary Lotan stores (`~/.lotan/repos/<key>/archive/`, `bench.sqlite`, `lotan-server` bare mirrors, and Git object stores) grow without bound.

## Live evidence

Measured read-only on the operator host (`2026-12-20`) after ~1 day of factory operation:

- `du -sh ~/projects/*`: **95 GiB** across **56** `*-sched-*` worktrees:
  - 5 `zaphon-sched-*` worktrees hold **15–18 GiB each** in nested `rust/target/` (~82 GiB total).
  - `lotan-sched-*` worktrees hold **332–358 MiB each**, mostly in nested `internal/hubui/web/node_modules` (201 MiB) and `.lotan/harness/lotan/node_modules` (78 MiB).
- `lotan worktrees` (in `lotan` and `zaphon`): kept **all 29** `lotan` entries and **all 13** `zaphon` entries as `in-use` with:
  `Kept as in use: which directories processes sit in could not be read (pid 31391: read cwd: readlink /proc/31391/cwd: permission denied).`
  (`pid 31391`: `kscreenlocker_greet`, `UID=1000`, non-dumpable `/proc/31391/cwd` owned by `root:root`).
- `du -sh ~/.cache/*`: **40 GiB** total, of which **35 GiB** is `~/.cache/go-build`.

## Industry Standards Grounding

Design decisions incorporate published large-scale engineering practices for ephemeral multi-workspace fleets:

- **Google / Kubernetes (`kubelet` node-pressure eviction):** Monitor both free bytes and free inodes (`inodesFree < 5%`), reclaim local storage *before* halting admission, and enforce recovery hysteresis (`evictionMinimumReclaim`) to prevent threshold flapping.
- **Google / Bazel & Go toolchain (`GOCACHE`):** Dual-criteria cache GC (`max_size` + `max_age`) with a 75% low watermark so caches stay bounded even on large drives with high free percentage; evict oldest-`mtime` files strictly inside Go's `00/`–`ff/` shard directories while leaving `trim.txt`, `testexpire.txt`, and locks untouched.
- **GitHub & Microsoft (`git maintenance` & `--cruft`):** Use serialized `git maintenance run --auto` (fallback `git gc --auto --cruft`) on the common git directory; never run `git gc --prune=now` concurrently with active worktrees.
- **Rust / Cargo (RFC 3452, stable in Rust 1.88):** Cargo auto-GCs `~/.cargo` globally via SQLite last-use tracking but never cleans project `target/` directories; Lotan therefore targets nested gitignored `**/target` dirs on idle worktrees and leaves `~/.cargo` to Cargo unless hitting the hard disk floor.
- **Apache Infra & Meta (Buck2 / EdenFS):** Treat agent workspaces as ephemeral across idle/post-task boundaries rather than retaining build outputs indefinitely.

## Scope

### In scope
- Fix `internal/worktreesweep` Linux `EACCES` handling for non-dumpable same-UID PIDs and add native macOS process cwd probing; remove clean closed-bead trees immediately (saving unmerged HEAD under `refs/lotan/reaped/*`); lower default `sweep_grace_days` from `7` to `1`; apply the same grace + ref-save retention to retired molecule roots.
- Allowlist `CARGO_TARGET_DIR` in worker `baselineEnv` (and bind safe configured paths RW inside OS sandboxes) while keeping parallel builds lock-free by default; add recursive gitignored build-artifact stripping (`internal/worktreesweep/artifacts.go`) gated by `git check-ignore` and empty `git ls-files` on idle/parked/dead-worker/grace worktrees.
- Add core disk hygiene engine (`internal/disk`) built into the scheduler loop by default (not gated on `[supervisor.host_hygiene]`): `statfs` byte + inode monitoring, two-tier hysteresis thresholds (soft reclaim + hard spawn hold via `pressureHold` + supervisor alert), host-flocked ambient cache trimming (`GOCACHE`, `golangci-lint`, `uv`, `npm`) with 75% low watermark and hard-floor emergency escalation, safe multi-worktree Git maintenance, archive/bench/hub-mirror retention, and unified `/tmp` cleanup.
- Add local-only `[disk]` configuration table, committable `[worktree]` artifact-stripping keys, `lotan disk` / `lotan disk gc [--apply]` CLI commands, `lotan status` disk summary/warning output, and OTLP host disk gauges and reclaim counters.
- Amend `lotan/configuration`, `lotan/worker`, `lotan/throttling`, `lotan/cli`, and `lotan/observability` specifications and add Tier-1 integration journeys.

### Out of scope
- Forced shared `CARGO_TARGET_DIR` across parallel Rust workers (due to Cargo's exclusive target lock) or fixed-pool target slots.
- Moving toolchain caches out of ambient `~/.cache/*` into an isolated `~/.lotan/cache/` root.
- Deleting tracked or non-gitignored files, or killing in-flight workers on disk pressure.

## Settled decisions

1. **Per-worktree build artifacts:** Keep parallel builds lock-free (no forced shared `CARGO_TARGET_DIR` or fixed target slots); allowlist `CARGO_TARGET_DIR` in worker `baselineEnv` (and sandbox RW bind when explicitly configured); recursively strip nested gitignored heavy build directories (defaults: `target`, `node_modules`, `.venv`, `.gradle`, `dist`, `build`, `.next`, `.nuxt`, `__pycache__`, `.pytest_cache`, `.mypy_cache`, `.ruff_cache`; configurable per-repo) on idle/parked/dead-worker/grace worktrees, strictly verified via `git check-ignore` so tracked or non-ignored files are never deleted.
2. **Ambient toolchain build caches:** Keep `~/.cache/*` shared with interactive shells; proactively bound and trim via dual-criteria (max size + max age) with 75% low-watermark hysteresis and host-wide flock serialization under `~/.lotan/` (default `GOCACHE` cap `10 GiB`, evicting oldest-`mtime` files strictly inside `00/`–`ff/` shards without touching `trim.txt`/`testexpire.txt`/locks; also cap `golangci-lint`, `uv`, `npm` caches when present; leave `~/.cargo` to Cargo RFC 3452 GC except in emergency); escalate to full clean (e.g., `go clean -cache`) only at the hard disk floor.
3. **Worktree sweeper & retention:** Skip unreadable `EACCES` non-dumpable same-UID PIDs on Linux and add native macOS process cwd probing (preserving live-run ownership, readable cwds, and quarantine safety); remove clean closed-bead worktrees immediately on reap/sweep; lower default `sweep_grace_days` from `7` to `1` (dirty/unmerged changes still preserved in `refs/lotan/reaped/*` for 30 days); apply the same grace + ref-save retention to retired molecule roots instead of keeping them forever.
4. **Guardrails & enforcement locus:** Run disk hygiene natively inside the scheduler loop by default (not gated on opt-in `[supervisor.host_hygiene]`); monitor both free bytes and free inodes via `statfs` with two-tier hysteresis (soft reclaim at `free < min(30 GiB, 15%)` or `free_inodes < 10%`; hard spawn hold via `pressureHold` + supervisor alert at `free < min(15 GiB, 5%)` or `free_inodes < 5%`, clearing only after `+2 GiB` free bytes and `+1%` free inodes recovery hysteresis), reclaiming local storage before holding and never killing in-flight workers.
5. **Secondary state hygiene:** Include safe multi-worktree Git maintenance (`git maintenance run --auto` / `git gc --auto --cruft` serialized on common git dir, never `git gc --prune=now` while worktrees are active), bounded retention for `~/.lotan/repos/<key>/archive/` and `bench.sqlite`, `lotan-server` bare mirror GC and orphan eviction, and unified `/tmp` cleanup harmonized with `[supervisor.host_hygiene]`.
6. **CLI & observability:** Add `lotan disk` (report with `--json`, and `lotan disk gc [--apply]` manual reclaim), surface disk status/warnings in `lotan status`, and add OTLP disk/reclaim metrics under `lotan/observability`.

## Affected Specifications and Documentation

- **Specs:** `lotan/configuration`, `lotan/worker`, `lotan/throttling`, `lotan/cli`, `lotan/observability`.
- **Docs & registry:** `docs/scheduler.md`, `openspec/specs/lotan/README.md`.
