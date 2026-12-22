# Tasks: Thin-Mode Supervisor Active LLM Unblocker & Judge (`supervisor-llm-unblocker-judge`)

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and its relevant linters/UI/skill gates) with only its `depends_on` merged.

```yaml
packages:
  # ==================== WAVE 1 (4 parallel, 100% file-disjoint) ====================
  - id: pkg-proto-contract
    title: Add PaneTail, RunEvents, triage metadata, and override fields to Hub protos
    owner: junior-engineer
    depends_on: []
    files:
      - proto/lotan/hub/v1/hub.proto
      - proto/lotan/hub/v1/http.proto
    spec: |
      Add to proto/lotan/hub/v1/hub.proto:
      - Request oneof: PaneTailRequest pane_tail = 18; RunEventsRequest run_events = 19;
      - Reply oneof: PaneTailResponse pane_tail = 19; RunEventsResponse run_events = 20;
      - Messages PaneTailRequest, PaneTailResponse, RunEventsRequest, RunEventView, RunEventsResponse.
      - SupervisorEscalation: update disposition=16 comment ("needs_decision"|"parked"|"triaging");
        add triage_delivered_at=20, triage_deadline_at=21, triage_extended=22.
      Add to proto/lotan/hub/v1/http.proto:
      - SupervisorInfo: triaging_escalations = 18; update open_escalations=16 comment.
      - LeaseAbortRequest: override = 2.
      - ClearExhaustedHTTPRequest (run_id=1, reason=2, override=3) and
        KillPaneHTTPRequest (run_id=1, pane_id=2, reason=3, override=4).
      Run `mise run go:generate` and `mise run repo:lint` (buf lint); never commit generated *.pb.go.
    acceptance_tests: |
      `mise run repo:lint` (buf lint) and `mise run go:generate && mise run go:test` pass with zero wire collisions.

  - id: pkg-hubstore-budgets
    title: Add hubstore migration v5 (hub_supervisor_budgets) and rolling-window CRUD
    owner: junior-engineer
    depends_on: []
    files:
      - internal/hubstore/migrations.go
      - internal/hubstore/supervisor_state.go
      - internal/hubstore/store_test.go
    spec: |
      Append idempotent migration version 5 to internal/hubstore/migrations.go creating
      hub_supervisor_budgets (shared SQLite+Postgres DDL with `scope_key TEXT NOT NULL` and
      nullable `hub_repo_id TEXT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE`
      so standalone clients use `scope_key="client:<id>"` + SQL NULL while hub repos cascade)
      plus idx_hub_supervisor_budgets_window(scope_key, action, target_key, created_at) and
      partial idx_hub_supervisor_budgets_dedup(scope_key, dedup_key) WHERE dedup_key <> ''.
      (If another migration claims v5 on main before merge, rebase cleanly to max(version)+1.)
      Add BudgetAction* constants (fix_bead, clear_exhausted, kill_pane, lease_abort),
      BudgetEntry struct (ScopeKey, optional HubRepoID, ...), and SupervisorStateStore methods
      (RecordSupervisorBudget, CountSupervisorBudgetSince, FindActiveBudgetByDedup,
      PruneSupervisorBudgetsBefore) in internal/hubstore/supervisor_state.go; add
      hub_supervisor_budgets to store_test.go cleanup.
    acceptance_tests: |
      store_test.go verifies v4->v5 upgrade, hub-repo and standalone (NULL hub_repo_id) rows,
      rolling 24h CountSupervisorBudgetSince boundary, FindActiveBudgetByDedup hit/miss/window,
      PruneSupervisorBudgetsBefore, and ON DELETE CASCADE on DeleteRepo.

  - id: pkg-doltbeads-read
    title: Add doltbeads Client.List and Client.Comments read methods
    owner: junior-engineer
    depends_on: []
    files:
      - internal/doltbeads/queries.go
      - internal/doltbeads/client.go
      - internal/doltbeads/client_test.go
    spec: |
      Add Comment struct and ListFilter struct in internal/doltbeads/client.go.
      Implement Client.Comments(beadID) querying comments(id, issue_id, author, text, created_at)
      ordered by created_at, id (returning beads.ErrNotFound when the issue does not exist).
      Implement Client.List(filter) with optional Statuses (default unfinished; ["all"] all),
      Label, IssueType, Parent, Query (case-insensitive substring), and Limit (default 100, max 500),
      always excluding ephemeral wisps and hydrating labels/deps via fetchRecords(..., listShape).
    acceptance_tests: |
      client_test.go covers Comments ordering/empty/not-found and List filtering by status, label,
      type, parent, query, limit clamping, and ephemeral exclusion.

  - id: pkg-config-triage-mcp-budgets
    title: Add local [supervisor.runtime] triage/MCP config and server [supervisor.budgets] config
    owner: mid-engineer
    depends_on: []
    files:
      - internal/config/supervisor.go
      - internal/config/supervisor_test.go
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/supervisor_config_test.go
    spec: |
      In internal/config/supervisor.go:
      - Add SupervisorMCPServer struct (Name, Type, Command, Args, URL, Env, EnvFrom, HeadersFrom).
      - Add to SupervisorRuntime: TriageTimeoutSeconds (default 240, 0..3600),
        QuestionTriageTimeoutSeconds (default 240, -1..3600), TriageMaxQueueWaitSeconds
        (default 600, 60..3600), TriageExtendSeconds (default 180, 30..1800),
        MCPServers ([]SupervisorMCPServer).
      - Validate bounds, unique valid MCP server names, URLs without userinfo (never echoing
        values), and env_from/headers_from identifier regex; keep local-only (refused in committed layer).
      In internal/hubcmd/supervisor_config.go:
      - Add SupervisorBudgets (MaxFixBeadsPer24h=3, MaxClearExhaustedPer24h=1,
        MaxKillPanePer24h=1, MaxLeaseAbortPer24h=1) parsed from [supervisor.budgets] in
        --supervisor-config with strict bounds validation.
    acceptance_tests: |
      Unit tests verify defaults, layering, out-of-bounds refusals naming keys without echoing values,
      and committed-layer refusal for [supervisor.runtime] triage/MCP keys.

  # ==================== WAVE 2 (3 parallel, 100% file-disjoint) ====================
  - id: pkg-worker-telemetry-relay
    title: Implement worker-side PaneTail and RunEvents Connect relays with secret scrubbing
    owner: mid-engineer
    depends_on:
      - pkg-proto-contract
    files:
      - internal/hubclient/actions.go
      - internal/hubclient/dispatch.go
      - internal/hubclient/hubclient_test.go
    spec: |
      Add Actions.PaneTail(ctx, runID, lines) (reads ScreenReader under 2s timeout, tails 1..500
      lines default 120, applies term.ScrubTerminalText(redact.Secrets(...)), caps UTF-8 safely at
      32 KiB with Truncated flag) and Actions.RunEvents(runID, limit) (checks os.Stat(path) BEFORE
      calling journal.Read because journal.Read returns (nil, nil) on missing files, returning
      ERROR_CODE_NOT_FOUND when os.ErrNotExist; then tails 1..200 events default 50, scrubs
      Data JSON/Actor/Event with redact.Secrets, caps at 64 KiB with Truncated flag). Wire
      Request_PaneTail and Request_RunEvents in hubclient/dispatch.go.
    acceptance_tests: |
      hubclient_test.go verifies PaneTail & RunEvents round-trips, line/byte truncation flags,
      secret redaction (Bearer, hvs., sk-, PEM, URL userinfo), and NOT_FOUND/REFUSED/UNAVAILABLE errors.

  - id: pkg-hubserver-read-govern-push
    title: Implement Hub read/inspect routes, scoped discovery, 24h budgets, dedup, scrubbing, and question push
    owner: senior-engineer
    depends_on:
      - pkg-proto-contract
      - pkg-hubstore-budgets
      - pkg-doltbeads-read
      - pkg-config-triage-mcp-budgets
    files:
      - internal/hubserver/auth.go
      - internal/hubserver/http.go
      - internal/hubserver/audit.go
      - internal/hubserver/registry.go
      - internal/hubserver/service.go
      - internal/hubserver/supervisor_relay.go
      - internal/hubserver/api.go
      - internal/hubserver/dispatch_api.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubsupervisor/unblock_adapter.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/hubcmd.go
      - internal/itaudit/manifests.go
      - internal/hubserver/server_test.go
      - internal/hubserver/tokens_test.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/hubserver/dispatch_api_test.go
      - internal/hubserver/supervisor_relay_test.go
      - internal/hubsupervisor/adapters_flow_test.go
    spec: |
      1. Scoped RoleSupervisor discovery: admit GET /api/v1/repos and GET /api/v1/clients in
         supervisorAdmitted; filter handleHubRepoList and handleClients to p.AllowsRepo(...).
         Update tokens_test.go to verify 200 filtered to allowed repo only.
      2. Add read routes in http.go + register in itaudit/manifests.go (initial unit-only coverage);
         define optional BeadReader interface ({List, Comments}, implemented by *doltbeads.Client)
         in supervisor_actions.go so existing BeadWriter test fakes stay unchanged:
         - GET /api/v1/repos/{repoId}/beads (handleBeadList)
         - GET /api/v1/repos/{repoId}/beads/{beadId} (handleBeadShow with Comments + redact.Secrets)
         - GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail (handlePaneTail)
         - GET /api/v1/clients/{clientId}/runs/{runId}/events (handleRunEvents)
      3. Budgets, dedup & guardrails:
         - Wire Budgets, Guardrails, GuardrailsForRepo on hubserver.Options & hubcmd/supervisor_wire.go.
         - Fail closed (503 unavailable) on governed routes when Store == nil; update
           TestSupervisorActionRoutesRelay in server_test.go to pass openTestStore(t) and add
           a nil-store 503 test.
         - Wrap handleHubDrainAdd with guardrail refusal (409 guardrail-blocked on needs-spec/
           needs-human/never_unattended) + hub_action_audit; audit standalone handleDrainAdd.
         - Wrap handleClearExhausted, handleKillPane, handleLeaseAbort with repo check,
           hub_supervisor_budgets 24h cap (scope_key=hubRepoID or "client:"+clientId with NULL
           hub_repo_id for standalone clients -> 409 budget-exceeded), RoleAdmin override (403
           for RoleSupervisor), and hub_action_audit.
         - Extend handleBeadCreate with dedupKey (stamps dedup:<key>, checks open beads + active
           budget link -> 409 duplicate-fix-bead {existingBeadId}), fixesBead (24h fix_bead cap 3),
           override, and auto-drain guardrail (409 guardrail-blocked).
         - Add budget-store interface & Budgets config field on hubsupervisor.HubActionRelay
           (wired in hubcmd/supervisor_wire.go) sharing clear_exhausted & kill_pane 24h budgets
           with UnblockFlow.
      4. Secret scrubbing: apply redact.Secrets in audit.go (Reason + DetailJSON) and all
         bead/drain/answer/action/relay handlers.
      5. Triaging counts & immediate question push:
         - In registry.go supervisorInfoLocked: exclude "triaging" from OpenEscalations; populate
           TriagingEscalations.
         - In registry.go SetState + service.go handle(ConnectRequest_State) + supervisor_relay.go:
           diff newly appearing Fleet.Questions and asynchronously push SupervisorWake
           (flow="question", kind="worker-question", severity="actionable") via a repo-scoped
           SendSupervisorWakeForRepo(ctx, repoName, wake) helper so both hub-managed and
           standalone clients strictly enforce p.AllowsRepo(repoName) and fail closed.
    acceptance_tests: |
      All updated unit suites (server_test, tokens_test, supervisor_actions_test, dispatch_api_test,
      supervisor_relay_test, adapters_flow_test) and `mise run go:it:audit` pass.

  - id: pkg-supervisorrun-triage-mcp
    title: Implement two-phase triaging SLA, headless question triage, and ACP mcpServers
    owner: senior-engineer
    depends_on:
      - pkg-proto-contract
      - pkg-config-triage-mcp-budgets
    files:
      - internal/supervisorrun/state.go
      - internal/supervisorrun/escalations.go
      - internal/supervisorrun/prompt_panes.go
      - internal/supervisorrun/question_triage.go
      - internal/supervisorrun/runner.go
      - internal/supervisorrun/hub_bridge.go
      - internal/supervisorrun/agy_acp.go
      - internal/supervisorrun/escalations_test.go
      - internal/supervisorrun/prompt_panes_test.go
      - internal/supervisorrun/question_triage_test.go
      - internal/supervisorrun/runner_test.go
      - internal/supervisorrun/agy_acp_test.go
    spec: |
      1. Add EscalationDispositionTriaging="triaging" and TriageDeliveredAt/TriageDeadlineAt/
         TriageExtended to EscalationRecord; EffectiveDisposition/IsTriaging/NeedsDecision/
         ActiveEscalations exclude triaging; update DefaultBootstrap in runner.go to separate
         e.IsTriaging() from NeedsDecision().
      2. Seed judgeable server wakes (non-transient-exhaustion, epic-wedged, branch-reset-exhausted,
         deploy-failed, blocked-run) as "triaging" with queue-starvation backstop deadline (600s);
         stamp TriageDeliveredAt & delivery-anchored deadline (240s) on flushWakes delivery;
         fail open to "needs_decision" on prompt failure, harness down, or deadline expiry.
      3. Add ExtendTriage (1x +180s for escalation or question; ErrTriageAlreadyExtended on 2nd call),
         Update --escalate promoting triaging -> needs_decision, and redact.Secrets in
         EscalationFields.scrubbed() & Park().
      4. Decouple question triage from PromptLauncher: run 15s reconciler unconditionally; handle
         pushed flow="question", kind="worker-question" immediately in onServerWake; when
         Launcher==nil, never create PromptFileDir or spawn mux panes, fail open to a
         needs_decision EscalationRecord (SuggestedAction="reply"), and auto-resolve once
         answered. Update TestNilPromptLauncherDisablesPromptPanes in prompt_panes_test.go
         accordingly (polling disabled only when Questions==nil or QuestionTriageTimeout<0 &&
         Launcher==nil).
      5. Wire TriageDeliveredAt/DeadlineAt/Extended in hub_bridge.go escalationProto.
      6. Pass configured MCPServers (resolving env_from/headers_from and registering secret values
         in stderrRing.secrets) into AgyACPDriver session/new.
    acceptance_tests: |
      Unit tests cover triaging seed->delivery->extend(1x/2nd-fail)->timeout fail-open,
      queue-starvation backstop, headless question push+triage+escalate+auto-resolve, secret
      redaction in escalations, and AgyACPDriver session/new mcpServers + stderr redaction.

  # ==================== WAVE 3 (2 parallel, 100% file-disjoint) ====================
  - id: pkg-cli-supervisor-verbs
    title: Add thin supervisor CLI read-only, governed action, and triage verbs
    owner: mid-engineer
    depends_on:
      - pkg-hubserver-read-govern-push
      - pkg-supervisorrun-triage-mcp
    files:
      - internal/cli/supervisor_cmd.go
      - internal/cli/supervisor_server_actions.go
      - internal/cli/supervisor_escalation_cmd.go
      - internal/cli/supervisor_triage_cmd.go
      - internal/cli/supervisor_run_cmd.go
      - internal/cli/supervisor_cmd_test.go
      - internal/cli/supervisor_server_actions_test.go
      - internal/cli/supervisor_escalation_cmd_test.go
      - internal/cli/supervisor_triage_cmd_test.go
    spec: |
      Add CLI verbs (all supporting --json, text scrubbed via term.ScrubTerminalText, exit 0/1/2):
      - Read-only: supervisor fleet, repos, drains, leases, bead list, bead show, run pane, run logs
        (dispatch `run pane|logs` before runSupervisorRun without breaking `supervisor run [--id ID]`).
      - Governed mutating: supervisor drain add, clear-exhausted, kill-pane, lease abort;
        extend `bead create` with --dedup-key, --fixes-bead, --override.
        Do NOT duplicate `unblock`, `bead close` (lotan-6u2ms), or `vault probe|status|seed` (PR #540).
      - Local triage/escalation: supervisor triage extend [--json] ID (lotan.supervisor.triage/v1);
        add `--disposition triaging` to `escalation list` and `--escalate` to `escalation update`.
      - Wire new [supervisor.runtime] triage timeouts and mcp_servers in supervisor_run_cmd.go.
    acceptance_tests: |
      CLI tests verify every new verb's flags, HTTP paths/bodies, 409 error handling (budget-exceeded,
      guardrail-blocked, duplicate-fix-bead), 501 unsupported hint, `supervisor run` compatibility,
      and `triage extend` 1x/refuse-2nd behavior.

  - id: pkg-hubui-triaging
    title: Hide triaging escalations from Hub UI operator attention badges and add quiet Triaging section
    owner: ux-designer
    depends_on:
      - pkg-proto-contract
      - pkg-hubserver-read-govern-push
    files:
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/hub.ts
      - internal/hubui/web/src/screens/Supervisors.tsx
      - internal/hubui/web/test/supervisors.test.tsx
      - internal/hubui/web/test/hub.test.ts
    spec: |
      Update types.ts (SupervisorEscalationDisposition += "triaging", triageDeliveredAt/DeadlineAt/
      Extended, SupervisorInfo.triagingEscalations) and hub.ts (isEscalationTriaging,
      isEscalationNeedsDecision). Update Supervisors.tsx so needsDecision strictly excludes
      "triaging" (never counted in attention badges, header warn pills, or Needs Decision panel),
      and render a quiet, collapsible secondary "Triaging" diagnostic section (neutral tone,
      deadline & extended state) below Parked.
      Run `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` (WCAG 2.2 AA).
    acceptance_tests: |
      Vitest confirms triaging escalations do not increment needsDecision counts/badges and appear
      in the quiet secondary Triaging section; `mise run hubui:verify` passes with 0 WCAG/console errors.

  # ==================== WAVE 4 (2 parallel, 100% file-disjoint) ====================
  - id: pkg-supervisor-skills-and-evals
    title: Update all 6 supervisor skills for pre-thin-shell parity and run mandatory live skill evals
    owner: mid-engineer
    depends_on:
      - pkg-cli-supervisor-verbs
    files:
      - .lotan/skills/lotan-supervisor.md
      - .lotan/skills/lotan-supervisor/
      - .lotan/skills/lotan-supervisor-unblock.md
      - .lotan/skills/lotan-supervisor-unblock/
      - .lotan/skills/lotan-supervisor-deploy.md
      - .lotan/skills/lotan-supervisor-deploy/
      - .lotan/skills/lotan-supervisor-closeout.md
      - .lotan/skills/lotan-supervisor-closeout/
      - .lotan/skills/lotan-supervisor-alerts.md
      - .lotan/skills/lotan-supervisor-alerts/
      - .lotan/skills/lotan-supervisor-vault.md
      - .lotan/skills/lotan-supervisor-vault/
      - .agents/skills/
    spec: |
      Update all 6 supervisor skills and their evals/tests to restore full pre-thin-shell operational
      parity: isolated capable-tier read-only diagnostic subagent (evidence-only, local read-only
      tools + Hub read verbs + ACP MCPs, no mutating verbs, no secret values), 3-way LLM judge
      (auto-answer/unblock vs deduped+drained bug fix bead + --dep blocks + park vs verified
      human-only escalation), triaging SLA & 1x `triage extend`, governed server action verbs,
      and clean PR #540 Vault coordination. Remove stale local `hc read` / `lotan --repo` /
      `lotan supervisor status` contradictions.
      Render adapters (`mise run go:adapters:render`), verify `mise run go:adapters:check` and
      `mise run go:skills:lint`, then run mandatory live evals:
      `lotan skill eval prepare --affected origin/main`,
      `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`,
      `lotan skill eval score --plan <dir> --json` (attach score report to bead/PR).
    acceptance_tests: |
      `mise run go:skills:lint`, `mise run go:adapters:check`, and live `lotan skill eval score` pass
      for all 6 affected skills with score report attached.

  - id: pkg-it-and-docs
    title: Add Tier-1 IT-HUB-20 and IT-SUP-14, extend IT-LIVE-04, seal manifests, and update docs
    owner: senior-engineer
    depends_on:
      - pkg-worker-telemetry-relay
      - pkg-cli-supervisor-verbs
      - pkg-hubui-triaging
    files:
      - internal/itest/seam_hub_test.go
      - internal/itest/seam_hub_dolt_test.go
      - internal/itest/seam_supervisor_test.go
      - internal/itest/shims_test.go
      - internal/itest/live/seam_postgres_live_test.go
      - internal/itaudit/manifests.go
      - docs/scheduler-web.md
      - docs/scheduler-drains.md
      - .agents/docs/reference/scheduler-cli.md
    spec: |
      1. Extend DoltServer in seam_hub_dolt_test.go to serve Client.List, Client.Comments, and
         Client.Create (issue_prefix config lookup, INSERT issues/dependencies), and add IT-HUB-20
         in seam_hub_test.go registered via itest.Register (zero time.Sleep, bound per design.md).
      2. Extend the agy shim in shims_test.go to capture session/new mcpServers, and add IT-SUP-14
         in seam_supervisor_test.go driving compiled `lotan supervisor run` + `lotan-server` +
         `agy` shim (headless triaging, `triage extend` 1x/refuse-2nd, short-timeout fail-open,
         `escalation update --escalate`, Hub-pushed headless question, mcpServers + stderr
         redaction, committed-layer refusal exit 2).
      3. Extend IT-LIVE-04 (seam_postgres_live_test.go) for Postgres hub_supervisor_budgets CRUD
         (both hub-repo scoped and standalone NULL hub_repo_id) + ON DELETE CASCADE.
      4. Seal the 4 new HTTP routes in internal/itaudit/manifests.go to `it:IT-HUB-20`.
      5. Update docs/scheduler-web.md, docs/scheduler-drains.md, and
         .agents/docs/reference/scheduler-cli.md for new endpoints, budgets, triage lifecycle,
         MCP config, and CLI verbs.
    acceptance_tests: |
      `mise run go:generate`, `mise run go:lint`, `mise run go:test:race`, `mise run go:test:it`,
      `mise run go:it:audit`, `mise run go:context:lint`, and `mise run repo:lint` all pass.

consolidation_docs: []
requires_deploy: false
```
