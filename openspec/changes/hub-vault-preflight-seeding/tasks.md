# Tasks: Hub-Mediated Vault Pre-Flight Diagnostics & Mechanical Secret Seeding (`hub-vault-preflight-seeding`)

> **Wave 9 Sequencing Requirement:** This epic slots at **Wave 9**. At publish time, BOTH the epic AND all Wave-1 children (`go-dep-xcrypto-hubvault-generate`, `proto-worker-vault-probe`) MUST be wired with `--blocked-by lotan-q1xvd` and `--blocked-by lotan-rmmq` due to shared touchpoints in `internal/hubvault/`, `internal/hubdeploy/`, `POST /deploy`, `proto/lotan/hub/v1/hub.proto`, `.lotan/skills/lotan-deploy.md`, and `.lotan/skills/lotan-supervisor.md`.
>
> **Reservations:** 0 `hubstore` migrations; `proto/lotan/hub/v1/hub.proto` uses `ConnectRequest.vault_probe = 12` and `ConnectResponse.vault_probe_result = 9` (leaving `ConnectResponse = 8` for `lotan-q1xvd`); Tier-1 integration test uses single consolidated `IT-HUB-19` (+1 scenario, 59/60 total).

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and relevant linters) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Dedicated Dependency PR & Proto/Worker IPC Contract (2 parallel, strictly file-disjoint) ----
  - id: go-dep-xcrypto-hubvault-generate
    title: Add golang.org/x/crypto dependency, register entry, and pure-Go mechanical secret generators
    owner: mid-engineer
    depends_on: []
    files:
      - go.mod
      - go.sum
      - .agents/docs/decisions/shachar-go-dependencies.md
      - internal/hubvault/generate.go
      - internal/hubvault/generate_test.go
    spec: |
      Strictly honor go.mod dependency PR policy (ONLY go.mod, go.sum, dependency register entry, and first consumer):
      - Add direct require `golang.org/x/crypto` in go.mod/go.sum and run `go mod tidy` only within this PR.
      - Add register entry in `.agents/docs/decisions/shachar-go-dependencies.md` for `golang.org/x/crypto` (replaces nothing in-tree; provides OpenSSH Ed25519 key marshalling/fingerprints via `x/crypto/ssh` and `x/crypto/bcrypt` for `internal/hubvault/generate.go`; pure Go, BSD-3-Clause, Google/Go team maintained; zero new transitive deps beyond already-present `golang.org/x/sys`).
      - Create `internal/hubvault/generate.go`:
        - Define `GeneratorKind` constants (`GeneratorSSHEd25519 = "ssh-ed25519"`, `GeneratorRandom = "random"`, `GeneratorUUID = "uuid"`, `GeneratorPasswordHash = "password-hash"`), `KeyGeneratorSpec`, `SecretGeneratorSpec`, `GeneratedKeyMeta{Key string; Length int; SHA256 string; BcryptCost int}`, and `GeneratedSecret{Values map[string]string; PublicKey string; Fingerprint string; Keys []GeneratedKeyMeta}`.
        - Implement `Validate() error` enforcing:
          - `ssh-ed25519`: optional single-line printable ASCII `comment` (<=128, default `"lotan-generated"`), `private_key_field` (default `"private_key"`), `public_key_field` (default `"public_key"`), distinct valid key names.
          - `random`: `encoding` in `{hex, base64, base64url, alphanumeric}` (default `"base64url"`), `length` in `16..128` (default `32`), `value_field` (default `"value"`).
          - `uuid`: RFC 4122 lowercase UUIDv4, `value_field` (default `"value"`).
          - `password-hash`: `encoding` in `{hex, base64, base64url, alphanumeric}` (default `"base64url"`), `length` in `16..72` (default `32`, capped at 72 bytes to prevent silent bcrypt truncation), `bcrypt_cost` in `10..14` (default `12`), `password_field` (default `"password"`), `hash_field` (default `"password_hash"`).
          - Multi-key `Keys map[string]KeyGeneratorSpec` (mutually exclusive with top-level `Generator`) supporting per-key `random` and `uuid` generators.
        - Implement `Generate(spec SecretGeneratorSpec) (GeneratedSecret, error)` using `crypto/rand`, `crypto/ed25519`, `golang.org/x/crypto/ssh`, and `golang.org/x/crypto/bcrypt`.
        - Ensure `GeneratedSecret.PublicKey` / `Fingerprint` / `Keys` carry ZERO private keys, passwords, bcrypt hashes, random values, or UUID values (for `ssh-ed25519`, return `public_key` + `ssh.FingerprintSHA256` and key lengths only, never hash the private key).
      - Create `internal/hubvault/generate_test.go` testing all 4 generators, multi-key generation, bounds validation (e.g. length 15/129, password-hash length 73, bcrypt cost 9/15), OpenSSH key parsing + `bcrypt.CompareHashAndPassword`, and zero secret leakage in metadata projections.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: proto-worker-vault-probe
    title: Add additive VaultProbe messages on HubService.Connect and worker run-dir IPC protocol
    owner: mid-engineer
    depends_on: []
    files:
      - proto/lotan/hub/v1/hub.proto
      - internal/worker/vault_probe.go
      - internal/worker/vault_probe_test.go
    spec: |
      - `proto/lotan/hub/v1/hub.proto`:
        - Add `VaultProbeRequest vault_probe = 12;` to `ConnectRequest.body` oneof (verify against origin/main after lotan-q1xvd merges).
        - Add `VaultProbeResponse vault_probe_result = 9;` to `ConnectResponse.body` oneof (explicitly leaving field 8 for `lotan-q1xvd`'s `deploy_auth_state`).
        - Define `VaultProbeRequest` (`request_id`, `lease_id`, `fencing_token` uint32, `secret_id`, `mount`, `path`, `check_keys`, `required_keys`, `reader_policy`, `reader_auth_role`, `reader_auth_mount`) and `VaultProbeResponse` (`request_id`, `error_code` ErrorCode, `error_message`, `verdict`, `mount`, `path`, `secret_exists`, `current_version` int32, `keys_checked`, `keys`, `missing_keys`, `reader_checked`, `reader_exists`, `reader_allowed`, `evaluated_policies`, `missing_policies`, `eval_error`, `detail`, `source`). Use zero 64-bit integer types per hub.proto header.
        - Run `mise run go:generate` to verify protobuf compilation (do not commit gitignored `*.pb.go`).
      - `internal/worker/vault_probe.go`:
        - Define shared `type HeldLeaseDir struct { LeaseID string; FencingToken uint32; RunID string; RunDir string }` so both `internal/scheduler` and `internal/hubclient` reference one canonical type without import cycles.
        - Define schemas `VaultProbeReqSchema = "lotan.worker.vault-probe-req/v1"` and `VaultProbeRespSchema = "lotan.worker.vault-probe-resp/v1"`, filename prefixes `VaultProbeReqPrefix = "vault-probe-req-"`, `VaultProbeRespPrefix = "vault-probe-resp-"`, max payload `16 KiB`, `VaultProbeIPCRequest`, `VaultProbeIPCResponse`, `VaultProbeIPCResult`.
        - Implement `RequestVaultProbe(ctx context.Context, runDir string, req VaultProbeIPCRequest, poll time.Duration) (VaultProbeIPCResponse, error)`: generates 16-hex `request_id`, writes `.vault-probe-req-<id>.tmp` (0600) and atomically renames to `vault-probe-req-<id>.json`, polls for `vault-probe-resp-<id>.json` with `time.NewTicker` (no `time.Sleep`) until `ctx.Done()`, reads and deletes response (and cleans up request on timeout/cancel).
        - Implement host helpers `ClaimVaultProbeRequests(runDir string) ([]ClaimedVaultProbe, error)` (atomic rename to `.inflight`, size cap, JSON parse), `WriteVaultProbeResponse(runDir, requestID string, resp VaultProbeIPCResponse) error` (atomic 0600 tmp + rename), and `RemoveVaultProbeFiles(runDir string)` (removes all `vault-probe-*` / `.vault-probe-*` files).
      - `internal/worker/vault_probe_test.go`: test atomic round-trip, concurrent requests, oversized request rejection, context timeout cleanup, and `RemoveVaultProbeFiles`.
    acceptance_tests: |
      `mise run go:generate`, `mise run repo:lint` (including `buf lint`), `mise run go:test:race`, and `mise run go:lint` pass.

  # ---- Wave 2: Vault ACL/Probe/Seed/Policy Engine & Host Worker IPC Relay (2 parallel, strictly file-disjoint) ----
  - id: hubvault-probe-acl-seed
    title: Implement ephemeral op-token minting, Vault HCL/JSON ACL evaluator, Status/Probe/Seed, and trusted policy resolver
    owner: senior-engineer
    depends_on:
      - go-dep-xcrypto-hubvault-generate
    files:
      - internal/hubvault/vault.go
      - internal/hubvault/acl.go
      - internal/hubvault/acl_test.go
      - internal/hubvault/policy.go
      - internal/hubvault/policy_test.go
      - internal/hubvault/probe.go
      - internal/hubvault/probe_test.go
      - internal/hubvault/seed.go
      - internal/hubvault/seed_test.go
      - internal/hubvault/fakevault_test.go
    spec: |
      - Keep `internal/hubvault/rotate.go` untouched (zero collision with `appsec-review-and-cve-triage`).
      - `internal/hubvault/vault.go`:
        - Generalize `op` extraction in `Client.do` (trim `/v1/` prefix) without changing existing token-API error semantics; support a `256 KiB` response cap for KV-v2/ACL reads with explicit `limit+1` truncation detection so oversized policies or payloads fail closed cleanly.
        - Add `(c *Client) withOpToken(ctx context.Context, policy, op string, ttl time.Duration, fn func(token string) error) (revokeWarn string, err error)`:
          - When `policy == ""`: uses `c.serverToken()` and does not revoke.
          - When `policy != ""`: calls `POST /v1/auth/token/create` with `policies: [policy]`, `renewable: false`, `ttl`, `display_name: "lotan-op-"+op`, `meta: {"source":"lotan-server","op":op}`. Fail closed on any mint error (never silently fall back to server token). Always revokes via `defer c.RevokeAccessor(rctx, accessor)` with 5s detached timeout; records non-secret warning on revoke failure.
      - `internal/hubvault/acl.go`:
        - Pure-Go Vault ACL policy parser `ParseACLPolicy(raw string) (*ACLPolicy, error)` accepting both JSON (`{"path": {...}}`) and HCL (`path "..." { capabilities = [...] }`, legacy `policy = "read"|"write"|"sudo"|"deny"`, `#`/`//`/`/* */` comments, safely skipping parameter blocks). Return `ErrPolicyParse` on invalid syntax.
        - Implement `EvaluatePolicies(policies []*ACLPolicy, targetPath string) (capabilities []string, allowedRead bool)` matching Vault `NewACL` / `pathRules`: merge rules across all policies keyed by exact normalized rule path (unioning capabilities per pattern, with `"deny"` winning on that pattern), then select one winning rule (exact match > later first wildcard > not ending in `*` > fewer `+` segments > longer path > lexicographically greater), with `"root"` allow and `"sudo"` not implying `"read"`.
      - `internal/hubvault/policy.go`:
        - Define `SecretSource` (`SourceMechanical = "mechanical"`, `SourceHuman = "human"`), `SecretSpec`, `RepoVaultPolicy`, `VaultPolicyConfig`, and `PolicyResolver`.
        - Implement `Validate()` refusing duplicate `(mount, path)`, `source="human"` with generator/keys, invalid mounts/paths/prefixes (prefixes must be `<mount>/<subpath>/`).
        - Implement `AuthorizeProbe(hubRepoID, repoName string, req ProbeRequest) (ResolvedProbe, error)` and `AuthorizeSeed(hubRepoID, repoName string, req SeedRequest) (ResolvedSeed, error)`: fail-closed by default; explicit `source = "human"` ALWAYS wins over `seed_prefixes` returning `ErrHumanSecretDenied`; registered `source = "mechanical"` enforces its configured generator spec; unknown paths return `ErrPathNotAllowed`.
      - `internal/hubvault/probe.go`:
        - Export `ValidateVaultMount`, `ValidateVaultPath`, `ValidateVaultKeyName`, `ValidateVaultPrefix`.
        - Implement `Client.Status(ctx)` (`GET /v1/sys/health?standbyok=true&perfstandbyok=true` + `GET /v1/auth/token/lookup-self`, zero raw token/accessor).
        - Implement `Client.Probe(ctx, req)`: ephemeral `probe_policy` token -> `GET /v1/<mount>/metadata/<path>` (checking `destroyed`/`deletion_time`) -> optional `GET /v1/<mount>/data/<path>` server-side key-name projection (discarding all values immediately) -> optional `GET /v1/auth/<auth_mount>/role/<role>` (`token_policies` + legacy `policies`; `unsupported_auth_method` fail-closed if absent) + `GET /v1/sys/policies/acl/<policy>` -> exact verdict precedence (`probe-token 403 -> policy-denied` > `reader-missing` > `reader policy-denied` > `missing` [path or required keys] > `present`).
      - `internal/hubvault/seed.go`:
        - Implement `Client.Seed(ctx, req)`: ephemeral `seed_policy` token -> `create-only` (`cas=0` -> `ErrAlreadyExists`) or `add-missing-keys` (`GET /data/` -> never overwrite existing non-empty keys -> refuse partial pair on `ssh-ed25519`/`password-hash` with `ErrPartialPairExists` -> noop if all keys exist -> merge + `POST /data/` with `cas=current_version` -> `ErrCASConflict` on CAS mismatch). Strictly server-generated values only; zero secret echo in result/errors.
      - Extend `fakevault_test.go` and write comprehensive unit tests in `acl_test.go`, `policy_test.go`, `probe_test.go`, `seed_test.go`.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: hubclient-scheduler-vault-ipc
    title: Bridge worker run-directory Vault probe IPC over host HubWorker and HubService.Connect
    owner: mid-engineer
    depends_on:
      - proto-worker-vault-probe
    files:
      - internal/scheduler/hub_worker.go
      - internal/scheduler/hub_worker_test.go
      - internal/hubclient/worker.go
      - internal/hubclient/client.go
      - internal/hubclient/worker_test.go
      - internal/hubclient/fakeworkerhub_test.go
      - internal/cli/hub_client.go
    spec: |
      - `internal/scheduler/hub_worker.go`:
        - Record `runDir` (via `s.Config.RunDir(runID)`) on `hubLease` when held/restored; add `HeldLeaseDirs() []worker.HeldLeaseDir` on `*HubWorker` (using `worker.HeldLeaseDir` from `internal/worker/vault_probe.go`).
        - Update `RemoveRunVaultFiles(runDir)` to also call `worker.RemoveVaultProbeFiles(runDir)`.
      - `internal/hubclient/worker.go` & `client.go`:
        - Extend `hubclient.Worker` interface with `HeldLeaseDirs() []worker.HeldLeaseDir` (implemented by `*scheduler.HubWorker` and `fakeworkerhub_test.go`).
        - In `session`: add `vaultProbes map[string]chan *hubpb.VaultProbeResponse` under `s.mu`, route `*hubpb.ConnectResponse_VaultProbeResult` to the waiting channel, and cancel all waiters on session end.
        - In `workerLoop`: start a session-scoped goroutine scanning `w.HeldLeaseDirs()` on a `100ms` ticker via `worker.ClaimVaultProbeRequests(dir)`, dispatching each claimed request onto a semaphore-bounded goroutine so one slow 15s probe never stalls concurrent panes:
          - Verify `req.LeaseID == lease.LeaseID` (write `ERROR_CODE_REFUSED` response immediately on mismatch).
          - Stamp authoritative `lease.FencingToken`, register waiter channel, send `ConnectRequest_VaultProbe`, wait up to `15s` (or `ctx.Done()`), and write `worker.WriteVaultProbeResponse(dir, req.RequestID, ...)`.
      - `internal/cli/hub_client.go`: ensure `startHubClient` wiring compiles cleanly with the extended `Worker` interface (already passes `*scheduler.HubWorker`).
      - Add unit tests in `hub_worker_test.go` and `worker_test.go` covering live round-trip, mismatched `lease_id` refusal, disconnect/timeout error response, and `RemoveRunVaultFiles` cleanup.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  # ---- Wave 3: hubdeploy Pre-Flight & CLI Commands (2 parallel, strictly file-disjoint) ----
  - id: hubdeploy-vault-preflight
    title: Add fail-closed Vault pre-flight to hubdeploy.Executor and DeployRunner wake propagation
    owner: mid-engineer
    depends_on:
      - hubvault-probe-acl-seed
    files:
      - internal/hubdeploy/preflight.go
      - internal/hubdeploy/preflight_test.go
      - internal/hubdeploy/executor.go
      - internal/hubdeploy/executor_test.go
      - internal/hubdeploy/fake.go
      - internal/hubsupervisor/adapters.go
      - internal/hubsupervisor/adapters_flow_test.go
    spec: |
      - `internal/hubdeploy/preflight.go`:
        - Define `ErrVaultPreflightFailed`, `VaultPreflightSpec` (`SecretID`, `Mount`, `Path`, `CheckKeys`, `RequiredKeys`, `ReaderPolicy`, `ReaderAuthRole`, `ReaderAuthMount`, `AutoSeedMechanical`, `SeedMode`), `VaultPreflightResult` (non-secret verdict/path/reader/seeded/fingerprint/publicKey summary), `VaultPreflightError{Results []VaultPreflightResult; Cause error}` (wrapping `ErrVaultPreflightFailed`), and `VaultPreflighter` interface `Check(ctx context.Context, hubRepoID string, specs []VaultPreflightSpec) ([]VaultPreflightResult, error)`.
        - Implement `MergePreflightSpecs(declarative, request []VaultPreflightSpec) []VaultPreflightSpec` (strictly additive: request entries append and never drop or weaken declarative checks).
      - `internal/hubdeploy/executor.go` & `fake.go`:
        - Add `PreflightVault []VaultPreflightSpec` to `DeployAdapterConfig` and `Request`, `VaultPreflight VaultPreflighter` to `Executor`, and `Preflight []VaultPreflightResult` to `Result`.
        - Validate `PreflightVault` specs in `DeployAdapterConfig.Validate()` (`seed_mode` in `""|"create-only"|"add-missing-keys"`, non-empty `SecretID` or `Path`).
        - In `Executor.Execute`: run merged `PreflightVault` AFTER `DeployHold` and `Approval` checks and BEFORE minting the adapter's `VaultPolicy` token or running `cfg.Command`. If `len(merged) > 0 && e.VaultPreflight == nil`, fail closed with `ErrVaultPreflightFailed`. On any non-`present` result, return `Result{BlastRadius: blast, Preflight: results}` + `*VaultPreflightError` without running the adapter.
      - `internal/hubsupervisor/adapters.go`:
        - Pass repo-level `PreflightVault` (via optional `Preflight func(hubRepoID string) []hubdeploy.VaultPreflightSpec` on `DeployRunner`) into `hubdeploy.Request`.
        - Recognize `errors.Is(err, hubdeploy.ErrVaultPreflightFailed)` in `DeployRunner.audit` (`AuditDenied`) and attach non-secret `preflight` results in `WakeDeployFailed.Facts["preflight"]`.
      - Add tests in `preflight_test.go`, `executor_test.go`, and `adapters_flow_test.go` verifying fail-closed ordering, additive merge, zero command execution on failure, and `WakeDeployFailed` facts.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: cli-supervisor-and-worker-vault
    title: Add lotan supervisor vault status|probe|seed, deploy preflight flags, and worker lotan vault probe
    owner: junior-engineer
    depends_on:
      - proto-worker-vault-probe
      - hubclient-scheduler-vault-ipc
    files:
      - internal/cli/vault_cmd.go
      - internal/cli/vault_cmd_test.go
      - internal/cli/dispatch.go
      - internal/cli/argv.go
      - internal/cli/admission_cmd.go
      - internal/cli/supervisor_server_actions.go
      - internal/cli/supervisor_server_actions_test.go
      - internal/cli/supervisor_cmd.go
      - internal/itaudit/manifests.go
    spec: |
      - `internal/cli/supervisor_server_actions.go` & `supervisor_cmd.go`:
        - Add `supervisorVaultVerb = "vault"` to `isSupervisorServerAction` ONLY when `len(argv) > 1 && (argv[1] == "status" || argv[1] == "probe" || argv[1] == "seed")` so bare `lotan supervisor vault [--json]` keeps routing to `runSupervisorBuiltinPlugin` unchanged!
        - Add builders:
          - `vault status`: `--hub-repo R [--json]` -> `GET /api/v1/repos/{R}/vault/status`
          - `vault probe`: `--hub-repo R (--secret-id ID | [--mount M] --path P) [--check-keys] [--require-key K]... [--reader-policy P] [--reader-auth-role R] [--reader-auth-mount M] [--json]` -> `POST /api/v1/repos/{R}/vault/probe`
          - `vault seed`: `--hub-repo R (--secret-id ID | [--mount M] --path P --generator G [--encoding E] [--length N] [--bcrypt-cost C] [--comment C] [--key-spec NAME:GEN[:OPTS]]...) [--mode create-only|add-missing-keys] [--json]` -> `POST /api/v1/repos/{R}/vault/seed`
        - Extend `deploy run` (`buildDeployRun`) with repeatable `--preflight-secret ID` and `--preflight-auto-seed` (default false) populating `preflightVault` in the JSON body.
        - Update `supervisorServerActionUsage` and `supervisorUsage`.
      - `internal/cli/vault_cmd.go`, `dispatch.go`, `argv.go`, `admission_cmd.go`:
        - Register top-level command `vaultSubcommand = "vault"` in `dispatch.go` (`runVaultSubcommand`), add `vault` to root `usage` in `argv.go`, and add `vault` to `admissionRootUsage` in `admission_cmd.go` (preserving `TestAdmissionRootUsageListsEverySubcommand`).
        - Implement `lotan vault probe (--secret-id ID | [--mount M] --path P) [--check-keys] [--require-key K]... [--reader-policy P] [--reader-auth-role R] [--reader-auth-mount M] [--timeout 20s] [--require-present] [--json]`.
        - Refuse any other subcommand (e.g. `lotan vault seed`) with exit `2` explaining seeding is supervisor/server-only.
        - Require `$LOTAN_HUB_LEASE` (and runDir from `$LOTAN_JOURNAL` / `--run`); fail with exit `1` when outside a hub-leased worker run.
        - Invoke `worker.RequestVaultProbe`; print compact summary or `--json`; exit `1` if IPC/hub refused or `--require-present` with `verdict != "present"`.
      - `internal/itaudit/manifests.go`: register `"vault": "unit-only:worker vault probe CLI; internal/cli vault_cmd_test.go"` (sealed to `it:IT-HUB-19` in Wave 6).
      - Add tests in `vault_cmd_test.go` and `supervisor_server_actions_test.go` (including regression test that bare `lotan supervisor vault --json` still outputs `lotan.supervisor.vault/v1`).
    acceptance_tests: |
      `mise run go:test:race`, `mise run go:lint`, and `mise run go:it:audit` pass.

  # ---- Wave 4: Hub Server HTTP/gRPC Vault API & Deploy Integration (1 task) ----
  - id: hubserver-vault-api-and-grpc
    title: Implement Hub Vault HTTP routes, lease-fenced Connect VaultProbe handler, and deploy 409 preflight mapping
    owner: mid-engineer
    depends_on:
      - hubvault-probe-acl-seed
      - hubdeploy-vault-preflight
      - cli-supervisor-and-worker-vault
    files:
      - internal/hubserver/vault_api.go
      - internal/hubserver/vault_api_test.go
      - internal/hubserver/http.go
      - internal/hubserver/auth.go
      - internal/hubserver/auth_test.go
      - internal/hubserver/service.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/hubserver/fakeactions_test.go
      - internal/itaudit/manifests.go
    spec: |
      - `internal/hubserver/vault_api.go` (NEW):
        - Define `VaultService` interface (satisfied by a thin adapter over `*hubvault.Client` + `*hubvault.PolicyResolver`): `Status(ctx, repo)`, `Probe(ctx, repo, req)`, `Seed(ctx, repo, req)`.
        - Audit constants `actionVaultProbe = "vault.probe"`, `actionVaultSeed = "vault.seed"`.
        - Implement `handleVaultStatus`, `handleVaultProbe`, and `handleVaultSeed` using `s.actionRepo`, `decodeJSON` (`DisallowUnknownFields`), `s.deny`/`s.fail`/`s.succeed`, mapping `ErrHumanSecretDenied` -> `403 human-secret-denied`, `ErrPathNotAllowed` -> `403 path-not-allowed`, `ErrAlreadyExists` -> `409 already-exists`, `ErrCASConflict` -> `409 cas-conflict`, `ErrPartialPairExists` -> `409 partial-pair-exists`, nil `s.opts.Vault` -> `503 unavailable`.
        - Implement `handleWorkerVaultProbe(ctx, c *conn, req *hubpb.VaultProbeRequest)`: verify `s.opts.Vault != nil` and `s.opts.Store != nil`, verify `store.GetLease(ctx, req.LeaseId)` matches `c.clientID`, `req.FencingToken`, live state, and `!now.After(ExpiresAt)`; resolve repo `store.GetRepo(ctx, lease.HubRepoID)`; call `s.opts.Vault.Probe`; record `vault.probe` audit row with `ActorRole: RoleWorker, ActorName: c.clientID` and zero secret values; send `ConnectResponse_VaultProbeResult`.
      - `internal/hubserver/http.go`, `auth.go`, `service.go`:
        - Add `Vault VaultService` and `RepoPreflightVault func(repo hubstore.Repo) []hubdeploy.VaultPreflightSpec` to `Options` and `VaultHandler` hook on `ServiceOptions`.
        - Register `GET /api/v1/repos/{repoId}/vault/status`, `POST /api/v1/repos/{repoId}/vault/probe`, `POST /api/v1/repos/{repoId}/vault/seed` in `routes()`.
        - Add `"vault"` to `supervisorRoute` in `auth.go` (under `case "repos":`).
        - Handle `*hubpb.ConnectRequest_VaultProbe` in `Service.handle` on a bounded goroutine (never blocking the stream receive loop).
      - `internal/hubserver/supervisor_actions.go`:
        - Add optional `PreflightVault []hubdeploy.VaultPreflightSpec` to `deployRequest`; merge with `s.opts.RepoPreflightVault(repo)` and pass into `hubdeploy.Request`.
        - Map `hubdeploy.ErrVaultPreflightFailed` in `handleDeploy` to `409 Conflict` (`error: "vault-preflight-failed"`, `preflight: pfErr.Results`) with `AuditDenied`.
      - `internal/itaudit/manifests.go`: register all 3 new routes (`Auth: AuthAdmin`, `Coverage: unitSupActions`, sealed to `it:IT-HUB-19` in Wave 6).
      - Add thorough unit tests in `vault_api_test.go`, `auth_test.go`, and `supervisor_actions_test.go`.
    acceptance_tests: |
      `mise run go:test:race`, `mise run go:lint`, and `mise run go:it:audit` pass.

  # ---- Wave 5: Trusted Config Wiring & Skills + Mandatory Skill Eval (2 parallel, strictly file-disjoint) ----
  - id: hubcmd-vault-config-wiring
    title: Parse trusted [vault] policies/secrets, [repos.*.vault], and preflight_vault and wire VaultService + hubdeploy pre-flight
    owner: mid-engineer
    depends_on:
      - hubserver-vault-api-and-grpc
    files:
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/supervisor_config_test.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      - `internal/hubcmd/supervisor_config.go`:
        - Extend `vaultTable` with `probe_policy`, `seed_policy`, `probe_ttl`, `seed_ttl`, `default_mount`, `default_auth_mount`, and `secrets map[string]vaultSecretTable`.
        - Extend `repoTable` with `vault *repoVaultTable` (`default_mount`, `default_auth_mount`, `probe_prefixes`, `seed_prefixes`) and `repoDeployTable` with `preflight_vault []preflightVaultTable`.
        - Extend `adapterTable` with `preflight_vault []preflightVaultTable`.
        - Build and validate `*hubvault.PolicyResolver` during `ParseSupervisorConfig` (fail-closed exit `2` on unknown keys, invalid mounts/paths/prefixes/TTLs, duplicate `(mount, path)`, `source="human"` with generator, or `preflight_vault` without `[vault]` / unknown `secret_id`).
      - `internal/hubcmd/supervisor_wire.go` & `hubcmd.go`:
        - Build `hubVaultService` implementing both `hubserver.VaultService` and `hubdeploy.VaultPreflighter` (auditing `vault.probe` and `vault.seed` from `hubdeploy` pre-flight runs into `hub_action_audit` with zero secret echo).
        - Wire `srvOpts.Vault`, `srvOpts.RepoPreflightVault`, `hubdeploy.Executor.VaultPreflight`, and `DeployRunner.Preflight`.
      - Add tests in `supervisor_config_test.go` and `hubcmd_test.go` covering all new TOML tables and fail-closed startup refusals.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: skills-vault-triage-and-eval
    title: Update Vault/Deploy/Supervisor skills, refresh eval suites, render adapters, and run mandatory skill evals
    owner: mid-engineer
    depends_on:
      - cli-supervisor-and-worker-vault
      - hubserver-vault-api-and-grpc
    files:
      - .lotan/skills/lotan-supervisor-vault.md
      - .lotan/skills/lotan-supervisor-vault/evals/
      - .lotan/skills/lotan-supervisor-vault/tests/
      - .lotan/skills/lotan-supervisor-deploy.md
      - .lotan/skills/lotan-supervisor-deploy/evals/
      - .lotan/skills/lotan-supervisor-deploy/tests/
      - .lotan/skills/lotan-deploy.md
      - .lotan/skills/lotan-deploy/evals/
      - .lotan/skills/lotan-deploy/tests/
      - .lotan/skills/lotan-supervisor.md
      - .lotan/skills/lotan-supervisor/evals/
      - .lotan/skills/lotan-supervisor/tests/
      - .agents/skills/lotan-supervisor-vault/SKILL.md
      - .agents/skills/lotan-supervisor-deploy/SKILL.md
      - .agents/skills/lotan-deploy/SKILL.md
      - .agents/skills/lotan-supervisor/SKILL.md
    spec: |
      - `.lotan/skills/lotan-supervisor-vault.md`: replace "escalation only / no verb" with server-mediated verbs (`lotan supervisor vault status|probe|seed`), documenting exact verdict triage (`present` -> proceed; `missing` + `mechanical` -> `seed` + re-probe; `missing` + `human` -> block & escalate; `reader-missing`/`policy-denied` -> block/defer deploy, file/link prereq infra/policy bead, escalate only if human apply/external secret required; never run local `vault`/`curl`/`ssh`, zero secret echo).
      - `.lotan/skills/lotan-supervisor-vault/{evals,tests}/`: replace stale pre-hub local `vault token lookup`/`vault login -method=approle` fixtures, graders, and contract tests with thin-mode `lotan supervisor vault status|probe|seed` scenarios (missing mechanical seed, missing human escalate, reader-missing/policy-denied prereq bead, zero local `vault` invocation).
      - `.lotan/skills/lotan-supervisor-deploy.md` (and evals/tests): handle `409 vault-preflight-failed` and `deploy-failed` wakes carrying `facts.preflight` via `lotan-supervisor-vault` triage (never blind-retry deploy on `reader-missing`/`policy-denied`).
      - `.lotan/skills/lotan-deploy.md` (and evals/tests): in step 1 (`prepare`), when `$LOTAN_HUB_LEASE` is set and the deploy depends on Vault/VSO secrets, run `lotan vault probe ... --json` before requesting approval or running rollout; stop and report `reader-missing`/`policy-denied`/`missing` cleanly instead of rolling a broken deploy.
      - `.lotan/skills/lotan-supervisor.md` (and fixture mirror): include `lotan supervisor vault status|probe|seed` in the server-backed verb list while preserving the zero-local-vault and zero-secret-echo stop conditions.
      - Run `mise run go:adapters:render && mise run go:adapters:check` and `mise run go:skills:lint`.
      - **Mandatory skill evaluation gate (per AGENTS.md — no lint-only exemption):** run:
        1. `lotan skill eval prepare --affected origin/main`
        2. `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`
        3. `lotan skill eval score --plan <dir> --json`
        Attach the passing score report to the PR/bead (if credentials or budget are unavailable, stop and block per AGENTS.md).
    acceptance_tests: |
      `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:context:lint`, and `lotan skill eval score --plan <dir> --json` all pass.

  # ---- Wave 6: Tier-1 Integration Journey (IT-HUB-19), Manifest Sealing & Docs/Spec Sync (1 task) ----
  - id: itest-vault-preflight-and-docs
    title: Add IT-HUB-19 integration journey, seal manifests.go, sync specs, and update docs
    owner: mid-engineer
    depends_on:
      - hubcmd-vault-config-wiring
      - skills-vault-triage-and-eval
    files:
      - internal/itest/seam_hub_test.go
      - internal/itaudit/manifests.go
      - docs/scheduler-web.md
      - docs/scheduler-enterprise.md
      - ARCHITECTURE.md
      - openspec/specs/lotan/supervisor-server-actions/spec.md
      - openspec/specs/lotan/cli/spec.md
      - openspec/specs/lotan/configuration/spec.md
      - openspec/specs/lotan/payload/spec.md
      - openspec/specs/lotan/worker/spec.md
      - openspec/specs/lotan/README.md
    spec: |
      - `internal/itest/seam_hub_test.go`:
        - Register **one** consolidated Tier-1 scenario `IT-HUB-19` (`Boundary: "hub"`, bringing fleet total to 59/60, bound to the new `SpecRefs` in `supervisor-server-actions`, `cli`, and `worker`).
        - Compile and run real `lotan-server` + real `lotan` CLI against a loopback fake Vault HTTP server and SQLite `hubstore`, verifying sequentially (no `t.Parallel()` inside `t.Run`, zero `time.Sleep`, using `WaitFor`):
          1. `lotan supervisor vault status|probe|seed`: KV-v2 metadata + key-name projection + HCL ACL & auth-role verdicts (`reader-missing`, `policy-denied`, `missing`, `present`), ephemeral `probe_policy`/`seed_policy` token mint + revoke, CAS `create-only` (`201` then `409 already-exists`), opt-in `add-missing-keys` preserving existing keys, `source = "human"` refused `403` even under `seed_prefixes`, and zero secret values in stdout, HTTP, or `GET /api/v1/audit`.
          2. `lotan supervisor deploy run` (`POST /api/v1/repos/{repoId}/deploy`): fail-closed `409 vault-preflight-failed` on `policy-denied`/`reader-missing`/`missing` with zero adapter execution, followed by opt-in `auto_seed_mechanical = true` seeding a mechanical secret and executing the adapter (`200`).
          3. Worker `lotan vault probe`: real worker-mode `Connect` stream + run-dir IPC succeeding for a live lease with zero secret values and refusing a stale/forged lease.
      - `internal/itaudit/manifests.go`: seal all 3 Vault HTTP routes (`GET /api/v1/repos/{repoId}/vault/status`, `POST /api/v1/repos/{repoId}/vault/probe`, `POST /api/v1/repos/{repoId}/vault/seed`) and top-level CLI command `"vault"` to `"it:IT-HUB-19"`.
      - Sync all 5 OpenSpec deltas into `openspec/specs/lotan/*/spec.md` and update `openspec/specs/lotan/README.md`.
      - Update `docs/scheduler-web.md`, `docs/scheduler-enterprise.md`, and `ARCHITECTURE.md` with the Vault pre-flight/seeding config tables, HTTP/gRPC contracts, worker run-dir IPC, and zero-echo guarantees.
    acceptance_tests: |
      `mise run go:generate`, `mise run go:test:race`, `mise run go:test:it`, `mise run go:it:audit`, `mise run go:lint`, `mise run repo:lint`, `mise run go:context:lint`, and `mise run go:adapters:check` all pass within budget.

consolidation_docs: []
requires_deploy: true
deploy_checklist:
  - "Roll out updated lotan-server with [vault] probe_policy/seed_policy, [vault.secrets.*], and [repos.*.vault] in --supervisor-config"
  - "Upgrade worker hosts' lotan binary so lotan loop serves run-dir Vault probe IPC and lotan vault probe is available in panes"
```
