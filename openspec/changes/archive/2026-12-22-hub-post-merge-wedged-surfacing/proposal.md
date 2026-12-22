# Proposal: Hub-Mode Post-Merge and Wedged Epic Drain Surfacing

## Problem

`openspec/changes/epic-post-merge-deadlock/` introduced two-phase `post-merge` epic closeout and wedged-epic detection in standalone `internal/drainstatus` and `supervisorflows.UnblockFlow`, while deliberately leaving `proto/lotan/hub/v1/hub.proto` untouched (`webview.DrainView.MarshalJSON` stripped `PostMerge`, `Wedged`, and `WedgedReason`). As a result, Hub-managed repositories and operators watching the Hub dashboard or running worker-mode `lotan drain status` still cannot see `post_merge` beads, `wedged` status, or `wedged_reason`, and server-hosted `UnblockFlow` never wakes supervisors when a Hub-managed epic drain wedges. Separately, `DeployFlow` adapters (`ServerDeploySource` and `prodDeploySource`) do not check `selection.PostMergeSet`, allowing a `deploy` + `post-merge` child without an explicit `blocks` edge to receive a deploy approval card or auto-deploy before `epic/<id>` lands on `main`.

## Live evidence

Observed on `tehomio/tevel` running `lotan` & `lotan-server` `v0.14.5` on `2026-12-21`:

- `lotan --repo tevel drain status tevel-notkkf --json` returned `progress` for epic `tevel-notkkf` (`11/15 closed, 0 workable, blocked: ["tevel-notkkf.15"], needsHuman: ["tevel-notkkf.12", "tevel-notkkf.14", "tevel-notkkf.15"], done: false, closeout: null`) with `postMerge`, `wedged`, and `wedgedReason` stripped by `protojson.UnmarshalOptions{DiscardUnknown: true}` in `internal/hubserver/dispatch_api.go:116-156`.
- `lotan --repo tevel drain status` printed only `tevel-notkkf [epic] 11/15 closed, 0 workable, 1 blocked, 3 need a person` with no `wedged` or detail lines.
- No `epic-wedged` wake was emitted by `lotan-server` (`ServerUnblockSource`) for hub-managed `tevel-notkkf`.

## Scope

### In scope

- **Proto & view plumbing:** Add backwards-compatible proto3 fields `post_merge = 21`, `wedged = 22`, and `wedged_reason = 23` to `lotan.hub.v1.DrainView` (`proto/lotan/hub/v1/hub.proto`), regenerate `internal/hubpb`, remove the temporary `webview.DrainView.MarshalJSON()` stripping workaround (`internal/webview/view.go`), and verify full round-tripping across `internal/hubclient/`, `internal/hubserver/dispatch_api.go`, and Hub SSE `event: state`.
- **Supervisor wedged-epic & deploy-withholding fixes:**
  - `ServerUnblockSource` (`internal/hubsupervisor/unblock_adapter.go`): measure Hub drains via `drainstatus.Measure` for `hub_drains` (`ClientID = "hub:" + hub_repo_id`) and read `DrainView.wedged` for standalone Hub clients (`liveClient`, `!dispatched`) even when `outside` is empty, while keeping worker-mode clients skipped so wakes never duplicate.
  - `prodUnblockSource` (`internal/cli/supervisor_unblock_adapter.go`): read `DrainView.wedged` in `remote()` (even when `outside` is empty) and skip local journal drains in `localDrains()` when `[server] mode == "worker"`.
  - `assembleStatus` (`internal/cli/supervisor_status.go`): emit `status:wedged:<label>:<epic>` anomalies for unfinished standalone board drains with `wedged == true`.
  - `ServerDeploySource` (`internal/hubsupervisor/deploy_adapter.go`) and `prodDeploySource` (`internal/cli/supervisor_deploy_adapter.go`): keep unfinished `selection.PostMergeSet` deploy beads `Unblocked: false` until the parent epic reaches `CloseoutPostMerge`.
- **Worker-mode CLI (`internal/cli/drain_hub.go`):** Keep the existing 1-line summary in `lotan drain status` and append indented detail lines when present (`closeout:`, `post-merge:`, `wedged:`, plus `blocked:`, `needs-human:`, `no-auto:` IDs when non-empty; `closeout:` still prints when `progress` is nil); keep `--json` as `HubDrainList` protojson.
- **Hub Web UI (`internal/hubui/web/src/`, owner `ux-designer`):** Extend `DrainView` TS types and surface `wedged` + `wedgedReason`, `postMerge`, and `closeout: post-merge` across `SharedDrainRow` (with parity for closeout PR links + `blocked`/`needs-human` IDs and `awaiting-release-pr` warn tone), `DrainItem`, `CompactDrainRow`, and `RepoPage`'s "Closed & drains" tab badge (`hot: true` when any drain is `wedged` or `release-failed`, leaving `Overview` `KpiStrip` unchanged), verified via `mise run hubui:verify` (WCAG 2.2 AA).
- **Specs, docs, and Tier-1 IT coverage:** Sync deltas into `openspec/specs/lotan/{web,cli,supervisor-server-actions}/spec.md` and `openspec/specs/lotan/README.md`, update `docs/scheduler-drains.md` and `docs/scheduler-web.md`, and update Tier-1 integration journeys (`IT-HUB-10`, `IT-HUB-09`, `IT-HUB-03`).

### Out of scope

- Retroactive handling of pre-`0.14.5` parked runs or auto-dismissing LLM-authored `status|needs-human` escalations.
- Changing `Overview` `KpiStrip` / `RepoCard` layout or replacing worker-mode `lotan drain status` 1-line summary with standalone multi-line format.
- Breaking changes to `hub.proto` or bumping `hubversion.Min()`.

## Settled decisions

1. **Worker-mode `lotan drain status` text format:** Keep the existing 1-line summary (`<id> [<kind>] <closed>/<total> closed, <workable> workable, <blocked> blocked, <needs-human> need a person`) and append indented detail lines beneath it when present (`closeout:`, `post-merge:`, `wedged:`, plus `blocked:`, `needs-human:`, `no-auto:` IDs when non-empty; `closeout:` still prints when `progress` is nil). Keep `--json` as `HubDrainList` protojson.
2. **Hub Web UI surfacing (`ux-designer`):** Surface `wedged` + `wedgedReason`, `postMerge`, and `closeout: post-merge` on all three drain row components (`SharedDrainRow` with parity for closeout PR links + `blocked`/`needs-human` IDs and `awaiting-release-pr` warn tone, `DrainItem`, and concise `CompactDrainRow`), tone `post-merge` as active `"accent"`, and mark `RepoPage`'s "Closed & drains" tab badge `hot: true` whenever any drain is `wedged` or `release-failed` (leaving `Overview` `KpiStrip` unchanged).
3. **`DeployFlow` `post-merge` withholding:** Include the fix in both `ServerDeploySource` and `prodDeploySource` so unfinished `selection.PostMergeSet` deploy beads stay `Unblocked: false` until the parent epic reaches `CloseoutPostMerge`.
4. **Thin-supervisor `assembleStatus` wedged anomaly:** Also emit `status:wedged:<label>:<epic>` anomalies in `assembleStatus` for unfinished standalone board drains with `wedged == true`, alongside `UnblockFlow`'s `WakeEpicWedged`.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`:
- `lotan/web` — additive `lotan.hub.v1.DrainView` fields (`post_merge`, `wedged`, `wedged_reason`) across `BoardView`, `HubDrainEntry.progress`, `SupervisorStatusSnapshot.instances`, HTTP APIs, and SSE `event: state`, plus Hub Web UI rendering in `SharedDrains`, `ClosedDrains`, `Supervisors`, and `RepoPage`.
- `lotan/cli` — worker-mode `lotan drain status` text detail lines and `HubDrainList` JSON progress fields; `prodUnblockSource` remote wedged extraction and worker-mode local-drain skip; `assembleStatus` `status:wedged:` anomalies; `prodDeploySource` `post-merge` withholding.
- `lotan/supervisor-server-actions` — `ServerUnblockSource` emitting `epic-wedged` `SupervisorWake` for Hub-managed and standalone epic drains, and `ServerDeploySource` withholding `post-merge` deploy beads until `CloseoutPostMerge`.
