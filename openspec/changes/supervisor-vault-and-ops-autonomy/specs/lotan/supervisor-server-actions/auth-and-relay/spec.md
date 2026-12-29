## ADDED Requirements

### Requirement: Shared GitHub OIDC verifier and CI-brokered deploy job endpoints

`lotan-server` SHALL verify GitHub OIDC JWTs via a shared `internal/huboidc` verifier for both release steps and CI-brokered `github_workflow` deploy jobs. Dispatching a `github_workflow` adapter via `POST /api/v1/repos/{repoId}/deploy` SHALL persist a single-use nonce hash, trigger the configured workflow on `workflow_ref`, and return HTTP `202` with the job id. `POST /api/v1/deploy-jobs/{jobId}/claim` and `POST /api/v1/deploy-jobs/{jobId}/result` SHALL accept only valid GitHub OIDC tokens (`AuthOIDC`), verifying `iss`, `aud`, `exp`, `nbf`, `event_name == "workflow_dispatch"`, `repository`, `ref`, `workflow_ref`, and constant-time nonce match on claim (`409` on replay) and matching claimed `run_id` on result. `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}` SHALL expose read-only job state to `RoleAdmin` and scoped `RoleSupervisor`. Repo-level blanket deploy authorization SHALL NOT waive `never_blanket` adapters or `never_unattended` deploy beads, which SHALL strictly require per-run `RoleAdmin` approval.

#### Scenario: High-blast `never_blanket` Terraform root refuses blanket deploy authorization

- **WHEN** `tehomio/tevel` has an active repo-level blanket deploy grant and a deploy targets an adapter marked `never_blanket = true` (such as `vault/prod`) without a per-run `RoleAdmin` approval
- **THEN** `POST /api/v1/repos/{repoId}/deploy` refuses with HTTP `409` citing `never_blanket`, dispatches no workflow, and records a `denied` audit entry
- **AND** a routine Terraform adapter (`never_blanket = false`, such as `homelab`) succeeds under the same blanket grant with HTTP `202`, claims once via GitHub OIDC (`409` on replay), and reports its non-secret result via `/result`

### Requirement: Operator drain hold state and removal suppression memory

`hub_drains` SHALL persist `hold_closeout`, `hold_reason`, and `held_by`. `PUT /api/v1/repos/{repoId}/drains/{beadId}/hold` SHALL be strictly `RoleAdmin`-only (`403` for `RoleSupervisor` and `RoleWorker`), allowing operators to park or release a drain. `POST /api/v1/repos/{repoId}/drains` SHALL accept `hold_closeout` and `hold_reason`, requiring `RoleAdmin` whenever `hold_closeout = true` (`403` for `RoleSupervisor`). When a `RoleAdmin` deletes a drain via `DELETE /api/v1/repos/{repoId}/drains/{beadId}`, `lotan-server` SHALL record operator-removal suppression memory in `hub_flow_state` (`unblock-suppress`) until the bead closes or a `RoleAdmin` explicitly re-drains it. `HubActionRelay.admitHubDrain` SHALL refuse operator-suppressed or held drains and SHALL always append new drains using `nextDrainRank`, never rank `0`.

#### Scenario: Supervisor cannot un-hold or re-admit an operator-removed epic drain

- **WHEN** an admin removes epic `E1` via `DELETE /api/v1/repos/{repoId}/drains/E1` and parks epic `E2` via `PUT /api/v1/repos/{repoId}/drains/E2/hold` with `hold_closeout = true`
- **THEN** `RoleSupervisor` calling `PUT .../drains/E2/hold` is refused `403` with a `denied` audit row, `UnblockFlow` attempting to re-admit `E1` is refused as operator-suppressed, and admitting an unsuppressed blocker `B3` appends `B3` at `nextDrainRank` rather than rank `0`
