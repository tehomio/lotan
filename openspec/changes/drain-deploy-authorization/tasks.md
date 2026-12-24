# Tasks: Repo-Level Blanket Deploy Authorization (`drain-deploy-authorization`)

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and its relevant linters/UI/skill gates) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Foundations (3 parallel, strictly file-disjoint) ----
  - id: journal-deploy-auth
    title: Add deploy_auth journal events, model fold, and store Board wiring
    owner: junior-engineer
    depends_on: []
    files:
      - internal/events/vocabulary.go
      - internal/events/vocabulary_test.go
      - internal/model/types.go
      - internal/model/runstate.go
      - internal/model/board.go
      - internal/model/fold.go
      - internal/model/coverage_test.go
      - internal/model/deploy_auth_fold_test.go
      - internal/store/store.go
      - internal/store/store_test.go
    spec: |
      Add events.DeployAuthGranted ("deploy_auth.granted"), events.DeployAuthRevoked
      ("deploy_auth.revoked"), and payload key constants (grant_id, granted_by, expires_at,
      no_expiry, note, revoked_by, reason) to internal/events/vocabulary.go and knownEvents.
      Add model.DeployAuth with ActiveAt(time.Time) bool and StatusAt(time.Time) string in
      internal/model/types.go, RunState.DeployAuth in runstate.go, Board.DeployAuth in
      board.go (preserved unnarrowed in Board.ForDomain), copy-on-write fold handlers in
      fold.go (replace on granted; revoke on matching or empty grant_id; ignore stale
      grant_id; fail-closed on missing/invalid expires_at unless no_expiry=true), and
      populate Board.DeployAuth in store.LoadBoard(). Add the new event keys to widePayload
      in internal/model/coverage_test.go and keep corpus_golden_test.go passing.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; unit tests cover KnownEvents/fold
      coverage partition, grant replace with new grant_id, revoke with matching/empty/stale
      grant_id, ActiveAt boundary (before/at/after expiry, no_expiry, malformed expires_at
      fail-closed), Board.ForDomain preservation, and store.LoadBoard replay.

  - id: hubstore-proto-deploy-auth
    title: Add hub_deploy_auth DB migration v12, store methods, and Hub proto contracts
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubstore/migrations.go
      - internal/hubstore/supervisor_state.go
      - internal/hubstore/store_test.go
      - proto/lotan/hub/v1/http.proto
      - proto/lotan/hub/v1/hub.proto
    spec: |
      Add migration v12 creating hub_deploy_auth (SQLite + Postgres shared DDL) in
      internal/hubstore/migrations.go, and add "hub_deploy_auth" to store_test.go's table
      cleanup list. Add hubstore.DeployAuth (with ActiveAt), GetDeployAuth, PutDeployAuth
      (upserts with fresh grant_id if empty, clears revoked_* fields, returns ErrNotFound on
      unknown hub_repo_id FK), and RevokeDeployAuth (returns updated row + bool revoked) to
      SupervisorStateStore and sqlStore in supervisor_state.go. Add HubDeployAuthGrant,
      HubDeployAuthStatus, HubDeployAuthGrantRequest, HubDeployAuthRevokeRequest,
      HubRepoInfo.deploy_auth = 12, and HubDrainList.deploy_auth = 3 in http.proto, and
      DeployAuthState + ConnectResponse.deploy_auth_state = 8 in hub.proto. Run
      `mise run go:generate` and `mise run repo:lint` (buf lint) to verify generated hubpb
      compiles cleanly (never commit generated *.pb.go).
    acceptance_tests: |
      `mise run go:test`, `mise run go:lint`, and `mise run repo:lint` pass; hubstore tests
      verify migration v12, PutDeployAuth insert & replace (new grant_id, clears prior
      revocation), FK refusal on unknown repo, RevokeDeployAuth active vs idempotent
      inactive, and ActiveAt clock boundaries.

  - id: supervisor-deploy-auth-core
    title: Add blanket deploy authorization and deploy_hold precedence to DeployFlow and hubdeploy.Executor
    owner: mid-engineer
    depends_on: []
    files:
      - internal/supervisorflows/deploy.go
      - internal/supervisorflows/deploy_test.go
      - internal/hubdeploy/executor.go
      - internal/hubdeploy/executor_test.go
    spec: |
      In internal/supervisorflows/deploy.go: add DeployDecidedByBlanket = "blanket",
      BlanketDeployAuth struct with ActiveAt(time.Time), DeployBead.DeployHold and
      DeployBead.BlanketAuth, and additive omitempty fields GrantID/GrantedBy/GrantedAt/
      ExpiresAt on DeployAttestation (keeping schema "lotan.supervisor.deploy-approval/v1").
      Update DeployFlow.one so DeployHold==true prevents blanket settlement and suppresses
      exec dispatch without spending execKey; update settle so active BlanketAuth (when
      !DeployHold) approves pending cards waiving require_approval and dangerous blast_radius
      (never a never_unattended bead label) (while preserving explicit operator DeployRejected); update
      attest to write decided_by="blanket" + grant metadata on supervisor_deploy_approval.
      In internal/hubdeploy/executor.go: add BlanketAuth bool and BlanketGrantID string to
      Request; keep DeployHold returning ErrDeployHold unconditionally first, then authorize
      RequireApproval/dangerous blast_radius when Approval==ApprovalApproved OR BlanketAuth.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; unit tests prove BlanketAuth waives
      require_approval and dangerous blast_radius but never a never_unattended label; DeployHold overrides
      BlanketAuth unconditionally; operator DeployRejected is preserved; expired BlanketAuth
      fails closed; DeployAttestation carries decided_by="blanket" and grant provenance.

  # ---- Wave 2: Server API, Sandbox/Mirror, Supervisor Adapters (3 parallel, strictly file-disjoint) ----
  - id: hubserver-deploy-auth-api
    title: Implement Hub deploy-auth HTTP API, RBAC, SSE, audit, handleDeploy, and gRPC live push
    owner: senior-engineer
    depends_on:
      - hubstore-proto-deploy-auth
      - supervisor-deploy-auth-core
    files:
      - internal/hubserver/deploy_auth.go
      - internal/hubserver/deploy_auth_test.go
      - internal/hubserver/auth.go
      - internal/hubserver/auth_test.go
      - internal/hubserver/http.go
      - internal/hubserver/registry.go
      - internal/hubserver/notify.go
      - internal/hubserver/api.go
      - internal/hubserver/dispatch_api.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/hubserver/service.go
      - internal/itaudit/manifests.go
    spec: |
      Register GET/PUT/DELETE /api/v1/repos/{repoId}/deploy-auth in http.go. Update auth.go:
      add PUT/DELETE .../deploy-auth to humanOnlyRoute + requireHuman; add "deploy-auth" to
      supervisorRoute for GET; add a narrow read-only exception in requireAuth allowing
      RoleWorker ONLY on canonical GET /api/v1/repos/{repoId}/deploy-auth with strict
      p.AllowsRepo(repo.RepoName) check (all other routes and PUT/DELETE remain 403).
      Implement handlers in deploy_auth.go: strict TTL validation (duration>0, future
      expires_at, or no_expiry:true, mutually exclusive; <=256B note), live deploy_hold join,
      hub_action_audit ("deploy_auth.grant" / "deploy_auth.revoke"), SSE ChangeDeployAuth
      ("deploy-auth") in registry.go/api.go/notify.go, and immediate gRPC
      ConnectResponse{DeployAuthState} broadcast to connected workers of hubRepoID (also
      broadcast from handleReleaseTrainHolds when deploy_hold changes, sent on Connect
      attachDispatch, and refreshed on LeaseRenew / periodic 30s tick). Populate deploy_auth
      on HubRepoInfo (handleHubRepoList) and HubDrainList (handleHubDrainList). Update
      handleDeploy to check activeDeployAuth live before Executor.Execute, pass
      BlanketAuth/BlanketGrantID, audit decidedBy="blanket" + grantId, and record blanket
      bead attestation/note when BeadID is set. Register GET (AuthWorker), PUT (AuthAdmin),
      and DELETE (AuthAdmin) /api/v1/repos/{repoId}/deploy-auth in
      internal/itaudit/manifests.go with unitSupActions so `mise run go:it:audit` stays green
      ahead of Wave 4.
    acceptance_tests: |
      `mise run go:test`, `mise run go:lint`, and `mise run go:it:audit` pass; hubserver
      tests cover full RBAC matrix (admin, repo-scoped supervisor, repo-scoped worker,
      cross-repo denial), invalid/past/conflicting TTL -> 400, grant replace & revoke
      idempotency, hub_action_audit rows, SSE deploy-auth emission, handleDeploy blanket
      approval vs deploy_hold 409, and live gRPC DeployAuthState push on connect, grant,
      revoke, and deploy_hold toggle.

  - id: sandbox-hub-deploy-auth-mirror
    title: Mirror Hub DeployAuthState to RO-mounted sandbox directory in hubclient, sandbox, and worker
    owner: mid-engineer
    depends_on:
      - hubstore-proto-deploy-auth
    files:
      - internal/hubclient/deploy_auth.go
      - internal/hubclient/deploy_auth_test.go
      - internal/hubclient/client.go
      - internal/hubclient/worker.go
      - internal/sandbox/sandbox.go
      - internal/sandbox/bwrap.go
      - internal/sandbox/seatbelt.go
      - internal/sandbox/sandbox_test.go
      - internal/worker/worker.go
      - internal/worker/sandbox_test.go
      - internal/cli/worker_cmd.go
    spec: |
      Add internal/hubclient/deploy_auth.go defining schema "lotan.hub.deploy-auth-mirror/v1",
      HubStateDir(stateDir) (<stateDir>/hub-state), DeployAuthMirrorPath(stateDir)
      (<stateDir>/hub-state/deploy-auth.json), SaveDeployAuthMirror (atomic temp+rename
      inside hub-state dir, persisting stale_after from RegisterResponse.StaleAfter),
      MarkDeployAuthDisconnected (sets connected=false on startup, failed Register, and
      stream disconnect), and LoadDeployAuthMirror. Wire ConnectResponse_DeployAuthState in
      hubclient/client.go and disconnect cleanup in session shutdown. Add
      sandbox.Spec.HubStateDir mounted READ-ONLY (ps.privateRO, directory bind so atomic
      renames inside it are immediately visible on Linux bwrap and macOS seatbelt). In
      worker.Run and cli/worker_cmd.go, set HubStateDir = hubclient.HubStateDir(StateDir)
      and create it 0700 on host before Wrap (never unmasking server.token or
      admin_token_file).
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; unit tests verify atomic mirror
      write/read/disconnect marking, bwrap argv binds HubStateDir via --ro-bind (never
      --bind) while masking server tokens, seatbelt profile allows file-read* only on
      HubStateDir, and worker_cmd wires HubStateDir cleanly.

  - id: supervisor-deploy-auth-adapters
    title: Wire live blanket deploy authorization into local and Hub supervisor deploy adapters
    owner: mid-engineer
    depends_on:
      - journal-deploy-auth
      - hubstore-proto-deploy-auth
      - supervisor-deploy-auth-core
    files:
      - internal/hubsupervisor/adapters.go
      - internal/hubsupervisor/deploy_adapter.go
      - internal/hubsupervisor/adapters_flow_test.go
      - internal/hubsupervisor/deploy_adapter_test.go
      - internal/cli/supervisor_deploy_adapter.go
      - internal/cli/supervisor_deploy_adapter_test.go
      - internal/hubcmd/supervisor_wire.go
    spec: |
      In internal/hubsupervisor/deploy_adapter.go: expand DeployStore with GetReleaseTrain
      and GetDeployAuth; populate DeployBead.DeployHold and DeployBead.BlanketAuth live in
      repoDeploys; include grant_id and granted_by in AttestDeploy comment when
      DecidedBy=="blanket". In internal/hubsupervisor/adapters.go: add DeployAuth reader to
      DeployRunner; in DeployRunner.run re-check GetDeployAuth and GetReleaseTrain live at
      d.now() (independent of stale wake facts), pass BlanketAuth/BlanketGrantID + DeployHold
      to Executor.Execute, allow dangerous cards when authorized by live BlanketAuth, fail
      closed if revoked/expired before execution, and record decidedBy="blanket" + grantId in
      audit detail. Wire DeployAuth: deps.Store in internal/hubcmd/supervisor_wire.go. In
      internal/cli/supervisor_deploy_adapter.go: populate DeployBead.BlanketAuth from
      board.DeployAuth.ActiveAt(now) and include grant_id/granted_by in AttestDeploy comment.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; unit tests prove local and hub
      DeploySource populate BlanketAuth/DeployHold live, DeployRunner executes dangerous
      deploys under live blanket grant, fails closed when revoked mid-flight or under
      deploy_hold, and records blanket attestation + audit detail.

  # ---- Wave 3: CLI & Hub UI (2 parallel, strictly file-disjoint) ----
  - id: cli-deploy-auth
    title: Add `lotan drain deploy-auth` CLI and surface active auth in `status` and `drain status`
    owner: mid-engineer
    depends_on:
      - journal-deploy-auth
      - hubserver-deploy-auth-api
      - sandbox-hub-deploy-auth-mirror
    files:
      - internal/cli/drain_deploy_auth_cmd.go
      - internal/cli/drain_deploy_auth_cmd_test.go
      - internal/cli/drain_cmd.go
      - internal/cli/drain_hub.go
      - internal/cli/drain_status_cmd.go
      - internal/cli/board_cmd.go
      - internal/drainstatus/drainstatus.go
      - internal/drainstatus/render.go
      - internal/drainstatus/drainstatus_test.go
    spec: |
      Add `lotan drain deploy-auth [repo]` in drain_deploy_auth_cmd.go and wire into
      drain_cmd.go usage/switch. Support positional [repo] (via resolveRepoTarget, mutually
      exclusive with --repo), --for <duration>, --expires <RFC3339>, --no-expiry, --revoke,
      --note (max 256B), --json (schema "lotan.drain.deploy-auth/v1"), and --hub-token-file.
      Refuse mutation flags when $LOTAN_RUN != "" (exit 2). Validate TTL strictly (exit 2 on
      zero/negative/past/conflicting/missing). For read-only inspect: when $LOTAN_HUB_LEASE
      != "", read hubclient.LoadDeployAuthMirror (fail closed if missing/disconnected/stale >
      max(2*stale_after, 2m)/deploy_hold/expired/revoked); else in worker mode call Hub GET
      (using admin or worker token); in standalone mode use buildWorkerClientConfig +
      LoadRun(_scheduler). Surface active/held deploy_auth in `lotan status` (board_cmd.go
      text + JSON omitempty) and `lotan drain status` (standalone drainstatus.Report
      snake_case deploy_auth omitempty; hub-mode HubDrainList protojson deployAuth; render
      text summary even when 0 drains are active).
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; CLI tests cover grant/extend/revoke/
      inspect in standalone & hub modes, positional repo resolution, exit-2 refusals (bad TTL,
      conflicting flags, $LOTAN_RUN mutation), hub-mirror fail-closed cases (missing,
      disconnected, stale, deploy_hold, expired), and status / drain status text+JSON output
      without breaking existing golden tests.

  - id: hubui-deploy-auth
    title: Add blanket deploy authorization badge, countdown, and grant/revoke controls in Hub UI
    owner: ux-designer
    depends_on:
      - hubserver-deploy-auth-api
    files:
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/api.ts
      - internal/hubui/web/src/hub.ts
      - internal/hubui/web/src/components/DeployAuthPanel.tsx
      - internal/hubui/web/src/screens/Overview.tsx
      - internal/hubui/web/src/screens/RepoPage.tsx
      - internal/hubui/web/test/deployAuth.test.tsx
      - internal/hubui/web/e2e/fixtures.ts
      - internal/hubui/web/e2e/overview-repos.spec.ts
    spec: |
      Add HubDeployAuthStatus/Grant types in types.ts, api.deployAuth / grantDeployAuth /
      revokeDeployAuth in api.ts, and SSE "deploy-auth" + deployAuthVersion (also bumped on
      "release-train") in hub.ts. Create reusable DeployAuthPanel (and compact badge/
      countdown component) with: live remaining countdown (or "No expiry"), non-color status
      cue (icon + label), explicit "Blocked by deploy hold" callout when deployHold==true,
      grant form with duration presets (1h, 4h, 8h, 24h), custom duration/RFC3339 input,
      explicit "No expiry" opt-in with ConfirmDialog guard, optional note, and
      ConfirmDialog-guarded Revoke button. Wire badge + controls into Overview's
      SharedRepoPanel (fed by HubRepoInfo.deployAuth; subscribe useSharedRepos in
      Overview.tsx to deployAuthVersion as well as sharedVersion/reconnectVersion so SSE
      deploy-auth and release-train updates reload Overview live) and RepoPage (refreshed on
      SSE).
      Ensure WCAG 2.2 AA contrast, focus management, keyboard navigation, and dark/light
      theme parity. Run `mise run hubui:build`, `mise run hubui:test`, `mise run hubui:verify`,
      and `mise run go:generate` (never commit dist/).
    acceptance_tests: |
      `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` pass with
      zero console errors and zero serious/critical WCAG 2.2 AA violations across desktop/
      mobile x dark/light themes.

  # ---- Wave 4: Worker Deploy Skill ----
  - id: deploy-skill-blanket-auth
    title: Update lotan-deploy skill and formula for live blanket deploy authorization and deploy_hold
    owner: mid-engineer
    depends_on:
      - cli-deploy-auth
      - supervisor-deploy-auth-core
    files:
      - .lotan/skills/lotan-deploy.md
      - .beads/formulas/lotan-deploy.formula.toml
    spec: |
      Update step 2 (`approve`) in .lotan/skills/lotan-deploy.md and
      .beads/formulas/lotan-deploy.formula.toml (bump formula version to 6):
      1. Run `lotan drain deploy-auth --json` live at step 2.
      2. If `deploy_hold` is true: stop/block immediately reporting `hold_reason` (never
         execute under deploy_hold, even with an active blanket grant or attestation).
      3. For an existing `supervisor_deploy_approval` bead attestation: accept `decided_by`
         in {"operator", "ask", "blanket"}, and when `decided_by` is "blanket" require the
         live `lotan drain deploy-auth --json` check to still report `effective: true`.
      4. If `effective` is true: log/post the full rollout plan from `prepare`, record the
         structured `supervisor_deploy_approval` attestation (`decided_by: "blanket"`,
         `grant_id`, `granted_by`, `granted_at`, `expires_at`, `note`) on the bead (if set)
         and report `deploy.approved` with grant_id, and skip the step-2 yes/no `lotan ask`.
      5. If `effective` is false (none, expired, revoked, unavailable): fall through to the
         normal single yes/no `lotan ask` gate.
      6. Preserve step-3 `lotan ask` pauses for genuinely attended operator commands (manual
         VM commands, OIDC login, hardware checks).
      Keep `.lotan/skills/lotan-deploy.md`'s frontmatter `description` unchanged so rendered
      adapter wrappers do not drift. Run `mise run go:adapters:check`, `mise run go:generate`,
      `mise run go:skills:lint`, and the mandatory `lotan skill eval prepare --affected
      origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`,
      `score --plan <dir> --json`.
    acceptance_tests: |
      `mise run go:skills:lint`, `mise run go:adapters:check`, and `lotan skill eval` score
      report pass (attach score report to PR/bead per AGENTS.md).

  # ---- Wave 5: Integration Tests & Docs (2 parallel, strictly file-disjoint) ----
  - id: itest-deploy-auth
    title: Add Tier-1/Tier-2 integration journeys for blanket deploy authorization and seal manifests.go
    owner: mid-engineer
    depends_on:
      - cli-deploy-auth
      - supervisor-deploy-auth-adapters
      - deploy-skill-blanket-auth
    files:
      - internal/itest/seam_hub_test.go
      - internal/itest/seam_supervisor_test.go
      - internal/itest/live/seam_postgres_live_test.go
      - internal/itest/live/seam_sandbox_live_test.go
      - internal/itaudit/manifests.go
    spec: |
      Add IT-HUB-18 and IT-SUP-12 registered via itest.Register (zero
      time.Sleep; use WaitFor). The CLI-only journey was dropped: it exercised no
      cross-component seam beyond the `internal/cli` unit tests and the hub mirror loop in
      the hub journey. Bind these two scenarios to the canonical SpecRefs
      (`openspec/specs/lotan/supervisor-server-actions/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push`,
      `openspec/specs/lotan/cli/spec.md#lotan drain deploy-auth manages repo-level blanket deploy authorization` for IT-HUB-18;
      `openspec/specs/lotan/supervisor-server-actions/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence` for IT-SUP-12),
      as `internal/itest` already does, rather than an `Invariant` placeholder. Extend IT-LIVE-04 (Postgres hub_deploy_auth CRUD after migration v12) and
      IT-LIVE-03 (sandbox RO hub-state live mirror atomic rename + EROFS/EPERM write refusal).
      Update internal/itaudit/manifests.go to bind GET/PUT/DELETE
      /api/v1/repos/{repoId}/deploy-auth to "it:IT-HUB-18" and POST
      /api/v1/repos/{repoId}/deploy to "it:IT-SUP-12".
    acceptance_tests: |
      `mise run go:test:it`, `mise run go:it:audit` (Tier-1 count <= 45, 0 spec-drift), and
      `mise run go:lint` pass.

  - id: docs-deploy-auth
    title: Document blanket deploy authorization in scheduler docs and ARCHITECTURE.md
    owner: junior-engineer
    depends_on:
      - cli-deploy-auth
      - supervisor-deploy-auth-adapters
      - hubui-deploy-auth
      - deploy-skill-blanket-auth
    files:
      - docs/scheduler-drains.md
      - docs/scheduler-web.md
      - docs/scheduler-enterprise.md
      - ARCHITECTURE.md
    spec: |
      Document `lotan drain deploy-auth` flags/TTL/revocation/JSON output and standalone vs
      hub trust boundaries in docs/scheduler-drains.md; document Hub endpoints, SSE
      `deploy-auth`, and Overview/RepoPage UI controls in docs/scheduler-web.md; document
      blanket deploy attestation (`decided_by: "blanket"`), `deploy_hold` precedence, and
      supervisor/executor behavior in docs/scheduler-enterprise.md; update ARCHITECTURE.md
      with `hub_deploy_auth`, `DeployAuthState` push, and RO `<StateDir>/hub-state` mirror.
    acceptance_tests: |
      `mise run go:context:lint` and `mise run repo:lint` pass.

consolidation_docs: []
requires_deploy: false
```
