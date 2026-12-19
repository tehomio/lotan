# Tasks: Scheduler Integration Test Suite (`scheduler-integration-test-suite`)

## Delivery Cutline & Wave Structure

- **Wave 0 (`T0.1`, `T0.2`)** — Prerequisites (parallel): canonical OpenSpec baseline reconciliation + fixing active red `nightly_go_race` and `lotan-r1ny` failures.
- **Wave 1 (`T1.1`, `T1.2`)** — Foundation (parallel): Tier-1 integration harness/shims/registry + `internal/itaudit` traceability/drift/budget engine and static guards.
- **Wave 2 (`T2.1`–`T2.6`)** — Six Tier-1 Seam Journeys + Overlap Deduplication (**all 6 strictly file-disjoint, 100% parallel**).
- **Wave 3 (`T3.1`, `T3.2`, `T3.3`)** — CI wiring, governance/personas/formulas/`lotan-it-audit` skill (`T3.1` and `T3.2` parallel), and `v0.14.0` cutline sign-off (`T3.3`).
- **`v0.14.0` Cutline:** Completes at `T3.3` (all 6 Tier-1 seams, spec baseline, traceability/drift/anti-bloat governance, CI `go-integration`, and green `nightly_go_race`).
- **Wave 4 (`T4.1`, NON-BLOCKING for `v0.14.0` / `0.14.x` follow-up):** Tier-2 live suite (`//go:build integration_live`: real `bd`/Dolt, `herdr-core`/`tmux`, `bwrap`, Postgres `hubstore`) wired into `nightly_go_it_live` on `lotan-trusted`.

---

## Wave 0 — Prerequisites

- [ ] 0.1 **T0.1: Reconcile and archive 17 shipped OpenSpec changes and restore `openspec/specs/lotan/README.md`** (`persona:mid-engineer`, depends on: none)
  - **Files:** `openspec/specs/lotan/**`, `openspec/changes/archive/**`, `openspec/changes/{repo-cicd,agentic-benchmark-suite,multi-provider-model-flipping,untrusted-repo-trust-boundary,harden-os-sandbox-confinement,rebrand-to-lotan,research-auto-drain-epic,supervisor-alert-watch,supervisor-renovate-epics,supervisor-plugins,managed-drain-supervisor,supervisor-runtime,agy-acp-provider-fallback,supervisor-alerts-oidc-auth,deterministic-supervisor-flows,hub-bead-dispatch,video-generation-skills}/**`
  - **Summary:** Reconcile and archive the 17 verified already-shipped changes into `openspec/specs/lotan/` in chronological merge order (`repo-cicd` → `agentic-benchmark-suite` → `multi-provider-model-flipping` → `untrusted-repo-trust-boundary` → `harden-os-sandbox-confinement` → `rebrand-to-lotan` → `research-auto-drain-epic` → `supervisor-alert-watch` → `supervisor-renovate-epics` → `supervisor-plugins` → `managed-drain-supervisor` → `supervisor-runtime` → `agy-acp-provider-fallback` → `supervisor-alerts-oidc-auth` → `deterministic-supervisor-flows` → `hub-bead-dispatch` → `video-generation-skills`), mapping pre-rebrand `specs/shachar/*` deltas (`untrusted-repo-trust-boundary`, `harden-os-sandbox-confinement`) into `openspec/specs/lotan/*` and preserving already-archived `2026-12-18-supervisor-complete-backings` and `2026-12-18-architecture-documenter` requirements. Leave `openspec/changes/skill-test-suite/` (`lotan-t51w`) and `openspec/changes/scheduler-integration-test-suite/` untouched. Restore `openspec/specs/lotan/README.md` from `5bde5398~1` with all archived deltas applied and register the `lotan/testing` domain entry.
  - **Acceptance:** `openspec validate --all --strict` exits `0`; only `skill-test-suite` and `scheduler-integration-test-suite` remain unarchived in `openspec/changes/`; canonical `openspec/specs/lotan/{cli,configuration,web,worker,admission,forge,throttling,tiers,harness,observability,journal,payload,dashboard,bench}/spec.md` cover Hub, Supervisor, Drains, and Trust Boundaries with `README.md` listing every domain.

- [ ] 0.2 **T0.2: Fix active `nightly_go_race` failures (5 tests) and `lotan-r1ny` bridge flake** (`persona:mid-engineer`, depends on: none)
  - **Files:** `internal/beads/fake.go`, `internal/hubclient/hubclient_test.go`, `internal/cli/supervisor_cmd_test.go`, `internal/cli/supervisor_run_test.go`, `internal/headless/headless.go`, `internal/headless/headless_test.go`, `internal/supervisorrun/hub_bridge.go`, `internal/supervisorrun/hub_bridge_test.go`
  - **Summary:**
    1. Eliminate the `DATA RACE` in `internal/hubclient/hubclient_test.go` (`:249` vs `:139`) by synchronizing `beads.Fake` map access (or protecting test mutations against the background `hubclient.Run` refresh goroutine).
    2. Isolate `TestAlertSourceOIDCProjectsNamesNeverValues` (`supervisor_cmd_test.go:790`), `TestSupervisorRunAttachRoundTrip` (`supervisor_run_test.go:148`), and `TestSupervisorAttachWithoutRunnerFails` (`supervisor_run_test.go:233`) from outer checkout Git ownership by passing `--repo <tempRepo>` / `t.Chdir(<tempRepo>)`.
    3. Fix Linux zombie handling in `internal/headless/headless.go` (`alive(pid)` checking `/proc/<pid>/stat` state `Z`) and `headless_test.go:161` so `TestHeadlessClosePaneTerminatesTheProcessGroup` passes reliably inside containers without a reaping PID 1.
    4. Fix `lotan-r1ny` in `internal/supervisorrun/hub_bridge.go` so `Heartbeat()` never observes transport `EOF` from an unconfirmed reconnecting stream.
  - **Acceptance:** `go test -race -count=5 ./internal/hubclient/... ./internal/headless/...` passes; `go test -race -count=50 -run TestBridgeSurvivesHubWithoutSupervisorConnectAndBadToken ./internal/supervisorrun/...` passes; `go test -race -count=3 -run 'TestAlertSourceOIDCProjectsNamesNeverValues|TestSupervisorRunAttachRoundTrip|TestSupervisorAttachWithoutRunnerFails' ./internal/cli/...` passes (even under an isolated `HOME` with `GIT_CONFIG_GLOBAL=/dev/null`).

---

## Wave 1 — Tier-1 Harness, Audit Engine & Static Guards

- [ ] 1.1 **T1.1: Build Tier-1 integration harness, single-compile `TestMain` binary cache, typed external-edge shims, and scenario registry** (`persona:senior-engineer`, depends on: T0.2)
  - **Files:** `internal/itest/doc.go`, `internal/itest/main_test.go`, `internal/itest/harness_test.go`, `internal/itest/shims_test.go`, `internal/itest/registry_test.go`, `internal/itest/testdata/README.md`
  - **Summary:** Create `package itest_test` under `//go:build integration` (one package-doc block in `doc.go`):
    - `main_test.go`: `TestMain` builds `./cmd/lotan` and `./cmd/lotan-server` once into a shared temp dir (propagating `-race` automatically when detected via `runtime/debug.ReadBuildInfo()`) and dispatches `LOTAN_ITEST_SHIM=<tool>` re-exec shims.
    - `harness_test.go`: `Env` helper providing private `0700` `HOME`, clean env isolation (`GIT_CONFIG_NOSYSTEM=1`, stripped `LOTAN_*`/`SHACHAR_*`/`VAULT_*`/`OTEL_*`), real Git repo + bare `origin`, real SQLite `hubstore`, live loopback `lotan-server` subprocess startup/readiness/teardown, process-group cleanup (`Setpgid: true`), failure log dump, and `WaitFor(t, timeout, desc, cond)` (no fixed sleeps).
    - `shims_test.go`: deterministic flock-serialized JSON-state shims for `bd`, `gh`, `hc` (or `hcrpc.FakeHC`), `pi` (`--mode rpc` JSONL + prompt mode), `agy`, plus loopback `httptest` Vault and OIDC/alert servers.
    - `registry_test.go`: `Register(t, Scenario{...})` enforcing unique ID, `SpecRefs`/`Invariant` presence, and `<=15s` per-scenario deadline; `Quarantine(t, QuarantineSpec{...})` failing closed past expiry.
  - **Acceptance:** `go test -count=1 ./...` compiles zero files in `internal/itest/`; `go test -tags integration -race -count=1 ./internal/itest/...` compiles cleanly and verifies harness lifecycle, shim state persistence, and expired-quarantine failure.

- [ ] 1.2 **T1.2: Implement `internal/itaudit` traceability/drift/budget engine and restore `conductor.Seams` & fine-grained PAT guards** (`persona:senior-engineer`, depends on: T0.1)
  - **Files:** `internal/itaudit/doc.go`, `internal/itaudit/main.go`, `internal/itaudit/parser.go`, `internal/itaudit/specs.go`, `internal/itaudit/budgets.go`, `internal/itaudit/manifests.go`, `internal/itaudit/audit_test.go`, `internal/cli/seam_sweep_guard_test.go`, `internal/supervisorforge/pat_guard_test.go`, `docs/scheduler-go-internals.md`
  - **Summary:**
    - Build `internal/itaudit` (`go run ./internal/itaudit -repo-root <dir> [-diff-base <ref>] [-json]`, exit `0`/`1`/`2`): AST scan of `Register(...)`, `Quarantine(...)`, and forbidden `time.Sleep` across `internal/itest/`; OpenSpec `### Requirement:` exact-heading resolution and `<base>...HEAD` hunk-to-requirement `MODIFIED`/`REMOVED` drift detection with `// itaudit:drift-reviewed=<id>` acknowledgement; scenario count budget (`25–45` target, `>50` warn, `>60` fail); quarantine bead + 30-day expiry validation; unused `internal/itest/testdata/` detection; structural manifest checks for `config.BuiltinSupervisorPlugins()`, `internal/hubserver/http.go` routes, `proto/lotan/hub/v1/hub.proto` RPCs, `internal/cli/dispatch.go` commands, and `internal/config/enterprise.go` trust-boundary tables (seeded with explicit pending waivers until Wave 2 lands and `T3.1` seals them).
    - Implement `internal/cli/seam_sweep_guard_test.go` (AST sweep of `conductor.Seams` fields bound in non-test `internal/cli/conduct*.go` with stale-checked exemptions for `CgroupRoot` and transitional `Clock`, plus anti-vacuity tests) and update `docs/scheduler-go-internals.md` to match real guard file paths.
    - Implement `internal/supervisorforge/pat_guard_test.go` forbidding `statusCheckRollup` in any non-test `.go` or `.lotan/skills/*.md` file (with anti-vacuity anchors).
  - **Acceptance:** `go test -race ./internal/itaudit/... ./internal/cli -run TestSeamSweep ./internal/supervisorforge/...` passes with synthetic positive and negative tests proving every audit rule and guard trips when violated.

---

## Wave 2 — Six Tier-1 Seam Journeys + Overlap Deduplication (All 6 Parallel)

- [ ] 2.1 **T2.1: Seam 1 — Standalone conductor, worktree, journal & epic closeout journeys (`IT-COND-01..06`) + overlap dedup** (`persona:mid-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_conductor_test.go`, `internal/itest/testdata/conductor/**`, `internal/cli/refresh_hold_integration_test.go`, `internal/scheduler/focus_tick_test.go`
  - **Summary:** Implement `IT-COND-01` through `IT-COND-06` (full drain-to-closeout tick loop, `ask`/`answer` + `questions` scrubbing golden, tick idempotency & crash replay, refresh-hold real git sync, worker `lotan.drain.epic` OTEL attribute stamping/stripping, tracker identity & durability gate), each bound to canonical `SpecRefs` and calling `t.Parallel()`. Retire superseded `internal/cli/refresh_hold_integration_test.go` and trim strictly duplicated real-git overlap in `internal/scheduler/focus_tick_test.go` while keeping fast unit coverage.
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITCond ./internal/itest/...` passes in `<15s` per scenario; `go test ./internal/cli/... ./internal/scheduler/...` passes; `go run ./internal/itaudit -repo-root .` reports zero `IT-COND-*` findings.

- [ ] 2.2 **T2.2: Seam 2 — Hub ↔ worker-mode strict-auth dispatch, leases, drain proxy & UI API projection journeys (`IT-HUB-01..06`) + overlap dedup** (`persona:senior-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_hub_test.go`, `internal/itest/testdata/hub/**`, `internal/cli/hub_worker_test.go`, `internal/cli/hub_client_test.go`
  - **Summary:** Implement `IT-HUB-01` through `IT-HUB-06` against real compiled `lotan-server` + SQLite + `lotan` binaries (strict admin vs. worker token 403/200 enforcement, centralized `DispatchLease` + fencing + `AbortLease`, worker-mode `lotan drain` proxy & `tick` refusal, Hub UI API projection of worker questions & `POST /answers` 204/409, `PaneDigest` SHA-256 privacy relay, Hub outage non-fatal reconnect). Audit `internal/cli/hub_worker_test.go` and `internal/cli/hub_client_test.go` to keep fast refusal/unit tests and slim strictly superseded loopback duplicates.
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITHub ./internal/itest/...` passes in `<15s` per scenario; `go test -race ./internal/cli/...` passes; `go run ./internal/itaudit -repo-root .` reports zero `IT-HUB-*` findings.

- [ ] 2.3 **T2.3: Seam 3 — Managed supervisor runtime, deterministic flows, approvals & attach/Hub round-trip journeys (`IT-SUP-01..07`) + overlap dedup** (`persona:senior-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_supervisor_test.go`, `internal/itest/testdata/supervisor/**`, `internal/cli/supervisor_flows_test.go`, `internal/cli/supervisor_run_test.go`
  - **Summary:** Implement `IT-SUP-01` through `IT-SUP-07` against real compiled `lotan` + `lotan-server` + typed `pi` RPC / `httptest` Vault+OIDC shims (all 8 plugins startup wiring + exit `2` static defects, active-drain deploy scoping & stale card pruning, single structured `WakeDeployExec` with zero duplicate raw prompts, strict-auth Hub bridge + `attach` + `SIGTERM` deregistration, Vault renewer + OIDC secret redaction, self-release `RELEASE_HOLD` fail-closed + persistent approvals, Renovate & Closeout flows over real bare Git + PAT-enforcing `gh`). Slim slow `FlowPollInterval + 15s` / heavy attach duplicates in `internal/cli/supervisor_flows_test.go` and `internal/cli/supervisor_run_test.go` while keeping fast refusal unit tests.
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITSup ./internal/itest/...` passes in `<15s` per scenario; `go test -race ./internal/cli/...` passes; `go run ./internal/itaudit -repo-root .` reports zero `IT-SUP-*` findings.

- [ ] 2.4 **T2.4: Seam 4 — Multi-repo host isolation, daemon lifecycle & layered config precedence journeys (`IT-ISO-01..05`) + overlap dedup** (`persona:mid-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_isolation_test.go`, `internal/itest/testdata/isolation/**`, `internal/cli/drain_daemon_cmd_test.go`, `internal/cli/up_cmd_test.go`
  - **Summary:** Implement `IT-ISO-01` through `IT-ISO-05` (two repos on one host with distinct repo-derived `tab_base` and zero cross-adoption, `herdr.space` attachment on workers & supervisor prompts, `lotan repo` + `drain start/stop/logs` + `up`/`down` `setsid`/`flock` lifecycle with `lotan.up/v1` & `lotan.down/v1` goldens, per-repo `[supervisor.runtime]` & deprecated-key layering precedence, outside-repo multi-repo supervisor auto-scope). Deduplicate overlapping multi-step daemon flows in `internal/cli/drain_daemon_cmd_test.go` and `internal/cli/up_cmd_test.go` while retaining CLI unit tests.
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITIso ./internal/itest/...` passes in `<15s` per scenario; `go test -race ./internal/cli/...` passes; `go run ./internal/itaudit -repo-root .` reports zero `IT-ISO-*` findings.

- [ ] 2.5 **T2.5: Seam 5 — Security trust boundaries, stealth mode, sandbox masking & fine-grained PAT journeys (`IT-TRUST-01..05`) + overlap dedup** (`persona:mid-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_trust_test.go`, `internal/itest/testdata/trust/**`, `internal/cli/sandbox_proxy_bridge_test.go`, `internal/cli/worker_cmd_test.go`
  - **Summary:** Implement `IT-TRUST-01` through `IT-TRUST-05` (default-deny committed `.agents/lotan.toml` & `[providers.*]` refusal before decode, `lotan init --stealth` zero-commit isolation, worktree `copy_paths` symlink/traversal & ref-injection refusal, sandbox fail-closed + `_sandbox-proxy-bridge` + `admin_token_file`/`token_file` masking, end-to-end fine-grained PAT 403-on-`statusCheckRollup` forge guard). Deduplicate the redundant `go build ../../cmd/lotan` loops in `internal/cli/sandbox_proxy_bridge_test.go` and `internal/cli/worker_cmd_test.go` (retaining fast unit tests and `TestWorkerSIGINTGolden` with cached binary).
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITTrust ./internal/itest/...` passes in `<15s` per scenario; `go test -race ./internal/cli/...` passes with measurably lower runtime; `go run ./internal/itaudit -repo-root .` reports zero `IT-TRUST-*` findings.

- [ ] 2.6 **T2.6: Seam 6 — Provider 429 stall/attribution, agy fallback latch & reload safety journeys (`IT-THR-01..04`)** (`persona:mid-engineer`, depends on: T1.1, T1.2)
  - **Files:** `internal/itest/seam_throttle_test.go`, `internal/itest/testdata/throttle/**`
  - **Summary:** Implement `IT-THR-01` through `IT-THR-04` (own-pane monthly 429 hold vs. subagent/tool-output 429 immunity, `agy` fallback `flock` latch & `fallback status`/`status` projection, multi-provider tier ladder & orchestrator floor on `claude`/`codex`, conductor reload fail-closed preflight keeping live panes untouched).
  - **Acceptance:** `go test -tags integration -race -count=3 -run TestITThr ./internal/itest/...` passes in `<15s` per scenario; `go run ./internal/itaudit -repo-root .` reports zero `IT-THR-*` findings.

---

## Wave 3 — CI Wiring, Governance & `v0.14.0` Cutline Verification

- [ ] 3.1 **T3.1: Wire `mise` tasks, `ci.yml` `go-integration` + `go:it:audit`, `nightly_tests.yml` flake-stress, and seal structural coverage manifests** (`persona:mid-engineer`, depends on: T2.1, T2.2, T2.3, T2.4, T2.5, T2.6)
  - **Files:** `.config/mise/conf.d/go.toml`, `.github/workflows/ci.yml`, `.github/workflows/nightly_tests.yml`, `internal/itaudit/manifests.go`, `internal/itaudit/audit_test.go`
  - **Summary:** Add `go:test:it`, `go:test:it:flake`, `go:test:it:live`, and `go:it:audit` tasks to `.config/mise/conf.d/go.toml`. Wire `go:it:audit` (with `-diff-base "origin/${GITHUB_BASE_REF}"` on PRs) into `go-lint` and add the parallel required `go-integration` job (`-race`, `<=60s` execution budget) to `.github/workflows/ci.yml` and its `ci` aggregator. Add `nightly_go_it_flake` (`-count=3 -race`) to `.github/workflows/nightly_tests.yml`. Seal `internal/itaudit/manifests.go` removing all temporary Wave-1 pending waivers so every built-in supervisor plugin, Hub route/RPC, CLI top-level command, and trust-boundary config table is mapped cleanly.
  - **Acceptance:** `mise run repo:lint` (including `actionlint`, `yamllint`, `taplo`), `mise run go:it:audit`, `mise run go:test:it`, and `mise run go:test:it:flake` all exit `0` with Tier-1 wall-clock `<=60s`.

- [ ] 3.2 **T3.2: Update testing policy, personas (`sdet`, `test-verifier`), Research/Build formulas, add `lotan-it-audit` skill, and re-render adapters** (`persona:mid-engineer`, depends on: T2.1, T2.2, T2.3, T2.4, T2.5, T2.6)
  - **Files:** `docs/testing.md`, `AGENTS.md`, `.lotan/personas/sdet.md`, `.lotan/personas/test-verifier.md`, `.lotan/skills/lotan-research.md`, `.lotan/skills/lotan-it-audit.md`, `.beads/formulas/lotan-research.formula.toml`, `.beads/formulas/lotan-build.formula.toml`, `.beads/formulas/lotan-build-direct.formula.toml`, `.agents/skills/**`, `.agents/agents/**`, `.pi/agents/**`
  - **Summary:**
    - Update `docs/testing.md` with `## Integration testing policy` (two tiers, `SpecRef`/`Invariant` rule, runtime/count budgets, no-sleep, quarantine expiry, retirement rule) and add the 3 `mise` commands (`go:test:it`, `go:test:it:live`, `go:it:audit`) to `AGENTS.md` (keeping it well under 80 lines).
    - Clean up stale Rust/`pytest`/`agent_guidelines`/`infra_tests` rules in `.lotan/personas/sdet.md` and add Lotan Tier-1/Tier-2 seam verification guidance.
    - Widen `.lotan/personas/test-verifier.md` to allow flagging superseded/redundant pre-existing integration tests in the same subsystem.
    - Add `## IT Impact` requirement to `.beads/formulas/lotan-research.formula.toml` and `.lotan/skills/lotan-research.md`; add fast diff-gated seam `sdet` + `go:test:it`/`go:it:audit` verification to `.beads/formulas/lotan-build.formula.toml` (`review-gate`) and `.beads/formulas/lotan-build-direct.formula.toml` (`review-verify`).
    - Author read-only pre-minor-release skill `.lotan/skills/lotan-it-audit.md` with compliant YAML frontmatter (and `evals/evals.json` if `skill-test-suite`'s `--require-evals` is already merged on `main`). Run `mise run go:adapters:render`.
  - **Acceptance:** `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, and `mise run repo:lint` all exit `0`.

- [ ] 3.3 **T3.3: `v0.14.0` cutline verification, runtime/flake sign-off, and canonical spec publication** (`persona:mid-engineer`, depends on: T3.1, T3.2)
  - **Files:** `openspec/specs/lotan/testing/spec.md`, `openspec/specs/lotan/README.md`, `docs/agent-tooling.md`
  - **Summary:** Document the two-tier scheduler integration test suite, `go:it:audit` spec-drift engine, and `lotan-it-audit` pre-release workflow in `docs/agent-tooling.md`. Publish `openspec/specs/lotan/testing/spec.md` and update `openspec/specs/lotan/README.md` (note: leave `openspec/changes/scheduler-integration-test-suite/` unarchived until non-blocking `T4.1` closes, OR archive at `T3.3` if `T4.1` is split to a `0.14.x` follow-up bead). Run the complete `v0.14.0` verification sweep (`go:test`, `go:test:it`, `go:test:it:flake`, `go:it:audit`, `go:lint`, `go:adapters:check`, `go:skills:lint`, `go:personas:lint`, `go:context:lint`, `go:bench:validate`, `go:standards:check`, `repo:lint`, `hubui:test`, `harness-telemetry:test`) and record exact Tier-1 wall-clock timing and scenario count (`33`) in PR notes.
  - **Acceptance:** Every verification gate exits `0`; Tier-1 `-race` wall-clock is `<=60s` with `0` flakes across `-count=3`; `openspec validate --all --strict` exits `0`.

---

## Wave 4 — Tier-2 Live Integration Suite (Non-Blocking for `v0.14.0` Cutline / `0.14.x` Follow-Up)

- [ ] 4.1 **T4.1: Implement Tier-2 live integration journeys (`//go:build integration_live`) and wire `nightly_go_it_live` on `lotan-trusted`** (`persona:senior-engineer`, depends on: T3.1, T3.2)
  - **Files:** `internal/itest/live/doc.go`, `internal/itest/live/live_harness_test.go`, `internal/itest/live/seam_dolt_live_test.go`, `internal/itest/live/seam_mux_live_test.go`, `internal/itest/live/seam_sandbox_live_test.go`, `internal/itest/live/seam_postgres_live_test.go`, `.github/workflows/nightly_tests.yml`, `docs/testing.md`
  - **Summary:** Implement the 4 Tier-2 live journeys (real `bd`/Dolt + `doltbeads` worker dispatch, real `tmux`/`herdr-core` pane lifecycle, real Linux `bwrap`/macOS Seatbelt worker confinement + proxy bridge, real Postgres `hubstore` migrations & fencing via `LOTAN_TEST_POSTGRES_DSN`), honoring `LOTAN_ITEST_LIVE_STRICT=1` in CI vs. clean `t.Skipf` locally. Register all Tier-2 scenarios in `Register(t, Scenario{Boundary: "live", ...})` so `go:it:audit` validates their `SpecRefs`. Wire `nightly_go_it_live` into `.github/workflows/nightly_tests.yml` on `lotan-trusted` and document local Tier-2 invocation in `docs/testing.md`. Archive `openspec/changes/scheduler-integration-test-suite/` if still open. *(Explicitly non-blocking for `v0.14.0` cutline per Settled Decision #8.)*
  - **Acceptance:** `mise run go:test:it:live` passes against available host dependencies (skipping unavailable ones locally, failing closed when `LOTAN_ITEST_LIVE_STRICT=1`); `mise run go:it:audit` and `mise run repo:lint` exit `0`; `openspec validate --all --strict` exits `0`.
