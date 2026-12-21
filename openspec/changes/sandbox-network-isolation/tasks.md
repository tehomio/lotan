# Tasks: Per-Runner Sandbox Network Isolation (`sandbox-network-isolation`)

> Tasks are strictly file-disjoint across parallel branches and assigned the lowest capable tier from lifecycle `package_owners` (`junior-engineer`, `mid-engineer`, `senior-engineer`). Every test follows `docs/testing.md` (observable behavioral contracts and live loopback tests; zero prose, static-config-inventory, or private-internal assertions).

## Dependency Graph

```text
T1 (config schema + config JSON goldens)
 └──► T2 (sandbox pasta+bwrap, loopback DNS, Seatbelt fail-closed, worker PGID reap)
       └──► T3a (worker_cmd, verify_cmd, init --stealth + writeStealthConfig fix)
             └──► T3b (Tier-1 IT-TRUST-02 / IT-TRUST-04 + Tier-2 IT-LIVE-03 + nightly CI)
                   └──► T4 (docs & full validation)
```

---

## Wave 1: Config Foundation

- [ ] **T1. Add `[worker.sandbox] network = "isolated"` and local-only `allow_host_ports` config schema & `lotan config` JSON**
  - **Owner:** `mid-engineer`
  - **Depends on:** `[]`
  - **Files:**
    - `internal/config/enterprise.go`
    - `internal/config/enterprise_test.go`
    - `internal/cli/config_cmd.go`
    - `internal/cli/config_cmd_test.go`
    - `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`
    - `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`
    - `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`
    - `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`
  - **Acceptance:**
    - `config.Sandbox` adds `AllowHostPorts []int` (`toml:"allow_host_ports"`) defaulting to `[]int{}` while keeping `Backend: "none"` and `Network: "full"`.
    - `validateSandbox` accepts `"isolated"` alongside `"full"`, `"none"`, `"proxy-only"`, and refuses any `allow_host_ports` entry outside `1..65535` naming `worker.sandbox.allow_host_ports`.
    - Committed `.agents/lotan.toml` refuses `worker.sandbox.allow_host_ports` and `worker.sandbox.network` before decode as local-only keys.
    - `lotan config` JSON renders `"allow_host_ports": []` (never `null`) under `worker.sandbox`; all four `TestConfigGolden` fixtures and `TestRunConfigEmptyCollectionsAreNotNull` pass.
    - `go test ./internal/config ./internal/cli -run 'Test.*Sandbox|TestConfig|TestRunConfig|TestEnterprise'` passes.

---

## Wave 2: Core `pasta`+`bwrap` Isolation & Worker Process-Group Reap

- [ ] **T2. Implement Linux `pasta`+`bwrap` `network = "isolated"`, loopback DNS forwarding, macOS fail-closed, and `worker.Run` process-group termination**
  - **Owner:** `senior-engineer`
  - **Depends on:** `[T1]`
  - **Files:**
    - `internal/sandbox/sandbox.go`
    - `internal/sandbox/pasta.go`
    - `internal/sandbox/bwrap.go`
    - `internal/sandbox/seatbelt.go`
    - `internal/sandbox/sandbox_test.go`
    - `internal/sandbox/pasta_test.go`
    - `internal/sandbox/integration_test.go`
    - `internal/worker/worker.go`
    - `internal/worker/sandbox_test.go`
  - **Acceptance:**
    - `sandbox.NetworkIsolated = "isolated"`, `Spec.AllowHostPorts`, `Spec.TrackerHostPort`, `WrapResult.ProcessGroup`, and `Host.ReadFile` (defaulting to `os.ReadFile`) are added.
    - `ValidateHost` fails closed (`errs.Configf`) when: `network = "isolated"` is used on `sandbox-exec` (macOS); `network = "isolated"` is used on `bwrap` without `pasta` on `PATH`; or any `allow_host_ports` entry is out of range or equals the local/wildcard `[server] address` port.
    - On Linux `bwrap` with `network = "isolated"`, `Wrap` omits `--unshare-net` from `bwrap`, wraps `bwrap` with `<pasta> --quiet --config-net -t none -u none -T <none|sorted-unique-ports> -U none --no-map-gw [--dns-forward <addr>] -- <bwrap ...>` (omitting `--no-pidns` and `--dns-host` for Ubuntu 24.04/Debian 12 `passt` portability), merges `AllowHostPorts` + `TrackerHostPort` (never forwarding the local `lotan-server` port), and sets `WrapResult.ProcessGroup = true`.
    - When `Host.ReadFile("/etc/resolv.conf")` contains loopback nameservers (`127.0.0.53`, `127.0.0.1`, `::1`), `pasta.go` emits `--dns-forward 169.254.0.53` (IPv4) / `--dns-forward fd00::53` (IPv6), writes a temp `resolv.conf` preserving `search`/`domain`/`options` and non-loopback nameservers, mounts it via `--ro-bind <tmp> /etc/resolv.conf` in `bwrap`, and removes it in `WrapResult.Cleanup`. Non-loopback host `/etc/resolv.conf` adds zero DNS flags and creates no temp file.
    - `seatbelt.Wrap` fails closed on `network = "isolated"` and refuses `AllowHostPorts` targeting local `lotan-server`.
    - `worker.Run` forwards `opts.Sandbox.AllowHostPorts` into `Spec`, launches with `SysProcAttr{Setpgid: true}` when `wrapped.ProcessGroup` is true, sends terminating signals to `-pgid` (including in the post-Start catch-up window), and records `-int(termSig)` on `worker.finished` when a signalled `ProcessGroup` wrapper exits `0` or `128+sig` (while preserving natural exit codes like `42` when unsignalled).
    - Unit tests in `sandbox_test.go`, `pasta_test.go`, and `worker/sandbox_test.go` set a deterministic non-loopback `ReadFile` stub on `fakeHost` by default (overriding `ReadFile` explicitly in loopback-DNS tests) and pass on every OS; live test in `integration_test.go` proves two concurrent `isolated` `bwrap` runs bind the same port without colliding and block a host `< 32768` listener by default (skipping cleanly if `bwrap` or `pasta` is absent).
    - `go test -race ./internal/sandbox ./internal/worker` passes.

---

## Wave 3: CLI Onboarding & Wiring

- [ ] **T3a. Wire loopback tracker auto-forwarding in `lotan worker`, `lotan verify` coverage, and `lotan init --stealth` Linux `isolated` default**
  - **Owner:** `mid-engineer`
  - **Depends on:** `[T2]`
  - **Files:**
    - `internal/cli/worker_cmd.go`
    - `internal/cli/worker_cmd_test.go`
    - `internal/cli/verify_sandbox_test.go`
    - `internal/install/stealth.go`
    - `internal/install/stealth_test.go`
    - `internal/cli/init_stealth.go`
    - `internal/cli/init_stealth_test.go`
  - **Acceptance:**
    - `workerSandboxSpec` copies `sb.AllowHostPorts` and populates `spec.TrackerHostPort` from `cfg.Tracker.Identity()` only when `shape == "server"` and `server_host` is loopback (`localhost`, `127.0.0.1`, `::1`, or any loopback IP).
    - `install.InstallStealth` writes `[worker.sandbox] network = "isolated"` alongside `backend = "auto"` (each only when unset) on Linux when both `bwrap` and `pasta` are detected, skips writing `network = "isolated"` when existing config explicitly sets `backend = "none"`, and leaves `network` unset on macOS or Linux hosts lacking `pasta`; `writeStealthConfig` matches table headers with `(?:\r?\n|$)` (inserting a newline after an EOF-terminated header before inserting keys) and emits a single `[worker.sandbox]` header when inserting multiple keys into a newly created table.
    - `StealthReport` and `initStealthDocument` expose `SandboxNetwork` (`sandbox_network,omitempty`) and render it cleanly in text output.
    - `verify_sandbox_test.go` verifies `lotan verify` exits `1` with `refused [sandbox]` when `network = "isolated"` lacks `pasta` on Linux, runs on macOS `sandbox-exec`, or configures `allow_host_ports` targeting `lotan-server`.
    - `go test -race ./internal/install ./internal/cli -run 'Test.*Stealth|TestVerify|TestWorker'` passes.

---

## Wave 4: Integration Suites & Nightly CI

- [ ] **T3b. Update Tier-1 (`IT-TRUST-02`, `IT-TRUST-04`), Tier-2 (`IT-LIVE-03`), and `nightly_go_it_live` CI for `network = "isolated"`**
  - **Owner:** `mid-engineer`
  - **Depends on:** `[T3a]`
  - **Files:**
    - `internal/itest/seam_trust_test.go`
    - `internal/itest/live/seam_sandbox_live_test.go`
    - `.github/workflows/nightly_tests.yml`
  - **Acceptance:**
    - `IT-TRUST-04` binds `openspec/specs/lotan/configuration/spec.md#Sandbox isolated network posture and host-port allowlist`, verifies compiled `lotan worker` under `network = "isolated"` fails closed when `pasta` is missing or `allow_host_ports` targets `lotan-server`, and executes the `pasta` shim with `--quiet --config-net -t none -u none -T ... -U none --no-map-gw` (including auto-forwarded loopback tracker port) when present (referencing `// itaudit:drift-reviewed=sandbox-network-isolation`).
    - `IT-TRUST-02` marks `// itaudit:drift-reviewed=sandbox-network-isolation` and asserts `init --stealth` writes `network = "isolated"` when both `bwrap` and `pasta` shims exist on Linux (and omits `network` when `pasta` is absent).
    - `IT-LIVE-03` adds a Linux `network = "isolated"` sub-journey (skipping cleanly when `pasta` is absent unless `LOTAN_ITEST_LIVE_STRICT=1`) proving two concurrent real `lotan worker` runs bind the same loopback port simultaneously, default-deny a host listener `< 32768`, reach an `allow_host_ports` port, journal `worker.sandbox` with `network: "isolated"`, and reap cleanly on `SIGTERM` with zero orphaned `bwrap`/`pasta`/agent processes.
    - `.github/workflows/nightly_tests.yml` installs `passt` alongside `tmux bubblewrap` in `nightly_go_it_live`.
    - `mise run go:test:it && mise run go:it:audit` passes (`mise run go:test:it:live` passes on Linux hosts with `bwrap` + `pasta`).

---

## Wave 5: Documentation & Full Verification

- [ ] **T4. Document `network = "isolated"` and `allow_host_ports`, update `docs/testing.md`, and run full verification gates**
  - **Owner:** `junior-engineer`
  - **Depends on:** `[T3b]`
  - **Files:**
    - `docs/scheduler-configuration-zellij-1.md`
    - `docs/scheduler-enterprise.md`
    - `docs/testing.md`
  - **Acceptance:**
    - `docs/scheduler-configuration-zellij-1.md` and `docs/scheduler-enterprise.md` document `[worker.sandbox] network = "isolated"` (Linux `pasta`+`bwrap`, automatic `systemd-resolved` loopback DNS forwarding, macOS fail-closed), local-only `allow_host_ports` (with `lotan-server` refusal), automatic loopback `[tracker] server_port` forwarding, and `lotan init --stealth` Linux `isolated` default.
    - `docs/testing.md` updates the `IT-LIVE-03` dependency table to list `bwrap` and `pasta` on Linux.
    - `mise run go:test:race && mise run go:test:it && mise run go:it:audit && mise run go:lint && mise run repo:lint` passes cleanly (including `GOOS=darwin GOARCH=arm64 go vet ./...`).
