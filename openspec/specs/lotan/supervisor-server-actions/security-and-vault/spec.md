# lotan/supervisor-server-actions/security-and-vault Specification

## Purpose
Server-hosted security flows, CVE correlation, zero-echo secret-leak containment, credential rotation, AppSec audits, and Vault token brokering, seeding, diagnostics, pre-flight, and worker probe IPC.

## Requirements
### Requirement: Vault self-renewal and per-lease worker token brokering

`lotan-server` SHALL renew its own Vault token on a background schedule and
SHALL mint a short-lived, non-renewable, policy-scoped Vault token for each
dispatched lease whose repository/workflow configures a worker Vault policy.
`lotan-server` SHALL persist only the Vault token accessor in `hub_vault_leases`,
deliver the token over the authenticated `Connect` stream in `DispatchLease`,
and revoke the accessor on `LeaseReport`, `AbortLease`, refusal, or expiry.

#### Scenario: Worker receives ephemeral lease Vault token and server revokes on completion

- **WHEN** `hubdispatch` leases a bead for a policy-configured repo to a worker
- **THEN** `DispatchLease.vault_token` carries the minted token, `hub_vault_leases` stores only its accessor, and the worker injects it into the run environment without writing it to the run journal
- **AND** when the worker sends `LeaseReport` (or the lease expires/aborts), `lotan-server` revokes the accessor in Vault and marks `revoked_at`

### Requirement: Server-hosted SecurityFlow dual-source ingestion
`lotan-server` SHALL host a deterministic `security` flow (`SecurityFlow`) polling GitHub Dependabot and Secret Scanning alerts (skipping `403`/`404` cleanly) and accepting push CI findings (`generic`, `govulncheck`, `trivy`, `gitleaks`, `sarif`) at `POST /api/v1/security/ingest/{source}` (`AuthWebhook`, audited `security.ingest`).

#### Scenario: Private repo without GHAS skips gracefully
- **WHEN** `SecurityFlow` polls GitHub Secret Scanning on a private repo returning `403` or `404`
- **THEN** the poll skips cleanly without error-log storms or bogus beads

### Requirement: High/Critical CVE correlation with Renovate PRs
For `high` and `critical` CVEs, `SecurityFlow` SHALL correlate open Renovate/Dependabot PRs (fast-tracking green non-major PRs without guardrails, or raising a dedicated `security-cve-merge` card for major/guardrail PRs) and file a deduped P1 `security-cve` bead only when no healthy fix PR exists (`drain_mode = "auto"`, `max_open_beads = 3`, skipping `never_unattended`). A PR label carrying `needs-human` or `needs-spec`, in either half of a `dimension:value` label too, SHALL count as a guardrail and never be fast-tracked.

#### Scenario: High CVE correlates with green Renovate PR without duplicate bead
- **WHEN** `SecurityFlow` ingests a `high` CVE matching an open green non-major Renovate PR with zero guardrails
- **THEN** the finding links `pr_number`, fast-tracks merge pinned to the head SHA, and files no duplicate `security-cve` bead

#### Scenario: Medium CVE is stored without filing a bead
- **WHEN** `SecurityFlow` ingests a `medium` CVE under default `min_severity = "high"`
- **THEN** the finding is persisted in `hub_security_findings` and zero beads or wakes are emitted

### Requirement: Zero-echo secret-leak containment
All secret-leak ingest paths SHALL drop or scrub raw secret material synchronously before persistence (`ErrSecretEchoBlocked`), filing a deduped P0 `security-secret-leak` + `needs-human` bead (never auto-drained, never rewriting git history, never setting `deploy_hold`) and emitting an urgent wake that names `security` at risk (sev1). A run that could not check a repository (its tick failed, or security is disabled for it) SHALL leave that repository's open `security-secret-leak` escalation open, even when the run succeeded for another repository.

#### Scenario: Secret leak never echoes raw secret bytes
- **WHEN** `gitleaks` ingest reports a secret leak
- **THEN** zero raw secret bytes appear in `hub_security_findings`, the P0 `needs-human` bead, audit logs, or wakes

### Requirement: Hybrid server-only credential rotation with approval and cooldown gates
`lotan-server` SHALL rotate credentials strictly server-side via pure-Go Vault APIs (`RevokeLeaseID`, `RotateAppRoleSecretID`, `RotateKVv2Secret`) and `--supervisor-config` non-shell adapters (`hubrotate`), gated by `auto_rotate` (default `false` -> `RoleAdmin` `security-rotate` card), `rotation_cooldown`, and `verify_command`. A failed automatic rotation SHALL raise `security-rotation-failed`, naming `security` at risk when a leak triggered it and `production` when the credential changed but was not verified (sev1), and nothing otherwise (sev2, the digest). The `security-cve-approval` and `security-rotate-approval` wakes SHALL name nothing at risk (sev2): the approval card asks the person.

#### Scenario: Admin approval executes rotation and enforces cooldown
- **WHEN** `RoleAdmin` approves a `security-rotate` card via `POST /api/v1/approvals/{approvalId}/decide`
- **THEN** `lotan-server` runs the Vault/adapter rotation and `verify_command`, audits `approval.decide` and `security.rotate`, publishes SSE `security`, and blocks immediate re-rotation under `rotation_cooldown`

#### Scenario: Supervisor role is refused on manual rotation and approval decisions
- **WHEN** a `RoleSupervisor` token calls `POST /api/v1/repos/{repoId}/security/rotate` or approves a `security-rotate` card
- **THEN** `lotan-server` responds `403` and performs no rotation

### Requirement: Periodic opt-in AppSec audits and read-only security HTTP/SSE routes
When `[security.audit] enabled = true`, `SecurityFlow` SHALL read `[security_trigger]` from bare Git mirrors without checkout and file a deduped P2 `security-audit` bead per interval. `lotan-server` SHALL serve repo-scoped `GET /api/v1/repos/{repoId}/security/{summary,findings,findings/{findingId},rotations}`, `POST .../security/audit`, emit SSE `security`, and persist in `hubstore` migration v11.

#### Scenario: Scheduled audit skips repo with empty security_trigger
- **WHEN** `[security.audit]` is enabled for a repo whose `.agents/lifecycle.toml` has an empty `[security_trigger]`
- **THEN** `SecurityFlow` records a `skipped` audit entry and files no `security-audit` bead

### Requirement: Server-mediated Vault diagnostics and ephemeral policy tokens

`lotan-server` SHALL expose repo-scoped `GET .../vault/status` and `POST .../vault/probe` for `RoleAdmin` and scoped `RoleSupervisor` (`403` for `RoleWorker`; `503` if unconfigured). Configured `probe_policy` SHALL mint a single-op child token (fail-closed, revoked on `defer`). `probe` SHALL evaluate KV-v2 metadata, optional key names, and Vault ACLs/roles into `present`, `missing`, `policy-denied`, or `reader-missing`, auditing `vault.probe` with zero secret echo.

#### Scenario: Probe distinguishes missing secret, missing reader, policy denial, and present secret without echoing values

- **WHEN** an authorized supervisor posts `POST /api/v1/repos/{repoId}/vault/probe` targeting an allowlisted KV-v2 path with `checkKeys: true`, `requiredKeys`, and `readerAuthRole`
- **THEN** `lotan-server` mints and revokes an ephemeral `probe_policy` child token, returns `reader-missing` when the auth role or policy returns `404`, `policy-denied` when the ACL denies or omits `read` on `<mount>/data/<path>` (or fails to parse), `missing` when the secret or any required key is absent, and `present` when both secret/keys and reader `read` capability are satisfied
- **AND** neither the HTTP response nor the `vault.probe` audit row contains any secret value or Vault token

#### Scenario: Configured operation policy fails closed when child token minting is refused

- **WHEN** `[vault]` configures `probe_policy` or `seed_policy` and Vault returns HTTP `403` on `/v1/auth/token/create`
- **THEN** `lotan-server` fails the request closed and MUST NOT retry the operation with the server's own broker token

### Requirement: Immutable server-generated mechanical secret seeding with CAS

`POST /api/v1/repos/{repoId}/vault/seed` SHALL generate server-side mechanical secrets (`ssh-ed25519`, `random`, `uuid`, `password-hash`) under an ephemeral `seed_policy` token when configured, rejecting caller literals. It SHALL default to `create-only` (`cas=0` -> `409`), support opt-in `add-missing-keys` (never overwriting keys), refuse `source = "human"` (`403`) even under `seed_prefixes`, and audit `vault.seed` with zero secret echo.

#### Scenario: Create-only and add-missing-keys seeding enforce CAS and zero secret echo

- **WHEN** an authorized caller seeds a registered `source = "mechanical"` `ssh-ed25519` secret in default `create-only` mode
- **THEN** `lotan-server` mints and revokes an ephemeral `seed_policy` token, writes `{private_key, public_key}` with `cas=0`, returns `201` containing only `publicKey` and `SSH SHA256` fingerprint, and audits `vault.seed` with zero private-key bytes
- **AND** a second `create-only` request to the same path fails with `409 already-exists`
- **AND** an `add-missing-keys` request on a multi-key secret adds only absent keys using `cas=current_version` without overwriting existing keys

#### Scenario: Explicit human secret is denied even under a repo seed prefix

- **WHEN** `[repos."org/repo".vault]` sets `seed_prefixes = ["kv/app/"]` and `[vault.secrets."ext-api"]` registers `kv/app/external-api` with `source = "human"`
- **THEN** `POST /api/v1/repos/{repoId}/vault/seed` for `kv/app/external-api` fails with HTTP `403 human-secret-denied` and writes nothing to Vault

### Requirement: Fail-closed `hubdeploy` Vault pre-flight before adapter execution

`hubdeploy.Executor` SHALL run merged declarative and additive request `preflight_vault` checks after hold and approval checks and before minting deploy tokens or running adapter commands. `auto_seed_mechanical` SHALL default to `false`, seeding authorized `missing` mechanical secrets only when enabled. Any non-`present` verdict SHALL fail closed with HTTP `409 vault-preflight-failed`, record a `denied` `deploy.exec` audit row, and attach verdicts to `DeployRunner`'s `deploy-failed` wake.

#### Scenario: Deploy pre-flight blocks rollout on reader policy denial and auto-seeds only when opted in

- **WHEN** `POST /api/v1/repos/{repoId}/deploy` targets an approved adapter whose `preflight_vault` check returns `policy-denied` or `reader-missing`
- **THEN** `lotan-server` returns HTTP `409 vault-preflight-failed` with the non-secret pre-flight verdicts, executes no adapter command, and records a `denied` `deploy.exec` audit row
- **AND** when a check has `auto_seed_mechanical = true` for a `missing` mechanical secret whose reader policy allows read, pre-flight seeds the secret, verifies `present`, audits `vault.seed`, and proceeds to execute the adapter

### Requirement: Lease-bound worker gRPC Vault probe on `HubService.Connect`

`HubService.Connect` SHALL add `ConnectRequest.vault_probe` (field `12`) and `ConnectResponse.vault_probe_result` (field `9`). `lotan-server` SHALL handle `VaultProbeRequest` off the receive loop, fence `(lease_id, fencing_token)` against live leases owned by `client_id`, scope probing to `lease.HubRepoID`'s allowlist, audit `vault.probe` for `RoleWorker`, and return zero secret values. Workers SHALL have no seed RPC.

#### Scenario: Live worker lease probes allowlisted secret while stale or unauthorized lease is fenced

- **WHEN** a connected worker sends `VaultProbeRequest` with its live `(lease_id, fencing_token)` for an allowlisted secret in `lease.HubRepoID`
- **THEN** `lotan-server` executes the probe under `probe_policy`, audits `vault.probe` for the worker, and returns `VaultProbeResponse` with the verdict and zero secret values
- **AND** a `VaultProbeRequest` presenting an expired, aborted, foreign, or stale-fencing-token `lease_id` is refused with `ERROR_CODE_REFUSED` and a `denied` audit row
