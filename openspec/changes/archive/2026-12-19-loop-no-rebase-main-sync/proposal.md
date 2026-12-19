# No-Rebase Loop & Safe Main Sync

## Problem

Rebasing live branches across Lotan's automation creates recurring friction and history-rewrite hazards:

1. **Scheduler Phase 13 (`internal/refresh`)** rebases worker worktrees onto `origin/main` whenever agent-facing files change. Because rebase rewrites history, it must skip pushed branches and dirty worktrees (leaving long-running panes on stale skills/formulas), and when it does run it drags every unrelated commit on `main` onto the worker branch, triggering avoidable conflicts that permanently retire the run from refresh.
2. **Build `merged-pr` and epic closeout (`lotan-build*.formula.toml`, `internal/supervisorflows/closeout.go`)** unconditionally rebase branches that fall behind `origin/main` and force-push with `--force-with-lease`, even when GitHub already reports the PR mergeable for squash-merge and branch protection does not require an up-to-date head.
3. **Repo-scoped `lotan update` and `ReleaseWatch`** reconcile updated agent assets directly into the primary checkout (`t.Root`), leaving local `main` dirty and blocking subsequent pulls or human work.
4. **Primary checkout refresh** skips silently whenever another branch is checked out, whenever untracked runtime noise (`.beads/`, `.pi/`) is present, or whenever local `main` has diverged or carries tracked edits — leaving local `main` (and the scheduler's own loaded instructions/source) stale indefinitely.

## Scope

### In scope
- Remove the rebase requirement across all three surfaces: scheduler Phase 13 (`internal/refresh`, `internal/scheduler/refreshphase.go`), Build `merged-pr` (`.beads/formulas/lotan-build*.formula.toml`), and epic closeout (`internal/supervisorflows/closeout.go`, `internal/cli/supervisor_closeout_adapter.go`, `.lotan/personas/release-mechanic.md`, `.lotan/skills/lotan-supervisor-closeout.md`).
- Replace Phase 13 worker rebase with a targeted sync commit on the worker branch updating only changed files under `[refresh] paths` (plus `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is watched), skipping branch-modified and dirty watched paths, using an isolated temporary git index so unrelated dirty/staged files are never swept, allowing pushed branches and dirty worktrees, notifying the pane with updated/skipped file lists, and preserving `lotan refresh-hold`.
- Update repo-scoped `lotan update` and `ReleaseWatch` to reconcile assets in a temporary detached worktree on branch `lotan/update-assets-<ver>`, commit, push, open a PR, and enable auto-squash-merge, with clean fallbacks when offline, `gh` is unavailable, or the target is not a git repository.
- Update Phase 13 primary checkout refresh to ignore untracked `.beads/` and `.pi/` runtime noise, fast-forward `refs/heads/<baseBranch>` ref-only when another branch is checked out, attempt deterministic `--ff-only` then clean 3-way `merge --no-edit` when on `<baseBranch>`, and spawn at most one short-lived LLM `main-sync` pane only on actual merge conflicts or tracked dirty files blocking merge (auto-closing on success, keeping open on failure/timeout, configurable timeout under `[refresh]`, per-`(HEAD, origin/main)` SHA-pair backoff, tick + journal alerts).
- Amend `lotan/cli`, `lotan/configuration`, `lotan/journal`, and `lotan/worker` OpenSpec specifications, docs, and rendered harness adapters.

### Out of scope
- Removing `lotan worktrees sync --strategy rebase` as an explicit manual CLI option (Build formulas switch to `--strategy merge`, while the manual flag remains available).
- Changing user-scope (`--user`) asset reconciliation (home directories are not git repositories and remain in-place).
- Breaking existing `[supervisor.closeout]` TOML/JSON schemas (`max_rebase_rounds` stays as the config/JSON key capping merge-sync rounds).
- Breaking historical journal replay (`run.rebased` and `run.rebase_conflicted` remain readable in `internal/events` and `internal/model`).

## Settled decisions

1. **Rebase removal scope:** Remove the rebase requirement across all three surfaces — (a) scheduler loop Phase 13 checkout refresh (`internal/refresh`), (b) Build `merged-pr` step (`.beads/formulas/lotan-build*.formula.toml`), and (c) epic closeout PRs (`internal/supervisorflows/closeout.go`, `.lotan/personas/release-mechanic.md`, `.lotan/skills/lotan-supervisor-closeout.md`). Squash-merge directly when GitHub reports mergeable; only sync (via `merge`, not `rebase`) if GitHub reports merge conflicts or branch protection requires up-to-date.
2. **Worker worktree targeted skill sync:** Replace `git rebase` in Phase 13 with a dedicated sync commit on the worker branch updating only changed files under `[refresh] paths` (default `[".lotan", ".beads/formulas", "AGENTS.md"]` + `.agents/overlay`, `.agents/lifecycle.toml`), skipping any path modified on the worker branch since `merge-base(HEAD, <baseRef>)` or dirty in the working tree. Allow pushed branches and dirty worktrees (never sweeping unrelated dirty files into the sync commit — e.g. via an isolated temporary `GIT_INDEX_FILE` or plumbing/targeted staging). Send a pane message listing the updated files (and any skipped paths). Keep `lotan refresh-hold` to freeze sync commits during review/publication.
3. **Repo-scoped `lotan update` asset publishing:** Fix `lotan update` (and `update.Watch`) so repo-scoped skill/asset updates do not leave local `main` dirty — create a branch (e.g. `lotan/update-assets-<ver>`, using a temporary worktree so primary checkout stays untouched), commit the updated assets, push, open a PR, and enable auto-squash-merge when green (with clean fallback if offline / `gh` unavailable / non-git repo).
4. **Keeping local `main` up to date:** In Phase 13 primary checkout refresh, ignore untracked runtime noise (`.beads/`, `.pi/`). When another branch is checked out on primary, fast-forward `refs/heads/main` ref-only without touching the working tree. When on `main`, try deterministic `git merge --ff-only <baseRef>` first, then deterministic clean 3-way `git merge --no-edit <baseRef>`; only spawn a short-lived LLM worker pane in the multiplexer on actual merge conflicts or tracked dirty files blocking the merge.
5. **Short-lived LLM `main-sync` pane lifecycle:** At most 1 active `main-sync` pane at a time; auto-close pane on success; keep pane open on failure or timeout (default `10m`, configurable under `[refresh]`) for human inspection; back off per `(HEAD, origin/main)` SHA pair on failure/timeout so it doesn't loop; alert via tick output and journal.

## Affected Specifications and Documentation

- **Specs:** `lotan/cli`, `lotan/configuration`, `lotan/journal`, `lotan/worker`.
- **Formulas, personas & skills:** `.beads/formulas/lotan-build.formula.toml`, `.beads/formulas/lotan-build-direct.formula.toml`, `.lotan/personas/release-mechanic.md`, `.lotan/skills/lotan-supervisor-closeout.md`, and rendered `.agents/skills/*` adapters.
- **Docs & registry:** `docs/scheduler-checkout-refresh.md`, `docs/scheduler.md`, `openspec/specs/lotan/README.md`.
