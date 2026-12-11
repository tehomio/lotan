# Proposal: Epic Closeout on PR Merge & Release Confirmation (`epic-close-on-pr-merge`)

## Problem

Parallel-epic integration branches (`epic/<id>`) landed in `lotan-kwt` (`4f03b77`, `0984a7b`, `60e7f9b`, `19f15fa`), letting epic-drain children merge cleanly onto `epic/<id>` and holding the epic open behind one integration PR (`epic/<id> -> main`). Live execution of `lotan-ziz` exposed five interconnected defects in epic closeout:

1. **Epic integration PRs sit open indefinitely:** `internal/github/github.go` enforces `NO MERGE BY DESIGN` in the Go scheduler, and no supervisor or subagent drives `epic/<id> -> main` through rebase, CI verification, OpenSpec archiving, and squash-merge. PR `#45` sat green and unmerged for ~90 minutes until a human merged it manually.
2. **Epics close immediately on PR merge with zero release confirmation:** 16 seconds after PR `#45` merged, `internal/scheduler/epicclose.go:holdForIntegration` saw `epic/lotan-ziz` merged/deleted and closed `lotan-ziz` (`nothing unfinished is left under it`) before Release Please PR `#33` was merged and before the `shachar/0.4.0` release publish workflow even ran—missing the subsequent `publish_release / publish` failure on run `48653017870`.
3. **Hidden closeout guards & bypasses:**
   - `closeBacklogEpics` (`internal/scheduler/epicclose.go:338`) calls `closePlan` with empty `focusEpic`, bypassing `holdForIntegration` if a drain is removed before its integration branch lands.
   - `openSpecHold` (`internal/scheduler/openspecguard.go`) runs against `origin/main` inside `selection.FinishedEpics` *before* `holdForIntegration`, creating a deadlock where an epic whose OpenSpec change is archived on `epic/<id>` is held before any integration PR is opened and its drain retires prematurely; meanwhile `shachar-research.formula.toml` wrote `openspec=<change>` into `notes` instead of `metadata.openspec_change`.
   - `holdForIntegration` hardcodes `feat(<slug>): <title>`, forcing a Release Please minor bump on `fix:`/`chore:`/`docs:` epics, ignores new commits pushed after an older merged PR, and recreates duplicate PRs on closed-unmerged PRs.
4. **Observability blind spots:** `holdForIntegration` writes no journal events; `shachar drain status` (`internal/drainstatus/drainstatus.go:159`) marks `done: true` as soon as children close; Hub UI (`ClosedDrains.tsx`, `Overview.tsx`) dims the drain as `done` and drops it from `active drains`; failed releases trigger no home-pane alert or human attention state.
5. **Child worktree sweep regression:** `internal/github/merged.go:51` (`BranchMerged`) hardcodes `--base main`, causing `internal/worktreesweep` to misclassify closed child worktrees squash-merged into `epic/<id>` as unmerged.

## Live evidence

Collected read-only on `tehomio/lotan` (2026-12-10 UTC):
- `gh pr list --state all --limit 30`: child PRs `#35–#44` merged into `epic/lotan-ziz` between `17:56:50Z` and `20:00:22Z`; scheduler opened integration PR `#45` (`epic/lotan-ziz -> main`) at `20:01:17Z`.
- `gh run list --limit 20`: PR `#45` `ci` run `48635005606` (`20:01:21Z`) succeeded; PR `#45` remained open until manual merge by `arinn1204` at `21:30:25Z` (`6bde748`).
- `bd show lotan-ziz --json`: `lotan-ziz` closed at `21:30:41Z` (16s after PR `#45` merged) with `close_reason: "nothing unfinished is left under it"`; `notes` held `openspec=agentic-benchmark-suite ...` with no `metadata.openspec_change` field, leaving `openspec/changes/agentic-benchmark-suite/` unarchived.
- `gh pr view 33`: Release Please PR `#33` (`chore(main): release shachar 0.4.0`) was manually merged by `arinn1204` at `21:35:11Z` (`c5d8fd8`).
- `gh run view 48653017870 --log-failed`: `release-please` run `48653017870` (`21:35:15Z`) created tag `shachar/0.4.0` and uploaded binary assets, but `publish_release / publish` (job `149538844688`) failed at `21:47:50Z` on `hashicorp/vault-action` (`claim "workflow_ref" does not match any associated bound claim values`), proving that tag/GitHub Release existence alone is insufficient to confirm release success.

## Scope

### In scope
- Repo-configurable `[release]` gate in `.shachar/adapters/lifecycle.toml`, `.shachar/schemas/lifecycle.schema.yaml`, `internal/lifecycleconfig/`, `shachar verify`, `shachar status`, and Lotan's committed `.agents/lifecycle.toml` (`mode = "release-please"`).
- Durable epic closeout state machine on `_scheduler` journal (`epic.closeout_updated`, `epic.closeout_cleared`, `epic.closeout_alerted`) with PAT-safe GitHub workflow/PR polling in `internal/github/` (preserving `NO MERGE BY DESIGN`).
- Scheduler closeout engine (`internal/scheduler/epicclose.go`, `epiccloseout.go`, `openspecguard.go`, `focus.go`): derived Conventional Commit PR title, `closeBacklogEpics` integration guard, `openSpecHold` ordering fix + `notes` fallback, release confirmation (`none`, `release-please`, `workflow`, `command`), auto-recovery from `release-failed`, and home-pane alerts (`internal/compact/humanalert.go`, `internal/conductor/serve.go`).
- End-to-end closeout visibility across `internal/drains/`, `internal/drainstatus/`, `shachar drain status`, `shachar status`, `tick --json`/`reports.jsonl`, `proto/shachar/hub/v1/hub.proto` (`DrainCloseout`), `internal/webview/`, `internal/hubclient/`, and Hub UI (`ClosedDrains.tsx`, `Overview.tsx`), keeping `done: false` until the epic actually closes.
- Proactive epic closeout in `.shachar/skills/shachar-supervisor.md` (single-flight background `release-mechanic` subagent per `(instance, epic)`), `.shachar/personas/release-mechanic.md`, and `metadata.openspec_change` stamping in `.beads/formulas/shachar-research.formula.toml`.
- `internal/github.BranchMerged` / `internal/worktreesweep` support for child branches squash-merged into `epic/*`.

### Out of scope
- Fixing the live Vault OIDC `lotan-release` role (`workflow_ref` vs `job_workflow_ref`, external infra config outside `lotan`).
- Retroactively archiving the already-landed `openspec/changes/repo-cicd/` and `openspec/changes/agentic-benchmark-suite/` directories.
- Changing `shachar-deploy` / live operational deploy beads (`deploy_adapter`).

## Settled decisions

1. **Responsibility split (Scheduler gate + Supervisor proactive closeout):**
   - **Scheduler (`shachar` Go loop)** owns the deterministic closeout gate, durable closeout state machine (journaled on `_scheduler`), release confirmation polling, observability, and epic closure + drain retirement. `internal/github` preserves its strict **NO MERGE BY DESIGN** invariant in the Go scheduler (still idempotently opening `epic/<id> -> main` with a derived Conventional Commit title when `ahead > 0` and no PR exists, so fleets without a supervisor still hold epics open safely).
   - **Supervisor (`shachar-supervisor.md`)** owns proactive epic closeout, mirroring its existing subagent deploy management: watching closeout state via Hub SSE (`/api/v1/events`) and/or `reports.jsonl`, spawning at most one background closeout subagent (`release-mechanic`, escalating to `failure-triager`/engineer on merge conflicts or red CI) per `(instance, epic)` in a clean temporary worktree on `epic/<id>` to archive any unarchived OpenSpec change, rebase/update onto `origin/main`, ensure accurate Conventional Commit PR title, drive CI green within bounded rounds, squash-merge `epic/<id> -> main` per `terminal_gate`, and (under `release-please` + `release_pr_merge = "auto"`) wait briefly for `release-please` on the epic merge SHA, handle any `GITHUB_TOKEN` CI re-trigger/check wait on the Release Please PR, and squash-merge it once green, then tear down its temporary worktree and exit. On `release-failed`, the supervisor wakes up, diagnoses failed run logs, and escalates/reports to the human without blindly re-running publish jobs.
2. **Epic PR autonomy gate:**
   - Honors resolved lifecycle `terminal_gate` (and per-epic `gate:<token>` label narrowing): under `merged-pr` (default), the supervisor's closeout subagent merges `epic/<id> -> main` autonomously once CI is green; under `ready-pr`, `draft-pr`, or `commit`, it stops at that gate and the scheduler holds the epic + drain open until landed.
3. **Repo-configurable release confirmation gate in `.agents/lifecycle.toml`:**
   - Core default `[release] mode = "none"` in `.shachar/adapters/lifecycle.toml`, validated via `.shachar/schemas/lifecycle.schema.yaml` and `shachar verify`, surfaced in `shachar --json status | jq .lifecycle`, with optional per-epic `release:<token>` label narrowing (matching `handoff:<token>` / `gate:<token>`).
   - Modes:
     - `none` (default): close epic once `epic/<id>` merges to `main`.
     - `release-please`: wait for the `release-please` workflow on the epic merge SHA; auto-skip and close if non-releasing commits produced no Release Please PR; otherwise wait for a merged Release Please PR covering the epic merge SHA (via commit ancestry, handling batched multi-epic releases) and confirm the resulting release/publish workflow completes with `conclusion == success` (never closing solely on tag or GitHub Release existence).
     - `workflow`: confirm named GitHub Actions workflow(s) on the merge commit/tag complete with `conclusion == success`.
     - `command`: run a repo-defined read-only verification probe to confirm the release.
   - Commit `.agents/lifecycle.toml` in `tehomio/lotan` configuring `mode = "release-please"` (confirming `release-please.yml` including `publish_release` completes `success`).
4. **Release Please PR merge policy (`release_pr_merge`):**
   - Configurable `auto` | `human`, defaulting to `auto` when checks are green (executed by the supervisor's closeout subagent). Under `human` (or per-epic `release:human`), the closeout subagent exits after merging `epic/<id> -> main` and the supervisor surfaces one concise prompt to the human (merging on "yes"), while the scheduler waits and then confirms the resulting release workflow.
5. **Full cohesive closeout & observability scope:**
   - Durable closeout state in `_scheduler` journal (`pr-open` -> `awaiting-release-pr` -> `awaiting-release` -> `release-failed` -> `closed`) surviving scheduler restarts.
   - `shachar drain status`, `shachar status`, `tick --json`, `reports.jsonl`, and Hub SSE/UI surface closeout stage + PR/release URLs and keep `Done = false` (drain active, not dimmed as done) until the epic actually closes.
   - Never auto-retry failed publish workflows blindly and never close an epic over a failed merge or failed release; emit a home-pane alert + surface attention/human-gated state and resume/close automatically once fixed/re-run to `success`.
   - Derive epic PR Conventional Commit type (`feat`/`fix`/`chore`/`docs`/etc.) from child commits / epic metadata instead of hardcoding `feat(<slug>):`.
   - Fix `openSpecHold` ordering deadlock so an OpenSpec archive on `epic/<id>` does not block integration PR creation or prematurely retire the drain; align `openspec_change` metadata with `shachar-research`; archive unarchived changes on `epic/<id>` during closeout.
   - Guard `closeBacklogEpics` so removing a drain cannot bypass the integration/release hold and close an epic over unmerged work.
   - Fix `internal/github.BranchMerged` / `worktreesweep` so child worktrees squash-merged into `epic/<id>` are accurately recognized as merged.
   - Epics with no `epic/<id>` branch or `0` commits ahead close cleanly without deadlocking.

## Blast Radius & Rollback Posture

- **Additive & backwards-compatible:**
  - `[release]` defaults to `mode = "none"` when omitted from older core/repo `lifecycle.toml` files.
  - New `_scheduler` journal events (`epic.closeout_updated`, `epic.closeout_cleared`, `epic.closeout_alerted`) are additive; older journals fold identically with empty `Board.EpicCloseouts`.
  - `proto/shachar/hub/v1/hub.proto` adds `DrainCloseout` at field `20` on `DrainView` using `int32` and `string` only (zero 64-bit ints); `hubclient.BoardView` uses `protojson.UnmarshalOptions{DiscardUnknown: true}` so older hubs/clients stay wire-compatible.
  - `drainstatus.Entry.Closeout` is `omitempty`; when absent, `shachar.drain.status/v1` output is byte-identical to today.
- **Rollback:** Reverting the change restores immediate close-on-PR-merge without requiring journal or tracker migration (unknown events are ignored by older folds).
