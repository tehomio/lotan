# Tasks: Supervisor Identity & Release Ownership

Six packages. Packages in the same wave change different files. The epic does not depend on `lotan-xc5p6` and ships before it.

## Wave 1

- [ ] 1.1 **`pkg-hub-actor-and-owner`: actor names, owner record, routes and refusals** (`senior-engineer`, depends on: none)
  - Files: `proto/lotan/hub/v1/http.proto`, `internal/hubserver/{auth,audit,http,registry,supervisor_relay,supervisor_actions,tokens}.go`, `internal/hubserver/release_owner.go` and test, `internal/hubstore/release_owner.go` and test, `internal/hubstore/store.go`, `internal/itaudit/manifests.go`
  - Scope: design §2 and §3. Reserved names, `declaredActor`, `SupervisorInfo.credential_role`, the owner record on `hub_flow_state` with a generation check, three routes, `409 release-owned-by-other`, admin warnings, the audit actions and the `release-owner-changed` wake. Register the routes in `manifests.go` as `unit-only` first; 3.1 binds them to `IT-HUB-01`.
  - Verify: `mise run go:generate && mise run go:test:race -- ./internal/hubserver/... ./internal/hubstore/... && mise run go:lint && mise run go:it:audit`
- [ ] 1.2 **`pkg-supervisor-token-config`: `[server] supervisor_token_file`** (`junior-engineer`, depends on: none)
  - Files: `internal/config/server.go` and test, `internal/sandbox/sandbox.go` and test, `docs/scheduler-enterprise.md`
  - Scope: the key, its environment override, validation, committed refusal and the sandbox mask.
  - Verify: `mise run go:test -- ./internal/config/... ./internal/sandbox/... && mise run go:lint`

## Wave 2

- [ ] 2.1 **`pkg-hub-flows-owner`: flows respect the owner** (`mid-engineer`, depends on: `pkg-hub-actor-and-owner`)
  - Files: `internal/hubsupervisor/{closeout_adapter,release_prs,host}.go` and tests, `internal/supervisorflows/closeout.go` and test
  - Scope: closeout and `ReleasePRManager` skip merges of owned PRs and keep tracking; the 12-hour `release-owner-idle` escalation.
  - Verify: `mise run go:test:race -- ./internal/hubsupervisor/... ./internal/supervisorflows/...`
- [ ] 2.2 **`pkg-cli-identity-and-owner`: token selection and `lotan release owner`** (`mid-engineer`, depends on: `pkg-hub-actor-and-owner`, `pkg-supervisor-token-config`)
  - Files: `internal/supervisorrun/harness_env.go`, `internal/cli/{hub_admin_token,supervisor_cmd,supervisor_decide_cmd,supervisor_run_cmd,supervisor_scope,supervisor_server_actions,supervisor_unblock_adapter,worker_cmd,verify_cmd,lifecycle_release_cmd}.go`, `internal/cli/release_owner_cmd.go`, tests, `.agents/docs/reference/scheduler-cli.md`
  - Scope: design §1 and §4 CLI, including the kept environment variable.
  - Verify: `mise run go:test:race -- ./internal/cli/... ./internal/supervisorrun/... && mise run go:lint`
- [ ] 2.3 **`pkg-hubui-owner`: owner line and admin-token warning** (`ux-designer`, depends on: `pkg-hub-actor-and-owner`)
  - Files: `internal/hubui/web/` (Release Train view, `Supervisors.tsx`, `api.ts`, `types.ts` including the `supervisor` token role, tests, e2e)
  - Verify: `mise run hubui:build && mise run hubui:test && mise run hubui:verify`

## Wave 3

- [ ] 3.1 **`pkg-skill-it-docs`: skill, integration tests, specs and docs** (`mid-engineer`, depends on: `pkg-hub-flows-owner`, `pkg-cli-identity-and-owner`, `pkg-hubui-owner`)
  - Files: `.lotan/skills/lotan-supervisor.md` and evals, rendered adapters, `internal/itest/{seam_hub,seam_supervisor}_test.go`, `internal/itaudit/manifests.go`, `openspec/specs/lotan/{supervisor-server-actions,cli,configuration,web}/spec.md`, `docs/scheduler-web.md`
  - Scope: update `IT-HUB-01` and `IT-SUP-01`; run the skill eval required by `AGENTS.md`.
  - Verify: `mise run go:test:it && mise run go:it:audit && mise run go:skills:lint && mise run go:adapters:check`, plus a passing `lotan skill eval score`

## Post-merge

- [ ] 4.1 **`pkg-switch-tokens`: use the new identities in production** (`junior-engineer`, labels: `post-merge`, `needs-human`, depends on: `pkg-skill-it-docs`)
  - Scope: after the release is on the server and on `arinn-desktop`, Aaron mints `sup-arinn-desktop` (role `supervisor`, repos `tehomio/lotan,tehomio/tevel,tehomio/zaphon`) and named admin tokens for himself and for sessions, writes them to `0600` files, sets `supervisor_token_file` and restarts the supervisor.
  - Verify: `lotan supervisor status --json` shows `hub_credential: "supervisor"`, and a supervisor action appears under its own name in `lotan supervisor audit`.
