# Tasks: Epic Acceptance Gate, Per-Bead Scope Integrity & Bidirectional Spec-to-Test Traceability (`epic-acceptance-and-scope-integrity`)

> **Sequencing requirement:** This epic MUST depend on `lotan-3f9v` (`server-supervisor-alerts`) closing first, so `internal/hubsupervisor/closeout_adapter.go` and `IT-HUB-08`/`IT-HUB-09` are present on `main`. At publish time, also file a separate follow-up epic to backfill the remaining ~520 legacy individual `### Requirement:` headings toward `coverage_mode = "all"`.

Tasks are dependency-ordered and strictly file-disjoint across parallel waves. Every package compiles and passes `mise run go:test` and `mise run go:it:audit` (or asset lints/evals) with only its `depends_on` merged.

```yaml
packages:
  - id: lifecycle-acceptance-spectests
    title: Add [acceptance] and [spec_tests] to lifecycleconfig and status rendering
    owner: mid-engineer
    depends_on: []
    files:
      - internal/lifecycleconfig/acceptance.go
      - internal/lifecycleconfig/spectests.go
      - internal/lifecycleconfig/acceptance_spectests_test.go
      - internal/lifecycleconfig/resolve.go
      - internal/lifecycleconfig/validate.go
      - .lotan/adapters/lifecycle.toml
      - internal/cli/lifecycle_report.go
      - internal/cli/status_lifecycle_test.go
      - internal/cli/testdata/status-lifecycle.golden
    spec: |
      Add layered [acceptance] (mode: "required"|"off" default "required",
      max_remediation_rounds: 0..5 default 2) and [spec_tests] (enabled: bool default false,
      spec_glob default "openspec/specs/**/spec.md", test_globs: []string required non-empty
      when enabled, run_command: single-line optional string, coverage_mode: "diff"|"all"
      default "diff", require_every_spec: bool default false, waiver_file: optional
      repo-relative path) to internal/lifecycleconfig with Core -> Global -> Repo -> HomeLocal
      layering and per-field Source attribution. Export ResolveAcceptanceLayered mirroring
      ResolveReleaseLayered. Add core defaults to .lotan/adapters/lifecycle.toml. Surface both
      tables in Effective JSON and internal/cli/lifecycle_report.go (renderLifecycle + source
      helpers), update internal/cli/testdata/status-lifecycle.golden to include the new
      acceptance and spec_tests lines, and extend internal/cli/status_lifecycle_test.go.
    acceptance_tests: |
      `mise run go:test` passes for `./internal/lifecycleconfig/...` and `./internal/cli/...`:
      - Core defaults resolve acceptance.mode="required", max_remediation_rounds=2,
        spec_tests.enabled=false, coverage_mode="diff", require_every_spec=false.
      - Cross-field validation refuses spec_tests.enabled=true with empty test_globs,
        invalid globs (leading /, ..), invalid modes, and out-of-range max_remediation_rounds.
      - `lotan --json status` and `lotan status` render acceptance and spec_tests with layer sources.

  - id: spectrace-engine
    title: Implement cross-language bidirectional spec-to-test traceability engine (internal/spectrace)
    owner: senior-engineer
    depends_on: []
    files:
      - internal/spectrace/doc.go
      - internal/spectrace/specs.go
      - internal/spectrace/parser.go
      - internal/spectrace/waivers.go
      - internal/spectrace/check.go
      - internal/spectrace/check_test.go
    spec: |
      Implement pure-Go package internal/spectrace (stdlib + BurntSushi/toml):
      - Index `### Requirement:` spans across spec_glob (skipping fenced code blocks) and
        active change delta specs under openspec/changes/<change>/specs/**/spec.md.
      - Scan test_globs for language-agnostic source-comment annotations
        (`@spec-ref: <file>#<Title>`, `@spec-waiver: <file>#<Title> | <reason>`,
        `@spec-drift-reviewed: <id>`) in //, #, /* */, --, and <!-- --> comments, PLUS
        native Go AST extraction of itest.Register(t, itest.Scenario{SpecRefs: [...]}) and
        `// itaudit:drift-reviewed=<id>` from *_test.go files.
      - Load optional TOML waiver_file (`[[waiver]]` with exact `spec_ref` and non-empty `reason`).
      - Enforce Test -> Spec (dangling-ref; diff-base REMOVED/MODIFIED spec-drift) and
        Spec -> Test (coverage_mode="diff" over added/modified canonical + active delta
        requirements, coverage_mode="all" over all requirements, require_every_spec per file
        allowing 100% explicitly waived external-repo specs).
      - Return deterministic Report (schema "lotan.spec.check/v1") with exit code 0/1/2.
    acceptance_tests: |
      `mise run go:test:race` on `./internal/spectrace/...` verifies:
      - Go, Python, TypeScript, Rust, and SQL test fixtures with `@spec-ref:` and `@spec-waiver:`
        plus Go `itest.Register` SpecRefs resolve accurately.
      - Dangling refs, empty-reason waivers, uncovered added/modified requirements in diff mode,
        uncovered requirements in all mode, 0%-covered spec files under require_every_spec,
        and unmodified test files on MODIFIED requirements fail with exit code 1 and exact rule names.
      - Fully waived external-repo specs satisfy require_every_spec cleanly.

  - id: acceptance-core
    title: Implement internal/acceptance state/report/planner, beads.Creator, and closeout stages
    owner: senior-engineer
    depends_on: []
    files:
      - internal/acceptance/doc.go
      - internal/acceptance/state.go
      - internal/acceptance/report.go
      - internal/acceptance/planner.go
      - internal/acceptance/acceptance_test.go
      - internal/beads/create.go
      - internal/beads/fake.go
      - internal/beads/create_test.go
      - internal/events/vocabulary.go
      - internal/model/types.go
      - internal/model/fold.go
    spec: |
      1. Package internal/acceptance:
         - State (`acceptance_json` metadata key, schema_version 1): status
           (pending|running|passed|remediating|escalated|waived), head_sha, rounds_used,
           max_rounds, updated_at, last_report_summary, remediation_beads, escalation_reason,
           waiver (head_sha, actor, actor_role, reason, waived_at).
         - ReadState, MergeMetadata (preserving sibling keys like openspec_change/terminal_gate/
           deploy_run), SatisfiedFor(headSHA), NeedsRun(headSHA), ApplyWaiver, CheckMergeGate
           returning *BlockedError wrapping ErrAcceptanceBlocked.
         - Report (`lotan.epic.acceptance.report/v1`): strict validation (40-hex head_sha match,
           verdict consistency, 64 KiB cap), FormatLeaseReason / ParseLeaseReason using
           "acceptance-report-v1:" prefix.
         - Evaluate(prev, expectedSHA, maxRounds, neverUnattended, rawReport, now) deciding
           ActionPass | ActionRemediate (with deduplicated RemediationSpec list carrying canonical
           `acceptance-dedup: acceptance:<epic>:<short-sha>:<gap-id>` marker line in Description) |
           ActionEscalate (malformed report, SHA mismatch, round cap exhausted, spec-contradiction,
           needs-human, or never_unattended guardrail hit). NeedsRun(tipSHA) returns true for
           StatusRunning when no live lease exists so dropped leases are cleanly re-dispatched.
      2. internal/beads/create.go & fake.go: add CreateRequest and narrow Creator interface
         (`CreateChild(req CreateRequest) (Record, error)`) implemented on *CLI (`bd create --json
         --parent ...`) and *Fake without modifying existing beads.Client implementers.
      3. internal/events/vocabulary.go: add WorkflowAcceptance = "acceptance" and
         EpicAcceptanceWaived = "epic.acceptance_waived".
      4. internal/model/types.go & fold.go: add CloseoutAcceptanceRunning,
         CloseoutAcceptanceRemediating, CloseoutAcceptanceEscalated stages and AcceptanceStatus /
         AcceptanceHeadSHA / AcceptanceRound fields on EpicCloseout; include
         CloseoutAcceptanceEscalated in CloseoutAlertPending(). Keep any WorkflowAcceptance helper
         unexported outside model.RunState so corpus_golden_test.go's reflective method census is
         unaffected.
    acceptance_tests: |
      `mise run go:test:race` passes for `./internal/acceptance/...`, `./internal/beads/...`,
      `./internal/events/...`, `./internal/model/...`:
      - MergeMetadata preserves openspec_change and terminal_gate untouched.
      - CheckMergeGate fails closed on missing, stale, running, remediating, or escalated state
        and passes only on exact head_sha pass or RoleAdmin waiver.
      - Evaluate escalates on never_unattended, needs-human, spec-contradiction, round-cap
        exhaustion, or corrupt/mismatched-SHA reports; emits deduplicated remediations otherwise.

  - id: scope-integrity-assets
    title: Add 3-stage scope integrity rules, lotan-epic-acceptance workflow/formula, and skill evals
    owner: mid-engineer
    depends_on: []
    files:
      - .lotan/personas/junior-engineer.md
      - .lotan/personas/mid-engineer.md
      - .lotan/personas/senior-engineer.md
      - .lotan/personas/review-senior-engineer.md
      - .lotan/personas/release-mechanic.md
      - .lotan/personas/sdet.md
      - .lotan/skills/lotan-hygiene-review.md
      - .lotan/skills/lotan-hygiene-review/evals/evals.json
      - .lotan/skills/lotan-hygiene-review/evals/fixtures/scope-narrowed/bin/
      - .lotan/skills/lotan-pull-request.md
      - .lotan/skills/lotan-pull-request/evals/evals.json
      - .lotan/skills/lotan-pull-request/evals/fixtures/deferred-scope/bin/
      - .lotan/skills/lotan-research.md
      - .lotan/workflows/lotan-build.md
      - .lotan/workflows/lotan-build/evals/evals.json
      - .lotan/workflows/lotan-epic-acceptance.md
      - .lotan/workflows/lotan-epic-acceptance/evals/evals.json
      - .lotan/workflows/lotan-epic-acceptance/evals/fixtures/
      - .lotan/workflows/lotan-epic-acceptance/evals/graders/grade.py
      - .lotan/workflows/lotan-epic-acceptance/tests/test_graders.py
      - .beads/formulas/lotan-build.formula.toml
      - .beads/formulas/lotan-build-direct.formula.toml
      - .beads/formulas/lotan-research.formula.toml
      - .beads/formulas/lotan-epic-acceptance.formula.toml
      - .agents/skills/
      - .agents/agents/
      - .lotan/agy-agents/
    spec: |
      1. Enforce per-bead scope integrity across all 3 stages:
         - junior/mid/senior-engineer: never silently narrow scope or defer in-scope criteria;
           block/escalate with the exact conflict.
         - review-senior-engineer, lotan-hygiene-review, lotan-build, lotan-build*.formula.toml:
           compare diff against full bead description & criteria; classify omitted requirements
           or unapproved deferrals as blocking must-fix (never advisory).
         - lotan-pull-request, release-mechanic: add mandatory `Scope check` section in PR body
           and ban unresolved scope deferrals from `Advisory notes`.
      2. Integrate `[spec_tests]` into lotan-research (+ formula `## IT Impact`), lotan-build
         (+ formulas), and sdet (run `lotan spec check --diff-base` and `[spec_tests] run_command`
         when enabled).
      3. Create `.lotan/workflows/lotan-epic-acceptance.md` (`disable-model-invocation: true`)
         and `.beads/formulas/lotan-epic-acceptance.formula.toml` orchestrating read-only
         `plan-architect` (OpenSpec-to-diff audit reading active or archived change dir) and
         `sdet` (quality_gates, spec_tests, go:test:it/go:it:audit, skill evals), emitting
         `lotan.epic.acceptance.report/v1` to `$LOTAN_ACCEPTANCE_OUTPUT`.
      4. Add behavioral eval suites for `lotan-epic-acceptance` and regression eval cases for
         `lotan-hygiene-review`, `lotan-pull-request`, and `lotan-build`. Render adapters via
         `mise run go:adapters:render`.
    acceptance_tests: |
      - `mise run go:adapters:render && mise run go:adapters:check` passes with zero drift.
      - `mise run go:skills:lint && mise run go:personas:lint && mise run go:context:lint` pass.
      - Mandatory per AGENTS.md: `lotan skill eval prepare --affected origin/main`,
        `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`,
        and `lotan skill eval score --plan <dir> --json` pass (`passed: true`, 0 invalid,
        0 missing); attach score report to PR/bead.

  - id: cli-spec-check
    title: Add lotan spec check CLI subcommand and register in itaudit manifest
    owner: mid-engineer
    depends_on:
      - lifecycle-acceptance-spectests
      - spectrace-engine
    files:
      - internal/cli/spec_cmd.go
      - internal/cli/spec_cmd_test.go
      - internal/cli/dispatch.go
      - internal/cli/argv.go
      - internal/itaudit/manifests.go
    spec: |
      Implement `lotan spec check [--diff-base <ref>] [--all] [--require-every-spec] [--json]`
      in internal/cli/spec_cmd.go backed by lifecycleconfig.ResolveLayered and internal/spectrace.
      Register `spec` in internal/cli/dispatch.go (and offlineCommands so no telemetry initializes)
      and internal/cli/argv.go root usage help text. When `[spec_tests] enabled == false` and
      neither `--all` nor `--require-every-spec` is passed, exit 0 reporting skipped. Default
      `--diff-base` to resolved `[worktree] base_ref` (fallback `origin/main`) in diff mode.
      Register `Commands["spec"]` in internal/itaudit/manifests.go (initially `unit-only:spec check
      CLI; internal/cli/spec_cmd_test.go`, upgraded to `it:IT-COND-07` in
      `openspec-sync-and-tier1-backfill`).
    acceptance_tests: |
      `mise run go:test:race` (`./internal/cli/...`) and `mise run go:it:audit` pass:
      - Exit 0 when clean or disabled/skipped, exit 1 on uncovered/dangling/drift findings,
        exit 2 on invalid flags/config/git error.
      - `--json` emits valid `lotan.spec.check/v1`.

  - id: closeout-merge-gate-and-waive-api
    title: Enforce epic acceptance merge gate in hubcloseout/hubserver/CloseoutFlow and add RoleAdmin waiver API
    owner: senior-engineer
    depends_on:
      - lifecycle-acceptance-spectests
      - acceptance-core
      - cli-spec-check
    files:
      - internal/closeout/gate.go
      - internal/hubcloseout/merge.go
      - internal/hubcloseout/merge_test.go
      - internal/hubserver/http.go
      - internal/hubserver/auth.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/acceptance_waive.go
      - internal/hubserver/acceptance_waive_test.go
      - internal/hubserver/fakeactions_test.go
      - internal/supervisorflows/closeout.go
      - internal/supervisorflows/closeout_test.go
      - internal/itaudit/manifests.go
    spec: |
      1. internal/closeout/gate.go: serialize AcceptanceStatus, AcceptanceHeadSHA, AcceptanceRound
         in closeout.Data.
      2. internal/hubcloseout/merge.go: add AcceptanceRequired bool and Acceptance *acceptance.State
         to MergeRequest; enforce acceptance.CheckMergeGate inside CheckMerge (before any forge
         HTTP or gh call).
      3. internal/hubserver:
         - Add SetMetadata to BeadWriter interface (already implemented by *doltbeads.Client;
           add to fakeactions_test.go).
         - Add optional AcceptanceResolver to Options (defaulting to mode="required", max_rounds=2).
         - In handlePRMerge ONLY (NOT the shared `mergeRequest` helper used by `handlePRCloseout`,
           so `POST /prs/{number}/closeout` still archives OpenSpec and merges `origin/main` before
           acceptance runs): for epic/<id> PRs whose epic carries openspec_change and acceptance
           mode=="required", populate MergeRequest.AcceptanceRequired + Acceptance (fail closed if
           tracker unreadable) and return HTTP 409 "acceptance-blocked" + AuditDenied when blocked.
         - Add `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive` (acceptance_waive.go),
           enforced RoleAdmin-only in auth.go (`humanOnlyRoute` -> 403 + AuditDenied for
           RoleSupervisor/RoleWorker), writing head_sha-pinned waiver to epic metadata
           `acceptance_json` and recording `epic.acceptance.waive` in hub_action_audit.
         - Register route in internal/itaudit/manifests.go (`AuthAdmin`, initially unit-only,
           upgraded to `it:IT-HUB-10` in `openspec-sync-and-tier1-backfill`).
      4. internal/supervisorflows/closeout.go: add WakeAcceptanceEscalated = "epic-acceptance-escalated"
         to CloseoutFlow.LevelKinds() and acceptance fields on CloseoutEpic; route CloseoutPROpen,
         CloseoutAcceptanceRunning, CloseoutAcceptanceRemediating, and CloseoutAcceptanceEscalated
         into epicPR inside CloseoutFlow.step() (emitting WakeAcceptanceEscalated on escalated
         status even when no PR is open yet); in drivePR (after archiveEpicBranch and syncBranch),
         refuse forge.MergePR while acceptance is unsatisfied for pr.HeadSHA.
    acceptance_tests: |
      `mise run go:test:race` (`./internal/closeout/... ./internal/hubcloseout/...
      ./internal/hubserver/... ./internal/hubforge/... ./internal/supervisorflows/...`) and
      `mise run go:it:audit` pass:
      - Epic PR merge without head_sha pass/waiver returns HTTP 409 "acceptance-blocked" before
        any forge HTTP call.
      - RoleSupervisor and RoleWorker receive HTTP 403 on `/acceptance/waive`; RoleAdmin succeeds
        and unblocks merge strictly for the waived head_sha (stale SHA still returns 409).
      - CloseoutFlow archives and merges origin/main before waiting on acceptance, never merges
        unsatisfied epic PRs, and emits WakeAcceptanceEscalated on escalated status.

  - id: hub-acceptance-dispatch-and-wiring
    title: Dispatch acceptance leases in hubdispatch, process reports/remediations, and wire hubcmd
    owner: senior-engineer
    depends_on:
      - closeout-merge-gate-and-waive-api
    files:
      - internal/hubdispatch/dispatcher.go
      - internal/hubdispatch/leases.go
      - internal/hubdispatch/acceptance.go
      - internal/hubdispatch/acceptance_test.go
      - internal/hubcloseout/runner.go
      - internal/hubcloseout/runner_test.go
      - internal/hubsupervisor/closeout_adapter.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/supervisor_config.go
    spec: |
      1. internal/hubdispatch:
         - Add AcceptanceHooks on Options (EpicBranchTip, ResolveAcceptance, NeverUnattended,
           EmitWake) so dispatchRepoLocked identifies finished epic drains carrying openspec_change
           whose origin/epic/<id> tipSHA NeedsRun(tipSHA), writes status="running"/head_sha=tipSHA
           into metadata.acceptance_json, and leases the epic bead with Workflow="acceptance",
           TargetBranch="epic/"+epicID, DrainEpic=epicID (zero proto changes).
         - On acceptance lease expiry, abort, or ack refusal (`takeBackLocked`), reset
           `status="running"` back to `status="pending"` in `metadata.acceptance_json` so dropped
           acceptance leases are cleanly re-dispatched rather than stuck.
         - In LeaseReport: when l.Workflow == events.WorkflowAcceptance, validate and evaluate
           report via internal/acceptance.Evaluate, persist acceptance_json via doltbeads.SetMetadata,
           atomically file deduplicated remediation child beads via doltbeads.Client.Create with
           Parent=epicID (embedding `acceptance-dedup:` in Description and deduplicating against
           existing children's Descriptions) on ActionRemediate, emit SupervisorWake
           ("epic-acceptance-escalated") on ActionEscalate, release epic bead back to open, and
           wake dispatcher.
      2. internal/hubcloseout/runner.go: keep finished openspec_change epics open while acceptance
         is unsatisfied and project acceptance stage/head_sha/round on hub_drains.
      3. internal/hubsupervisor/closeout_adapter.go (from lotan-3f9v): update
         ServerCloseoutSource.Epics to enumerate CloseoutAcceptanceRunning,
         CloseoutAcceptanceRemediating, and CloseoutAcceptanceEscalated alongside pr-open,
         awaiting-release-pr, and release-failed, and populate CloseoutEpic acceptance fields from
         epic bead metadata and resolved [acceptance] config.
      4. internal/hubcmd: add optional per-repo `[repos.<name>.acceptance]` overrides in
         supervisor_config.go (defaulting to mode="required", max_remediation_rounds=2) and wire
         AcceptanceHooks, AcceptanceResolver, and WakeSink in supervisor_wire.go and hubcmd.go.
    acceptance_tests: |
      `mise run go:test:race` (`./internal/hubdispatch/... ./internal/hubcloseout/...
      ./internal/hubsupervisor/... ./internal/hubcmd/...`) passes:
      - Finished openspec_change epic dispatches a single Workflow="acceptance" lease pinned to tipSHA.
      - Valid pass report persists status="passed" pinned to tipSHA and releases epic to open.
      - Valid fail report within round cap files deduplicated child remediation beads under the epic;
        guardrail hit or cap exhaustion escalates without creating child beads and emits a wake.
      - Malformed/missing/wrong-SHA worker report fails closed to escalated.

  - id: scheduler-acceptance-and-waive-cli
    title: Wire acceptance workflow in scheduler/hub-worker/config and add lotan supervisor epic waive CLI
    owner: senior-engineer
    depends_on:
      - closeout-merge-gate-and-waive-api
    files:
      - internal/config/types.go
      - internal/prompts/prompts.go
      - internal/prompts/prompts_test.go
      - internal/worker/worker.go
      - internal/worker/worker_test.go
      - internal/cli/worker_cmd.go
      - internal/scheduler/scheduler.go
      - internal/scheduler/tick.go
      - internal/scheduler/completion.go
      - internal/scheduler/reap.go
      - internal/scheduler/deadworkers.go
      - internal/scheduler/revive.go
      - internal/scheduler/hub_worker.go
      - internal/scheduler/spawnpane.go
      - internal/scheduler/paneorchestrator.go
      - internal/scheduler/panemodel.go
      - internal/scheduler/spawn.go
      - internal/scheduler/epicclose.go
      - internal/scheduler/epiccloseout.go
      - internal/scheduler/acceptance.go
      - internal/scheduler/acceptance_test.go
      - internal/cli/supervisor_cmd.go
      - internal/cli/supervisor_server_actions.go
      - internal/cli/supervisor_epic_waive.go
      - internal/cli/supervisor_epic_waive_test.go
      - internal/cli/supervisor_closeout_adapter.go
    spec: |
      1. internal/config/types.go & internal/prompts: add optional local-only
         `[worker] acceptance_command` (enterprise.go's default-deny committableKeys already
         refuses committed worker.acceptance_command automatically), AcceptanceGrantsSentence
         (included in InjectedPrompts()), and RequireAcceptanceCommand() (falling back to
         RequireWorkerCommand() when unset); feed AcceptanceCommand into worker prompt fingerprint.
      2. internal/worker/worker.go & internal/cli/worker_cmd.go: add `lotan worker` flags and env
         exports for LOTAN_WORKFLOW, LOTAN_ACCEPTANCE_HEAD_SHA, and LOTAN_ACCEPTANCE_OUTPUT so
         wrapAgentArgv passes them through scrubbed [worker.env_policy] into the spawned agent pane.
      3. internal/scheduler (hub_worker, spawnpane, paneorchestrator, panemodel, spawn, scheduler,
         tick, completion, reap, deadworkers, revive):
         - Accept events.WorkflowAcceptance in leaseWorkflow.
         - Spawn acceptance pane in detached worktree off origin/epic/<id>, resolving
           LOTAN_ACCEPTANCE_HEAD_SHA from origin/epic/<id> and exporting LOTAN_WORKFLOW=acceptance
           and LOTAN_ACCEPTANCE_OUTPUT (<runDir>/acceptance-report.json) via wrapAgentArgv.
         - Treat exited WorkflowAcceptance runs as completed in completion.go, deadworkers.go,
           revive.go, and reap.go (exempt from bead-close checks, reap.require_pr_merged, and
           dead-worker BeadAttemptFailed tallies).
         - Capture <runDir>/acceptance-report.json (capped at 64 KiB) BEFORE reap/archiveRun moves
           <runDir> into archive/ (reap runs before Phase 11 HubWorker.reconcile in tick.go),
           feeding both standalone completeAcceptance and HubWorker's LeaseReport.Reason
           ("acceptance-report-v1:<json>"); refuse direct worker SetMetadata writes containing
           acceptance_json while holding an acceptance lease.
      4. Standalone scheduler (acceptance.go, epicclose.go, epiccloseout.go):
         - Gate finished openspec_change epics in holdForCloseout when [acceptance] mode=="required".
         - Enqueue and spawn isolated acceptance run (dispatchAcceptance), evaluate the captured
           acceptance-report.json on completion, persist acceptance_json via Beads.SetMetadata,
           file deduplicated remediation children via beads.Creator (embedding `acceptance-dedup:`
           in Description), and hold/alert on escalation.
      5. CLI waiver (`lotan supervisor epic waive`):
         - Hub mode: `--hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID` calling
           `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`.
         - Standalone local mode: `--local --head-sha SHA --reason TEXT [--json] EPIC_ID`
           updating local bead metadata `acceptance_json` and journalling `epic.acceptance_waived`.
         - Wire acceptance fields in standalone internal/cli/supervisor_closeout_adapter.go.
    acceptance_tests: |
      `mise run go:test:race` (`./internal/config/... ./internal/prompts/...
      ./internal/scheduler/... ./internal/cli/...`) passes:
      - Hub-worker accepts Workflow="acceptance" leases, launches isolated read-only pane,
        transports bounded JSON report in LeaseReport.Reason, and blocks direct worker
        acceptance_json writes.
      - Standalone scheduler holds epic closeout until acceptance passes/waives, files child
        remediation beads within round cap, and escalates/alerts on exhaustion or guardrail hit.
      - `lotan supervisor epic waive` works in both hub and `--local` modes.

  - id: openspec-sync-and-tier1-backfill
    title: Sync canonical OpenSpec deltas, enable lotan [spec_tests], add Tier-1 journeys and CI gate
    owner: mid-engineer
    depends_on:
      - scope-integrity-assets
      - hub-acceptance-dispatch-and-wiring
      - scheduler-acceptance-and-waive-cli
    files:
      - openspec/specs/lotan/admission/spec.md
      - openspec/specs/lotan/cli/spec.md
      - openspec/specs/lotan/configuration/spec.md
      - openspec/specs/lotan/payload/spec.md
      - openspec/specs/lotan/supervisor-server-actions/spec.md
      - openspec/specs/lotan/testing/spec.md
      - .agents/lifecycle.toml
      - .agents/lotan.toml
      - .agents/spec-waivers.toml
      - internal/itest/seam_hub_test.go
      - internal/itest/seam_conductor_test.go
      - internal/itest/seam_isolation_test.go
      - internal/itaudit/manifests.go
      - .github/workflows/ci.yml
      - docs/testing.md
    spec: |
      1. Sync all 6 OpenSpec deltas from openspec/changes/epic-acceptance-and-scope-integrity/specs/
         into canonical openspec/specs/lotan/*/spec.md so openspecarchive succeeds cleanly.
      2. Enable `[acceptance]` and `[spec_tests]` in `.agents/lifecycle.toml` (`enabled = true`,
         `spec_glob = "openspec/specs/lotan/*/spec.md"`, `test_globs = ["internal/itest/**/*_test.go"]`,
         `run_command = "mise run go:test:it"`, `coverage_mode = "diff"`, `require_every_spec = true`,
         `waiver_file = ".agents/spec-waivers.toml"`). Add `.lotan/workflows/lotan-epic-acceptance.md`
         and `.beads/formulas/lotan-epic-acceptance.formula.toml` to `.agents/lotan.toml`
         `[prompts] worker`.
      3. Create `.agents/spec-waivers.toml` waiving:
         - the 21 external-repo requirements in `openspec/specs/lotan/dashboard/spec.md`
           (citing `tehomio/tevel` Grafana Terraform stack), and
         - the 2 `MODIFIED` workflow-definition requirements in `openspec/specs/lotan/testing/spec.md`
           (`CI and nightly workflows gate PRs on Tier-1 race runs and audit` and
           `Agent workflows enforce freshness and active retirement of integration tests`),
           citing GitHub Actions CI + `lotan skill eval` per `docs/testing.md` (no fake prose/YAML
           Go ITs), so every ADDED and MODIFIED requirement across all 6 delta specs is either
           bound to an explicit SpecRef in `IT-HUB-10`/`IT-COND-07`/`IT-COND-08`/`IT-ISO-06` or
           explicitly waived.
      4. Add 4 cohesive Tier-1 journeys (total 40 scenarios, inside 25-45 target, zero time.Sleep):
         - `IT-HUB-10` (seam_hub_test.go): epic acceptance dispatch, gap remediation, guardrail
           escalation, 409 merge refusal, RoleAdmin waiver + RoleSupervisor 403 + audit trail.
         - `IT-COND-07` (seam_conductor_test.go): standalone epic acceptance + local waiver +
           journal event folding (`journal/spec.md`) + `lotan spec check` bidirectional diff/all/
           require-every-spec/dangling/drift checks (`cli/spec.md`, `configuration/spec.md`,
           `testing/spec.md`).
         - `IT-COND-08` (seam_conductor_test.go): `lotan bench` offline lifecycle (`bench/spec.md`)
           + GitHub forge adapter & review-comment feedback loop (`forge/spec.md`).
         - `IT-ISO-06` (seam_isolation_test.go): embedded payload install/verify/update, overlays,
           skill-test-path exclusion, and `lotan-epic-acceptance` bundling (`payload/spec.md`).
      5. Upgrade `Commands["spec"]` -> `"it:IT-COND-07"` and waiver route -> `"it:IT-HUB-10"` in
         `internal/itaudit/manifests.go`.
      6. Add `mise exec -- go run ./cmd/lotan spec check --diff-base "origin/${GITHUB_BASE_REF}"`
         in `.github/workflows/ci.yml` `go-lint` job (after `go:generate` / `go:lint`) and
         document `[spec_tests]`, `@spec-ref:`, `@spec-waiver:`, and `lotan spec check` in
         `docs/testing.md`.
    acceptance_tests: |
      - `mise run go:generate && mise run go:test:race` passes.
      - `mise run go:test:it` passes (40 Tier-1 scenarios, within 60s PR CI budget).
      - `LOTAN_ITAUDIT_DIFF_BASE=origin/main mise run go:it:audit` exits 0 with zero warnings.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits 0
        (zero uncovered diff requirements, zero capability specs at 0%).
      - `mise run go:lint && mise run go:adapters:check && mise run go:skills:lint &&
        mise run go:personas:lint && mise run repo:lint` all pass.
consolidation_docs:
  - openspec/specs/lotan/README.md
requires_deploy: false
```
