## ADDED Requirements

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
