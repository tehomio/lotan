# Design: Epic Closeout on PR Merge & Release Confirmation (`epic-close-on-pr-merge`)

## 1. Architecture Overview

Epic closeout splits cleanly into two cooperating actors with strict separation of authority:

```text
  SCHEDULER (Go loop — deterministic, NO MERGE BY DESIGN)
  ─────────────────────────────────────────────────────────────────────────────
  children closed & epic/<id> ahead > 0
      ├─► idempotently open PR epic/<id> -> main (derived CC title)
      ├─► journal epic.closeout_updated {stage: pr-open, pr_number, pr_url, pr_ci}
      │        │
      │        ▼  (observed via Hub SSE /api/v1/events & reports.jsonl)
      │   SUPERVISOR (shachar-supervisor.md)
      │   └─► spawns 1 background closeout subagent (release-mechanic) per (instance, epic)
      │       in clean temp worktree on epic/<id>:
      │       1. archive active openspec_change on epic/<id> (if merged-pr)
      │       2. rebase onto origin/main (escalate conflicts to failure-triager/engineer;
      │          push epic/<id> with --force-with-lease)
      │       3. ensure accurate CC PR title; drive CI green (bounded rounds)
      │       4. honor terminal_gate: squash-merge epic/<id> -> main under merged-pr
      │       5. if release-please + release_pr_merge=auto: wait for release-please on
      │          merge SHA, ensure CI runs/passes on Release Please PR, squash-merge it
      │       6. tear down temp worktree & exit
      │
  epic/<id> merged (merge_sha recorded)
      ├─► fetch origin; resolve lifecycle [release] + per-epic release:<token>
      ├─► mode=none ──────────────────────────────────────────► fresh openSpecHold ─► bd close
      ├─► mode=release-please:
      │     ├─► stage: awaiting-release-pr (poll release-please run on merge_sha;
      │     │     no PR created -> confirm no-release & close;
      │     │     open PR -> wait [human prompt if release_pr_merge=human];
      │     │     merged PR whose MergeSHA is descendant of merge_sha -> advance)
      │     └─► stage: awaiting-release (poll release-please run on rp_merge_sha)
      ├─► mode=workflow:
      │     └─► stage: awaiting-release (poll named workflow runs on merge_sha)
      └─► mode=command:
            └─► stage: awaiting-release (run read-only probe: 0=ok, 75=pending, else fail)
      │
      ├─► any failure / timeout ─► stage: release-failed
      │     ├─► home-pane alert (epic.closeout_alerted, once per episode)
      │     ├─► Hub UI / drain status / supervisor wake (diagnose & escalate, no blind retry)
      │     └─► auto-recovers & closes on next tick once workflow/probe succeeds
      │
      └─► confirmed ─► fresh uncached openSpecHold on fetched base_ref
            ├─► still active ─► epic.closeout_cleared{reason: openspec-active} + out.held
            └─► archived/none ─► bd close ─► epic.closeout_cleared + epic.closed ─► focus.cleared
```

## 2. Lifecycle `[release]` Schema & Resolver (`internal/lifecycleconfig/`)

### 2.1 TOML & JSON Schema
Add `[release]` to `.shachar/adapters/lifecycle.toml` and `.shachar/schemas/lifecycle.schema.yaml`:

```toml
[release]
mode = "none"
allowed = ["none", "release-please", "workflow", "command"]
release_pr_merge = "auto"
timeout_minutes = 45
```

And commit `.agents/lifecycle.toml` in `tehomio/lotan`:

```toml
[release]
mode = "release-please"
release_pr_merge = "auto"
workflow_name = "release-please"
```

Field rules in `internal/lifecycleconfig/validate.go` (and `lifecycle.schema.yaml`):
- `mode`: `"none"` | `"release-please"` | `"workflow"` | `"command"` (core default `"none"`).
- `allowed`: non-empty list of valid mode tokens; effective `allowed` MUST contain effective `mode`.
- `release_pr_merge`: `"auto"` | `"human"` (core default `"auto"`).
- `workflow_name`: non-empty string (default `"release-please"` when `mode == "release-please"`).
- `workflows`: non-empty `[]string` (required when effective `mode == "workflow"`).
- `command`: non-empty string (required when effective `mode == "command"`; `lifecycleconfig.Resolve` never executes it).
- `timeout_minutes`: integer `1..240` (core default `45`).
- Backwards compatibility: `[release]` is optional in `validateCore` (falling back to the built-in defaults above if an older checkout's `.shachar/adapters/lifecycle.toml` predates `[release]`), while `.shachar/adapters/lifecycle.toml` in Lotan declares it explicitly.

### 2.2 Per-Epic Label Narrowing (`release:<token>`)
Extend `labelChoices` in `internal/lifecycleconfig/resolve.go` to recognize `release:<token>`:
- Mode tokens (`none`, `release-please`, `workflow`, `command`): narrow `Release.Mode` iff in `Release.Allowed` (source = `Label`); unknown or disallowed mode returns an error.
- Merge-policy tokens (`auto`, `human`): override `Release.ReleasePRMerge` (source = `Label`) without changing `Release.Mode`.
- Two distinct mode labels (e.g. `release:none` + `release:workflow`) or two distinct merge-policy labels (`release:auto` + `release:human`) fail resolution; combining one mode label and one merge-policy label (e.g. `release:release-please` + `release:human`) is valid.

### 2.3 Go Types & CLI Exposure
```go
type Release struct {
	Choice
	ReleasePRMerge Point[string]   `json:"release_pr_merge"`
	WorkflowName   Point[string]   `json:"workflow_name,omitempty"`
	Workflows      Point[[]string] `json:"workflows,omitempty"`
	Command        Point[*string]  `json:"command,omitempty"`
	TimeoutMinutes Point[int]      `json:"timeout_minutes"`
}
```
- Add `Release Release` (`json:"release"`) to `lifecycleconfig.Effective`.
- Add `ResolveRelease(repoRoot string, labels []string) (Release, error)`: calls `Resolve(repoRoot, labels)` when `.shachar/adapters/lifecycle.toml` exists; if the core file is absent (e.g. minimal checkout/test repo without payload) and `.agents/lifecycle.toml` is absent, returns default `mode = "none"`, `release_pr_merge = "auto"`, `timeout_minutes = 45` (applying label validation); if `.agents/lifecycle.toml` exists and is malformed, fails closed with its validation error.
- `cmd/shachar/lifecycle_report.go` renders `release [source]: ...` in `renderLifecycle` (updating `cmd/shachar/testdata/status-lifecycle.golden`); `shachar verify` validates `[release]` through `verifyLifecycle`; `shachar --json status | jq .lifecycle.release` exposes it to `shachar-supervisor`.

## 3. Durable Journal & Board Model (`internal/events/`, `internal/model/`, `internal/store/`)

### 3.1 Events on `_scheduler` (`internal/events/vocabulary.go`)
Add three known events (actor `scheduler`), registered in both `events.knownEvents` and `model.foldHandlers`:

1. `events.EpicCloseoutUpdated = "epic.closeout_updated"`
   - Keys: `epic`, `stage` (`"pr-open"` | `"awaiting-release-pr"` | `"awaiting-release"` | `"release-failed"`), `pr_number` (int), `pr_url`, `pr_ci`, `merge_sha`, `release_mode`, `release_pr_merge`, `release_pr_number` (int), `release_pr_url`, `release_pr_merge_sha`, `release_run_id` (string), `release_run_url`, `release_tag`, `detail`.
   - **Idempotent emission:** Scheduler compares the newly computed `model.EpicCloseout` against `board.EpicCloseouts[epic]` (ignoring `StartedAt`/`UpdatedAt`/`AlertedAt`); if identical, it writes nothing to the journal.
2. `events.EpicCloseoutCleared = "epic.closeout_cleared"`
   - Keys: `epic`, `reason`. Removes `epic` from `RunState.EpicCloseouts` / `Board.EpicCloseouts`.
3. `events.EpicCloseoutAlerted = "epic.closeout_alerted"`
   - Keys: `epic`, `updated_at`, `channel` (`"home_pane"`). Sets `AlertedAt = updated_at` when matching the current episode's `UpdatedAt`, mirroring `events.RunHumanAlerted`.

`events.EpicClosed` remains in `model.deliberateNoOps` (unchanged fold behavior) and may carry optional informational keys `pr_number`, `merge_sha`, `release_tag`.

### 3.2 Folded Struct (`internal/model/`)
```go
type CloseoutStage string

const (
	CloseoutPROpen            CloseoutStage = "pr-open"
	CloseoutAwaitingReleasePR CloseoutStage = "awaiting-release-pr"
	CloseoutAwaitingRelease   CloseoutStage = "awaiting-release"
	CloseoutReleaseFailed     CloseoutStage = "release-failed"
)

type EpicCloseout struct {
	Epic              string        `json:"epic"`
	Stage             CloseoutStage `json:"stage"`
	PRNumber          int           `json:"pr_number,omitempty"`
	PRURL             string        `json:"pr_url,omitempty"`
	PRCI              string        `json:"pr_ci,omitempty"`
	MergeSHA          string        `json:"merge_sha,omitempty"`
	ReleaseMode       string        `json:"release_mode,omitempty"`
	ReleasePRMerge    string        `json:"release_pr_merge,omitempty"`
	ReleasePRNumber   int           `json:"release_pr_number,omitempty"`
	ReleasePRURL      string        `json:"release_pr_url,omitempty"`
	ReleasePRMergeSHA string        `json:"release_pr_merge_sha,omitempty"`
	ReleaseRunID      string        `json:"release_run_id,omitempty"`
	ReleaseRunURL     string        `json:"release_run_url,omitempty"`
	ReleaseTag        string        `json:"release_tag,omitempty"`
	Detail            string        `json:"detail,omitempty"`
	StartedAt         string        `json:"started_at,omitempty"`
	UpdatedAt         string        `json:"updated_at,omitempty"`
	AlertedAt         string        `json:"alerted_at,omitempty"`
}
```
- Fold rules (`internal/model/fold.go`, `internal/model/replay.go`):
  - `foldState` in `replay.go` holds `epicCloseouts` keyed by epic ID (serialized back onto `RunState.EpicCloseouts` in deterministic order on replay finish).
  - When `epic.closeout_updated` transitions an epic to a *new* `Stage` (or creates a new entry), `StartedAt = record.TS`; otherwise `StartedAt` is preserved so `timeout_minutes` is accurate across scheduler restarts.
  - `UpdatedAt = record.TS`; if `Stage` changed or `Stage == CloseoutReleaseFailed` with a new `Detail`/`ReleaseRunID`, `AlertedAt` is cleared so the new episode alerts once.
  - `CloseoutAlertPending()` is true when `(Stage == CloseoutReleaseFailed || (Stage == CloseoutAwaitingReleasePR && ReleasePRMerge == "human" && ReleasePRNumber > 0)) && AlertedAt != UpdatedAt`.
- `store.LoadBoard()` projects `schedulerState.EpicCloseouts` into `Board.EpicCloseouts map[string]model.EpicCloseout` (carried unnarrowed through `Board.ForDomain`, matching `Focuses`).
- Existing model test harnesses updated in lockstep: `internal/model/board_test.go` (`populated`), `internal/model/corpus_golden_test.go` (strip zero `epic_closeouts` for pre-existing corpus goldens), and `internal/model/coverage_test.go` (`widePayload` carrying the new closeout event keys).
- `beads.Record` (`internal/beads/beads.go:135`) adds `Notes string` (`json:"notes"`) so `openSpecChangeOf` can read fallback `openspec=<change>` / `openspec_change=<change>` when `Metadata` is absent.

## 4. PAT-Safe GitHub Reads & Worktree Sweep Fix (`internal/github/`, `internal/worktreesweep/`)

### 4.1 Read-Only `github.Client` Additions (NO MERGE BY DESIGN preserved)
`internal/github/github.go` adds **zero** merge methods. Note `TestTheClientCannotMergeAtAll` (`internal/github/github_test.go:344-357`), which enforces via reflection that **no exported method name on `*github.CLI` or `*github.Fake` contains `"merge"` (case-insensitive)**; every new method name MUST satisfy this guard.

Add read-only PAT-safe methods (implemented on both `*CLI` and `*Fake`):
- `WorkflowRunsForSHA(headSHA string) ([]WorkflowRun, bool)`: runs `gh run list --limit 400 --json databaseId,workflowName,headSha,headBranch,event,status,conclusion,url,createdAt` (matching `actionsStatus`'s `--limit 400` in `internal/github/github.go:375` so runs are not paged out on busy repos, or `--commit <headSHA>` when validated as a commit SHA) and filters locally by `headSha == headSHA`. Returns `(nil, false)` on `gh`/decode failure so callers fail closed and retry next tick rather than mistaking an outage for "no runs".
- `PullRequestsForBase(base, state string, limit int) ([]PullRequestRef, bool)`: runs `gh pr list --base <base> --state <state> --limit <limit> --json number,url,state,headRefName,baseRefName,headRefOid,mergeCommit,title,labels,createdAt,mergedAt`. Returns `(nil, false)` on `gh`/decode failure.
- `CIState(headSHA, branch string) model.CiState` is already implemented on `*CLI`; expose it on `github.Client` (and `*Fake`) so closeout polling can attach CI status to open integration / Release Please PRs without extra GraphQL calls.

### 4.2 `BranchMerged` & `worktreesweep` Fix (`internal/github/merged.go`, `internal/worktreesweep/classify.go`)
- Remove hardcoded `--base main` from `github.BranchMerged` (`internal/github/merged.go:51`) and request `--json number,headRefOid,baseRefName`.
- Accept a merged PR record whose `headRefOid == tip` and whose `baseRefName` is `""` (backwards-compatible with existing tests), `"main"`, or prefixed with `"epic/"`.
- In `internal/worktreesweep/classify.go:326-348`, `p.merged(c)` continues checking `merge-base --is-ancestor <tip> refs/remotes/origin/main` first, then falls back to `github.BranchMerged`, which now accurately recognizes closed child worktrees squash-merged into `epic/<id>` both while `epic/<id>` is open and after `epic/<id>` squash-merges into `main`.

## 5. Scheduler Closeout Engine (`internal/scheduler/`)

### 5.1 Guarding Drain & Backlog Epics, Stale-Closeout Sweep, `openSpecHold` Ordering, and Board Freshness
1. **`closeDrainPlan` (`internal/scheduler/epicclose.go:141-170`):**
   - Extend `closeDrainPlan` to take `records map[string]beads.Record` and `full model.Board`.
   - Call `s.holdForCloseout(rec, full, out, report)` for **every** epic candidate (both drain root epics AND `closeBacklogEpics` candidates).
   - Fast path: if `rec.ID` has no entry in `full.EpicCloseouts` AND `remoteBranchTip(remote, "epic/"+rec.ID)` reports `!exists`, return `false` immediately (zero GitHub calls; tracking/umbrella/direct-to-main epics close cleanly with zero deadlock).
2. **Stale-closeout cleanup sweep (`sweepStaleCloseouts` in `closeDrainEpics`):**
   - `closeDrainEpics` skips drain epics absent from `unfinished` or in `selection.UnfocusableStatuses`, so an epic closed externally (e.g., manually via `bd close`) or moved to an unfocusable status would otherwise leave a stale `full.EpicCloseouts[id]` entry indefinitely.
   - At the end of `closeDrainEpics`, sweep every key `id` in `full.EpicCloseouts` not already handled this tick that is absent from `unfinished` or in `selection.UnfocusableStatuses`: call `s.Beads.Show(id)` and record `epic.closeout_cleared{epic: id, reason: ...}` only when `bd` confirms the bead is closed/unfocusable or `errors.Is(err, beads.ErrNotFound)`. On transient `errs.ErrScheduler` read errors, leave the entry intact for retry next tick.
3. **`openSpecHold` deadlock fix & post-merge uncached re-check (`internal/scheduler/openspecguard.go`, `epicclose.go`):**
   - `openSpecChangeOf(rec)` checks `metadata.openspec_change` first, then falls back to `openspec=<name>` / `openspec_change=<name>` tokens in `rec.Notes` (validated against `safeOpenSpecChange`).
   - In `closeDrainEpics`: when `selection.FinishedEpics` holds *only* the drain root epic itself for `verdictActive` (`openspec change <name> is still active on <baseRef>`) AND (`remoteBranchTip` shows `epic/<drain.Epic>` exists with `ahead > 0` OR `full.EpicCloseouts[drain.Epic]` is active):
     - Do **not** treat the drain as `only held epics are left under it` and do **not** drop the root from `closeDrainPlan`; instead run `s.holdForCloseout` so the integration PR is opened/held and the supervisor can archive the change on `epic/<id>` and merge `epic/<id> -> main`.
   - Once `holdForCloseout` returns `false` (after fetching `<remote>` so `origin/<defaultBranch>` reflects the merged PR), re-evaluate using a **fresh uncached** `s.openSpecHold(report)` (NOT the pre-fetch memoized `out.hold`, which cached `verdictActive` before the fetch):
     - If the fresh check reports archived (not held), proceed to `s.Beads.Close`.
     - If the fresh check still holds the epic (`verdictActive` — i.e., `epic/<id>` merged without archiving the change), record `epic.closeout_cleared{epic: id, reason: "openspec-active"}`, populate `out.held[id]` and `out.holds[id]` with the OpenSpec hold cause, and do **NOT** add `id` to `out.deferred` (so closeout clears cleanly instead of re-polling GitHub on every future tick while the epic stays held open on OpenSpec).
4. **Same-tick board freshness (`internal/scheduler/tick.go:345-357`):**
   - Track `closes.closeoutChanged bool` whenever `closeDrainEpics` or `closeBacklogEpics` writes `epic.closeout_updated` or `epic.closeout_cleared`.
   - In `internal/scheduler/tick.go`, immediately after `closeDrainEpics` (when `closes.closeoutChanged`), re-read `full, owned, err = s.boards(fleet)` before `s.resolveTickScopes(full, listing, closes, &report)` so `report.Focuses` carries fresh `closeout` state on the very tick it changed.
   - Immediately after `closeBacklogEpics` (if it wrote closeout events), re-read `full, owned, err = s.boards(fleet)` again so `s.finaliseReport(&report, full, owned, fleet.Owns)` always sees fresh `full.EpicCloseouts` and populates `report.CloseoutAlerts` even when `free <= 0` or `len(pauses) > 0` (ticks where `spawn` does not run).

### 5.2 Derived Conventional Commit PR Title (`deriveEpicPRTitle`)
When opening a missing integration PR (`epic/<id> -> <defaultBranch>`):
1. Run `git -C <repo> log --format=%s%x1f%b%x1e <base>..<remote>/epic/<id>`.
2. Match each subject against `^(feat|fix|hotfix|perf|refactor|docs|ci|chore|test|build)(?:\([^)]*\))?(!)?:`.
3. Select the highest-precedence semantic type present (`feat > fix > hotfix > perf > refactor > build > ci > test > docs > chore`), preserving `!` if any commit carries `!` or `BREAKING CHANGE:` in its body. Fallback to `feat` if no recognized CC commit exists.
4. Strip any duplicate leading `<type>(...): ` prefix from the epic title and format `<type><bang>(<slug>): <title>`.

### 5.3 Closeout State Machine (`internal/scheduler/epiccloseout.go`)
`holdForCloseout(rec, full, out, report) bool` returns `true` to hold the epic open (adding `rec.ID` to `out.deferred` so `focus.go` keeps the drain alive) and `false` when ready to close:

1. **Integration PR phase (`pr-open`):**
   - Replace bool-only `remoteBranchExists` with `remoteBranchTip(remote, head) (tip string, exists bool, err error)` parsing the 40-hex (or non-empty) SHA from `git ls-remote --exit-code --heads <remote> refs/heads/<head>` stdout (`<sha>\trefs/heads/<head>`).
   - If branch exists (`exists == true`):
     - Query `pr := s.Github.PullRequestForBranch(head)`.
     - **`pr != nil && pr.State == model.PrOpen`:** evaluate `ci := s.Github.CIState(pr.HeadSHA, head)`, upsert `epic.closeout_updated{stage: pr-open, pr_number, pr_url, pr_ci}`, report `EpicIntegrationKind` (`"epic-integration"`), return `true`.
     - Fetch `remote` and count `ahead = rev-list --count base..remote/head`.
     - **Zero ahead & no active closeout & (`pr == nil || !pr.Merged()`):** return `false` (close immediately).
     - **`pr != nil && pr.State == model.PrClosed` && `ahead > 0`:** do NOT create a duplicate PR; upsert `epic.closeout_updated{stage: release-failed, pr_number, pr_url, detail: "epic integration PR #<N> was closed without merging"}`, report `EpicCloseoutKind`, return `true`.
     - **`pr != nil && pr.Merged()`:**
       - Because squash-merging `epic/<id>` into `main` creates a new squash commit on `main`, `git rev-list --count origin/main..origin/epic/<id>` STILL returns `ahead > 0` if `epic/<id>` was not deleted on merge (and in unit tests like `TestFinishedDrainEpicIsHeldBehindOneIntegrationPRUntilItMerges` where `pr.HeadSHA == ""`).
       - Treat `epic/<id>` as **merged** and proceed to step 2 (capturing `mergeSHA = pr.MergeSHA`, falling back to `origin/<defaultBranch>` HEAD only if `pr.MergeSHA == ""` under non-`none` release mode) whenever:
         `ahead == 0 || pr.HeadSHA == "" || remoteTip == pr.HeadSHA`.
       - Treat `epic/<id>` as having **advanced past an older merged PR** (re-entering PR creation below) ONLY when `ahead > 0 && pr.HeadSHA != "" && remoteTip != pr.HeadSHA`.
     - **`ahead > 0` (no PR yet, or branch strictly advanced past an older merged PR):** open PR with `deriveEpicPRTitle`, upsert `epic.closeout_updated{stage: pr-open, ...}`, report `EpicIntegrationKind`, return `true`.
   - If branch does NOT exist (`exists == false`):
     - If `full.EpicCloseouts[rec.ID]` already has a `MergeSHA` (e.g., branch deleted by GitHub `delete_branch_on_merge` after PR merge), reuse `MergeSHA` and proceed to step 2.
     - Else if `full.EpicCloseouts[rec.ID]` exists in `pr-open` (PR was just merged & deleted): query `pr := s.Github.PullRequestForBranch(head)` to capture `pr.MergeSHA` (falling back to `origin/<defaultBranch>` HEAD only after confirming `pr.Merged()`), and proceed to step 2; if `pr` is not merged (branch manually deleted unmerged), clear closeout and return `false`.
     - Else (never had an integration branch): return `false`.
2. **Release confirmation phase (`advanceReleaseCloseout`):**
   - Fetch `<remote>` (`git -C <repo> fetch <remote> --quiet`) so `origin/<defaultBranch>` and tags are fresh.
   - Resolve `rel, err := lifecycleconfig.ResolveRelease(s.Config.RepoRoot, rec.Labels)`. On error → upsert `release-failed` with error detail, return `true`.
   - **`none`:** release confirmation satisfied immediately; return `false` (post-merge fresh `openSpecHold` runs before `bd close`, which clears closeout on success).
   - **`release-please`:**
     - `wfName := rel.WorkflowName.Value` (default `"release-please"`).
     - While `ReleasePRMergeSHA == ""` (`awaiting-release-pr`):
       1. Read `runs, ok := s.Github.WorkflowRunsForSHA(mergeSHA)`. If `!ok` → report tick error, keep current state, return `true`.
       2. Find newest run matching `wfName`.
          - Absent: if `elapsed(StartedAt) >= timeout`, upsert `release-failed` ("timed out waiting for release-please workflow"); else upsert `awaiting-release-pr`, return `true`.
          - `Status != "completed"`: upsert `awaiting-release-pr` with `release_run_id`/`release_run_url`, return `true`.
          - `Conclusion` not in `{success, skipped, neutral}`: upsert `release-failed` with `release_run_id`/`release_run_url`, return `true`.
       3. `release-please` on `mergeSHA` succeeded → read `prs, ok := s.Github.PullRequestsForBase(defaultBranch, "all", 30)` filtered to Release Please PRs (head prefix `release-please--branches--<defaultBranch>` or label `autorelease: pending` / `autorelease: tagged`). If `!ok` → tick error, return `true`.
       4. Check **merged** Release Please PRs for ancestry: `git -C <repo> merge-base --is-ancestor <mergeSHA> <rp.MergeSHA>` (exit 0). If found → advance to `awaiting-release` with `ReleasePRNumber`, `ReleasePRURL`, `ReleasePRMergeSHA = rp.MergeSHA` and immediately run step 5 below.
       5. Else if an **open** Release Please PR exists → evaluate its CI, upsert `awaiting-release-pr` with `ReleasePRNumber`, `ReleasePRURL`, `ReleasePRMerge = rel.ReleasePRMerge.Value`, `PRCI`, return `true`.
       6. Else (no open RP PR and no merged RP PR covering `mergeSHA` after `release-please` succeeded on `mergeSHA`) → non-releasing epic; return `false` (release confirmed as no-release; proceed to post-merge `openSpecHold` and close).
     - Once `ReleasePRMergeSHA != ""` (`awaiting-release` or recovering from `release-failed`):
       1. Read `runs, ok := s.Github.WorkflowRunsForSHA(releasePRMergeSHA)`. If `!ok` → tick error, return `true`.
       2. Find newest run matching `wfName` (picking newest `DatabaseID` ensures manual re-runs automatically recover from `release-failed`).
       3. Absent → wait until `timeout_minutes`, then `release-failed`.
       4. `Status != "completed"` → upsert `awaiting-release` with run ID/URL, return `true`.
       5. `Conclusion == "success"` → read optional `release_tag` via `git tag --points-at <releasePRMergeSHA>` after `git fetch --tags`; return `false` (confirmed).
       6. Any other conclusion → upsert `release-failed` with run ID/URL and failure detail, return `true`.
   - **`workflow`:**
     - Query `runs, ok := s.Github.WorkflowRunsForSHA(mergeSHA)` for every workflow in `rel.Workflows.Value`.
     - Newest run per workflow: any non-success terminal conclusion → `release-failed` (auto-recovers on re-run to `success`); any missing/in-progress → `awaiting-release` (up to `timeout_minutes`, then `release-failed`); all `success` → return `false` (confirmed).
   - **`command`:**
     - Run `sh -c <rel.Command>` in `s.Config.RepoRoot` (60s timeout) with env `SHACHAR_EPIC_ID`, `SHACHAR_MERGE_SHA`, `SHACHAR_DEFAULT_BRANCH`, `SHACHAR_PR_NUMBER`, `SHACHAR_PR_URL`.
     - Exit `0` → return `false` (confirmed); exit `75` → `awaiting-release` (up to `timeout_minutes`, then `release-failed`); any other non-zero exit → `release-failed` with scrubbed stderr/stdout tail (retried each tick for automatic recovery).
3. **On `bd close` success (`closeSucceeded`):**
   - If `full.EpicCloseouts[id]` existed, record `events.EpicCloseoutCleared {epic: id, reason: "closed"}` and attach optional `pr_number`, `merge_sha`, `release_tag` on `events.EpicClosed`.

## 6. Observability, Home-Pane Alerts & Hub UI

- **Tick report (`internal/scheduler/types.go`, `focus.go`, `report.go`, `tick.go`):**
  - Add `EpicCloseoutKind = "epic-closeout"` action kind for release stages.
  - Attach `"closeout"` map onto each `report.Focuses[]` entry when `full.EpicCloseouts[drain.Epic]` is active (available in `tick --json` and `reports.jsonl` without breaking `TickReportDocument` top-level key order).
  - Add Go-internal fields `CloseoutAlerts []EpicCloseoutAlert` and `CloseoutNotice string` on `TickReport` (separate from `parkRuns`'s `HumanGateNotice` so neither phase overwrites the other!).
  - In `internal/conductor/serve.go`, emit `c.Seams.Notify(report.CloseoutNotice)` when non-empty (beside `HumanGateNotice`) and pass `report` into `compact.AlertHumanGated`, which handles both `report.HumanGated` and `report.CloseoutAlerts` (typing one scrubbed fixed-wording line into the home pane naming epic ID and fixed phrase `"epic release failed"` or `"epic release PR awaiting approval"`—never interpolating tracker or workflow text—and journaling `events.EpicCloseoutAlerted`).
- **`internal/drains/`, `internal/drainstatus/`, & `proto/shachar/hub/v1/hub.proto`:**
  - `drains.Entry` carries `Closeout *model.EpicCloseout` populated from `board.EpicCloseouts[f.Epic]` in `drains.Entries(board)`.
  - `drainstatus.Entry` adds `Closeout *Closeout `json:"closeout,omitempty"`` (carrying `stage`, `pr_number`, `pr_url`, `pr_ci`, `merge_sha`, `release_mode`, `release_pr_merge`, `release_pr_number`, `release_pr_url`, `release_run_id`, `release_run_url`, `release_tag`, `detail`, `updated_at`).
  - `entry.Done = entry.Total == entry.Closed && entry.Closeout == nil` (keeps drains in closeout active and not falsely marked `done`).
  - `drainstatus.Report.Text()` prints a `  closeout: <stage> ...` line when `e.Closeout != nil`.
  - **Proto lockstep (`TestBoardViewMapsEveryViewField`):** Because `internal/hubclient/hubclient_test.go:392-432` strictly unmarshals every exported field of `webview.View` (`DiscardUnknown: false`), `proto/shachar/hub/v1/hub.proto` adds `message DrainCloseout` (using `int32` for `pr_number` / `release_pr_number` and `string` for all URLs/SHAs/run IDs—strictly zero 64-bit ints, with `//` doc comments on the message and every field to satisfy `buf.yaml` `COMMENTS` lint) and `DrainCloseout closeout = 20;` on `DrainView` in the **same** task (T6) that adds `drainstatus.Entry.Closeout`, so `go test ./...` stays green standalone.
- **`shachar status` (`cmd/shachar/board_cmd.go`):**
  - `statusDrain` carries `Closeout *model.EpicCloseout `json:"closeout,omitempty"``; `boardDrainLines` (updating its call sites including `TestBoardDrainLinesPerEntry` in `cmd/shachar/board_cmd_test.go`) prints `    closeout: <stage> ...` under the drain entry when active.
- **Webview, Hub Relay & UI (`internal/webview/view.go`, `internal/hubclient/state.go`, `internal/hubui/web/`):**
  - In `webview.Compose` (`internal/webview/view.go:191-215`), copy `e.Closeout` onto `drainstatus.Entry.Closeout` in the `!c.trackerOK` fallback branch too so closeout state stays visible even during transient tracker outages.
  - `hubclient.BoardView` maps `webview.DrainView.Closeout` to `hubpb.DrainView.Closeout` automatically via `protojson`.
  - `ClosedDrains.tsx` keeps rows with `d.closeout` active (not `className="done"` / `· done`), renders a stage badge (`release-failed` styled as error/warn), clickable `https://` PR / Release PR / Actions run links, and detail text.
  - `Overview.tsx` `active drains` counts `drains.filter((d) => !d.done).length`, automatically keeping epics in closeout active.

## 7. Supervisor Proactive Closeout Protocol (`.shachar/skills/shachar-supervisor.md`, `.shachar/personas/release-mechanic.md`, `.beads/formulas/shachar-research.formula.toml`)

Add a concise **Proactive epic closeout** section to `.shachar/skills/shachar-supervisor.md` (keeping total lines < 230, well under `target_body_lines_max = 250` in `internal/skillstd/standards.toml`):
- Watch Hub SSE (`board.drains[].closeout`) and/or `reports.jsonl` (`focuses[].closeout`).
- Enforce single-flight: at most one background closeout subagent per `(instance, epic)`.
- **`stage == "pr-open"`:** read `shachar --repo <root> status --json | jq .lifecycle` + `bd show <epic> --json` (for `gate:<token>` / `release:<token>` / `openspec_change`). Spawn background `release-mechanic` subagent working in a clean temporary worktree on `epic/<epic>` (`git -C <root> worktree add <tmp> -B epic/<epic> origin/epic/<epic>`):
  1. **OpenSpec archive (under `merged-pr`):** If the epic names an active `openspec_change` under `openspec/changes/<name>/`, run `python3 .shachar/scripts/openspec_archive.py archive --repo <tmp> --change <name> --epic <epic>` and commit on `epic/<epic>`. If `openspec_archive.py` returns `delta-spec-unsynced`, escalate delta-spec syncing to `technical-writer`/engineer (never pass `--skip-spec-sync` unless deltas are already verified synced on `epic/<epic>`).
  2. **Rebase onto `origin/main`:** Escalate merge conflicts to `failure-triager`/engineer; push the rebased `epic/<epic>` branch with `--force-with-lease` (never `--force` over `main` or other shared branches).
  3. **Ensure epic PR:** Ensure PR `epic/<epic> -> main` exists with accurate Conventional Commit title (`gh pr edit` if needed; `--draft` under `draft-pr`/`ready-pr`).
  4. **Honor `terminal_gate`:** Stop at `commit`/`draft-pr`; under `ready-pr`/`merged-pr` drive CI green on exact `headRefOid` via PAT-safe `gh run list` + commit statuses (max 3 fix rounds, escalating failures to `failure-triager`/engineer); `ready-pr` marks ready and stops; `merged-pr` verifies `CLEAN` + required reviews and runs `gh pr merge <N> --squash --match-head-commit <head-sha>`.
  5. **Release Please follow-through (under `release.mode == "release-please"` and `release_pr_merge == "auto"`):** Wait bounded (up to 5m) for `release-please` on epic merge SHA; if a Release Please PR opened/updated and no `ci` run started within 60s (e.g. `GITHUB_TOKEN` suppression), close/reopen the PR once to trigger `ci`; once green, `gh pr merge <rp> --squash --match-head-commit <rp-head-sha>`.
  6. **Cleanup:** Always tear down `<tmp>` worktree (`git -C <root> worktree remove --force <tmp>`) and exit; scheduler confirms release workflow and closes epic.
- **`stage == "awaiting-release-pr"` with `release_pr_merge == "human"`:** surface one concise prompt (`"Merge Release Please PR #<M> (<url>) to cut <version>?"`); on `"yes"`, spawn `release-mechanic` to verify green CI and squash-merge it.
- **`stage == "release-failed"`:** wake up, inspect failed run logs (`gh run view <run-id> --log-failed` tail), diagnose root cause, and escalate to human—never blindly re-run publish jobs.
- Update `.shachar/personas/release-mechanic.md` (keeping < 70 lines, well under `target_body_lines_max = 110`): clarify line 15 to forbid `--force` over `main` / shared refs while explicitly allowing `--force-with-lease` on `epic/<id>` after closeout rebase, and add the epic closeout step to `<workflow>`.
- Update `.beads/formulas/shachar-research.formula.toml:186` to stamp `metadata` JSON `{"openspec_change":"{{change}}","terminal_gate":"<g>"}` on created epics.

## 8. Failure Modes & Edge Cases

| Case | Behavior |
|---|---|
| Epic with no `epic/<id>` branch or `0` commits ahead | Fast-path returns `false`; closes cleanly with zero release deadlock. |
| Squash-merged `epic/<id>` still present on remote | `remoteBranchTip` equals `pr.HeadSHA` (or `pr.HeadSHA == ""`); treated as merged (advances to release confirmation) rather than looping `CreatePullRequest`. Only `ahead > 0 && pr.HeadSHA != "" && remoteTip != pr.HeadSHA` opens a new PR. |
| Concurrent merge to `main` makes `epic/<id>` behind / conflicted | Supervisor's closeout subagent rebases onto `origin/main` (escalating conflicts to `failure-triager`/engineer, pushing `--force-with-lease`); bounded 3 rounds before escalating to human. |
| `epic/<id>` merges without archiving active OpenSpec change | Post-merge fresh uncached `openSpecHold` detects active change on fetched `origin/main`, records `epic.closeout_cleared{reason: "openspec-active"}` and populates `out.held`/`out.holds` (not `out.deferred`), holding the epic open without infinite GitHub polling. |
| Epic closed externally mid-closeout | `sweepStaleCloseouts` confirms closed/unfocusable/`ErrNotFound` via `bd show` and writes `epic.closeout_cleared`; transient `ErrScheduler` errors preserve state for next tick. |
| Non-releasing epic (`docs:`/`chore:`/`ci:`) in `release-please` repo | Derived CC title avoids spurious bump; once `release-please` succeeds on `mergeSHA` with no Release Please PR covering `mergeSHA`, scheduler confirms no-release and closes epic. |
| Batched Release Please PR covering multiple epics | Each waiting epic checks `git merge-base --is-ancestor <epicMergeSHA> <rpMergeSHA>`; all covered epics advance together to `awaiting-release` and close once the shared release workflow succeeds. |
| Publish workflow fails after tag/GitHub Release creation (e.g. `shachar/0.4.0`) | Scheduler checks workflow `conclusion == "success"` (not tag existence), enters `release-failed`, alerts home pane once, holds epic + drain open; auto-recovers and closes when fixed and re-run to `success`. |
| Operator runs `shachar drain remove <epic>` mid-closeout | `closeBacklogEpics` runs the same `holdForCloseout` gate, preventing closure over unmerged/unreleased work. |
| Scheduler restart mid-closeout | `Board.EpicCloseouts` replays from `_scheduler` journal (`StartedAt`, `MergeSHA`, `ReleasePRMergeSHA`, `AlertedAt` preserved); polling resumes seamlessly without duplicate PRs or duplicate alerts. |
| Transient `gh` or `git fetch` failure | Methods return `ok=false`/error; scheduler reports tick error, holds current stage, retries next tick (fail-closed). |
| Integration PR closed unmerged by human | Transitions to `release-failed` naming PR `#N` closed without merging rather than creating duplicate PRs in a loop. |

## 9. Testing Strategy (per `docs/testing.md`)

All tests verify observable behavior through public package interfaces and native validators (zero tests of prose, config inventories, or private internals):
- **Lifecycle config (`internal/lifecycleconfig/resolve_test.go`, `cmd/shachar/status_lifecycle_test.go`):** behavioral tests for `[release]` defaults, repo override, validation refusals (invalid mode, missing `workflows`/`command`, out-of-range timeout, `allowed` missing effective mode), `release:<token>` label narrowing (mode + merge policy + conflict refusals), and `shachar status --json` / `shachar verify` output (including updated `status-lifecycle.golden`).
- **Journal & model (`internal/model/epiccloseout_test.go`, `board_test.go`, `corpus_golden_test.go`, `coverage_test.go`, `internal/store/store_test.go`):** replay/fold transitions (`pr-open` → `awaiting-release-pr` → `awaiting-release` → `release-failed` → cleared), `StartedAt` preservation across updates, `AlertedAt` episode reset, vocabulary partition coverage.
- **GitHub & worktree sweep (`internal/github/github_test.go`, `internal/github/merged_test.go`, `internal/worktreesweep/classify_test.go`):** `TestTheClientCannotMergeAtAll` reflection guard preserved, PAT-safe `WorkflowRunsForSHA` (`--limit 400`) / `PullRequestsForBase` decoding and fail-closed degradation, `BranchMerged` accepting `epic/*` merged PRs and rejecting wrong tip/unmerged PRs, worktree sweep removing clean closed child worktrees merged to `epic/*`.
- **Scheduler closeout engine (`internal/scheduler/epiccloseout_test.go`, `epic_branch_test.go`, `epicclose_test.go`, `openspecguard_test.go`):** full state-machine transitions using `github.Fake` + `process.RecordingRunner` / real git bare repos: `remoteBranchTip` squash-merge handling (no duplicate PR loop, advancing branch opens new PR), CC title derivation, `none`/`release-please` (releasing, non-releasing skip, batched multi-epic ancestry, `human` vs `auto`, failed workflow + re-run recovery, timeout)/`workflow`/`command` (`0`/`75`/non-zero), `closeBacklogEpics` guard, stale closeout sweep, `openSpecHold` deadlock fix + uncached post-merge re-check + `openspec-active` clear + `notes` fallback, same-tick board freshness on paused/no-slot ticks, restart durability, closed-unmerged PR non-looping.
- **Home-pane alerts (`internal/compact/humanalert_test.go`, `internal/conductor/humanalert_test.go`):** fixed-wording alert once per episode, dedup across restarts, `CloseoutNotice` independent of `HumanGateNotice`, tracker/workflow text never interpolated into pane input.
- **CLI, proto & Hub UI (`internal/drainstatus/*_test.go`, `cmd/shachar/*_test.go`, `internal/webview/view_test.go`, `internal/hubclient/hubclient_test.go`, `internal/hubui/web/test/screens.test.tsx`):** `done: false` while closeout active, text/JSON output, `TestBoardViewMapsEveryViewField` strict proto round-trip, tracker-down webview closeout preservation, Hub UI rendering active closeout stage/links and non-dimmed row.
- **Native static validators:** `mise run go:generate`, `mise run go:lint`, `mise run go:test`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run repo:lint`, `mise run hubui:build`, `mise run hubui:test`.
