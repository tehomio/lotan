# Tasks: Complete Supervisor Runtime & Plugin Production Backings

Parallelization summary:
- **Wave 1 (5 parallel, file-disjoint):** `T1`, `T2`, `T3`, `T4`, `T5`
- **Wave 2 (2 parallel, file-disjoint):** `T7` (after T1), `T8` (after T1,T4)
- **Wave 3 (3 parallel, file-disjoint):** `T6` (after T1,T2,T3,T5,T7), `T9` (after T3,T8), `T10` (after T4,T7,T8)
- **Wave 4 (integration):** `T11` (after T6,T9,T10)
- **Wave 5 (docs & full verification):** `T12` (after T11)

---

## Wave 1 — Independent Foundations (Parallel)

- [ ] **T1 — Config reconciliation, `[supervisor.vault]` & custom plugin `command` schema, and deprecation warnings**
  - **Depends on:** none
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/config/supervisor_plugins.go`
    - `internal/config/supervisor.go`
    - `internal/config/load.go`
    - `internal/config/supervisor_test.go`
    - `internal/config/supervisor_plugins_test.go`
    - `internal/cli/config_cmd.go`
    - `internal/cli/supervisor_cmd.go`
    - `internal/cli/supervisor_cmd_test.go`
    - `internal/cli/testdata/golden/TestConfigGolden/*.golden`
  - **Work:**
    - Add `Address` (`address`) and `TokenFile` (`token_file`) to `config.SupervisorVault`; validate `address` via `IsSafeEndpointURL` and `token_file` via `validateAlertPath` (never echoing values).
    - Add `Command` (`command`, `StringList`) and `IntervalSeconds` (`interval_seconds`, `0` or `60..86400`) to `config.SupervisorCustomPlugin`; validate non-empty control-free command words and bounds; confirm committed `.agents/lotan.toml` refuses them before decode.
    - Change `DefaultSupervisorRuntime().TmpCleanupEnabled` to `false` (and update the existing expectation in `internal/config/supervisor_test.go`).
    - Track explicit presence of `supervisor.vault.{enabled,address}`, `supervisor.host_hygiene.enabled`, and deprecated `supervisor.runtime.{vault_renew_enabled,vault_address,tmp_cleanup_enabled}` across local layers in both `config.Load` and `config.LoadSupervisor` / `config.LoadSupervisorRuntime`; emit one-line deprecation warnings to exported `config.RetiredKeyWarnings`; apply `reconcileSupervisorPlugins` fallback only when the authoritative plugin table did not set the key.
    - Project `address` and `token_file` (expanded in `supervisor vault --json`, raw in `lotan config --json`) and custom plugin `command`/`interval_seconds` in `supervisor plugins --json`; regenerate the 4 `internal/cli/testdata/golden/TestConfigGolden/*.golden` fixtures for the added `"vault"` fields.
    - Add `config.ValidateCustomPluginSkills(sup Supervisor, repoRoot string) error` verifying each enabled custom plugin's skill file resolves (refusing relative paths when `repoRoot == ""`), exists, and is a regular readable file.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/config/... ./internal/cli -run 'TestSupervisor|TestConfig'` passes.
    - Behavioral tests prove: deprecated `[supervisor.runtime]` keys emit deprecation warnings and fall back when plugin tables are unset; authoritative `[supervisor.vault]` / `[supervisor.host_hygiene]` keys win over deprecated ones; committed `.agents/lotan.toml` refuses `[supervisor.plugins.<name>] command` and `[supervisor.vault]` before decode; invalid `address`, `token_file`, `command`, and `interval_seconds` are refused naming the dotted key without echoing values; `ValidateCustomPluginSkills` accepts readable files and refuses missing/unreadable/directory/user-scope-relative skill paths.

- [ ] **T2 — Pure-Go Vault HTTP renewer over `internal/netutil`**
  - **Depends on:** none
  - **Owner:** `senior-engineer`
  - **Files:**
    - `internal/netutil/http.go`
    - `internal/netutil/http_test.go`
    - `internal/supervisorrun/vault.go`
    - `internal/supervisorrun/vault_test.go`
  - **Work:**
    - Add `netutil.CAPathFiles(dir string) ([]string, error)` returning sorted regular PEM/cert file paths in `dir` (non-recursive, failing closed if `dir` is missing/unreadable).
    - Implement `HTTPVaultConfig`, `HTTPVaultRenewer`, and `NewHTTPVaultRenewer` in `internal/supervisorrun/vault.go`:
      - Address precedence: explicit `Address` -> `VAULT_ADDR`, validated with `config.IsSafeEndpointURL`.
      - Transport via `netutil.NewHTTPClient(timeout, true, extraCAFiles...)` merging `VAULT_CACERT` and `VAULT_CAPATH` (proxy-aware, redirects disabled, TLS verification always enabled).
      - Token precedence read fresh per `Renew(ctx)`: explicit `TokenFile` (refuse symlinks, 4 KiB cap; missing -> `ErrVaultReauth`) -> `VAULT_TOKEN` env -> `~/.vault-token` (refuse symlinks, 4 KiB cap; missing -> `ErrVaultReauth`).
      - Two-step Vault API: `GET /v1/auth/token/lookup-self` (send `X-Vault-Token` and optional `X-Vault-Namespace`; 403 or `renewable: false` -> `ErrVaultReauth`), then `POST /v1/auth/token/renew-self` with `{}` (200 -> `nil`; 403 or non-renewable 400 -> `ErrVaultReauth`; other errors -> sanitized transient error never containing token or response body).
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/netutil/... ./internal/supervisorrun -run 'Test.*Vault|TestCAPath'` passes.
    - Behavioral tests against `httptest.NewTLSServer` prove: custom CA via `VAULT_CACERT` and `VAULT_CAPATH`; `X-Vault-Namespace` header delivery; token precedence (`token_file` > `VAULT_TOKEN` > `~/.vault-token`); symlinked token file rejected; HTTP 302 redirect not followed (token never sent to redirect target); 403/missing/non-renewable yields `ErrVaultReauth`; 500/network outage yields sanitized transient error containing zero token bytes.

- [ ] **T3 — Durable approval persistence in `RuntimeState` and `ApprovalStore`**
  - **Depends on:** none
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/supervisorrun/state.go`
    - `internal/supervisorrun/state_test.go`
    - `internal/supervisorrun/approvals.go`
    - `internal/supervisorrun/approvals_test.go`
  - **Work:**
    - Add `ApprovalDecisionRecord` and `ResolvedApprovals map[string]ApprovalDecisionRecord` (`json:"resolved_approvals,omitempty"`) to `RuntimeState` (`schema_version = 1`), with bounded pruning (`maxResolvedApprovals = 256`, evicting oldest `ResolvedAt`).
    - Implement `ApprovalStore` (`NewApprovalStore(store *Store, clock Clock)`) satisfying both `supervisorflows.DeployApprovals` (`Get`, `Publish`, `Resolve`) and `supervisorflows.SelfReleaseApprovals` (`Status`, `Request`), preserving idempotency on duplicate `Publish`/`Request` and atomic flock-guarded writes.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/supervisorrun -run 'TestState|TestApprovalStore'` passes.
    - Behavioral tests prove: `Publish` -> `Resolve` persists across fresh `Store.Load()`; existing `schema_version = 1` files without `resolved_approvals` load cleanly; duplicate `Publish`/`Request` is a no-op once pending or resolved; pruning keeps the 256 newest decisions.

- [ ] **T4 — Hub `PaneDigest` protobuf, gRPC/HTTP server relay, and conductor screen-hash handler**
  - **Depends on:** none
  - **Owner:** `senior-engineer`
  - **Files:**
    - `proto/lotan/hub/v1/hub.proto`
    - `internal/hubserver/service.go`
    - `internal/hubserver/api.go`
    - `internal/hubserver/http.go`
    - `internal/hubserver/server_test.go`
    - `internal/hubclient/actions.go`
    - `internal/hubclient/dispatch.go`
    - `internal/hubclient/client.go`
    - `internal/hubclient/hubclient_test.go`
    - `internal/cli/hub_client.go`
  - **Work:**
    - Extend `proto/lotan/hub/v1/hub.proto` with `rpc PaneDigest(PaneDigestRequest) returns (PaneDigestResponse)`, `Request.pane_digest = 16`, `Reply.pane_digest = 17`, `PaneDigestRequest`, `PaneScreenDigest`, and `PaneDigestResponse`; run `mise run go:generate` to regenerate `internal/hubpb`.
    - Implement `Service.PaneDigest` gRPC handler (mapping `ErrClientNotFound`/`ErrClientOffline`/`ErrClientTimeout`/`ERROR_CODE_UNSUPPORTED` to standard gRPC codes) and `GET /api/v1/clients/{clientId}/pane-digests` behind `requireAuth`.
    - Add `ScreenReader func(ctx context.Context, paneID string) (string, error)` and `PaneDigest(ctx, runIDs)` to `hubclient.Actions`, dispatching `*hubpb.Request_PaneDigest` in `internal/hubclient/dispatch.go`; hash screen output locally to lowercase 64-hex SHA-256 and discard raw text immediately.
    - Wire `ScreenReader` in `internal/cli/hub_client.go` over `buildMultiplexer` (`herdr-core`, `tmux`, `zellij`; `headless` returns empty).
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `mise run go:generate && go test ./internal/hubserver/... ./internal/hubclient/...` passes and `buf lint` passes.
    - Behavioral tests prove: end-to-end gRPC `PaneDigest` and HTTP `GET /api/v1/clients/{id}/pane-digests` return exact SHA-256 digests and `pending_question` flags; raw screen secret strings never appear in serialized protobuf or HTTP responses; unauthenticated calls are rejected; older conductor returning `ERROR_CODE_UNSUPPORTED` maps cleanly to `codes.Unimplemented` / HTTP `501`.

- [ ] **T5 — Fix `SupervisorSkill` fingerprinting outside repository scope**
  - **Depends on:** none
  - **Owner:** `junior-engineer`
  - **Files:**
    - `internal/prompts/prompts.go`
    - `internal/prompts/supervisor_skill_test.go`
  - **Work:**
    - When `cfg.RepoRoot == ""`: make `CoreRoot(cfg)` resolve `~/.lotan/user-assets`, make `supervisorOverlayDirs(cfg)` return `(privateRoot, "", "")` without calling `config.ResolveLayout("")`, and make `resolveSupervisorSkill` skip relative custom plugin skill paths instead of resolving them against CWD.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/prompts/...` passes.
    - Behavioral test proves `prompts.Resolve(config.Config{Supervisor: ...})` with `RepoRoot == ""` fingerprints `~/.lotan/user-assets/.lotan/skills/lotan-supervisor*.md`, `~/.lotan/overlay/skills/`, and `~`-expanded custom plugin skills, ignores CWD `.lotan/` and relative custom paths, and changes digest when any included skill file is edited.

---

## Wave 2 — Flow Extensions & Multi-Repo Discovery (Parallel)

- [ ] **T7 — Flow extensions: `UnblockPane.ScreenSHA256`, `AlertsFlow.FeedClient` + `netutil`, `RenovateFlow` multi-repo targets, and `CustomPluginFlow`**
  - **Depends on:** T1
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/supervisorflows/unblock.go`
    - `internal/supervisorflows/unblock_test.go`
    - `internal/supervisorflows/alerts.go`
    - `internal/supervisorflows/alerts_feed.go`
    - `internal/supervisorflows/alerts_feed_test.go`
    - `internal/supervisorflows/renovate.go`
    - `internal/supervisorflows/renovate_test.go`
    - `internal/supervisorflows/custom_plugin.go`
    - `internal/supervisorflows/custom_plugin_test.go`
    - `internal/supervisorflows/relay.go`
  - **Work:**
    - Add `ScreenSHA256 string` to `UnblockPane`; use it directly without double-hashing and skip stall tracking when both `ScreenSHA256` and `Screen` are empty.
    - Add `FeedClient *AlertsFeedClient` to `AlertsFlow` (defaulting to `&AlertsFeedClient{Home: home}` when `Poll == nil`) so OIDC sources work out of the box with per-source caching; switch `getFeed` (`alerts_feed.go`) and default `HubRelay.HTTP` (`relay.go`) to `netutil.NewHTTPClient(..., true)`.
    - Add `RenovateTarget` and `Targets func(ctx context.Context) ([]RenovateTarget, error)` to `RenovateFlow` so multi-repo invocations iterate each repo with its own layered `Renovate`, `Guardrails`, `Forge`, and `ClientID` (falling back to `env.RepoRoot` when `Targets == nil`).
    - Implement `CustomPluginFlow` (`internal/supervisorflows/custom_plugin.go`) executing `[supervisor.plugins.<name>] command` without a shell, 30s timeout, 64 KiB output cap, scrubbed env (no Vault/Hub secrets), exit `0` -> quiet pass, non-zero -> `WakeException`.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/supervisorflows/...` passes.
    - Behavioral tests prove: pre-hashed `ScreenSHA256` detects stalls and skips empty digests; OIDC alert source polls through `AlertsFlow` without manual `Poll` override; `RenovateFlow` iterates multiple repos with separate per-repo configs and `ClientID`s; `CustomPluginFlow` stays quiet on exit `0`, wakes with scrubbed output on non-zero exit, and strips `VAULT_TOKEN`/`LOTAN_SERVER_TOKEN` from child env.

- [ ] **T8 — Auto-scope target resolver, `StatusCollector`, and composite local/Hub `ActionRelay`**
  - **Depends on:** T1, T4
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/cli/supervisor_scope.go`
    - `internal/cli/supervisor_scope_test.go`
    - `internal/cli/supervisor_status.go`
    - `internal/cli/supervisor_status_test.go`
  - **Work:**
    - Implement `supervisorTarget` and `supervisorTargetResolver`: single layered repo inside repo scope; union of `repos.List(home)` (per-repo `config.Load`, skipping broken repos with warning) + Hub `GET /api/v1/clients` (joining local `ClientID`s and adding remote clients) outside repo scope.
    - Implement `compositeRelay` routing `ClearExhausted`/`DrainAdd`/`KillPane` to `HubRelay` when Hub is enabled and `clientID != ""`, else locally via `hubclient.Actions` + local multiplexer/hc.
    - Implement `prodStatusCollector` (`supervisorrun.StatusCollector`) assembling `StatusReport` (`SummaryText`, protojson `hubpb.DrainView` `Instances`, deduplicated `Anomalies` for failing schedulers, human-gated parks, unanswered questions, and `release-failed` closeouts).
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/cli -run 'TestSupervisorTarget|TestCompositeRelay|TestStatusCollector'` passes.
    - Behavioral tests prove: in-repo scope returns only that repo; out-of-repo scope merges `~/.lotan/repos.json` layered configs with Hub clients and degrades gracefully when Hub is down; `StatusCollector` returns valid `DrainView` JSON instances, human summary text, zero anomalies for a healthy fleet, and keyed anomalies for failing/parked/release-failed states.

---

## Wave 3 — Runtime Loops & Production Flow Adapters (Parallel)

- [ ] **T6 — Wire `Runner` to `[supervisor.vault]` & `[supervisor.host_hygiene]`, persist `InputApproval`, add `ValidateRunnerWiring` & attach `/self-release`**
  - **Depends on:** T1, T2, T3, T5, T7
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/supervisorrun/runner.go`
    - `internal/supervisorrun/loops.go`
    - `internal/supervisorrun/plugins.go`
    - `internal/supervisorrun/validate.go`
    - `internal/supervisorrun/runner_test.go`
    - `internal/supervisorrun/validate_test.go`
    - `internal/cli/supervisor_attach_cmd.go`
  - **Work:**
    - Add `VaultConfig config.SupervisorVault` and `HostHygiene config.SupervisorHostHygiene` to `RunnerConfig`; add `NewTmpFSAt(root string) TmpFS`.
    - Drive Vault ticker from `VaultConfig.Enabled && Vault != nil` at `VaultConfig.RenewIntervalMinutes`, honoring `VaultConfig.EscalateInteractiveAuth` in `vaultPass`.
    - Drive Tmp ticker from `HostHygiene.Enabled && Tmp != nil`, using `TmpDir`, `PrunePercent`, `AlertPercent`, and `MinAgeMinutes` in `tmpPass`. Update existing Vault/Tmp fixtures in `internal/supervisorrun/runner_test.go` to set `VaultConfig.Enabled` / `HostHygiene.Enabled`.
    - In `Runner.onInput(InputApproval)`: atomically persist normalized `"approved"`/`"rejected"` in `RuntimeState.ResolvedApprovals` (pruning to 256), preserve raw `in.Decision` in the LLM prompt string, and immediately resume `self_release` (`controlFlow`) or `deploy` (`startFlow`) when approved.
    - Include custom plugin `Command` and `IntervalSeconds` in `LivePluginRegistry`'s `pluginDigest`.
    - Implement `ValidateRunnerWiring(rc RunnerConfig, sup config.Supervisor) error` checking every enabled descriptor in `config.BuiltinSupervisorPlugins()`, plus `Status` and `Plugins`.
    - Add `/self-release` to `internal/cli/supervisor_attach_cmd.go`.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/supervisorrun/... ./internal/cli -run 'TestSupervisorAttach'` passes.
    - Behavioral tests prove: `escalate_interactive_auth = false` suppresses `ErrVaultReauth` wakes while `true` wakes once; `HostHygiene` thresholds (`prune_percent`, `alert_percent`, `min_age_minutes`) govern pruning and wakes; `InputApproval` persists to `ResolvedApprovals` and immediately triggers `deploy`/`self_release`; `ValidateRunnerWiring` fails on any unwired enabled built-in plugin and passes when all are wired.

- [ ] **T9 — Production adapters for `closeout`, `deploy`, and `self_release` (`Conductors()` + `Approvals`)**
  - **Depends on:** T3, T8
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/cli/supervisor_closeout_adapter.go`
    - `internal/cli/supervisor_closeout_adapter_test.go`
    - `internal/cli/supervisor_deploy_adapter.go`
    - `internal/cli/supervisor_deploy_adapter_test.go`
    - `internal/cli/supervisor_selfrelease.go`
    - `internal/cli/supervisor_selfrelease_test.go`
  - **Work:**
    - Implement `prodCloseoutSource`, `gitCloseout`/`gitCloseoutTree` (`openspec_archive.py` refusal parsing, detached worktree rebase+abort, `--force-with-lease`, `gh pr create`), and `ghCloseout` (`forge.NewGitHub` `CIState` & `MarkReady`).
    - Implement `prodDeploySource` (listing open/dispatched deploy beads with blocking edges, `lotan ask` approval detection, `InFlightSubagents` finished check, dependent runs, and `blast_radius.py` JSON runner returning `nil, nil` when script absent).
    - Introduce `newSelfReleaseFlowWithStore(cfg config.Config, store *supervisorrun.Store) *supervisorflows.SelfReleaseFlow` wiring `Approvals: supervisorrun.NewApprovalStore(store, nil)` when `store != nil`, and keep `newSelfReleaseFlow(cfg)` delegating with `nil` so `internal/cli/supervisor_flows.go` stays compiling until `T11`.
    - Implement `localReleaseHost.Conductors(ctx)` probing `repos.List(home)` + current repo via `election.Probe(stateDir)` and collecting exhausted runs from each live conductor's board.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/cli -run 'TestCloseoutAdapter|TestDeployAdapter|TestSelfRelease'` passes.
    - Behavioral tests prove: `gitCloseoutTree` parses `delta-spec-unsynced` into `*ArchiveRefusal` and aborts conflicting rebases cleanly; `prodDeploySource` parses `blast_radius.py` JSON and returns `nil, nil` when absent; `localReleaseHost.Conductors()` discovers a live `loop.lock` PID via `election.Probe` and collects its exhausted runs; `SelfReleaseFlow` with `require_approval = true` publishes a card to `Store` and proceeds once approved in `Store`.

- [ ] **T10 — Production adapters for `unblock` (Hub `PaneDigest` + local mux), `alerts` (`AlertBeads`), and `renovate` (`FixBeads` + multi-repo)**
  - **Depends on:** T4, T7, T8
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/cli/supervisor_unblock_adapter.go`
    - `internal/cli/supervisor_unblock_adapter_test.go`
    - `internal/cli/supervisor_beads_adapter.go`
    - `internal/cli/supervisor_beads_adapter_test.go`
  - **Work:**
    - Implement `prodUnblockSource`: reads local boards, drains, blockers, and local multiplexer `DumpScreen` (hashed to `ScreenSHA256`), and for remote Hub clients reads `GET /api/v1/clients/{id}/state` + calls `HubService.PaneDigest` over gRPC (degrading cleanly on `codes.Unimplemented`). Implement local-only `ResetBranch` refusing `main`/base refs and returning an error for remote clients (no SSH).
    - Implement `bdAlertBeads` (`OpenAlertBeads` filtering `Unfinished()` by `source:<source>`, `CommentBead` via `beads.CLI.Comment`) and `bdFixBeads` (`OpenFixBeads` filtering `Unfinished()` by `renovate-fix`, `FileFixBead` via `bd create --json`).
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/cli -run 'TestUnblockAdapter|TestAlertBeadsAdapter|TestFixBeadsAdapter'` passes.
    - Behavioral tests prove: local pane screens are hashed locally; remote clients query `HubService.PaneDigest` and skip stall checks gracefully on `codes.Unimplemented`; `ResetBranch` refuses default/base branches and remote clients; `bdAlertBeads` and `bdFixBeads` filter labels and parse `bd create --json` IDs accurately.

---

## Wave 4 — Production Wiring, Startup Invariant & Contract Test

- [ ] **T11 — Wire complete production `RunnerConfig` & `supervisorFlowKit`, enforce startup invariant, and add Go contract test**
  - **Depends on:** T6, T9, T10
  - **Owner:** `mid-engineer`
  - **Files:**
    - `internal/cli/supervisor_flows.go`
    - `internal/cli/supervisor_run_cmd.go`
    - `internal/cli/supervisor_flows_test.go`
    - `internal/cli/supervisor_run_test.go`
    - `internal/cli/supervisor_contract_test.go`
  - **Work:**
    - Fix per-repo `[supervisor.runtime]` layering in `runSupervisorRun` by loading `flowCfg` via `supervisorFlowConfig(opts, home)` first and taking `Runtime`, `Vault`, `HostHygiene`, and plugin configs from `flowCfg.Supervisor`.
    - Extract `buildSupervisorRunnerConfig(...)` shared by `runSupervisorRun` and the contract test; wire:
      - `rc.Vault` (`NewHTTPVaultRenewer` when `Vault.Enabled`),
      - `rc.Tmp` (`NewTmpFSAt` when `HostHygiene.Enabled`),
      - `rc.Status` (`prodStatusCollector`),
      - `rc.Plugins` (`LivePluginRegistry` in BOTH repo scope and user scope),
      - all 6 built-in flows in `newSupervisorFlowKit` (preserving its 4-arg signature for `supervisor_selfrelease.go:79` by delegating to `newSupervisorFlowKitWithStore` with `supervisorrun.NewStore(home)`) with all production adapters (`CloseoutFlow`, `RenovateFlow`, `UnblockFlow`, `newSelfReleaseFlowWithStore`, `AlertsFlow`, `DeployFlow`) + `CustomPluginFlow` for each custom plugin with `Command`,
      - `ApprovalStore` shared across `DeployFlow` and `SelfReleaseFlow`.
    - Enforce startup invariant before harness/socket startup: `config.ValidateCustomPluginSkills` + `supervisorrun.ValidateRunnerWiring` -> fail fast with exit `2` on static config/wiring/skill-file defects while never failing startup on transient Vault/Hub/GitHub outages.
    - Write `TestAllBuiltinSupervisorPluginsHaveProductionBackings` in `internal/cli/supervisor_contract_test.go`.
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - `go test ./internal/cli -run 'TestSupervisor|TestAllBuiltinSupervisorPlugins'` passes.
    - Behavioral tests prove: per-repo `[supervisor.runtime]` override takes effect in `supervisor run`; missing custom plugin skill file or enabled Vault with no address fails fast with exit `2`; unreachable Hub/Vault does NOT prevent `supervisor run` startup; `TestAllBuiltinSupervisorPluginsHaveProductionBackings` dynamically checks every entry in `config.BuiltinSupervisorPlugins()` in both repo and user scopes.

---

## Wave 5 — Documentation, Spec Registry & Full Verification

- [ ] **T12 — Update documentation, spec registry, and run full verification gates**
  - **Depends on:** T11
  - **Owner:** `junior-engineer`
  - **Files:**
    - `docs/scheduler-enterprise.md`
    - `openspec/specs/lotan/README.md`
  - **Work:**
    - Update `docs/scheduler-enterprise.md` to document `[supervisor.vault]` (`address`, `token_file`, pure-Go HTTP renewer), `[supervisor.host_hygiene]` as the single source of truth, deprecated `[supervisor.runtime]` keys, custom plugin `command`/`interval_seconds` and startup skill check, durable approvals, `StatusCollector`, multi-repo auto-scope, and Hub `PaneDigest` RPC; remove all "not wired yet" caveats.
    - Update `openspec/specs/lotan/README.md` entries for `lotan/configuration`, `lotan/cli`, `lotan/web`, and `lotan/worker` to reference `supervisor-complete-backings`.
    - Run full verification suite:
      - `mise run go:generate`
      - `mise run go:test`
      - `mise run go:lint`
      - `mise run repo:lint`
      - `mise run hubui:build`
      - `mise run hubui:test`
  - **Acceptance criteria & tests (`docs/testing.md`):**
    - All verification commands exit `0` with zero warnings/errors and no uncommitted generated files.
