# Tasks: Server-Backed Supervisor Actions (`server-backed-supervisor-actions`)

Parallel waves are strictly file-disjoint. Each package passes `mise run go:test` (or `hubui:test` / `go:skills:lint`) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Foundations (all parallel, zero dependencies) ----
  - id: hubstore-v2-supervisor-state
    title: Add hubstore migration v2 for RoleSupervisor, approvals, audit, release-train, counters, and vault leases
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubstore/migrations.go
      - internal/hubstore/store.go
      - internal/hubstore/supervisor_state.go
      - internal/hubstore/store_test.go
    spec: |
      Add migration v2 in internal/hubstore/migrations.go (SQLite + Postgres compatible):
      - Expand hub_tokens.role CHECK to ('worker', 'admin', 'supervisor'); add RoleSupervisor = "supervisor" constant.
      - Create tables: hub_approvals, hub_action_audit, hub_release_train, hub_reset_counters, hub_vault_leases (accessor only, never raw token).
      Add Store interface methods and sqlStore implementations in internal/hubstore/supervisor_state.go for:
      - Approvals: PutApproval, GetApproval, ListApprovals, ResolveApproval, WithdrawApproval
      - Audit: AppendAudit, ListAudit(AuditFilter)
      - ReleaseTrain: GetReleaseTrain, UpsertReleaseTrain
      - ResetCounters: GetCounter, IncrementCounter, ResetCounter
      - VaultLeases: PutVaultLease, MarkVaultLeaseRevoked, ListUnrevokedTerminalVaultLeases
    acceptance_tests: |
      Verify v1->v2 migration idempotency, RoleSupervisor token create/lookup, approval create/resolve/withdraw invariants (first decision wins), audit append/filter ordering, release-train upsert/read, counter increment, and vault lease accessor lifecycle.

  - id: proto-supervisor-actions
    title: Extend hub.proto with ResetBranch, LeaseVaultToken, and SupervisorWake
    owner: mid-engineer
    depends_on: []
    files:
      - proto/lotan/hub/v1/hub.proto
    spec: |
      Add strictly additive proto3 messages/fields to proto/lotan/hub/v1/hub.proto:
      - Request.reset_branch (field 17: ResetBranch{branch, base_ref, reason}) and Reply.reset_branch (field 18: ResetBranchResult{reset, head_sha}).
      - DispatchLease.vault_token (field 11: LeaseVaultToken{token, address, namespace, expires_at}).
      - SupervisorCommand.wake (field 6: SupervisorWake{flow, kind, hub_repo_id, target, summary, details_json}).
      Run `mise run go:generate` and `buf lint` (do not commit generated *.pb.go).
    acceptance_tests: |
      `mise run go:generate` and `mise run repo:lint` (buf lint) pass cleanly with zero breaking wire changes.

  - id: doltbeads-create-dep
    title: Add Create and AddDep transactional Dolt SQL writes to doltbeads
    owner: mid-engineer
    depends_on: []
    files:
      - internal/doltbeads/client.go
      - internal/doltbeads/queries.go
      - internal/doltbeads/client_test.go
    spec: |
      Add Create(CreateBeadRequest) (beads.Record, error) and AddDep(issueID, dependsOnID, depType string) error to doltbeads.Client.
      - Create generates a unique prefixed ID (<prefix>-<rand4>), inserts into issues, labels, and optional parent-child/blocks dependencies, runs sqlRecomputeBlocked, and commits via CALL DOLT_COMMIT('-Am', ...) in one SQL transaction.
      - AddDep validates both beads exist and depType is 'blocks' or 'parent-child', inserts idempotently, recomputes is_blocked, and commits via DOLT_COMMIT.
    acceptance_tests: |
      Extend internal/doltbeads/client_test.go using fakedriver_test.go to verify Create (with labels/parent/blockers), AddDep (blocks + parent-child + idempotent no-op + missing target ErrNotFound), and DOLT_COMMIT execution.

  - id: gonative-archive-blastradius
    title: Implement Go-native OpenSpec archive and blast-radius evaluators
    owner: junior-engineer
    depends_on: []
    files:
      - internal/openspecarchive/archive.go
      - internal/openspecarchive/archive_test.go
      - internal/blastradius/blastradius.go
      - internal/blastradius/blastradius_test.go
    spec: |
      - internal/openspecarchive: Archive(ctx, runner, worktreeDir, change, epic) verifies openspec/changes/<change>/ exists and delta specs are synced against openspec/specs/ (returning *ArchiveRefusal{Reason: "delta-spec-unsynced"} when unsynced), moves change to openspec/changes/archive/YYYY-MM-DD-<change>/, and commits with `git -c core.hooksPath=/dev/null`.
      - internal/blastradius: Evaluate(files []string, extraPatterns []string) supervisorflows.DeployBlastRadius matches repo-relative paths against trusted patterns (built-in high-risk defaults + extraPatterns), returning bounded Dangerous, Matches, and Callout without running any external script.
    acceptance_tests: |
      Temp git repo tests verifying synced archive succeeds and commits without running git hooks, unsynced delta returns ArchiveRefusal, and blast-radius flags dangerous paths while leaving safe paths non-dangerous.

  - id: releasetrain-gate
    title: Implement release-train capability gate classifier and state machine
    owner: junior-engineer
    depends_on: []
    files:
      - internal/releasetrain/gate.go
      - internal/releasetrain/gate_test.go
    spec: |
      Implement internal/releasetrain:
      - Mode constants: ModeAcceptingCapabilities = "accepting-capabilities", ModePatchOnly = "patch-only".
      - Classification enum: ClassPatchSafe, ClassCapability, ClassUnknown.
      - Classify(prTitle string, prLabels []string, beadType string, beadLabels []string) Classification: fail-closed (missing/unrecognized Conventional Commit prefix -> ClassUnknown; feat/feat!/!:/capability/breaking/feature -> ClassCapability; fix/hotfix/chore/docs/ci/refactor/test/build/perf without ! or capability/breaking label -> ClassPatchSafe).
      - IsMajorMinorZeroTag(tag string) bool: detects semver `.0` releases (vX.Y.0, X.Y.0, shachar/vX.Y.0).
      - AllowsMerge(mode Mode, releaseHold bool, c Classification) (bool, string).
    acceptance_tests: |
      Table-driven unit tests covering all Conventional Commit prefixes, breaking `!`, label overrides, unrecognized titles (fail-closed), `.0` vs patch tags, and manual release_hold.

  - id: build-pr-title-labels
    title: Align lotan-pull-request skill and release-mechanic persona with release-train labels
    owner: junior-engineer
    depends_on: []
    files:
      - .lotan/skills/lotan-pull-request.md
      - .lotan/personas/release-mechanic.md
    spec: |
      Update .lotan/skills/lotan-pull-request.md and .lotan/personas/release-mechanic.md so PR creation enforces Conventional Commit titles and automatically applies `--label capability` for `feat`/`feat!`/breaking PRs and `--label patch-only` for patch-safe PRs (`fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`).
    acceptance_tests: |
      `mise run go:skills:lint`, `mise run go:personas:lint`, and `mise run go:adapters:check` pass.

  # ---- Wave 2: Core Server Subsystems & Worker Protocol (parallel) ----
  - id: hubserver-role-supervisor-audit
    title: Add RoleSupervisor auth, token minting, and server-side audit helper
    owner: mid-engineer
    depends_on:
      - hubstore-v2-supervisor-state
      - proto-supervisor-actions
    files:
      - internal/hubserver/auth.go
      - internal/hubserver/auth_test.go
      - internal/hubserver/tokens.go
      - internal/hubserver/tokens_test.go
      - internal/hubserver/audit.go
      - internal/hubcmd/token_cmd.go
      - internal/hubcmd/token_cmd_test.go
    spec: |
      - Add RoleSupervisor = "supervisor" in internal/hubserver/auth.go and tokens.go.
      - Update grpcPrincipal (allow RoleSupervisor on SupervisorConnect; deny on Register/Connect) and requireAuth / route-level guards (allow RoleSupervisor on supervisor/repo action routes; deny 403 on /api/v1/tokens*, client forget, human-only approval/release-train-open endpoints).
      - Support `--role supervisor` in internal/hubcmd/token_cmd.go and --auth-config.
      - Add audit helper in internal/hubserver/audit.go recording actor role/name/token_id, repo, action, target, outcome, reason, detail into hub_action_audit.
    acceptance_tests: |
      Verify RoleSupervisor can connect on SupervisorConnect and call allowed HTTP routes, receives 403 on token admin and human-only endpoints, fails closed on unauthorized repos, and emits durable audit rows.

  - id: hubdispatch-host-routing-vault-broker
    title: Add host:<hostname> routing to hubdispatch and implement hubvault lease token broker
    owner: mid-engineer
    depends_on:
      - hubstore-v2-supervisor-state
      - proto-supervisor-actions
    files:
      - internal/hubvault/vault.go
      - internal/hubvault/vault_test.go
      - internal/hubdispatch/router.go
      - internal/hubdispatch/dispatcher.go
      - internal/hubdispatch/leases.go
      - internal/hubdispatch/dispatcher_test.go
    spec: |
      - internal/hubvault: pure-Go Vault client (using internal/netutil) for server self-renewal (lookup-self/renew-self) and per-lease token brokering (MintLeaseToken via /v1/auth/token/create returning raw token + accessor; RevokeAccessor via /v1/auth/token/revoke-accessor; SweepOrphanedAccessors). Raw tokens never logged or persisted.
      - internal/hubdispatch: add Worker.Host, LabelHost = "host:" in router.go (case-insensitive match alongside worker-tag:), and optional VaultBroker hook in Options. In leaseLocked, mint lease token if policy configured, store accessor in hub_vault_leases, attach LeaseVaultToken to DispatchLease. Revoke accessor on LeaseReport, AbortLease, ack refusal, and expiry sweep.
    acceptance_tests: |
      Test host:<hostname> routing (single, multiple, combined with worker-tag), Vault httptest mint/renew/revoke lifecycle, and confirmation that hub_vault_leases stores only accessors and revokes on every lease terminal path.

  - id: worker-reset-branch-vault-env
    title: Handle ResetBranch relay in hubclient and inject per-lease Vault token in worker runs
    owner: mid-engineer
    depends_on:
      - proto-supervisor-actions
    files:
      - internal/hubclient/actions.go
      - internal/hubclient/dispatch.go
      - internal/hubclient/hubclient_test.go
      - internal/scheduler/hub_worker.go
      - internal/scheduler/spawn.go
      - internal/scheduler/hub_worker_test.go
      - internal/worker/worker.go
    spec: |
      - internal/hubclient/actions.go & dispatch.go: add `case *hubpb.Request_ResetBranch:` in session.handle and implement ResetBranch handler performing clean branch reset to base_ref (refusing dirty/protected default branch) and returning ResetBranchResult{reset, head_sha}.
      - internal/scheduler/hub_worker.go, internal/scheduler/spawn.go & internal/worker/worker.go: accept DispatchLease.VaultToken, write an ephemeral 0600 Vault token file (cleaned up on run end/abort) and pass VAULT_ADDR/VAULT_NAMESPACE/VAULT_TOKEN_FILE (or env) through launchClaimed/spawnPane into the leased worker process only, never leaking raw tokens in argv or the run journal.
    acceptance_tests: |
      Test ResetBranch relay success and refusal on default branch; test leased run receives ephemeral Vault env and journal contains zero token substrings.

  - id: hubdeploy-and-closeout-merge
    title: Implement trusted server deploy executor and mirror-backed PR/stack merge & archive
    owner: mid-engineer
    depends_on:
      - gonative-archive-blastradius
      - releasetrain-gate
    files:
      - internal/hubdeploy/executor.go
      - internal/hubdeploy/executor_test.go
      - internal/hubcloseout/merge.go
      - internal/hubcloseout/archive.go
      - internal/hubcloseout/runner_test.go
    spec: |
      - internal/hubdeploy: trusted server-config DeployAdapterConfig (explicit argv, timeout, require_approval, vault_policy, blast_patterns) and Executor accepting narrow deploy_hold / approval-state inputs (keeping Wave 2 decoupled from hubstore), checking blast radius, running argv directly (no sh -c) with scrubbed env + optional Vault token, and returning bounded output.
      - internal/hubcloseout: add mirror-backed detached worktree helper (`git -c core.hooksPath=/dev/null`) calling internal/openspecarchive.Archive, rebase + --force-with-lease push, and supervisorforge MergePR (--match-head-commit) gated by internal/releasetrain.
    acceptance_tests: |
      Test deploy refusal on deploy_hold or missing approval, successful execution with scrubbed env, and mirror-backed archive/merge honoring release-train patch-only vs accepting-capabilities.

  # ---- Wave 3: Hub Server API Surface & Server-Hosted Flow Engine (parallel) ----
  - id: hubserver-supervisor-action-apis
    title: Expose server-backed supervisor action HTTP/gRPC endpoints and wire host & wake relay
    owner: senior-engineer
    depends_on:
      - hubstore-v2-supervisor-state
      - proto-supervisor-actions
      - doltbeads-create-dep
      - releasetrain-gate
      - hubserver-role-supervisor-audit
      - hubdispatch-host-routing-vault-broker
      - hubdeploy-and-closeout-merge
    files:
      - internal/hubserver/http.go
      - internal/hubserver/registry.go
      - internal/hubserver/service.go
      - internal/hubserver/dispatch_api.go
      - internal/hubserver/supervisor_relay.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/supervisor_actions_test.go
    spec: |
      - Return client host from registry.go:Dispatched (or read via s.reg) and pass it into hubdispatch.Worker in service.go:attachDispatch.
      - Add SendSupervisorWake(ctx, wake) in supervisor_relay.go to push SupervisorCommand{Wake} to connected supervisors.
      - Register and implement all routes in design §4 in supervisor_actions.go:
        POST /api/v1/repos/{repoId}/beads (atomic create + host/tag target + drain),
        PATCH /api/v1/repos/{repoId}/beads/{beadId}, POST .../close,
        GET /api/v1/repos/{repoId}/prs, POST .../prs/{number}/merge, POST .../prs/{number}/closeout,
        POST /api/v1/clients/{clientId}/reset-branch,
        GET /api/v1/repos/{repoId}/release-train, POST .../open, POST .../holds,
        POST /api/v1/repos/{repoId}/deploy,
        GET /api/v1/approvals, POST /api/v1/approvals/{approvalId}/decide,
        GET /api/v1/audit.
      - Every mutating endpoint checks RBAC + AllowsRepo, enforces approvals/holds/release-train, and writes hub_action_audit.
    acceptance_tests: |
      End-to-end HTTP + gRPC tests covering atomic create+target+drain, PR merge blocked 409 in patch-only and allowed after admin open, deploy blocked by hold/unapproved and allowed when approved, ResetBranch relay + counter cap, and audit log verification.

  - id: hubsupervisor-flow-host
    title: Implement server-hosted deterministic supervisor flow engine (hubsupervisor)
    owner: senior-engineer
    depends_on:
      - hubstore-v2-supervisor-state
      - doltbeads-create-dep
      - releasetrain-gate
      - hubdispatch-host-routing-vault-broker
      - hubdeploy-and-closeout-merge
    files:
      - internal/hubsupervisor/host.go
      - internal/hubsupervisor/adapters.go
      - internal/hubsupervisor/release_train_watch.go
      - internal/hubsupervisor/host_test.go
    spec: |
      Implement internal/hubsupervisor hosting deterministic supervisorflows (closeout, renovate, alerts, unblock, deploy, vault) inside lotan-server:
      - Server-native adapters over hubstore (approvals, reset counters, release-train), doltbeads, hubcloseout, hubdeploy, hubvault, and in-process relay.
      - Release-train watcher detecting newly published `.0` tags, flipping repo to patch-only, creating a pending `release-train` approval card, and emitting SupervisorWake.
      - Routes every WakeException from flows to connected thin supervisors via WakeSink.
    acceptance_tests: |
      Test flow ticks against fake Dolt/Forge/Vault/Relay verifying closeout respects release-train gate, `.0` release enters patch-only and raises approval card, unblock uses hub_reset_counters, deploy executes on approval, and Vault renewal wakes on ErrVaultReauth.

  # ---- Wave 4: Server Wiring, Thin CLI/Supervisor Cutover, Hub UI & Docs (parallel) ----
  - id: hubcmd-supervisor-wiring
    title: Wire --supervisor-config, hubsupervisor, hubvault, and hubdeploy into lotan-server serve
    owner: mid-engineer
    depends_on:
      - hubdispatch-host-routing-vault-broker
      - hubserver-supervisor-action-apis
      - hubsupervisor-flow-host
    files:
      - internal/hubcmd/flags.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      Add `--supervisor-config` (env `LOTAN_SERVER_SUPERVISOR_CONFIG`) to `lotan-server serve` parsing trusted server-side TOML for `[vault]`, `[deploy.adapters.*]`, `[flows.*]`, and `[release_train]`.
      Wire hubvault broker into hubdispatch, hubdeploy + releasetrain into hubserver, and run hubsupervisor.Host alongside Dispatcher and hubcloseout.Runner in serve().
    acceptance_tests: |
      Test config validation (refusing empty/unsafe Vault URL or invalid deploy adapter argv with exit 2) and full `lotan-server serve` startup/shutdown with --supervisor-config.

  - id: thin-supervisor-cli-cutover
    title: Add server-backed lotan supervisor action CLI subcommands and cut over thin supervisor run
    owner: mid-engineer
    depends_on:
      - hubserver-supervisor-action-apis
    files:
      - internal/cli/supervisor_cmd.go
      - internal/cli/supervisor_run_cmd.go
      - internal/cli/supervisor_server_actions.go
      - internal/cli/supervisor_server_actions_test.go
      - internal/supervisorrun/hub_bridge.go
      - internal/supervisorrun/runner.go
    spec: |
      - Add server-backed CLI subcommands in internal/cli/supervisor_server_actions.go:
        `supervisor bead create|update|close`, `supervisor pr list|merge|closeout`,
        `supervisor deploy run`, `supervisor release-train status|open|hold`,
        `supervisor branch reset`, `supervisor audit` (all supporting `--json`).
      - Update supervisorrun.HubBridge to receive `SupervisorCommand.Wake` and enqueue structured LLM wakes into Runner.
      - Cut over `lotan supervisor run` when server-backed to thin LLM+UI/attach mode: zero local flow runners (except optional host_hygiene), zero local ApprovalStore, zero local repo/bd/gh/vault fallbacks.
    acceptance_tests: |
      Test every new CLI subcommand against an httptest hub server (request shapes, JSON output, error exit codes) and verify thin `lotan supervisor run` starts and processes SupervisorWake with no local git repo, bd, gh, or vault token.

  - id: hubui-release-train-audit
    title: Add Hub UI release-train prompt/holds, server approvals, and audit log view
    owner: mid-engineer
    depends_on:
      - hubserver-supervisor-action-apis
    files:
      - internal/hubui/web/src/api.ts
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/screens/RepoPage.tsx
      - internal/hubui/web/src/screens/Supervisors.tsx
    spec: |
      Extend Hub UI API client and screens:
      - RepoPage: display release-train mode badge (`patch-only` vs `accepting-capabilities`), `deploy_hold`/`release_hold` toggles, and one-click "Open capability window" prompt when a `.0` release-train approval is pending.
      - Supervisors: display server-backed pending approvals (from `/api/v1/approvals`) with approve/reject actions and a filterable action audit log table (from `/api/v1/audit`).
    acceptance_tests: |
      `mise run hubui:build` and `mise run hubui:test` pass, with Vitest coverage of release-train window opening, hold toggles, and approval resolution API calls.

  - id: supervisor-skills-and-architecture-doc
    title: Update supervisor skills for thin server-backed CLI and update ARCHITECTURE.md invariants
    owner: junior-engineer
    depends_on:
      - thin-supervisor-cli-cutover
    files:
      - .lotan/skills/lotan-supervisor.md
      - .lotan/skills/lotan-supervisor-closeout.md
      - .lotan/skills/lotan-supervisor-deploy.md
      - .lotan/skills/lotan-supervisor-unblock.md
      - .lotan/skills/lotan-supervisor-vault.md
      - .lotan/skills/lotan-supervisor-renovate.md
      - .lotan/skills/lotan-supervisor-alerts.md
      - ARCHITECTURE.md
    spec: |
      - Update `.lotan/skills/lotan-supervisor*.md` to instruct the thin supervisor LLM to invoke server-backed `lotan supervisor ...` CLI subcommands exclusively (removing instructions for local `gh`, `bd`, `vault`, or SSH).
      - Update `ARCHITECTURE.md` §2 & §5 to document `lotan-server`'s deterministic merge/deploy authority, `RoleSupervisor`, Vault lease brokering, and untrusted-repo isolation while keeping `internal/scheduler` `NO MERGE BY DESIGN`.
    acceptance_tests: |
      `mise run go:skills:lint`, `mise run go:adapters:check`, and `mise run go:context:lint` pass.

consolidation_docs:
  - docs/scheduler.md
requires_deploy: true
deploy_checklist:
  - Upgrade lotan-server binary and verify hubstore migration v2 applies cleanly
  - Configure --supervisor-config (Vault, deploy adapters, enabled flows) and mint RoleSupervisor token
  - Upgrade worker-mode lotan loops and remove standing worker Vault tokens
  - Cut over laptop lotan supervisor to thin mode with RoleSupervisor token
```
