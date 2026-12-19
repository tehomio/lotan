# Tasks: `supervisor-runtime`

> Dependency legend: tasks without blocking dependencies can execute in parallel (file-disjoint). Tasks marked **[after `supervisor-plugins`]** are sequenced behind the `supervisor-plugins` epic landing on `main`.

- [ ] **T1: Local-only `[supervisor.runtime]` config & path helpers**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/supervisor.go`, `internal/config/supervisor_test.go`
  - **Acceptance:** `[supervisor.runtime]` loads from user-global/local layers with defaults (`harness="pi"`, `trim_high_tokens=70000`, `trim_target_tokens=48000`, `idle_recycle_minutes=45`, `status_interval_sec=600`), validates bounds (`trim_target_tokens < trim_high_tokens`), refuses committed `.agents/lotan.toml` before decode, decodes `top["runtime"]` in `decodeSupervisor`, excludes `supervisor.runtime.` from `LoadSupervisorAlerts`'s unknown-key filter, exposes `LoadSupervisorRuntime`, `SupervisorRuntimeStatePath`, and `SupervisorAttachSocketPath`, and leaves `[compact]` untouched.

- [ ] **T2: Protobuf schema & generated `hubpb` for `SupervisorConnect`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `proto/lotan/hub/v1/hub.proto`, `proto/lotan/hub/v1/http.proto` (plus `mise run go:generate` verification)
  - **Acceptance:** Adds `rpc SupervisorConnect(stream SupervisorConnectRequest) returns (stream SupervisorConnectResponse)` on `HubService`, additive runtime/event/command/reply messages (no 64-bit ints, RFC 3339 UTC strings), and additive summary fields on `SupervisorInfo`; `buf lint` and `mise run go:generate` pass cleanly.

- [ ] **T3: Lotan Pi extension supervisor context windowing**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `.lotan/harness/lotan/src/supervisor-context.ts`, `.lotan/harness/lotan/index.ts`, `.lotan/harness/lotan/test/supervisor-context.test.ts`
  - **Acceptance:** Gated by `LOTAN_SUPERVISOR_RUNTIME=1` (no-op otherwise); `on("session_before_compact")` returns `{ cancel: true }`; `on("context")` leaves messages unmodified below `trimHighTokens` and trims oldest contiguous completed turns to `<= trimTargetTokens` without splitting tool call/result pairs while pinning system instructions, active skills, and compact `runtime-state.json` summary (wrapping state-file reads/parsing and trimming in `try/catch` so missing/corrupt state fails open cleanly); `mise run harness-telemetry:test` passes.

- [ ] **T4: Operational state store (`runtime-state.json`) & `PluginRegistry` interface**
  - **Owner:** `junior-engineer`
  - **Depends on:** T1
  - **Files:** `internal/supervisorrun/state.go`, `internal/supervisorrun/plugins.go`, `internal/supervisorrun/state_test.go`
  - **Acceptance:** Atomic flock-guarded `0600` writes in `0700` `~/.lotan/supervisor/` via `internal/fspath` (refusing symlinks/foreign owners), `CanRecycle()` enforces deferral while subagents or pending approvals exist, corrupt JSON recovers cleanly, and `PluginRegistry` + `StaticSkillPluginRegistry` produce deterministic fingerprints.

- [ ] **T5: `HarnessDriver` interface & `PiRPCDriver` (`pi --mode rpc`)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1, T4
  - **Files:** `internal/supervisorrun/driver.go`, `internal/supervisorrun/pi_rpc.go`, `internal/supervisorrun/pi_rpc_test.go`
  - **Acceptance:** `PiRPCDriver` drives NDJSON stdin/stdout commands (`prompt`, `steer`, `abort`, `new_session`, `get_state`), emits typed `DriverEvent`s, injects `LOTAN_SUPERVISOR_RUNTIME=1` and budget env vars without leaking Hub/Vault tokens, and surfaces subprocess exit cleanly for restart. Tested against a scripted fake RPC subprocess.

- [ ] **T6: Deterministic Go loops & orchestrator (`internal/supervisorrun`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T4, T5
  - **Files:** `internal/supervisorrun/loops.go`, `internal/supervisorrun/runner.go`, `internal/supervisorrun/runner_test.go`
  - **Acceptance:** Runs heartbeat (local registry + callback), opt-in Vault renew, `/tmp` cleanup (>70% prune, >80% wake), and 10m status snapshot deterministically without waking the LLM when quiet; wakes LLM on anomalies/human input; defers idle/fingerprint/manual recycles until subagents and approvals drain; restarts crashed driver with backoff.

- [ ] **T7: Hub server gRPC `SupervisorConnect` relay & HTTP+SSE API**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2
  - **Files:** `internal/hubserver/supervisor_relay.go`, `internal/hubserver/service.go`, `internal/hubserver/http.go`, `internal/hubserver/api.go`, `internal/hubserver/registry.go`, `internal/hubserver/supervisor_relay_test.go`
  - **Acceptance:** `SupervisorConnect` registers/tracks live managed supervisors on `Service` under existing gRPC bearer auth; exposes `GET /api/v1/supervisors/{supervisorId}/runtime`, `GET /api/v1/supervisors/{supervisorId}/events` (SSE), `POST .../messages`, `POST .../approvals/{approvalId}`, and `POST .../control` behind `requireAuth` (mapping `ErrSupervisorOffline` to `409 supervisor-offline` in `errorFor`); legacy HTTP heartbeats keep working unchanged.

- [ ] **T8: Runner outbound Hub gRPC client & local Unix attach socket**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T6
  - **Files:** `internal/supervisorrun/hub_bridge.go`, `internal/supervisorrun/attach_server.go`, `internal/supervisorrun/attach_peer_linux.go`, `internal/supervisorrun/attach_peer_darwin.go`, `internal/supervisorrun/attach_test.go`
  - **Acceptance:** Connects outbound to `lotan-server` over gRPC with bearer token metadata (falling back gracefully on `codes.Unimplemented` or offline Hub); serves `0600` Unix socket in `0700` `~/.lotan/supervisor/` with OS build-tagged peer UID verification (`unix.GetsockoptUcred` on Linux, `unix.GetsockoptXucred`/fallback on Darwin so `darwin/arm64` `go vet` passes) and NDJSON snapshot/event/command framing.

- [ ] **T9: CLI `lotan supervisor run` & `lotan supervisor attach` TUI**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T8
  - **Files:** `internal/cli/supervisor_cmd.go`, `internal/cli/supervisor_run_cmd.go`, `internal/cli/supervisor_attach_cmd.go`, `internal/cli/supervisor_run_test.go`
  - **Acceptance:** `lotan supervisor run [--id ID]` launches the managed runner and deregisters cleanly on SIGINT/SIGTERM; `lotan supervisor attach [--id ID]` connects to the local Unix socket, renders live stream/context meter/approvals/status, and supports interactive messaging, approvals, and `/trim` / `/recycle` controls.

- [ ] **T10: Hub UI native Supervisor screen (`hubui`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T7
  - **Files:** `internal/hubui/web/src/screens/Supervisors.tsx`, `internal/hubui/web/src/App.tsx`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/screens/Supervisors.test.tsx`
  - **Acceptance:** Adds `/supervisors` and `/supervisors/:id` routes and nav item; displays live chat/wake stream via per-supervisor SSE, inline deploy/release approvals, context token meter, active skills/plugins, in-flight subagents, 10m status snapshot, and manual trim/recycle controls; `mise run hubui:build` and `mise run hubui:test` pass.

- [ ] **T11: Wire live `supervisor-plugins` registry into `supervisorrun` [after `supervisor-plugins`]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T6, T9, `supervisor-plugins` epic
  - **Files:** `internal/supervisorrun/plugins.go`, `internal/cli/supervisor_run_cmd.go`, `internal/supervisorrun/plugins_test.go`
  - **Acceptance:** Replaces `StaticSkillPluginRegistry` default with the `supervisor-plugins` registry implementation so dynamic plugin enable/disable/upgrade updates `active_plugins`, `active_skills`, and `plugin_fingerprint`, triggering deferred clean session recycles on fingerprint change.
