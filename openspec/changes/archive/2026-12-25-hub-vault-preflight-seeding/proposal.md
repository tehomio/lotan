# Proposal: Hub-Mediated Vault Pre-Flight Diagnostics & Mechanical Secret Seeding (`hub-vault-preflight-seeding`)

## Problem

When Vault lifecycle management moved to `lotan-server` (`internal/hubvault` + `[vault]` / `[flows.vault]`), `.lotan/skills/lotan-supervisor-vault.md` was locked down to "escalation only — never touch Vault" without server-mediated diagnostic or mechanical-seeding verbs. In live incident `tehomio/tevel` `tevel-notkkf.14`, two operational gaps surfaced immediately:

1. **No Vault pre-flight distinguishing missing secrets from unapplied reader ACLs:** A deploy worker rolled a live Helm upgrade (Jellyfin G-binary cutover) and triggered a ~10-minute outage and rollback because Vault Secrets Operator (VSO) received HTTP `403` on `kv/data/jellyfin/rffmpeg-ssh`. Neither the supervisor nor deploy pre-flight could probe whether a secret was absent (`404`), missing required keys, or unreadable by the target VSO auth role/policy (`403` / missing role or policy).
2. **Mechanical secrets still escalated to humans:** Self-generated internal secrets (random Ed25519 SSH keypairs, random internal tokens/passwords, UUIDs, bcrypt password/hash pairs) still required human intervention instead of being generated and written to Vault server-side with zero LLM exposure.

## Scope

### In scope
- **Pure-Go Vault diagnostics, ACL evaluation, and mechanical seeding (`internal/hubvault`):**
  - Read-only Vault health/status (`Status`), strict KV-v2 `/metadata/` probing with opt-in server-side key-name projection (`/data/` returning sorted key names and presence booleans only, zero values), and pure-Go Vault HCL/JSON ACL policy & auth-role capability evaluation distinguishing `present`, `missing`, `policy-denied`, and `reader-missing`.
  - Ephemeral single-operation child token minting (`probe_policy` / `seed_policy`, `renewable: false`, short TTL, revoked on `defer`, fail-closed when configured, falling back to the server broker token only when unset).
  - Pure-Go mechanical secret generation (`ssh-ed25519`, `random`, `uuid`, `password-hash`) backed by `golang.org/x/crypto` (added in its own dedicated dependency PR per `go.mod` policy), with KV-v2 CAS create-only default (`cas=0` -> `409 already-exists`) and opt-in `add-missing-keys` (`cas=current_version`, never overwriting existing keys, rejecting mismatched partial pairs), strictly server-generated values only.
- **Trusted server-only config gating (`internal/hubcmd`):**
  - Extend `--supervisor-config` with `[vault]` operational policy/TTL/mount fields, `[vault.secrets."<id>"]` hybrid registry (`source = "mechanical"|"human"`, generator specs, required keys, optional reader policy/role), `[repos."<id>".vault]` per-repo `probe_prefixes` / `seed_prefixes` allowlists (fail-closed; explicit `source = "human"` always wins), and declarative `preflight_vault` on `[deploy.adapters.<name>]` and `[repos."<id>".deploy]`.
- **Server HTTP API, `hubdeploy` pre-flight, and lease-bound worker gRPC probe (`internal/hubserver`, `internal/hubdeploy`, `internal/hubsupervisor`, `proto/lotan/hub/v1/hub.proto`):**
  - Supervisor/admin HTTP endpoints `GET /api/v1/repos/{repoId}/vault/status`, `POST /api/v1/repos/{repoId}/vault/probe`, and `POST /api/v1/repos/{repoId}/vault/seed` behind repo-scoped `RoleSupervisor`/`RoleAdmin` auth and immutable `hub_action_audit` rows (`vault.probe`, `vault.seed`) with zero secret echo.
  - Fail-closed Vault pre-flight in `hubdeploy.Executor` (declarative adapter/repo requirements + additive per-request `preflightVault` overrides on `POST /api/v1/repos/{repoId}/deploy`, `auto_seed_mechanical = false` default), returning `409 vault-preflight-failed` before any adapter command executes.
  - Additive `ConnectRequest.vault_probe = 12` / `ConnectResponse.vault_probe_result = 9` on `HubService.Connect` (reserving `ConnectResponse = 8` for `lotan-q1xvd`), fenced by `(lease_id, fencing_token)` and scoped strictly to `lease.HubRepoID`, bridged into sandboxed worker panes via atomic run-directory IPC files (`internal/worker/vault_probe.go`) so workers never gain network access to `lotan-server` or read hub/Vault tokens.
- **CLI & skill surfaces (`internal/cli`, `.lotan/skills`):**
  - Supervisor verbs `lotan supervisor vault status|probe|seed` (preserving bare `lotan supervisor vault [--json]` plugin output) and `--preflight-secret` / `--preflight-auto-seed` flags on `lotan supervisor deploy run`.
  - Worker read-only verb `lotan vault probe` (strictly probe-only, requires `$LOTAN_HUB_LEASE`).
  - Updated `.lotan/skills/lotan-supervisor-vault.md`, `lotan-supervisor-deploy.md`, `lotan-deploy.md`, and `lotan-supervisor.md` (with refreshed eval suites), rendered adapters, and mandatory skill evaluation pass.

### Out of Scope
- Any `internal/hubui/` React dashboard changes (V1 reuses the existing Audit view for `vault.probe` and `vault.seed` rows).
- Any `hubstore` schema migrations (0 migrations; all audit entries use existing `hub_action_audit`).
- Caller-supplied literal secret values, overwriting existing keys, or secret rotation/revocation (owned by `appsec-review-and-cve-triage` in `internal/hubvault/rotate.go`).
- Granting worker sandboxes direct network access to `lotan-server`, hub tokens, Vault admin/seed tokens, or `lotan vault seed`.
- Non-KV-v2 secret engines or Vault Enterprise namespace-crossing auth delegation beyond the configured `[vault] namespace`.

## Settled decisions

- **D1 (Probe semantics):** Strict KV-v2 `/metadata/` default + optional server-side key-name projection (reading `/data/` server-side and returning only sorted key names & presence booleans, zero values) + Go-native Vault ACL policy & auth-role capability evaluation distinguishing `present`, `missing`, `policy-denied`, and `reader-missing`.
- **D2 (Vault broker privilege separation):** `lotan-server` mints ephemeral single-op child tokens (`renewable: false`, revoked on `defer`) from configured `probe_policy` / `seed_policy` (falling back to server broker token if unset), combined with Go-enforced allowlists and KV-v2 CAS.
- **D3 (Trusted config gating):** Hybrid secret registry (`source = "mechanical"|"human"`, `generator`, `keys`, optional reader policy/role) plus optional per-repo prefix allowlists in trusted server-only `--supervisor-config` (fail-closed; explicit `source = "human"` always wins over prefix allowlists).
- **D4 (Caller surfaces & worker isolation):** Lease-bound worker gRPC probe-only (`lotan vault probe` over worker `Connect` stream, never exposing Vault or Hub supervisor tokens to sandboxes) + supervisor HTTP `status`/`probe`/`seed` (`lotan supervisor vault status|probe|seed`) + server-side `hubdeploy` pre-flight.
- **D5 (Immutability & inputs):** Create-only by default (`cas=0` -> `409 already-exists`), opt-in `add-missing-keys` (`cas=current_version`, never overwrites existing keys), strictly server-generated values only (no caller literals).
- **D6 (V1 generators):** `ssh-ed25519` (returns `public_key` + `SHA256` fingerprint only), `random` (`hex`|`base64`|`base64url`|`alphanumeric`, `16..128`), `uuid` (UUIDv4), and `password-hash` (random password + `bcrypt` hash pair, fingerprints only), backed by `golang.org/x/crypto` in a dedicated dependency PR.
- **D7 (`hubdeploy` pre-flight):** Declarative adapter/repo `preflight_vault` in `--supervisor-config` plus optional per-request overrides on `POST /api/v1/repos/{repoId}/deploy`, fail-closed before adapter execution; `auto_seed_mechanical` defaults to `false` (opt-in).
- **D8 (UI & supervisor triage):** Zero `internal/hubui/` changes in V1 (reuse existing Audit view); on `reader-missing`/`policy-denied`, supervisor blocks/defers deploy, files/links a prereq bead, and escalates only when human apply/external secret is required.

## Sequencing & Reservations

- **Wave 9 scheduling:** Slots at **Wave 9**. At publish time, BOTH the epic and all Wave-1 children (`go-dep-xcrypto-hubvault-generate`, `proto-worker-vault-probe`) MUST be wired with `--blocked-by lotan-q1xvd` and `--blocked-by lotan-rmmq` due to shared touchpoints in `internal/hubvault/`, `internal/hubdeploy/`, `POST /deploy`, `proto/lotan/hub/v1/hub.proto`, `.lotan/skills/lotan-deploy.md`, and `.lotan/skills/lotan-supervisor.md`.
- **Database migrations:** Zero `hubstore` migrations (v5–v10 are reserved by earlier epics).
- **Proto field reservations:** `ConnectResponse.vault_probe_result = 9` (leaving `= 8` reserved for `lotan-q1xvd`'s `deploy_auth_state`); `ConnectRequest.vault_probe = 12`.
- **Tier-1 IT budget:** Adds **+1** consolidated Tier-1 scenario (`IT-HUB-19`), bringing fleet total from `58/60` to `59/60` (preserving headroom under the 60-scenario hard ceiling).

## Affected Specs

- `lotan/supervisor-server-actions`
- `lotan/cli`
- `lotan/configuration`
- `lotan/payload`
- `lotan/worker`
