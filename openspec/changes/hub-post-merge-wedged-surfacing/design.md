# Design: Hub-Mode Post-Merge and Wedged Epic Drain Surfacing

## Architecture Overview

This change extends the Hub wire contract (`lotan.hub.v1.DrainView`) additively so `drainstatus.Entry`'s `post_merge`, `wedged`, and `wedged_reason` measurements flow end-to-end from `drainstatus.Measure` through `lotan-server`, `hubclient`, worker-mode `lotan drain status`, the Hub Web UI (`internal/hubui/web/`), and the server/local supervisor flows (`UnblockFlow`, `DeployFlow`, and `StatusCollector`).

### 1. Protobuf Wire Contract & View Round-Trip (`proto/lotan/hub/v1/hub.proto`, `internal/webview/view.go`, `internal/hubclient/`, `internal/hubserver/`)

- **`proto/lotan/hub/v1/hub.proto:760-803` (`message DrainView`):**
  Append three additive proto3 fields with leading doc comments (required by `buf.yaml` `STANDARD` + `COMMENTS` lint and `WIRE_JSON` breaking rules):
  ```protobuf
    // Unfinished scope beads in the epic's post-merge set.
    repeated string post_merge = 21;
    // Whether the epic drain is wedged with no workable or in-progress work.
    bool wedged = 22;
    // Deterministic one-line summary of what holds a wedged drain.
    string wedged_reason = 23;
  ```
  No 64-bit integer types are introduced, and `hubversion.Min()` stays unchanged.
- **`internal/webview/view.go:105-113`:**
  Delete `func (d DrainView) MarshalJSON() ([]byte, error)` and its unused `"encoding/json"` import. Because `drainstatus.Entry` already tags `post_merge`, `wedged`, and `wedged_reason` with `omitempty`, non-wedged drains without post-merge beads keep byte-identical JSON in `internal/webview/testdata/golden/`.
- **Automatic round-tripping:**
  - `internal/hubclient/state.go:177-197` (`BoardView`) marshals `webview.View` and unmarshals via `boardJSON` into `hubpb.BoardView`. `internal/hubclient/hubclient_test.go:617` (`TestBoardViewMapsEveryViewField`) runs strict `protojson.UnmarshalOptions{}` on a reflection-populated `webview.View`, guaranteeing every field maps 1:1.
  - `internal/hubserver/dispatch_api.go:116-156` (`drainEntries`) marshals each `drainstatus.Entry` and unmarshals via `progressJSON` (`DiscardUnknown: true`) into `hubpb.DrainView`. Because the JSON tags (`post_merge`, `wedged`, `wedged_reason`) match the proto3 field names, `HubDrainEntry.progress` populates automatically after `mise run go:generate`.
  - `internal/hubserver/http.go:426` (`writeProto`) uses `protojson.MarshalOptions{EmitUnpopulated: true}`, emitting camelCase `"postMerge"`, `"wedged"`, and `"wedgedReason"` on `GET /api/v1/repos/{repoId}/drains` and `GET /api/v1/clients/{clientId}/state`. When Dolt is unreachable, `HubDrainEntry.progress` is `null` while `HubDrainEntry.closeout` still surfaces from `hub_drains`.
- **Wire backwards compatibility:**
  - Older clients -> newer Hub: fields 21–23 decode to proto3 zero values (`[]`, `false`, `""`); no false wedged alerts.
  - Newer clients -> older Hub: proto3 wire format ignores unknown tags 21–23 cleanly.
  - Newer Hub -> older CLI / UI: `decodeHubDrainDoc` (`internal/cli/drain_hub.go:154`) and `hubAPIClient.getProto` (`internal/cli/supervisor_scope.go:114`) use `DiscardUnknown: true`; older browsers ignore extra JSON keys.

### 2. Server-Side Supervisor Unblock & Deploy Adapters (`internal/hubsupervisor/`)

- **`ServerUnblockSource` (`internal/hubsupervisor/unblock_adapter.go`):**
  - **Hub-managed repos (`Clients:275-296`, `repoBlocked:401-470`):**
    Refactor `repoBlocked` into `repoDrains(ctx, repo) ([]supervisorflows.UnblockBlocked, []supervisorflows.UnblockWedgedEpic, error)`:
    1. Read `drainRows` from `s.Store.ListDrains(ctx, repo.HubRepoID)` and open `cli, err := s.Trackers(repo)`.
    2. Convert `drainRows` into `[]drains.Entry` (`ID`, `Kind`, `MaxPriority`, `Note`, `Allowed`, `Closeout` — matching `internal/hubserver/dispatch_api.go:124-127`) and call `drainstatus.Measure(entries, "hub", cli)`. (Verified: `doltbeads.Client` implements `FocusTree` and `Show`, and `hubdispatch.Dispatcher.leaseLocked` marks leased beads `in_progress` in Dolt via `tr.Claim` before pushing `DispatchLease`, so active leases suppress `Wedged` accurately.)
    3. For every measured entry with `e.Wedged`, append `supervisorflows.UnblockWedgedEpic{Epic: e.ID, Reason: e.WedgedReason, Blocked: slices.Clone(e.Blocked), NeedsHuman: slices.Clone(e.NeedsHuman)}`.
    4. Keep existing outside-blocker computation over `cli.Unfinished()`. If `drainstatus.Measure` fails while `Unfinished()` succeeds (or vice versa), log a warning and return whichever list succeeded rather than silently dropping the other.
    5. In `Clients(ctx)`, append the synthetic `UnblockClient{ClientID: "hub:" + repo.HubRepoID, Repo: repo.HubRepoID, Blocked: blocked, WedgedEpics: wedged}` whenever `len(blocked) > 0 || len(wedged) > 0`.
    6. `UnblockFlow.surfaceWedgedEpics` emits one `escalate` wake per wedged epic with `dedup_key = "unblock|epic-wedged|hub:<hub_repo_id>|<epic>"`, delivered once per hub repo over `SupervisorConnect` regardless of worker count. Because `WakeEpicWedged` is in `UnblockFlow.LevelKinds()`, the wake clears automatically once the epic becomes workable, in-progress, actively closing out, or done.
  - **Standalone Hub clients (`liveClient:300-346`):**
    Inside `if !dispatched`, inspect each `d` in `board.GetDrains()` for `!d.GetDone() && d.GetWedged() && d.GetId() != ""` **before** skipping drains with `len(d.GetOutside()) == 0`, appending `UnblockWedgedEpic` (`Epic: d.GetId()`, `Reason: d.GetWedgedReason()`, `Blocked: slices.Clone(d.GetBlocked())`, `NeedsHuman: slices.Clone(d.GetNeedsHuman())`). Dispatched worker-mode clients remain skipped (`if !dispatched`) so they never duplicate `"hub:<repo>"` wakes.
  - **Test fake (`internal/hubsupervisor/fake_test.go:258`):**
    Update `fakeDoltTracker.FocusTree` to return all records in `t.records` (closed + unfinished) so `drainstatus.Measure` reports accurate `Total` and `Closed` counts in unit tests.
- **`ServerDeploySource` (`internal/hubsupervisor/deploy_adapter.go:175-285`):**
  - Compute `withheld := withheldHubPostMerge(drainRows, unfinished)`: for each epic drain in `drainRows` (`dr.Kind == string(drains.KindEpic)`) whose closeout is not `model.CloseoutPostMerge` (`dr.Closeout == nil || dr.Closeout.Stage != model.CloseoutPostMerge`), mark every ID in `selection.PostMergeSet(dr.BeadID, unfinished)` as withheld.
  - Set `Unblocked: !blocked && len(edges[rec.ID]) == 0 && !withheld[rec.ID]`. While `Unblocked == false` (and `AskApproved == false`), `DeployFlow.one` (`internal/supervisorflows/deploy.go:416`) returns `nil, nil`, creating no pending approval card and triggering no `DeployRunner` execution until `hubcloseout.Runner` lands `epic/<id> -> main` and persists `CloseoutPostMerge`.
- **`ServerCloseoutSource` (`internal/hubsupervisor/closeout_adapter.go:110-116`):**
  Verified intentional: `isCloseoutFlowStage` omits `CloseoutPostMerge` because `CloseoutFlow.step` (`internal/supervisorflows/closeout.go:275-291`) is a no-op for `CloseoutPostMerge`. No change needed.

### 3. CLI Worker Drain Status, Local Supervisor Adapters & Status Collector (`internal/cli/`)

- **Worker-mode `lotan drain status` (`internal/cli/drain_hub.go:289-333`):**
  - `--json` stays `HubDrainList` protojson (`emitJSON` with `EmitUnpopulated: true`), automatically carrying `progress.postMerge`, `progress.wedged`, `progress.wedgedReason`, and `closeout`.
  - When `status == false` (`lotan drain list`), output stays unchanged (one line per drain).
  - When `status == true` (`lotan drain status [ID]`):
    - Keep the existing first summary line unchanged when `p := d.GetProgress(); p != nil`:
      `<id> [<kind>] <closed>/<total> closed, <workable> workable, <blocked> blocked, <needs-human> need a person`
      (preserving scripts and `IT-HUB-03`), or the ceiling/note summary line when `p == nil`.
    - Append indented two-space detail lines beneath that line in the same order as `internal/drainstatus/render.go:30-60`:
      1. `  closeout: ...` rendered via `drainstatus.Closeout.Line()` from `d.GetCloseout()` (falling back to `p.GetCloseout()`) whenever `Stage != ""` — printed **even when `p == nil`** (tracker unreachable).
      2. `  blocked: <ids>` when `p != nil && len(p.GetBlocked()) > 0`.
      3. `  needs-human: <ids>` when `p != nil && len(p.GetNeedsHuman()) > 0`.
      4. `  no-auto: <ids>` when `p != nil && len(p.GetNoAuto()) > 0`.
      5. `  post-merge: <ids>` when `p != nil && len(p.GetPostMerge()) > 0`.
      6. `  wedged: <reason>` when `p != nil && p.GetWedgedReason() != ""`, else `  wedged: yes` when `p != nil && p.GetWedged()`.
    - Scrub all output through `term.ScrubTerminalText`.
- **`prodUnblockSource` (`internal/cli/supervisor_unblock_adapter.go`):**
  - `remote` (`:341-381`): for each `d` in `board.GetDrains()`, check `!d.GetDone() && d.GetWedged() && d.GetId() != ""` **before** skipping `len(d.GetOutside()) == 0`, appending `UnblockWedgedEpic`.
  - `localDrains` (`:248-252`): return `nil, nil, nil` immediately when `serverFor(cfg).Mode == config.ServerModeWorker`, preventing a stale pre-worker local journal from emitting spurious `Blocked` or `WedgedEpics` wakes.
- **`prodDeploySource` (`internal/cli/supervisor_deploy_adapter.go:184-235`):**
  - Compute `withheld := withheldLocalPostMerge(board, unfinished)` over `drains.Entries(board)` for every non-bead drain whose `e.Closeout == nil || e.Closeout.Stage != model.CloseoutPostMerge`, unioning `selection.PostMergeSet(e.ID, unfinished)`.
  - Set `Unblocked: !blocked && len(edges[rec.ID]) == 0 && !withheld[rec.ID]` (and keep `AskApproved` gated with `!withheld[rec.ID]`).
- **`assembleStatus` (`internal/cli/supervisor_status.go:193-252`):**
  - In the `for _, d := range board.GetDrains()` loop (`:240-247`), alongside the existing `CloseoutReleaseFailed` anomaly, emit:
    - Key: `"status:wedged:" + s.label + ":" + d.GetId()`
    - Summary: `supervisorflows.Scrub(fmt.Sprintf("%s: epic drain %s is wedged: %s", s.label, d.GetId(), d.GetWedgedReason()), statusDetailBytes)` (omitting `: <reason>` when `d.GetWedgedReason() == ""`)
    - Guard: `!d.GetDone() && d.GetWedged() && d.GetId() != ""`.
  - `rep.Instances` continues marshaling each `hubpb.DrainView` with `protojson.Marshal`, automatically carrying `postMerge`, `wedged`, and `wedgedReason` into `SupervisorStatusSnapshot.instances`.

### 4. Hub Web UI Surfacing (`internal/hubui/web/src/`, owner `ux-designer`)

- **`src/types.ts:140-161` (`DrainView`):**
  Add optional fields for backwards compatibility with older hubs/conductors and test fixtures:
  ```ts
  postMerge?: string[];
  wedged?: boolean;
  wedgedReason?: string;
  ```
- **Closeout tone normalization (`SharedDrains.tsx`, `ClosedDrains.tsx`, `Supervisors.tsx`):**
  - `"release-failed"` -> `"danger"` (with `TriangleAlert` icon)
  - `"awaiting-release-pr"` -> `"warn"` (bring `SharedDrains.tsx` into parity with `ClosedDrains.tsx` and `Supervisors.tsx`)
  - `"post-merge"` -> `"accent"` (active phase; integration landed, remaining beads running against default branch — distinct from `"ok"` `done`)
  - All other active closeout stages -> `"accent"`
- **`src/screens/SharedDrains.tsx` (`SharedDrainRow`, used in both `Overview.tsx` `SharedRepoPanel` and `ClosedDrains.tsx` `SharedDrainsPanel`):**
  - Render a prominent semantic `danger` pill (`TriangleAlert` + `wedged`) when `Boolean(p?.wedged && !p.done)` alongside a visible `wedgedReason` callout line (`p.wedgedReason`, using WCAG AA contrast tokens `border-danger/40 bg-danger-tint text-danger`).
  - Surface `post-merge` beads (`p?.postMerge`), `blocked` IDs (`p?.blocked`), and `needs-human` IDs (`p?.needsHuman`, `warn` label) cleanly below the header row when non-empty.
  - Bring closeout rendering to parity with `ClosedDrains.tsx`: render PR / release PR / release run external links (`prUrl`, `releasePrUrl`, `releaseRunUrl`, with `sr-only` "(opens in a new tab)") and `releaseTag` alongside `closeout.stage` pill and `closeout.detail`.
- **`src/screens/ClosedDrains.tsx` (`DrainItem`):**
  - Add `<Ids label="Post-merge" ids={d.postMerge ?? []} />` to the drain metadata `<dl>`.
  - When `d.wedged && !done`, render a `danger` `wedged` pill in the item header and a styled callout block showing `d.wedgedReason` (if non-empty).
- **`src/screens/Supervisors.tsx` (`DrainRowData`, `useSupervisorDrains`, `CompactDrainRow`):**
  - Extend `DrainRowData` with `wedged: boolean`, `wedgedReason: string`, and `postMergeCount: number` (populated from `e.progress` for worker repos, `d` for standalone clients, and `d` for `lastStatusSnapshot.instances`).
  - In `CompactDrainRow`, keep the compact single-row layout: render a `danger` `wedged` pill (`TriangleAlert` + `wedged`, with `title={d.wedgedReason || undefined}`) and, when `d.postMergeCount > 0`, a compact `accent` pill (`${d.postMergeCount} post-merge`); show `d.wedgedReason` as a compact danger/muted sub-line when wedged so touch/keyboard users (who cannot hover `title`) can read why it is wedged without breaking WCAG AA.
- **`src/screens/RepoPage.tsx` (`tabCount`):**
  - For `key === "drains"`, mark `hot: true` whenever any active drain for that repository (from `shared.drains` in worker mode, or `state.board.drains` in standalone mode) has `wedged === true` or `closeout?.stage === "release-failed"`; update the `sr-only` label accordingly (e.g. `"active drains, attention needed"` when hot).
  - Leave `Overview.tsx` `KpiStrip` and `RepoCard` structure unchanged.

## Failure Modes & Safeguards

| Failure Mode | Safeguard |
|---|---|
| Older worker or standalone client omits `post_merge` / `wedged` / `wedged_reason` | Proto3 defaults (`[]`, `false`, `""`) and optional TS properties produce zero false wedged banners/wakes and zero deserialization errors. |
| Dolt tracker unreachable during `GET /api/v1/repos/{id}/drains` or worker `lotan drain status` | `HubDrainEntry.progress` is `null` while `HubDrainEntry.closeout` persists from `hub_drains`; worker CLI still prints `  closeout: ...` and UI still displays the closeout pill/detail. |
| Active Hub lease falsely flagged `wedged` by `ServerUnblockSource` | `hubdispatch.Dispatcher.leaseLocked` calls `tr.Claim(bead)` (`status = in_progress` in Dolt) before pushing `DispatchLease`; `drainstatus.Measure` counts `inProgress > 0` and sets `Wedged = false`. |
| Multiple workers attached to one Hub repo emit duplicate `epic-wedged` wakes | `ServerUnblockSource.liveClient` skips `board.GetDrains()` when `dispatched == true`; only `"hub:" + hub_repo_id` emits `UnblockClient.WedgedEpics` (`dedup_key = unblock|epic-wedged|hub:<repo>|<epic>`). |
| Stale local journal on a worker-mode checkout emits local `UnblockFlow` wakes | `prodUnblockSource.localDrains` returns empty immediately when `serverFor(cfg).Mode == config.ServerModeWorker`. |
| `DeployFlow` cards or runs a `post-merge` deploy before `epic/<id>` merges | Both `ServerDeploySource` and `prodDeploySource` force `Unblocked = false` for every ID in `selection.PostMergeSet` while the owning epic drain is not in `CloseoutPostMerge`. |
| Untrusted tracker/reason text reaches terminal, supervisor LLM, or Hub UI | CLI scrubs via `term.ScrubTerminalText`, `assembleStatus` scrubs and caps at `statusDetailBytes` (200), `UnblockFlow` scrubs via `supervisorflows.Scrub`, and React renders all strings as escaped text. |
| Hub UI contrast or mobile overflow regressions | Verified by `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA across desktop & mobile viewports in dark & light themes with zero console errors). |

## Testing Approach (per `docs/testing.md`)

- **Unit & contract tests (`mise run go:test:race`):**
  - `internal/webview/view_test.go`, `internal/hubclient/hubclient_test.go` (`TestBoardViewMapsEveryViewField`), `internal/hubserver/dispatch_api_test.go`.
  - `internal/hubsupervisor/adapters_flow_test.go` (`ServerUnblockSource` hub/standalone/worker cases + `ServerDeploySource` `post-merge` withholding).
  - `internal/cli/drain_hub_test.go`, `internal/cli/supervisor_unblock_adapter_test.go`, `internal/cli/supervisor_status_test.go`, `internal/cli/supervisor_deploy_adapter_test.go`.
- **Hub Web UI tests (`mise run hubui:build`, `mise run hubui:test`, `mise run hubui:verify`):**
  - Vitest coverage in `test/screens.test.tsx` and `test/supervisors.test.tsx`.
  - Playwright + axe-core WCAG 2.2 AA E2E coverage in `e2e/overview-repos.spec.ts` and `e2e/supervisors.spec.ts`.
- **Static checks:** `mise run go:generate`, `mise run repo:lint` (`buf lint`), `mise run go:lint`, `mise run go:context:lint`, `mise run go:it:audit`.

## IT Impact

- **Update `IT-HUB-10`** (`internal/itest/seam_hub_test.go`, `TestITHubPostMergeTwoPhaseCloseout`): assert `GET /api/v1/repos/{repoId}/drains` populates `progress.postMerge` (`[postMerge, dependent]`) before and during `closeout.stage == "post-merge"`, and execute worker-mode `lotan drain status` (text + `--json`) verifying `closeout: post-merge` and `post-merge` surfacing end-to-end. Bind the new/modified `lotan/web` and `lotan/cli` `SpecRefs`.
- **Update `IT-HUB-09`** (`internal/itest/seam_hub_test.go`, `TestITHubServerFlowsFailClosedAndCoexist`): add a wedged Hub epic drain (blocked child carrying `needs-human`) and a non-integrated `post-merge` deploy child; assert `GET /api/v1/repos/{repoId}/drains` reports `progress.wedged == true` + `progress.wedgedReason`, connected supervisor receives `SupervisorWake` (`flow: "unblock"`, `kind: "epic-wedged"`, `target: <wedgedEpic>`, `dedup_key: "unblock|epic-wedged|hub:<repo>|<wedgedEpic>"`), and the non-integrated `post-merge` deploy child receives no pending deploy card. Bind the new `lotan/supervisor-server-actions` `SpecRefs`.
- **Update `IT-HUB-03`** (`internal/itest/seam_hub_test.go`, `TestITHubWorkerModeDrainProxyAndTickRefusal`): verify worker-mode `lotan drain status` preserves its 1-line summary while appending indented detail lines (e.g. `no-auto: app-9`) and JSON `progress` fields.
- **Manifests & count budget:** Zero new HTTP routes or gRPC RPCs (`internal/itaudit/manifests.go` routes/RPCs unchanged); Tier-1 scenario count remains **41** (well inside the 25–45 target). `mise run go:it:audit` passes with zero `spec-drift` errors.
