## MODIFIED Requirements

### Requirement: Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy

`lotan loop` SHALL accept `--hub-mode standalone|worker`, failing fast if `worker` mode lacks `[server] enabled = true` or a `server`-shape tracker. Under `[server] mode = "worker"`, `lotan drain` SHALL proxy to the hub drain API: `drain status` text output SHALL keep its 1-line summary and append scrubbed indented detail lines (`closeout:`, `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, `wedged:`) when present; `--json` SHALL emit `HubDrainList` protojson.

#### Scenario: Worker-mode `lotan loop` refuses local-only tracker or disabled server

- **WHEN** an operator runs `lotan loop --hub-mode worker` in a repository with `[server] enabled = false` or `[tracker] shape = "local"`
- **THEN** `lotan loop` exits non-zero before starting any tick with a clear diagnostic message

#### Scenario: Worker-mode `lotan drain status` prints closeout, post-merge, and wedged detail lines under the summary line

- **WHEN** an operator runs `lotan drain status` in a worker-mode repository whose Hub epic drain carries `closeout.stage == "post-merge"` and `postMerge` beads, or is `wedged: true` with `wedgedReason` and `blocked`/`needsHuman`/`noAuto` beads
- **THEN** text output prints the 1-line progress summary (`<id> [<kind>] <closed>/<total> closed, <workable> workable, <blocked> blocked, <needs-human> need a person`) followed by two-space indented `closeout:` (via `drainstatus.Closeout.Line()`, even when `progress` is nil), `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, and `wedged:` lines as present, and `--json` emits `HubDrainList` protojson with `progress.postMerge`, `progress.wedged`, `progress.wedgedReason`, and `closeout`

### Requirement: Supervisor `unblock` flow emits `epic-wedged` escalation wakes

`supervisorflows.UnblockFlow` SHALL include `"epic-wedged"` in `LevelKinds()` and emit one deduplicated `escalate`-severity wake (`unblock|epic-wedged|<client_id>|<epic>`) per wedged epic drain reported by its `UnblockSource`, carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`. `prodUnblockSource` SHALL populate `WedgedEpics` from `drainstatus.Measure` locally and from `DrainView.wedged` remotely, and SHALL skip local journal drains when `[server] mode = "worker"`.

#### Scenario: Wedged epic drain produces a single deduplicated `epic-wedged` wake

- **WHEN** `UnblockFlow.Tick` receives a client reporting wedged epic `E`
- **THEN** it emits one `WakeException` with `flow: "unblock"`, `kind: "epic-wedged"`, `severity: "escalate"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|<client_id>|E"`

#### Scenario: Remote Hub client wedged drain surfaces via `prodUnblockSource.remote` and worker local journals are skipped

- **WHEN** `prodUnblockSource.remote` reads a Hub client `BoardView` whose drain `E` has `wedged: true` and zero `outside` blockers, and `prodUnblockSource.localDrains` inspects a checkout configured with `[server] mode = "worker"`
- **THEN** `remote` populates `WedgedEpics` for `E` and `localDrains` returns empty without reading stale local journal drains

## ADDED Requirements

### Requirement: Supervisor status collector surfaces wedged standalone drains as anomalies

`assembleStatus` (`internal/cli/supervisor_status.go`) SHALL emit one scrubbed, key-stable `status:wedged:<label>:<epic>` anomaly for each unfinished standalone board drain with `wedged == true`, alongside `UnblockFlow`'s `WakeEpicWedged`, and SHALL omit the anomaly once the drain finishes or is no longer wedged.

#### Scenario: Wedged standalone drain raises a stable `status:wedged:` anomaly

- **WHEN** `prodStatusCollector.Collect` observes an unfinished drain `d-1` with `wedged: true` and a `wedgedReason` containing terminal escapes
- **THEN** the returned `StatusReport` includes anomaly key `status:wedged:<label>:d-1` with a control-scrubbed summary, and omits the anomaly once `wedged` becomes `false` or `done` becomes `true`

### Requirement: Local supervisor deploy source withholds `post-merge` deploy beads until integration lands

`prodDeploySource` (`internal/cli/supervisor_deploy_adapter.go`) SHALL compute `selection.PostMergeSet` for every active local epic drain whose closeout is not in stage `CloseoutPostMerge` and SHALL mark those unfinished deploy beads `Unblocked: false` so `DeployFlow` neither publishes a pending approval card nor dispatches them before `epic/<id>` lands on `base_ref`.

#### Scenario: Unintegrated `post-merge` deploy bead stays withheld in `prodDeploySource`

- **WHEN** a local epic drain has not reached `CloseoutPostMerge` and contains an open `deploy` + `post-merge` child with zero open `blocks` dependencies
- **THEN** `prodDeploySource.Deploys` reports `Unblocked: false` for that bead until the epic drain transitions to `CloseoutPostMerge`
