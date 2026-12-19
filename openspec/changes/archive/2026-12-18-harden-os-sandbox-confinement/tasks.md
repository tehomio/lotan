# Tasks: Harden OS Sandbox Confinement (`harden-os-sandbox-confinement`)

> Tasks are strictly file-disjoint across all parallelizable branches and assigned the lowest capable tier per `.shachar/adapters/lifecycle.toml` (`junior-engineer`, `mid-engineer`, `senior-engineer`). Every test follows `docs/testing.md` (observable behavioral contracts and live loopback tests; zero prose, static-config-inventory, or private-internal assertions).

## Dependency Graph

```text
T1 (config schema + LoadWithOptions)
 ├──► T2a (Go proxy relay & upstream validation) ──► T3 (bwrap + Seatbelt hardening + worker.Run)
 └──► T2b (worker CLI subcommands resilience)    ──┐      │
                                                   ▼      ├──► T4b (init --stealth, verify, conduct)
                                                  T4a (worker_cmd + _sandbox-proxy-bridge)
                                                   │      │
                                                   └──┬───┘
                                                      ▼
                                                     T5 (docs & full validation)
```

---

## Wave 1: Config Foundation

- [ ] **T1. Add local-only `[worker.sandbox] proxy` & `allow_credential_paths`, `config` JSON rendering, and `config.LoadWithOptions{TolerateUnreadableHome}`**
  - **Owner:** `mid-engineer`
  - **Needs:** `[]`
  - **Files:**
    - `internal/config/enterprise.go`
    - `internal/config/enterprise_test.go`
    - `internal/config/layout.go`
    - `internal/config/load.go`
    - `internal/config/load_test.go`
    - `cmd/shachar/config_cmd.go`
    - `cmd/shachar/config_cmd_test.go`
    - `cmd/shachar/testdata/golden/TestConfigGolden/synthesised-layer.golden`
    - `cmd/shachar/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`
    - `cmd/shachar/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`
    - `cmd/shachar/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`
  - **Acceptance:**
    - `config.Sandbox` gains `Proxy string` (`toml:"proxy"`) and `AllowCredentialPaths StringList` (`toml:"allow_credential_paths"`) with defaults `""` and `[]string{}` while keeping `Backend: "none"` and `Network: "full"`.
    - Committed `.agents/scheduler.toml` refuses both keys before decode naming `worker.sandbox.proxy` / `worker.sandbox.allow_credential_paths`.
    - `validateSandbox` refuses invalid/non-http(s)/control-char `proxy` URLs without echoing URL values or credentials, and refuses empty, control-char, relative, or bare `"~"` entries in `allow_credential_paths`.
    - `cmd/shachar/config_cmd.go` renders `proxy` (with userinfo redacted) and `allow_credential_paths` (non-nil `[]`) in `shachar config` JSON; golden files and `TestRunConfigEmptyCollectionsAreNotNull` pass.
    - `config.LoadWithOptions(repoRoot, explicit, config.LoadOptions{TolerateUnreadableHome: true})` treats `fs.ErrPermission` (`EPERM`/`EACCES`) on `~/.shachar/config.toml` and `~/.shachar/repos/<key>/config.toml` as absent AND skips `validateTierRefs` (preventing `EPERM` on hidden `~/.shachar/tiers.toml`/`overlay/` and `ENOENT` on home-defined provider refs), while still refusing symlinks (`ErrUnsafePrivatePath`), foreign owners, bad modes, malformed TOML, and committed-layer violations.
    - `go test ./internal/config ./cmd/shachar -run 'TestConfig|TestHomeConfig|TestRunConfig|TestEnterprise|TestLoad'` passes.

---

## Wave 2: Proxy Relay Core & Worker CLI Resilience (Parallel)

- [ ] **T2a. Implement zero-dependency in-process Go proxy relay and upstream proxy validation (`internal/sandbox/proxy.go`)**
  - **Owner:** `mid-engineer`
  - **Needs:** `[T1]`
  - **Files:**
    - `internal/sandbox/proxy.go`
    - `internal/sandbox/proxy_test.go`
  - **Acceptance:**
    - `ResolveUpstreamProxy(cfgProxy, serverAddr, lookupEnv)` resolves `[worker.sandbox] proxy` > `HTTPS_PROXY` > `https_proxy` > `HTTP_PROXY` > `http_proxy`, fails closed (`errs.Configf`) when absent or malformed without leaking userinfo, and fails closed when the upstream host:port targets the local `shachar-server` address (covering `127.0.0.1`, `localhost`, `::1`, `0.0.0.0`, `::`, and explicit `serverAddr` matches).
    - `StartTCPProxyRelay(upstream)` binds `127.0.0.1:0`, relays raw TCP streams (and `tls.Dial` with `ServerName` + custom CA via `internal/netutil` when upstream scheme is `https`), propagates half-close, builds rewritten `http://[userinfo@]127.0.0.1:<port>` env overrides + `NO_PROXY`/`no_proxy` unset list, and shuts down cleanly on `Close()`.
    - `StartUDSProxyRelay(upstream, tempDir)` creates a short `0700` dir (`< 96`-byte socket path, falling back to `/tmp` when `tempDir` is deep) with `0600` `r.sock`, relays UDS ↔ upstream TCP/TLS, and removes the dir on `Close()`.
    - `RunTCPToUDSBridge(ctx, udsPath)` binds `127.0.0.1:0` and forwards TCP ↔ UDS cleanly.
    - Live loopback tests in `proxy_test.go` prove HTTP and HTTPS `CONNECT` tunneling, `Proxy-Authorization` header preservation, `https://` TLS upstream proxying, clean shutdown/file cleanup, and local `shachar-server` refusal; `go test -race ./internal/sandbox -run TestProxy` passes.

- [x] **T2b. Make worker-invoked CLI subcommands (`report`/`pr`/`done`/`blocked`/`exhausted`/`ask`/`molecule`) confinement-resilient**
  - **Owner:** `mid-engineer`
  - **Needs:** `[T1]`
  - **Files:**
    - `cmd/shachar/cli_paths.go`
    - `cmd/shachar/cli_paths_test.go`
    - `cmd/shachar/report_cmd.go`
    - `cmd/shachar/report_cmd_test.go`
    - `cmd/shachar/question_cmd.go`
    - `cmd/shachar/admission_molecule_cmd.go`
    - `cmd/shachar/admission_cmd_test.go`
  - **Acceptance:**
    - `buildWorkerClientConfig` delegates to `config.LoadWithOptions(..., TolerateUnreadableHome: true)` and tolerates `fs.ErrPermission` from `fspath.EnsurePrivateDir` when no `--config`/`TEVEL_SCHEDULER_CONFIG` is given and env/flags supply both repo and state dir; preserves exact `buildConfig` behavior otherwise (including `TestQuestionAskDispatchesNotification`).
    - `report`, `pr`, `done`, `blocked`, `exhausted`, `ask`, and `molecule` all use `buildWorkerClientConfig` and succeed when `~/.shachar/config.toml` and `~/.shachar/repos/<key>/config.toml` are absent or unreadable (`chmod 0000`).
    - `admission_molecule_cmd.go` reads `IgnoredBeads` via `st.LoadRun(config.SchedulerRunID)` instead of `st.LoadBoard()`, succeeding even when sibling run directories under `<StateDir>/runs/` are unreadable or hidden.
    - `go test ./cmd/shachar -run 'Test.*Report|Test.*Question|Test.*Molecule|Test.*BuildConfig|Test.*WorkerClient'` passes.

---

## Wave 3: Core OS Sandbox Confinement & `worker.Run` Wiring

- [ ] **T3. Harden `bwrap` and Seatbelt confinement (D1–D5, symlink & write-deny fixes, `.git` hardening, `ValidateHost`) and wire env deltas into `worker.Run`**
  - **Owner:** `senior-engineer`
  - **Needs:** `[T1, T2a]`
  - **Files:**
    - `internal/sandbox/sandbox.go`
    - `internal/sandbox/gitprotect.go`
    - `internal/sandbox/bwrap.go`
    - `internal/sandbox/seatbelt.go`
    - `internal/sandbox/command.go`
    - `internal/sandbox/fake_test.go`
    - `internal/sandbox/sandbox_test.go`
    - `internal/sandbox/integration_test.go`
    - `internal/worker/worker.go`
    - `internal/worker/sandbox_test.go`
  - **Acceptance:**
    - `Wrapper.Wrap` returns `(WrapResult, error)` with `Argv`, `EnvOverrides`, `EnvUnset`, and idempotent `Cleanup`; `worker.Run` applies `EnvOverrides`/`EnvUnset` to `cmd.Env` and performs pre-`Wrap` `0700` host dir setup for `SchedulerRunDir` and stealth `OpenSpecRoot` inside `wrapSandbox` (using `fspath.EnsurePrivateDir` under `~/.shachar`/`~/.lotan` and `os.MkdirAll(..., 0o700)` for external custom state dirs).
    - **D1/D2:** Both backends deny `~/.shachar` and `~/.lotan` by default and allowlist ONLY `StateRunDir` (RW), `SchedulerRunDir` (RW), stealth `AssetsRoot`/`RenderedRoot` (RO), stealth externalized `TrackerDir`/`OpenSpecRoot` (RW), `usage.json` (RO), and `exe` if inside app root (RO); expand `sensitiveHome` across `$HOME`, `$XDG_CONFIG_HOME/{shachar,lotan}/otlp.env`, and cross-harness auth; apply `allow_credential_paths` strictly RO after masks while refusing `~`, `~/.shachar`, `~/.lotan`, `server.token`, custom `[server] token_file`, or any symlink resolving to them.
    - **D3:** `bwrap` supports `network = "proxy-only"` via `--unshare-net`, `0700` UDS bind-mount, and `<exe> _sandbox-proxy-bridge --uds <sock> -- <agent-argv...>`; Seatbelt binds `StartTCPProxyRelay` on `127.0.0.1:<ephemeral>` and restricts network to `(allow network-outbound (remote ip "localhost:<ephemeral>"))` (closing `localhost:*`).
    - **D4:** `gitprotect.go` protects `<GitCommonDir>/{hooks,config,info,modules}`, `<GitCommonDir>/worktrees/<name>/config.worktree`, and linked-worktree `<WorktreeDir>/.git` (skipping directory `.git` in main checkouts, refusing symlinked `.git`), strictly non-mutating on host `<GitCommonDir>`.
    - **D5:** Linux `bwrap` unconditionally passes `--unshare-pid --unshare-ipc --unshare-uts --new-session`, plus `--perms 0700 --tmpfs` and top-down `--perms 0700 --dir` for every intermediate ancestor under `~/.shachar`/`~/.lotan`.
    - **Seatbelt fixes:** `withResolved` uses `fspath.ResolvePrefix` + `EvalSymlinks` (plus dangling-symlink targets), `sensitiveHome` emits `(deny file-read* file-write* ...)` in exact last-match-wins order (steps 1→9 ending with non-overridable `server.token` deny), Step 4a emits metadata-only `(allow file-read-metadata (literal "<ancestor>"))` for unique intermediate ancestors under `~/.shachar`/`~/.lotan` (enabling `fspath.ResolvePrefix` / Node `realpathSync` without exposing directory listings), and Step 4b includes `(literal "<resolved-exe>")` when `exe` sits under `~/.shachar`/`~/.lotan`.
    - `ValidateHost` verifies binary presence, `proxy-only` upstream validity/non-hub target, and `allow_credential_paths` invariants.
    - Portable tests in `sandbox_test.go` and `worker/sandbox_test.go` pass on every OS; live integration tests in `integration_test.go` (intercepting `_sandbox-proxy-bridge` in `TestMain` via `RunTCPToUDSBridge` + `Host.Executable`) run when `bwrap`/`sandbox-exec` is available and skip cleanly otherwise; `go test -race ./internal/sandbox ./internal/worker` passes.

---

## Wave 4: CLI Wiring & Enterprise/Stealth Posture (Parallel)

- [ ] **T4a. Wire full `SandboxSpec` in `shachar worker` and add hidden `shachar _sandbox-proxy-bridge` helper**
  - **Owner:** `mid-engineer`
  - **Needs:** `[T2b, T3]`
  - **Files:**
    - `cmd/shachar/main.go`
    - `cmd/shachar/worker_cmd.go`
    - `cmd/shachar/worker_cmd_test.go`
    - `cmd/shachar/sandbox_proxy_bridge_cmd.go`
    - `cmd/shachar/sandbox_proxy_bridge_test.go`
  - **Acceptance:**
    - `workerSandboxSpec` stays strictly side-effect-free (no host `MkdirAll`) and populates `HomeDir`, `GitCommonDir`, `SchedulerRunDir`, `XDGConfigHome`, `Harness`, `Proxy`, `AllowCredentialPaths`, `ServerAddress`, `ServerTokenFile`, and (when stealth via `assetroots.Load`) `AssetsRoot`, `RenderedRoot`, externalized `TrackerDir`, and `OpenSpecRoot` (`worker.Run` creates missing `0700` dirs right before `Wrap`).
    - `cmd/shachar/main.go` dispatches `_sandbox-proxy-bridge` before `commandHandlers` and before `telemetry.Install` (hidden from `usage()`, zero telemetry, `TestAdmissionRootUsageListsEverySubcommand` passes untouched).
    - `sandbox_proxy_bridge_cmd.go` bridges `127.0.0.1:<ephemeral>` → `--uds <path>`, rewrites `HTTP_PROXY`/`HTTPS_PROXY`/`http_proxy`/`https_proxy`/`ALL_PROXY`/`all_proxy` (folding any `SHACHAR_SANDBOX_PROXY_USERINFO` and deleting it), deletes `NO_PROXY`/`no_proxy`, forwards `SIGINT`/`SIGTERM`/`SIGHUP`, and propagates child exit status (`128+sig` on signal death).
    - Live loopback test in `sandbox_proxy_bridge_test.go` verifies full child execution through UDS relay + env rewriting + signal propagation; `go test -race ./cmd/shachar -run 'TestWorker|TestSandboxProxyBridge|TestAdmissionRootUsage'` passes.

- [ ] **T4b. Update `shachar init --stealth`, `shachar verify`, and `loop`/`serve`/`attach` startup warnings (D6)**
  - **Owner:** `mid-engineer`
  - **Needs:** `[T3]`
  - **Files:**
    - `internal/install/stealth.go`
    - `internal/install/stealth_test.go`
    - `cmd/shachar/init_stealth.go`
    - `cmd/shachar/init_stealth_test.go`
    - `cmd/shachar/verify_cmd.go`
    - `cmd/shachar/verify_sandbox_test.go`
    - `cmd/shachar/conduct.go`
    - `cmd/shachar/conduct_sandbox_test.go`
  - **Acceptance:**
    - `install.InstallStealth` detects host sandbox availability (`sandbox.Select("auto", o.SandboxHost)`): writes `[worker.sandbox] backend = "auto"` (only if unset, splitting `strings.Split(k.table, ".")` at both `md.IsDefined` sites and escaping `regexp.QuoteMeta(k.table)` in `writeStealthConfig`) when detected, or leaves `backend` unset and sets a clear `SandboxWarning` when absent; idempotent on repeat runs.
    - `cmd/shachar/init_stealth.go` surfaces `sandbox_backend` / `sandbox_warning` in text and JSON output.
    - `cmd/shachar/verify_cmd.go` (repo/stealth scope only, not `--user`, gated on explicit `cfg.Repo.Mode == config.RepoModeStealth`): emits a non-fatal warning (`warning [sandbox]: ...`, `warnings[]` in JSON, `ok: true`, exit `0`) when stealth mode runs with `backend = "none"`; emits a fatal finding (`refused [sandbox]: ...`, `findings[]` in JSON, `ok: false`, exit `1`) when any configured non-`none` backend fails `sandbox.ValidateHost` (missing binary, unsupported OS, `proxy-only` without upstream proxy or targeting `shachar-server`, or forbidden `allow_credential_paths`). Committed and uninitialized/`auto` repos with `backend = "none"` remain completely unchanged.
    - `cmd/shachar/conduct.go` (`runConduct`, covering `loop`, `serve`, and `attach`) writes one stderr warning line ONLY when `cfg.Repo.Mode == config.RepoModeStealth` and `backend` is `""` or `"none"`, keeping existing `conduct_test.go` (`repo.mode = "auto"`) and committed/sandboxed repos completely silent.
    - `go test ./internal/install ./cmd/shachar -run 'Test.*Stealth|TestVerify|TestConduct'` passes.

---

## Wave 5: Documentation & Final Verification

- [ ] **T5. Update sandbox reference documentation and run full repository checks**
  - **Owner:** `junior-engineer`
  - **Needs:** `[T4a, T4b]`
  - **Files:**
    - `docs/scheduler-configuration-zellij-1.md`
    - `docs/scheduler-enterprise.md`
  - **Acceptance:**
    - `docs/scheduler-configuration-zellij-1.md` and `docs/scheduler-enterprise.md` document `[worker.sandbox] proxy` and `allow_credential_paths`, deny-by-default `~/.shachar`/`~/.lotan` isolation, expanded `sensitiveHome` + cross-harness auth masks, cross-platform `network = "proxy-only"`, in-sandbox `.git` confinement (including the non-mutating Linux `bwrap` residual for absent paths), Linux namespaces/`--new-session`, `init --stealth` auto-sandbox setup, `verify` checks, and `loop`/`serve`/`attach` startup warnings.
    - `mise run go:test && mise run go:lint && mise run repo:lint` passes cleanly (including `GOOS=darwin GOARCH=arm64 go vet ./...`).
