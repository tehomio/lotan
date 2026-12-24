# lotan/supervisor-server-actions Specification Delta

## ADDED Requirements

### Requirement: Hub blanket deploy authorization persistence, RBAC API, and live worker push

`lotan-server` SHALL persist one repo-level grant in `hub_deploy_auth` (migration v12; the migration runner applies each version by its own `schema_migrations` row, so it neither needs nor assumes v11) and serve `/api/v1/repos/{repoId}/deploy-auth`: `GET` returns live status joined with `deploy_hold` for `RoleAdmin`, repo-scoped `RoleSupervisor`, and repo-scoped `RoleWorker`; `PUT` (validated TTL or `no_expiry`) and `DELETE` SHALL be `RoleAdmin`-only, write `hub_action_audit`, emit SSE `deploy-auth`, and push `DeployAuthState` over gRPC `Connect` (also on `deploy_hold` changes).

#### Scenario: Supervisor and worker tokens are refused on PUT and DELETE

- **WHEN** a `RoleSupervisor` or `RoleWorker` token calls `PUT` or `DELETE /api/v1/repos/{repoId}/deploy-auth`
- **THEN** the hub responds `403 Forbidden`, makes no DB write, and records a denied entry in `hub_action_audit` for `RoleSupervisor`

#### Scenario: Scoped worker token can read its own repo's deploy-auth but not another repo's

- **WHEN** a `RoleWorker` token scoped to `["org/a"]` calls `GET /api/v1/repos/org%2Fa/deploy-auth` vs `GET /api/v1/repos/org%2Fb/deploy-auth`
- **THEN** `org/a` returns `200 OK` with `HubDeployAuthStatus` and `org/b` returns `403 Forbidden`

### Requirement: Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence

With an active blanket grant and `deploy_hold` false, `DeployFlow.settle` SHALL approve pending cards (waiving `require_approval` and `dangerous` `blast_radius`, while preserving explicit rejections; never for a bead carrying a `never_unattended` token, which stays pending for a person) and attest `decided_by: "blanket"` with grant provenance. `DeployRunner` and `handleDeploy` SHALL re-check the DB live before `hubdeploy.Executor.Execute`, which SHALL unconditionally enforce `ErrDeployHold` first and audit `decidedBy: "blanket"` + `grantId`. A blanket grant authorizes deploys only: it SHALL NOT stand in for a person on a deploy bead labelled `needs-spec`, `needs-human` or a server or repository `never_unattended` token, SHALL NOT satisfy, decide or bypass a release pipeline (`release-plan-approve`, `release-promote`) or `release-pr-merge` card, and SHALL NOT run a hosted deploy while an admin holds the repository's release ownership (a supervisor's `POST /deploy` stays subject to release ownership whatever the grant).

#### Scenario: `deploy_hold` overrides active blanket grant in `DeployFlow`, `DeployRunner`, and `handleDeploy`

- **WHEN** a repo has an active blanket grant AND `hub_release_train.deploy_hold = true`
- **THEN** `DeployFlow` does not auto-approve or emit `deploy-exec`, `POST /api/v1/repos/{repoId}/deploy` returns `409 deploy-hold`, and `DeployRunner.run` refuses with `ErrDeployHold` and audits `denied`

#### Scenario: Revocation between card settlement and execution fails closed

- **WHEN** `DeployFlow` settles a card under blanket auth, the operator immediately revokes the grant, and `DeployRunner.run` executes
- **THEN** `DeployRunner.run` observes no active blanket grant live, refuses with `ErrApprovalRequired`, audits `denied`, and raises `deploy-failed`

#### Scenario: A blanket grant never waives `never_unattended` or a release approval card

- **WHEN** a repo has an active blanket grant and a deploy targets a bead labelled with a `never_unattended` token, or cites a `release-pr-merge`, `release-plan-approve` or `release-promote` card
- **THEN** `DeployFlow` leaves the never_unattended bead's card pending, `POST /api/v1/repos/{repoId}/deploy` answers `409` (`approval-required` for the bead, `approval-mismatch` for the release card) without running the adapter, and the release card stays pending
