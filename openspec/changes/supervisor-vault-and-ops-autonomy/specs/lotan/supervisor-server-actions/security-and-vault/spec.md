## MODIFIED Requirements

### Requirement: Vault self-renewal and per-lease worker token brokering

`lotan-server` SHALL authenticate to Vault using configured `auth_method` (`"token"`, `"kubernetes"` re-reading the projected ServiceAccount JWT file on every login, or `"approle"` reading `role_id_file` and `secret_id_file`), caching the active non-token-file client token strictly in memory. `lotan-server` SHALL renew its own Vault token on a background schedule and, for `kubernetes` and `approle`, SHALL automatically re-login once on HTTP `403`, expiry, or max-TTL exhaustion, escalating `ErrReauth` only after `max_reauth_failures` (default `3`) consecutive login failures. `lotan-server` SHALL mint a short-lived, non-renewable, policy-scoped Vault token for each dispatched lease whose repository/workflow configures a worker Vault policy, SHALL persist only the Vault token accessor in `hub_vault_leases`, deliver the token over the authenticated `Connect` stream in `DispatchLease`, and revoke the accessor on `LeaseReport`, `AbortLease`, refusal, or expiry. Raw JWTs, AppRole secrets, and Vault tokens SHALL never be logged or persisted.

#### Scenario: Worker receives ephemeral lease Vault token and server revokes on completion

- **WHEN** `hubdispatch` leases a bead for a policy-configured repo to a worker
- **THEN** `DispatchLease.vault_token` carries the minted token, `hub_vault_leases` stores only its accessor, and the worker injects it into the run environment without writing it to the run journal
- **AND** when the worker sends `LeaseReport` (or the lease expires/aborts), `lotan-server` revokes the accessor in Vault and marks `revoked_at`

#### Scenario: Kubernetes Vault token hitting max-TTL re-logins silently with rotated SA JWT

- **WHEN** `lotan-server` uses `auth_method = "kubernetes"` and Vault returns HTTP `400` (`max ttl`) or HTTP `403` on renewal or lease minting
- **THEN** `lotan-server` re-reads `k8s_jwt_file`, logs in via `/v1/auth/<k8s_mount>/login`, retries the operation with the new in-memory token, emits zero `vault:reauth` wakes, and escalates `ErrReauth` only if login fails `max_reauth_failures` times in a row
