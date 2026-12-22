# Design: Epic Acceptance Gate, Per-Bead Scope Integrity & Bidirectional Spec-to-Test Traceability

## Sequencing & Coordination with `lotan-3f9v`

This epic is explicitly sequenced **after** `lotan-3f9v` (`server-supervisor-alerts`) merges:
- `lotan-3f9v` adds `hub_flow_state` migration v3, server-hosted `CloseoutFlow` adapter (`internal/hubsupervisor/closeout_adapter.go`), and Tier-1 scenarios `IT-HUB-08` and `IT-HUB-09` (taking Tier-1 from 34 to 36).
- Storing acceptance state in epic bead metadata (`acceptance_json`) avoids any SQL migration collision with `lotan-3f9v` and works identically in Dolt/hub and standalone local `bd` mode.
- New Tier-1 scenario IDs start at `IT-HUB-10`, `IT-COND-07`, `IT-COND-08`, and `IT-ISO-06` (zero ID collisions with `lotan-3f9v`).

## Key Architectural Decisions & Route Comparisons

### 1. Ordering of OpenSpec Archive / Base-Merge vs. Exact `head_sha` Acceptance Pin

**Hazard:** If acceptance passes at `SHA1` and `CloseoutFlow` / `PRCloseoutWorker` subsequently commits an OpenSpec archive (`docs(openspec): archive <change>`) or merges `origin/main` onto `epic/<id>`, `HEAD` moves to `SHA2 != SHA1`, invalidating `SHA1` and risking a redundant acceptance re-run.

**Chosen design (linear archive/sync-before-acceptance, zero `head_sha` loopholes):**
1. When all implementation children close and `CloseoutFlow` (`internal/supervisorflows/closeout.go`) is active, `epicPR` runs `archiveEpicBranch` (when delta specs are synced) and `syncBranch` (merge-only `origin/<default>` into `epic/<id>`) **before** waiting on the acceptance gate.
2. Acceptance runs on the resulting exact tip `HEAD` (`SHA_final`). The `lotan-epic-acceptance` workflow reads OpenSpec artifacts from `openspec/changes/<change>/` when active **or** `openspec/changes/archive/*-<change>/` when already archived.
3. If `CloseoutFlow` is disabled or delta specs are unsynced, acceptance still runs on `HEAD`, catches unsynced delta specs as a blocking gap, and files a remediation bead. If a human or later `main` merge advances `HEAD` after acceptance passes, the strict `head_sha` pin re-triggers acceptance on the new SHA (or accepts a `RoleAdmin` waiver on the new SHA).

### 2. Acceptance Worker Dispatch Without `hub.proto` Changes

**Options considered:**
- *Option A (Proto RPC expansion):* Add a new `AcceptanceLease` / `AcceptanceReport` oneof to `proto/lotan/hub/v1/hub.proto`. Rejected: requires coordinated client/server proto rollout and breaks older workers unnecessarily.
- *Option B (Reuse existing `DispatchLease` + `LeaseReport` — **Chosen**):* `DispatchLease` (`proto/lotan/hub/v1/hub.proto:184-210`) already carries `workflow`, `target_branch`, `drain_epic`, `bead_id`, `bead_title`, and `bead_labels`, and `LeaseReport` (`proto/lotan/hub/v1/hub.proto:238-252`) already carries `outcome` and `reason`.
  - `hubdispatch` creates a lease for the epic bead itself with `Workflow = "acceptance"`, `TargetBranch = "epic/<id>"`, `DrainEpic = "<id>"`, claiming the epic (`in_progress` stays focusable per `selection.UnfocusableStatuses`) and stamping `status = "running", head_sha = tipSHA` in `metadata.acceptance_json`.
  - The worker executes `lotan-epic-acceptance` in an isolated detached worktree off `origin/epic/<id>` and writes its JSON manifest (`lotan.epic.acceptance.report/v1`, max 64 KiB) to `$LOTAN_RUN_DIR/acceptance-report.json`.
  - On completion, `HubWorker.reconcile` (`internal/scheduler/hub_worker.go`) attaches `"acceptance-report-v1:" + compactJSON` to `LeaseReport.Reason`.
  - **Trust boundary:** In hub mode, workers NEVER self-attest `acceptance_json`. `hubBeads.SetMetadata` rejects worker writes touching `acceptance_json` while holding an acceptance lease, and `lotan-server` (`hubdispatch.Dispatcher.LeaseReport`) is the sole validator and writer of `metadata.acceptance_json` and remediation child beads in Dolt, releasing the epic bead back to `open` when the lease ends.

### 3. Existing Worker Compatibility (`[worker] acceptance_command`)

- Add an optional local-only `[worker] acceptance_command` (`StringList`) to `internal/config/types.go` alongside `command` and `research_command`.
- When `[worker] acceptance_command` is unset, `Scheduler.agentCommand(events.WorkflowAcceptance, "")` falls back to `[worker] command` with `config.AcceptanceGrantsSentence` substituted for `{grants}` (explicitly directing the pane to follow `.lotan/workflows/lotan-epic-acceptance.md` read-only at `$LOTAN_ACCEPTANCE_HEAD_SHA` and write `$LOTAN_ACCEPTANCE_OUTPUT`, NOT `lotan-build`).
- Both `AcceptanceCommand` and `AcceptanceGrantsSentence` feed `config.InjectedPrompts()` and `internal/prompts/prompts.go` worker fingerprinting.

---

## Component Designs

### 1. Lifecycle Configuration (`internal/lifecycleconfig`, `.lotan/adapters/lifecycle.toml`)

#### `[acceptance]` (`internal/lifecycleconfig/acceptance.go`)
```go
const (
	AcceptanceModeRequired = "required"
	AcceptanceModeOff      = "off"
	DefaultAcceptanceMaxRemediationRounds = 2
	maxAcceptanceRemediationRounds        = 5
)

type Acceptance struct {
	Mode                  Point[string] `json:"mode"`
	MaxRemediationRounds  Point[int]    `json:"max_remediation_rounds"`
}
```
- Layered `Core -> Global -> Repo -> HomeLocal`. Core defaults (`.lotan/adapters/lifecycle.toml`): `mode = "required"`, `max_remediation_rounds = 2`.
- Validation (`validate.go`): `mode` one of `"required" | "off"`; `max_remediation_rounds` integer in `[0, 5]`. Unknown keys refused.
- Pure data; `ResolveAcceptanceLayered(opts ResolveOptions) (Acceptance, error)` mirrors `ResolveReleaseLayered` so standalone and hub callers can resolve `[acceptance]` without requiring full core materialization.

#### `[spec_tests]` (`internal/lifecycleconfig/spectests.go`)
```go
const (
	SpecCoverageDiff = "diff"
	SpecCoverageAll  = "all"
	DefaultSpecGlob  = "openspec/specs/**/spec.md"
)

type SpecTests struct {
	Enabled          Point[bool]     `json:"enabled"`
	SpecGlob         Point[string]   `json:"spec_glob"`
	TestGlobs        Point[[]string] `json:"test_globs"`
	RunCommand       Point[*string]  `json:"run_command,omitempty"`
	CoverageMode     Point[string]   `json:"coverage_mode"`
	RequireEverySpec Point[bool]     `json:"require_every_spec"`
	WaiverFile       Point[*string]  `json:"waiver_file,omitempty"`
}
```
- Layered `Core -> Global -> Repo -> HomeLocal`. Core defaults: `enabled = false`, `spec_glob = "openspec/specs/**/spec.md"`, `test_globs = []`, `run_command = nil`, `coverage_mode = "diff"`, `require_every_spec = false`, `waiver_file = nil`.
- Validation:
  - `spec_glob` and every `test_globs[i]` must be non-empty repo-relative patterns (no leading `/`, no `\`, no `..` segment, no control chars).
  - `coverage_mode` one of `"diff" | "all"`.
  - `run_command` is single-line without control chars (empty string clears a lower layer; data-only — never executed by `lifecycleconfig` or `lotan-server`, executed only inside worker sandboxes / local developer shells).
  - `waiver_file` uses `optionalRule(architecturePath)`.
  - Cross-field rule: when effective `enabled == true`, `len(test_globs.Value) > 0` is required (else refusal naming `spec_tests.test_globs`).
- `Effective` (`internal/lifecycleconfig/resolve.go`) adds `Acceptance Acceptance` (`json:"acceptance"`) and `SpecTests SpecTests` (`json:"spec_tests"`). `internal/cli/lifecycle_report.go` renders both in `lotan status` text and JSON.

---

### 2. Cross-Language Spec-to-Test Traceability (`internal/spectrace` & `lotan spec check`)

#### Package `internal/spectrace`
Zero external dependencies beyond stdlib and `github.com/BurntSushi/toml` (already in `go.mod`).

1. **Spec indexing (`specs.go`):**
   - Matches files using doublestar-capable repo-relative glob (`spec_glob`) over `fs.FS`.
   - Parses `### Requirement: <Title>` spans (skipping fenced code blocks ` ``` ` / `~~~`), normalizing internal whitespace identically to `internal/itaudit/specs.go:40-96`.
   - Parses active delta specs under `openspec/changes/<change>/specs/**/spec.md` (excluding `archive/`) for `ADDED`, `MODIFIED`, and `REMOVED` sections.

2. **Test annotation & Go AST scanning (`parser.go`):**
   - Matches files via `test_globs`.
   - **Universal source-comment scanner (any language):** recognizes line/block comment markers (`//`, `#`, `/*`, `*`, `--`, `<!--`) carrying:
     - `@spec-ref: <spec-file>#<Requirement Title>`
     - `@spec-waiver: <spec-file>#<Requirement Title> | <reason>` (non-empty `<reason>` required; malformed waiver fails exit `1`)
     - `@spec-drift-reviewed: <change-or-pr>` (non-empty token required)
   - **Native Go AST scanner (`*_test.go`):** parses `itest.Register(t, itest.Scenario{SpecRefs: []string{...}})` composite literals and `// itaudit:drift-reviewed=<id>` comments, merging them into the same `Binding` set without requiring duplicate `@spec-ref:` comments in `internal/itest/`.

3. **Structured waiver file (`waivers.go`):**
   - Optional TOML file at `waiver_file` (e.g. `.agents/spec-waivers.toml`):
     ```toml
     [[waiver]]
     spec_ref = "openspec/specs/lotan/dashboard/spec.md#Lotan fleet dashboard"
     reason = "external-repo: Grafana dashboard JSON and Terraform live in tehomio/tevel"
     ```
   - Exact `spec_ref` matching only (no wildcards, so newly added requirements cannot be silently waived); duplicate or empty-reason entries fail closed.

4. **Bidirectional engine (`check.go`):**
   ```go
   type Options struct {
       FS               fs.FS
       Git              func(args ...string) ([]byte, error)
       SpecGlob         string
       TestGlobs        []string
       WaiverFile       string
       DiffBase         string // empty disables diff-scoped checks
       CoverageMode     string // "diff" | "all"
       RequireEverySpec bool
   }
   ```
   - **Test -> Spec (always):**
     - `dangling-ref`: every `@spec-ref:`, Go `SpecRef`, `@spec-waiver:`, and `waiver_file` entry must resolve to an existing `### Requirement:` in `spec_glob`.
     - `spec-drift` (when `DiffBase != ""`): `REMOVED` requirements still referenced fail exit `1`; `MODIFIED` requirements whose bound test file is unchanged in `<DiffBase>...HEAD` and lacks `@spec-drift-reviewed:` / `// itaudit:drift-reviewed=` fail exit `1`.
   - **Spec -> Test:**
     - `CoverageMode == "diff"` (requires `DiffBase != ""`): every `ADDED` or `MODIFIED` `### Requirement:` in `<DiffBase>...HEAD` (both canonical specs and active change deltas) must be covered by >=1 linked test or valid waiver, else `uncovered-requirement` (exit `1`).
     - `CoverageMode == "all"`: every `### Requirement:` across all files in `spec_glob` must be covered by >=1 linked test or valid waiver, else `uncovered-requirement` (exit `1`).
     - `RequireEverySpec == true`: every spec file matched by `spec_glob` must have >=1 linked test OR 100% of its requirements explicitly waived with non-empty reasons; otherwise `uncovered-spec-file` (exit `1`).
   - Output document (`schema = "lotan.spec.check/v1"`): `enabled`, `skipped`, `coverage_mode`, `require_every_spec`, `diff_base`, `specs_total`, `specs_covered`, `specs_waived`, `requirements_total`, `requirements_covered`, `requirements_waived`, `findings` (`severity`, `rule`, `file`, `line`, `spec_ref`, `message`), `exit_code` (`0` clean, `1` findings, `2` usage/config/git error).

#### CLI: `lotan spec check` (`internal/cli/spec_cmd.go`)
- Registered in `internal/cli/dispatch.go` (`specSubcommand = "spec"`) and added to `offlineCommands` (zero telemetry setup).
- Flags: `--diff-base <ref>`, `--all` (overrides `coverage_mode = "all"`), `--require-every-spec` (overrides `require_every_spec = true`), `--json`.
- When resolved `[spec_tests] enabled == false` and neither `--all` nor `--require-every-spec` is set, prints a skipped summary (or `{"schema":"lotan.spec.check/v1","enabled":false,"skipped":true,"exit_code":0}`) and exits `0`.
- When `[spec_tests] enabled == true` and `coverage_mode == "diff"` with no `--diff-base`, defaults `--diff-base` to `[worktree] base_ref` (fallback `origin/main`).
- Registered in `internal/itaudit/manifests.go` under `Commands["spec"]` (`"unit-only:..."` in `cli-spec-check`, upgraded to `"it:IT-COND-07"` in `openspec-sync-and-tier1-backfill`).

---

### 3. Acceptance State, Manifest Validator & Remediation Planner (`internal/acceptance`)

#### Metadata Schema (`acceptance_json` inside epic bead `metadata`)
```go
const (
	MetadataKey       = "acceptance_json"
	StateSchemaV1     = 1
	ReportSchemaV1    = "lotan.epic.acceptance.report/v1"
	LeaseReportPrefix = "acceptance-report-v1:"
	MaxReportBytes    = 64 * 1024
)

type Status string
const (
	StatusPending     Status = "pending"
	StatusRunning     Status = "running"
	StatusPassed      Status = "passed"
	StatusRemediating Status = "remediating"
	StatusEscalated   Status = "escalated"
	StatusWaived      Status = "waived"
)

type Waiver struct {
	HeadSHA   string `json:"head_sha"`
	Actor     string `json:"actor"`
	ActorRole string `json:"actor_role"`
	Reason    string `json:"reason"`
	WaivedAt  string `json:"waived_at"`
}

type State struct {
	SchemaVersion     int      `json:"schema_version"`
	Status            Status   `json:"status"`
	HeadSHA           string   `json:"head_sha"`
	RoundsUsed        int      `json:"rounds_used"`
	MaxRounds         int      `json:"max_rounds"`
	UpdatedAt         string   `json:"updated_at"`
	LastReportSummary string   `json:"last_report_summary,omitempty"`
	RemediationBeads  []string `json:"remediation_beads,omitempty"`
	EscalationReason  string   `json:"escalation_reason,omitempty"`
	Waiver            *Waiver  `json:"waiver,omitempty"`
}
```
- `ReadState(rec beads.Record) (*State, error)` reads `acceptance_json` leniently if absent (`nil, nil`) and fails closed on corrupt JSON.
- `MergeMetadata(existing json.RawMessage, st State) (json.RawMessage, error)` performs an object-level read-modify-write preserving `openspec_change`, `terminal_gate`, `deploy_run`, and any unknown keys.
- `SatisfiedFor(headSHA string) bool`: true iff `(Status == StatusPassed && EqualFold(HeadSHA, headSHA))` OR `(Waiver != nil && EqualFold(Waiver.HeadSHA, headSHA) && Waiver.Reason != "" && Waiver.ActorRole == "admin")`.
- `CheckMergeGate(st *State, headSHA string) error`: returns `nil` when `st != nil && st.SatisfiedFor(headSHA)`, else `*BlockedError` wrapping `ErrAcceptanceBlocked` with stable `Reason` (`acceptance_missing`, `acceptance_running`, `acceptance_remediating`, `acceptance_stale`, `acceptance_escalated`).

#### Structured Gap Manifest (`report.go`) & Evaluator (`planner.go`)
- Validates `schema == "lotan.epic.acceptance.report/v1"`, matching `epic_id`, 40-hex `head_sha` equal to expected tip SHA, valid `verdict` (`pass` forbids any `blocking` gap or `fail` check; `fail` requires >=1 `blocking` gap or `fail` check), valid `owner` (`junior-engineer | mid-engineer | senior-engineer` or lifecycle owner), and non-empty `title`/`summary`.
- `Evaluate(prev *State, expectedSHA string, maxRounds int, neverUnattended []string, rawReport []byte, now time.Time) Decision`:
  - Invalid/missing/oversized/SHA-mismatched report -> `ActionEscalate` (`reason = "invalid acceptance report: ..."`).
  - Valid `verdict == "pass"` -> `ActionPass` (sets `StatusPassed`, `HeadSHA = expectedSHA`).
  - Valid `verdict == "fail"`:
    - If any blocking gap has `category` in `{"spec-contradiction", "needs-human"}` or carries a label/token matching `neverUnattended` or `"needs-human"` -> `ActionEscalate` (guardrail violation; zero child beads created).
    - If `prev.RoundsUsed + 1 > maxRounds` -> `ActionEscalate` (`reason = "remediation round cap exhausted"`).
    - Otherwise -> `ActionRemediate`: increments `RoundsUsed`, returns deduplicated `[]RemediationSpec` (dedup key line `acceptance-dedup: acceptance:<epic>:<short-sha>:<gap-id>` embedded atomically in the created bead's `Description`, supported by both `doltbeads.Client.Create` and `bd create --description` and decoded into `beads.Record.Description`, so retries never file duplicate beads), sets `StatusRemediating`.
- Atomic child creation uses `beads.Creator` (`CreateChild(beads.CreateRequest) (beads.Record, error)`):
  - Implemented in `internal/beads/create.go` (`bd create --json --parent <epic> --type task ...`) and `internal/beads/fake.go` for standalone mode.
  - Adapted over `*doltbeads.Client.Create(doltbeads.CreateBeadRequest)` in `internal/hubdispatch/acceptance.go` for hub mode.

---

### 4. Merge Gate, Waiver API & Dispatch Integration

#### Merge Gate Enforcement (3 synchronized enforcement points)
1. **`internal/hubcloseout/merge.go`:** Add `AcceptanceRequired bool` and `Acceptance *acceptance.State` to `MergeRequest`. `CheckMerge(req)` checks release train first, then `acceptance.CheckMergeGate(req.Acceptance, req.HeadSHA)` when `req.AcceptanceRequired`. Because both `hubforge.Client.MergePR` (`internal/hubforge/client.go:887`) and `Mirrors.MergePR` (`internal/hubcloseout/merge.go:69`) call `CheckMerge`, no merge can reach GitHub HTTP or `gh` without passing.
2. **`internal/hubserver/supervisor_actions.go` (`handlePRMerge`):** Strictly inside `handlePRMerge` (NOT the shared `mergeRequest` helper used by `handlePRCloseout`, so `POST /api/v1/repos/{repoId}/prs/{number}/closeout` can still archive OpenSpec and merge `origin/main` before acceptance runs), when `pr.HeadRef` has prefix `epic/`, resolve epic bead `<id>` from tracker; if `closeout.OpenSpecChangeOf(rec)` is present and resolved `[acceptance] mode == "required"`, populate `req.AcceptanceRequired = true` and `req.Acceptance` (failing closed `503`/`409` if tracker is unavailable or metadata corrupt). On `acceptance.ErrAcceptanceBlocked`, respond HTTP `409 Conflict`, code `"acceptance-blocked"`, and record `AuditDenied` in `hub_action_audit`.
3. **`internal/supervisorflows/closeout.go` (`CloseoutFlow.step` & `CloseoutFlow.drivePR`):** Add `AcceptanceRequired bool`, `AcceptanceStatus acceptance.Status`, `AcceptanceHeadSHA string`, `AcceptanceWaivedSHA string`, `AcceptanceDetail string` to `CloseoutEpic`. Route `model.CloseoutPROpen`, `model.CloseoutAcceptanceRunning`, `model.CloseoutAcceptanceRemediating`, and `model.CloseoutAcceptanceEscalated` into `epicPR` inside `CloseoutFlow.step()`, add `WakeAcceptanceEscalated` (`"epic-acceptance-escalated"`) to `CloseoutFlow.LevelKinds()`, and emit `WakeAcceptanceEscalated` (`WakeEscalate`) when `AcceptanceStatus == acceptance.StatusEscalated` even if no PR is open yet. Inside `drivePR`, after `archiveEpicBranch`, `syncBranch`, and green CI, before `forge.MergePR`: if `AcceptanceRequired` and not satisfied for `pr.HeadSHA`, skip merge. Populated in both `internal/hubsupervisor/closeout_adapter.go` (post-`lotan-3f9v`, also updating `ServerCloseoutSource.Epics` to enumerate the acceptance stages) and standalone `internal/cli/supervisor_closeout_adapter.go`.

#### `RoleAdmin`-Only Waiver Route & CLI
- **Route:** `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive` (`internal/hubserver/acceptance_waive.go`, registered in `internal/hubserver/http.go` and `internal/itaudit/manifests.go`).
- **Auth:** Added to `humanOnlyRoute` in `internal/hubserver/auth.go` (and absent from `supervisorRoute`): `RoleSupervisor` and `RoleWorker` receive HTTP `403` + `AuditDenied`. Only `RoleAdmin` is admitted.
- **Behavior:** Requires `{"headSha": "<40-hex>", "reason": "<non-empty <= 1024B>"}` (disallowing unknown fields). Reads epic bead via `BeadWriter.Show(epicId)` (verified `issue_type == "epic"`), merges `Waiver{HeadSHA, Actor, ActorRole: RoleAdmin, Reason, WaivedAt}` into `metadata.acceptance_json` via `BeadWriter.SetMetadata` (`*doltbeads.Client` already implements `SetMetadata` at `internal/doltbeads/client.go:841`), appends `epic.acceptance.waive` row in `hub_action_audit`, returns `200` with the updated `acceptance.State`.
- **CLI (`internal/cli/supervisor_epic_waive.go`):**
  - Hub mode: `lotan supervisor epic waive --hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID`
  - Standalone local mode: `lotan supervisor epic waive --local --head-sha SHA --reason TEXT [--json] EPIC_ID` (updates `metadata.acceptance_json` via local `beads.CLI.SetMetadata` and journals `events.EpicAcceptanceWaived` on `_scheduler`).

#### Acceptance Worker Dispatch
- **Hub mode (`internal/hubdispatch/acceptance.go`, `leases.go`):** During `dispatchRepoLocked`, for each active epic drain whose epic bead has zero unfinished children, carries `openspec_change`, has `[acceptance] mode == "required"`, has remote `origin/epic/<id>` ahead of `origin/<default>` at `tipSHA` (read via injected mirror/forge tip callback), and whose `acceptance_json` satisfies `NeedsRun(tipSHA)` (and has no live lease): write `status = "running", head_sha = tipSHA` into `acceptance_json` and lease the epic bead to an eligible worker with `Workflow = events.WorkflowAcceptance`, `TargetBranch = "epic/"+epicID`, `DrainEpic = epicID`. On lease expiry, abort, or ack refusal (`takeBackLocked`), reset `status = "running"` back to `status = "pending"` (and ensure `NeedsRun(tipSHA)` returns `true` for `StatusRunning` when no live lease exists) so a dropped lease is cleanly re-dispatched rather than stuck. On `LeaseReport` for `Workflow == events.WorkflowAcceptance`: run `acceptance.Evaluate`, persist updated `acceptance_json`, atomically create remediation child beads (embedding the canonical `acceptance-dedup:` line in `Description`) if `ActionRemediate`, emit `SupervisorWake` (`epic-acceptance-escalated`) if `ActionEscalate`, release the epic bead back to `open`, and wake dispatcher.
- **Worker wrapper & lifecycle (`internal/worker/worker.go`, `internal/cli/worker_cmd.go`, `internal/scheduler/{scheduler.go,tick.go,completion.go,reap.go,deadworkers.go,revive.go,acceptance.go,epicclose.go,epiccloseout.go,spawn.go,spawnpane.go,hub_worker.go}`):**
  - Because `[worker.env_policy]` scrubs ambient env and `Mux.NewPane` accepts only `argv`, pass `LOTAN_WORKFLOW`, `LOTAN_ACCEPTANCE_HEAD_SHA` (resolved from `origin/epic/<id>` when cutting the acceptance worktree in hub-worker mode since `DispatchLease` has no `head_sha`), and `LOTAN_ACCEPTANCE_OUTPUT` through `lotan worker` flags (`internal/cli/worker_cmd.go` -> `internal/worker/worker.go` `Flag*`/`Env*`/`Options`) into the spawned agent process.
  - Read-only acceptance runs never close the epic bead and never open a PR: treat exited `WorkflowAcceptance` runs as completed in `completion.go`, `deadworkers.go`, `revive.go`, and `reap.go` (exempt from bead-close checks, `reap.require_pr_merged`, and dead-worker `BeadAttemptFailed` tallies; keep any `WorkflowAcceptance` helper unexported outside `model.RunState` so `internal/model/corpus_golden_test.go`'s reflective method census stays clean).
  - Capture `<runDir>/acceptance-report.json` (capped at 64 KiB) **before** `reap` / `archiveRun` moves `<runDir>` into `archive/` (since `reap` runs before Phase 11 `HubWorker.reconcile` in `tick.go`), feeding both standalone `completeAcceptance` and `HubWorker`'s `LeaseReport.Reason` (`"acceptance-report-v1:<json>"`).
  - Standalone mode mirrors `dispatchResearch` with `dispatchAcceptance`: `holdForCloseout` gates finished `openspec_change` epics when `[acceptance] mode == "required"`, queues `dispatchAcceptance`, evaluates the captured report on completion, persists `acceptance_json`, files remediation children via `beads.Creator`, and releases the epic bead back to `open`.

---

### 5. Workflow, Formula & Three-Stage Scope-Integrity Assets

- **New workflow & formula:**
  - `.lotan/workflows/lotan-epic-acceptance.md` (`disable-model-invocation: true`, adding `0` passive context bytes) + `.lotan/workflows/lotan-epic-acceptance/{evals,tests}/`.
  - `.beads/formulas/lotan-epic-acceptance.formula.toml` (auto-bundled via `archive.IsCoreFormula("lotan-*")`):
    1. `intake` (`workflow-mechanic` / pane): verify clean worktree at `$LOTAN_ACCEPTANCE_HEAD_SHA`, locate OpenSpec directory (`openspec/changes/<change>/` or `openspec/changes/archive/*-<change>/`), read child beads/PR summaries.
    2. `spec-audit` (`plan-architect`, read-only): audit `proposal.md`, `design.md` (incl. `## IT Impact`), `tasks.md`, `specs/**/spec.md`, and child notes against `git diff origin/<default>...HEAD`.
    3. `verify-audit` (`sdet`, read-only): run hermetic checks (`quality_gates`, `lotan spec check --diff-base origin/<default>` + `[spec_tests] run_command` when enabled, `go:test:it`/`go:it:audit` when seams touched, `lotan skill eval` when skills touched) and judge test/eval adequacy.
    4. `emit-report`: assemble and validate `lotan.epic.acceptance.report/v1` JSON at `$LOTAN_ACCEPTANCE_OUTPUT` and end with `lotan done`.
- **Three-stage per-bead scope integrity:**
  - Stage 1 (`.lotan/personas/{junior,mid,senior}-engineer.md`): forbid silent scope narrowing or unapproved deferrals; mandate stopping and escalating/blocking when any acceptance criterion cannot be met cleanly.
  - Stage 2 (`.lotan/personas/review-senior-engineer.md`, `.lotan/skills/lotan-hygiene-review.md`, `.lotan/workflows/lotan-build.md`, `.beads/formulas/lotan-build*.formula.toml`, `.lotan/personas/sdet.md`): check diff against the **full** bead description and criteria; classify omitted requirements or unapproved deferrals as blocking `must-fix` (never `advisory`); enforce `[spec_tests]` `lotan spec check` + `run_command` when enabled.
  - Stage 3 (`.lotan/skills/lotan-pull-request.md`, `.lotan/personas/release-mechanic.md`): require `## Scope check` in PR bodies and explicitly forbid unresolved scope deferrals in `## Advisory notes`.
  - Research (`.lotan/skills/lotan-research.md`, `.beads/formulas/lotan-research.formula.toml`): require `## IT Impact` to cover `[spec_tests]` bindings when `[spec_tests] enabled = true`.
  - Regression eval cases added to `lotan-hygiene-review`, `lotan-pull-request`, `lotan-build`, and `lotan-epic-acceptance` eval suites; validated with mandatory `lotan skill eval prepare --affected origin/main`, `run --approve-model-run`, `score --json`.

---

## Testing Strategy

Follows `docs/testing.md`:
- **Unit tests (`mise run go:test:race`):**
  - `internal/lifecycleconfig`: `[acceptance]` and `[spec_tests]` layering (`Core -> Global -> Repo -> HomeLocal`), cross-field validation (`enabled = true` without `test_globs`), clearing optional strings, refusal messages.
  - `internal/spectrace`: multi-language `@spec-ref:` / `@spec-waiver:` / `@spec-drift-reviewed:` parsing (`//`, `#`, `/* */`, `--`, `<!-- -->`), Go `itest.Register` AST parsing, structured TOML waivers, dangling refs, diff-base `ADDED`/`MODIFIED`/`REMOVED` coverage and drift, `coverage_mode = "all"`, `require_every_spec`.
  - `internal/acceptance`: `acceptance_json` metadata read/merge preserving sibling keys, `SatisfiedFor` SHA pinning, report schema/size/SHA validation, guardrail blocks (`never_unattended`, `needs-human`, `spec-contradiction`), round-cap exhaustion, remediation dedup.
  - `internal/hubcloseout`, `internal/hubserver`, `internal/hubdispatch`, `internal/supervisorflows`, `internal/scheduler`, `internal/cli`: merge-gate refusal before forge HTTP, `RoleAdmin` vs `RoleSupervisor`/`RoleWorker` `403` + audit trail, lease dispatch & report handling, standalone acceptance loop, `lotan spec check` and `lotan supervisor epic waive` exit codes and JSON documents.
- **Skill/persona/adapter static & behavioral evals:** `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, and mandatory `lotan skill eval prepare/run/score` for all touched skills/workflows.
- **Tier-1 integration journeys (`mise run go:test:it`) & audit (`mise run go:it:audit` + `lotan spec check`):** End-to-end compiled-binary journeys across seams with zero `time.Sleep`.

## IT Impact

Current Tier-1 inventory: **34** scenarios (`IT-COND-01..06`, `IT-HUB-01..07`, `IT-ISO-01..05`, `IT-SUP-01..07`, `IT-THR-01..04`, `IT-TRUST-01..05`). After prerequisite `lotan-3f9v` adds `IT-HUB-08` and `IT-HUB-09`, baseline is **36** scenarios.

This change **adds 4 cohesive Tier-1 scenarios** (bringing the total to **40** — cleanly inside `docs/testing.md`'s `25–45` target, `10` below the `50` warning threshold and `20` below the `60` hard ceiling, requiring zero budget relaxation) and **retires 0**:

| Action | ID | File | Boundary | Capabilities / SpecRefs covered |
|---|---|---|---|---|
| `add` | `IT-HUB-10` | `internal/itest/seam_hub_test.go` | `hub` | `lotan/supervisor-server-actions` (acceptance merge gate `409 acceptance-blocked`, `RoleAdmin` waiver + `RoleSupervisor` `403` + `hub_action_audit`), `lotan/admission` (acceptance lease dispatch `workflow=acceptance`, gap remediation bead creation, guardrail/round-cap escalation), `lotan/cli` (`lotan supervisor epic waive`) |
| `add` | `IT-COND-07` | `internal/itest/seam_conductor_test.go` | `conductor` | `lotan/cli` (`lotan spec check`, `status` lifecycle `[acceptance]`/`[spec_tests]`, local `--local` waiver), `lotan/configuration` (`[acceptance]`, `[spec_tests]`, `[worker] acceptance_command`), `lotan/testing` (cross-language `@spec-ref:`/`@spec-waiver:`, bidirectional diff coverage, `require_every_spec`), `lotan/journal` (run/closeout/acceptance event vocabulary & folding — **backfills 0%-covered `journal/spec.md`**) |
| `add` | `IT-COND-08` | `internal/itest/seam_conductor_test.go` | `conductor` | `lotan/bench` (offline `bench init/validate/plan/run` refusal exit `2`/report/snapshot — **backfills 0%-covered `bench/spec.md`**), `lotan/forge` (`GH_HOST` GitHub adapter & bounded PR review-comment feedback loop — **backfills core `forge/spec.md`**) |
| `add` | `IT-ISO-06` | `internal/itest/seam_isolation_test.go` | `isolation` | `lotan/payload` (embedded `payload.tar.gz`, `init`/`verify`/`update`, three-layer overlays + read-only review persona refusal, `evals/`/`tests/` exclusion, bundled `lotan-epic-acceptance` workflow/formula — **backfills 0%-covered `payload/spec.md`**) |

- **External-repo & CI/workflow waivers (`.agents/spec-waivers.toml`):**
  - Per `openspec/specs/lotan/README.md`, `openspec/specs/lotan/dashboard/spec.md` has `Paths: none in this repository today` (Grafana dashboard JSON and Terraform live in `tehomio/tevel`). Its 21 requirements are explicitly waived in `.agents/spec-waivers.toml` (`external-repo: tehomio/tevel Grafana Terraform stack owns lotan-fleet dashboard`).
  - The two `MODIFIED` workflow-definition requirements in `openspec/specs/lotan/testing/spec.md` (`CI and nightly workflows gate PRs on Tier-1 race runs and audit` and `Agent workflows enforce freshness and active retirement of integration tests`) are explicitly waived in `.agents/spec-waivers.toml` citing GitHub Actions CI + `lotan skill eval` (per `docs/testing.md`, prose/YAML workflow files are never fake-tested in Go ITs), so every `ADDED` and `MODIFIED` requirement across all 6 delta specs is either bound to an explicit `SpecRef` in `IT-HUB-10`/`IT-COND-07`/`IT-COND-08`/`IT-ISO-06` or explicitly waived, ensuring `lotan spec check --diff-base origin/main --require-every-spec` exits `0`.
- **Manifests updated in lockstep:** `internal/itaudit/manifests.go` registers `Commands["spec"]` (`cli-spec-check`, upgraded to `it:IT-COND-07` in `openspec-sync-and-tier1-backfill`) and `Routes["POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive"]` (`AuthAdmin`, `closeout-merge-gate-and-waive-api`, upgraded to `it:IT-HUB-10` in `openspec-sync-and-tier1-backfill`).
- **PR CI:** `.github/workflows/ci.yml` invokes `mise exec -- go run ./cmd/lotan spec check --diff-base "origin/${GITHUB_BASE_REF}"` in `go-lint` (after `go:generate` / `go:lint`, since no prebuilt `lotan` binary is on `$PATH`) alongside `mise run go:it:audit`.
