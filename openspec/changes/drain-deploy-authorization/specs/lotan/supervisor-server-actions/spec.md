# lotan/supervisor-server-actions Specification Delta

## ADDED Requirements

### Requirement: Hub blanket deploy authorization persistence, RBAC API, and live worker push

`lotan-server` SHALL persist one repo-level grant in `hub_deploy_auth` (migration v5) and serve `/api/v1/repos/{repoId}/deploy-auth`: `GET` returns live status joined with `deploy_hold` for `RoleAdmin`, repo-scoped `RoleSupervisor`, and repo-scoped `RoleWorker`; `PUT` (validated TTL or `no_expiry`) and `DELETE` SHALL be `RoleAdmin`-only, write `hub_action_audit`, emit SSE `deploy-auth`, and push `DeployAuthState` over gRPC `Connect` (also on `deploy_hold` changes).

#### Scenario: Supervisor and worker tokens are refused on PUT and DELETE

- **WHEN** a `RoleSupervisor` or `RoleWorker` token calls `PUT` or `DELETE /api/v1/repos/{repoId}/deploy-auth`
- **THEN** the hub responds `403 Forbidden`, makes no DB write, and records a denied entry in `hub_action_audit` for `RoleSupervisor`

#### Scenario: Scoped worker token can read its own repo's deploy-auth but not another repo's

- **WHEN** a `RoleWorker` token scoped to `["org/a"]` calls `GET /api/v1/repos/org%2Fa/deploy-auth` vs `GET /api/v1/repos/org%2Fb/deploy-auth`
- **THEN** `org/a` returns `200 OK` with `HubDeployAuthStatus` and `org/b` returns `403 Forbidden`

### Requirement: Supervisor `DeployFlow`, `DeployRunner`, and `hubdeploy.Executor` honor live blanket deploy authorization under `deploy_hold` precedence

With an active blanket grant and `deploy_hold` false, `DeployFlow.settle` SHALL approve pending cards (waiving `require_approval`, `never_unattended`, and `dangerous` `blast_radius`, while preserving explicit rejections) and attest `decided_by: "blanket"` with grant provenance. `DeployRunner` and `handleDeploy` SHALL re-check the DB live before `hubdeploy.Executor.Execute`, which SHALL unconditionally enforce `ErrDeployHold` first and audit `decidedBy: "blanket"` + `grantId`.

#### Scenario: `deploy_hold` overrides active blanket grant in `DeployFlow`, `DeployRunner`, and `handleDeploy`

- **WHEN** a repo has an active blanket grant AND `hub_release_train.deploy_hold = true`
- **THEN** `DeployFlow` does not auto-approve or emit `deploy-exec`, `POST /api/v1/repos/{repoId}/deploy` returns `409 deploy-hold`, and `DeployRunner.run` refuses with `ErrDeployHold` and audits `denied`

#### Scenario: Revocation between card settlement and execution fails closed

- **WHEN** `DeployFlow` settles a card under blanket auth, the operator immediately revokes the grant, and `DeployRunner.run` executes
- **THEN** `DeployRunner.run` observes no active blanket grant live, refuses with `ErrApprovalRequired`, audits `denied`, and raises `deploy-failed`
