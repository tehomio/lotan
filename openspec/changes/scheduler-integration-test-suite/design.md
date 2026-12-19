# Design: Scheduler Integration Test Suite (`scheduler-integration-test-suite`)

## 1. Architecture & Package Layout

The suite uses a strict two-tier build-tagged Go layout that leaves bare `go test ./...` (`mise run go:test`) untouched and never links test harnesses or fakes into shipped binaries:

```text
internal/
├── itaudit/                          # Offline traceability, drift, budget & manifest audit CLI
│   ├── doc.go                        # One package-doc block (package main)
│   ├── main.go                       # CLI entry: go run ./internal/itaudit -repo-root . [-diff-base <ref>] [-json]
│   ├── parser.go                     # AST scan of internal/itest Register/Quarantine/Sleep calls
│   ├── specs.go                      # OpenSpec requirement indexer & git-diff hunk drift detector
│   ├── budgets.go                    # Count (25-45/50/60), sleep ban, quarantine expiry, orphan fixtures
│   ├── manifests.go                  # Structural coverage manifests (Hub routes/RPCs, CLI verbs, plugins, config)
│   └── *_test.go                     # Unit tests over synthetic fstest.MapFS + temp git repos (runs in go:test)
├── itest/                            # Tier 1 + shared metadata registry
│   ├── doc.go                        # //go:build integration || integration_live — package itest (//shachar:testonly)
│   ├── registry.go                   # //go:build integration || integration_live — package itest (stdlib-only Scenario/Register/Quarantine)
│   ├── main_test.go                  # //go:build integration (package itest_test) — single-compile cmd/lotan + cmd/lotan-server & shim dispatch
│   ├── harness_test.go               # //go:build integration — Env: private HOME, Git+bare origin, SQLite hub, loopback server, WaitFor
│   ├── shims_test.go                 # //go:build integration — typed Go re-exec shims (bd, gh, hc, pi, agy) + httptest Vault/OIDC
│   ├── seam_conductor_test.go        # Seam 1: 6 journeys (IT-COND-01..06)
│   ├── seam_hub_test.go              # Seam 2: 6 journeys (IT-HUB-01..06)
│   ├── seam_supervisor_test.go       # Seam 3: 7 journeys (IT-SUP-01..07)
│   ├── seam_isolation_test.go        # Seam 4: 5 journeys (IT-ISO-01..05)
│   ├── seam_trust_test.go            # Seam 5: 5 journeys (IT-TRUST-01..05)
│   ├── seam_throttle_test.go         # Seam 6: 4 journeys (IT-THR-01..04)
│   ├── testdata/                     # Wire/CLI JSON goldens (testutil.Golden) + shim fixtures
│   └── live/                         # Tier 2: //go:build integration_live (pure *_test.go, package itestlive_test; imports internal/itest)
│       ├── live_harness_test.go      # Live capability probes & strict env guards (fail on nightly if expected)
│       ├── seam_dolt_live_test.go    # Real bd + Dolt server durability & claim replication
│       ├── seam_mux_live_test.go     # Real herdr-core / tmux pane spawn, adopt, space & kill
│       ├── seam_sandbox_live_test.go # Real Linux bwrap / macOS Seatbelt confinement + proxy bridge
│       └── seam_postgres_live_test.go# Real Postgres hubstore migrations & lease fencing (LOTAN_TEST_POSTGRES_DSN)
├── cli/
│   └── seam_sweep_guard_test.go      # Restored AST guard: every conductor.Seams field bound across non-test internal/cli/*.go
└── supervisorforge/
    └── pat_guard_test.go             # Repo-wide Go AST guard: zero statusCheckRollup in non-comment Go code/string literals
```

### Key Design Decisions
- **Clean build-tag & `//shachar:testonly` package boundary:** `internal/itest/doc.go` and `internal/itest/registry.go` live in `package itest` under `//go:build integration || integration_live` with `//shachar:testonly` in `doc.go`'s sole package-doc block (enforced by `internal/beads/fake_containment_test.go`) and **stdlib-only imports** (never importing `internal/testutil` or any `fake*.go`). Tier-1 tests (`internal/itest/*_test.go`, `package itest_test`, `//go:build integration`) and Tier-2 tests (`internal/itest/live/*_test.go`, `package itestlive_test`, `//go:build integration_live`, pure `*_test.go` with no non-test files) both import `github.com/tehomio/lotan/internal/itest` for `itest.Scenario`, `itest.Register`, `itest.Quarantine`, and `itest.QuarantineSpec`.
- **Single-compile `TestMain` binary caching:** `internal/itest/main_test.go` compiles `./cmd/lotan` and `./cmd/lotan-server` once into an `os.MkdirTemp` directory at startup (passing `-race` automatically when the test binary itself was compiled with `-race`, detected via `runtime/debug.ReadBuildInfo()` `"-race"` build setting — so subprocesses ALSO run with the race detector!). When `LOTAN_ITEST_BIN` and `LOTAN_SERVER_ITEST_BIN` are pre-set, `TestMain` reuses them. All 33 scenarios share those two binaries, keeping build overhead to ~1.5s total instead of per-test `go build`.
- **Self-re-exec typed Go external-edge shims (`shims_test.go`):** Rather than fragile bash mocks, `TestMain` checks `os.Getenv("LOTAN_ITEST_SHIM")`. `Env.InstallShim(tool, rules)` writes a tiny executable trampoline (`exec "$LOTAN_ITEST_TESTBIN" "$@"` with `LOTAN_ITEST_SHIM=<tool>` and `LOTAN_ITEST_SHIM_STATE=<dir>`) into a per-test `bin/` prepended to `PATH`. The Go shim reads/updates an `flock`-protected JSON state file in `<dir>` for `bd`, `gh` (supporting both `gh run list --commit <head>` from `internal/supervisorforge/github.go:177` and `gh run list --limit 400 --json ...` from `internal/github/github.go:322`), `hc` (or Unix socket via `hcrpc.FakeHC`), `agy`, and `pi` (`--mode rpc` JSONL protocol or interactive prompt echo). Vault and OIDC/alert feeds run over real loopback `httptest.Server` instances.
- **Strict hermetic isolation:** Every `Env` creates a `0700` temp `HOME`, clears all ambient `LOTAN_*`, `SHACHAR_*`, `ZELLIJ_*`, `TMUX*`, `VAULT_*`, `OTEL_*`, and `GIT_*` variables (explicitly setting `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_SYSTEM=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`), initializes a real Git repository + bare `origin` remote, and tears down every child process group (`SIGTERM` → `SIGKILL` on `-pgid`) in `t.Cleanup`, dumping captured stdout/stderr/journals/logs only when `t.Failed()`.
- **No fixed `time.Sleep` waits:** `harness_test.go` exposes `WaitFor(t, timeout, what, cond)` using exponential/tight polling (`10ms`→`50ms`) bounded by the scenario context deadline. `internal/itaudit` statically bans `time.Sleep` everywhere else under `internal/itest/`.
- **Parallelism & runtime budget:** Each `Env` is fully isolated (`t.TempDir()`, ephemeral `:0` loopback ports, private `HOME`), so all Tier-1 scenarios call `t.Parallel()`. With `-race`, 33 parallel scenarios target **20–45s wall-clock** (hard CI ceiling `<=60s`; per-scenario ceiling `<=15s`).

---

## 2. Tier-1 Scenario Catalog (33 Journeys Across 6 Seams)

Every journey below runs real compiled `lotan` (and `lotan-server` where applicable) processes end-to-end and binds in Go metadata to a canonical `SpecRef` (after Wave 0 baseline reconciliation) or an explicit `Invariant` class.

### Seam 1 — Standalone Conductor, Worktree, Journal & Epic Closeout (`seam_conductor_test.go`, 6 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-COND-01` | **Full drain-to-closeout tick loop:** `lotan drain add <epic>` → `lotan --json tick` claims child, creates real Git worktree off `origin/main`, spawns worker wrapper, records journal; worker reports `pr` + `done`; merged PR closes child, opens epic integration PR, confirms release, closes epic, sweeps worktree. | Revamp A/B end-to-end drift | `bd`, `gh`, `headless` | `openspec/specs/lotan/admission/spec.md`, `openspec/specs/lotan/cli/spec.md` (epic closeout) |
| `IT-COND-02` | **Worker `ask` / `answer` & `questions` scrubbing round-trip:** Live `lotan worker` calls `lotan ask`, blocks until operator runs `lotan answer`, receives answer verbatim; `lotan --json questions` matches wire golden and scrubs ANSI control bytes. | Terminal safety & worker IPC | `bd`, `headless` | `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/worker/spec.md` |
| `IT-COND-03` | **Tick idempotency & crash recovery by journal replay:** Kill conductor mid-run, restart `lotan --json tick` against unchanged world → zero duplicate journal events, existing pane adopted, worktree preserved. | Recovery-by-replay invariant | `bd`, `hc` | `openspec/specs/lotan/journal/spec.md` |
| `IT-COND-04` | **Refresh-hold blocks & resumes real worktree sync:** Advance `origin/main` on watched path; worker sets `lotan refresh-hold`, tick skips sync and keeps `HEAD`; `--clear` releases hold and next tick fast-forwards worktree. | Real git + tick coordination | `bd`, `headless` | `openspec/specs/lotan/worker/spec.md` |
| `IT-COND-05` | **Worker `OTEL_RESOURCE_ATTRIBUTES` stamping & stale-env stripping:** Spawn worker on epic drain, single-bead drain, and revived session → worker env stamps exact `lotan.drain.epic` for epic drains and strips inherited stale values otherwise. | `lotan-pdds` (`f56de98a`) | `bd`, `headless` | `openspec/specs/lotan/observability/spec.md` |
| `IT-COND-06` | **Tracker identity & durability gate:** Missing, invalid, or shape-mismatched `[tracker]` identity halts claim with exit `2`/non-durable status; valid local shape commits durably without remote; home-local `[tracker]` works when none committed. | `lotan-dfz`, `0846ef25` | `bd` | `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/cli/spec.md` |

### Seam 2 — Hub ↔ Worker-Mode Strict-Auth Dispatch, Leases, Drain Proxy & UI Projection (`seam_hub_test.go`, 6 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-HUB-01` | **Strict auth separation (worker token vs. admin token):** Boot `lotan-server` with minted worker token + admin token; worker token succeeds on gRPC `Register`/`Connect` but receives HTTP `403` on `/api/v1/supervisors`, `/api/v1/clients`, `/api/v1/repos/{id}/drains`, `/api/v1/tokens`; admin token (`admin_token_file` / `LOTAN_HUB_ADMIN_TOKEN_FILE`) succeeds on all admin routes. | `lotan-sf8w` (`b496b491`) | none (real `lotan-server` + SQLite) | `openspec/specs/lotan/web/spec.md`, `openspec/specs/lotan/configuration/spec.md` |
| `IT-HUB-02` | **Centralized Hub bead lease lifecycle & fencing:** Worker-mode `lotan loop` connects over gRPC `Connect`, receives `DispatchLease` (fencing token `1`), acks lease, spawns pane without local `bd claim`, reports completion; aborted/expired lease triggers `AbortLease` and fences tracker writes. | `lotan-tx9z` (`d8ff1344`) | `bd`, `headless` | `openspec/specs/lotan/admission/spec.md`, `openspec/specs/lotan/web/spec.md` |
| `IT-HUB-03` | **Worker-mode `lotan drain` proxy & local refusal:** In `[server] mode = "worker"`, `lotan tick` refuses (exit `2`), while `lotan drain add|list|remove|allow` proxies via admin token to `lotan-server` `/api/v1/repos/{id}/drains` and updates SQLite drains. | `lotan-tx9z`, `lotan-sf8w` | none (real `lotan-server`) | `openspec/specs/lotan/cli/spec.md` |
| `IT-HUB-04` | **Hub UI API projection of worker questions & answers:** Worker calls `lotan ask`, conductor pushes `RepoState` to `lotan-server`; `GET /api/v1/clients/{id}/state` projects pending question (consumed by Supervisor screen) and `POST /api/v1/clients/{id}/answers` relays answer into worker journal (second answer → HTTP `409`). | `lotan-ld52` (`7213c65c`) | `bd`, `hc` | `openspec/specs/lotan/web/spec.md` |
| `IT-HUB-05` | **Hub `PaneDigest` gRPC/HTTP privacy & relay:** `GET /api/v1/clients/{id}/pane-digests` relays `PaneDigest` over `Connect` and returns 64-hex SHA-256 digests only — never raw pane text or planted sentinel secrets. | `lotan-9fmf` (`3698ca8d`) | `hc` | `openspec/specs/lotan/web/spec.md`, `openspec/specs/lotan/worker/spec.md` |
| `IT-HUB-06` | **Hub outage resilience & reconnect without blocking ticks:** Kill `lotan-server`, run conductor tick → tick still exits `0` with bounded warning; restart `lotan-server` → conductor reconnects and re-registers cleanly. | Warn-and-continue invariant | `bd`, `headless` | `Invariant: "resilience:hub-outage-nonfatal"` |

### Seam 3 — Managed Supervisor Runtime, Deterministic Flows, Approvals & Attach/Hub Round-Trip (`seam_supervisor_test.go`, 7 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-SUP-01` | **All 8 built-in plugins startup wiring & static-defect fail-closed:** `lotan supervisor run` with all 8 plugins + custom command plugin starts cleanly in both repo and outside-repo scopes; missing custom skill file or enabled vault without address exits `2` at startup before dialing any network. | `lotan-9fmf` (`3698ca8d`) | `pi` (RPC), `httptest` Vault | `openspec/specs/lotan/cli/spec.md`, `Invariant: "wiring:supervisor-backings"` |
| `IT-SUP-02` | **Deploy approval scoping & stale card pruning:** Seed 1 active-drain deploy bead, 1 historical undrained backlog deploy bead, and 1 already-closed deploy bead with lingering card → `DeployFlow` queues ONLY the active-drain bead, ignores backlog, and withdraws the closed card (reaping its prompt pane). | `lotan-bne0` (`0b94b466`) | `bd`, `hc`, `pi` | `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/worker/spec.md` |
| `IT-SUP-03` | **Single structured wake on deploy approval (no double-wake / no race):** Approve/reject flow-owned deploy card via `lotan supervisor approve` / `lotan supervisor reject` (`internal/cli/supervisor_cmd.go:64-65,77`) or Hub API → `runtime-state.json` persists `resolved_approvals`, `DeployFlow` emits exactly one structured `WakeDeployExec` to `pi` RPC, and `runner` sends ZERO duplicate raw `Approval: approve` prompts. | `lotan-bne0`, `lotan-4qaj`, `lotan-kfii` | `bd`, `pi` | `openspec/specs/lotan/cli/spec.md`, `Invariant: "concurrency:single-approval-wake"` |
| `IT-SUP-04` | **Managed supervisor ↔ Hub strict-auth bridge, attach & control:** `lotan supervisor run` connects to strict-auth `lotan-server` using admin token (never worker token), projects `GET /api/v1/supervisors` + `/runtime`, handles `POST /approvals/{id}` and `lotan supervisor attach` round-trip, and deregisters cleanly on `SIGTERM`. | `lotan-sf8w`, `lotan-hss0`, `lotan-r1ny` | `pi` | `openspec/specs/lotan/web/spec.md`, `openspec/specs/lotan/cli/spec.md` |
| `IT-SUP-05` | **Vault HTTP renewer & OIDC alert source secret redaction:** Pure-Go Vault renewer hits loopback `httptest` `/v1/auth/token/lookup-self` & `/renew-self`; OIDC alert source exchanges token and fetches alerts; `lotan supervisor vault --json`, `lotan supervisor alerts --json`, `lotan --json config`, and supervisor logs NEVER leak token or OIDC secret sentinels. | `lotan-q1ss`, `lotan-9fmf` | `pi`, `httptest` Vault+OIDC | `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/cli/spec.md` |
| `IT-SUP-06` | **Self-release `RELEASE_HOLD` fail-closed & approval persistence:** `lotan supervisor self-release run --json` against real bare origin with `RELEASE_HOLD` exits `2` and pushes zero tags; with `require_approval = true`, approval persists across supervisor restarts in `runtime-state.json`. | `lotan-jyi3`, `lotan-9fmf` | `gh`, `pi` | `openspec/specs/lotan/cli/spec.md` |
| `IT-SUP-07` | **Renovate & Closeout deterministic flows over real bare Git + fine-grained-PAT `gh`:** Renovate flow evaluates PR checks using `gh run list --commit` + commit statuses (refusing if `statusCheckRollup` is requested) and handles empty/pending checks pessimistically; Closeout flow checks epic readiness over real Git branches. | `lotan-zr5x` (`84bac15e`), `lotan-3ewp` | `bd`, `gh`, `pi` | `openspec/specs/lotan/forge/spec.md`, `openspec/specs/lotan/cli/spec.md` |

### Seam 4 — Multi-Repo Host Isolation, Daemon Lifecycle & Layered Config Precedence (`seam_isolation_test.go`, 5 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-ISO-01` | **Two repositories on one host never cross-adopt panes:** Register and run ticks for repo `alpha` and repo `beta` sharing one `HOME` and one `hc` fake → default `tab_base` derives distinct repo basenames (`alpha`, `beta`), zero cross-adoption or wrong-repo revivals; explicit home-tab label is adopted on restart. | `lotan-may` (`7f5341f5`) | `bd`, `hc` | `openspec/specs/lotan/cli/spec.md`, `Invariant: "isolation:multi-repo-fleet"` |
| `IT-ISO-02` | **`herdr-core` `herdr.space` workspace attachment:** Spawn worker and supervisor prompt panes under `herdr-core` with `LOTAN_HERDR_SPACE` / config workspace → `hc` receives exact `herdr.space` label/arg on both worker and supervisor launches. | `lotan-mmas` (`e8d64951`) | `bd`, `hc`, `pi` | `openspec/specs/lotan/worker/spec.md`, `openspec/specs/lotan/cli/spec.md` |
| `IT-ISO-03` | **Managed drain daemon & `lotan up` / `lotan down` lifecycle:** `lotan repo register` + `lotan drain start` spawns detached `setsid` daemon holding `flock` election, idempotent second `start` reports running, `lotan drain logs` reads log, `lotan down` terminates cleanly and releases `flock`; JSON matches `lotan.up/v1` / `lotan.down/v1` goldens. | `lotan-hk8y` (`083babb4`) | `bd`, `headless` | `openspec/specs/lotan/cli/spec.md` |
| `IT-ISO-04` | **Per-repo `[supervisor.runtime]` & deprecated key layering precedence:** Configure deprecated `[supervisor.runtime]` keys in user-global and authoritative `[supervisor.vault]`/`[supervisor.host_hygiene]` + per-repo `[supervisor.runtime]` overrides in repo-local → authoritative table wins, per-repo runtime overrides user-global, deprecation warnings emit once without echoing values. | `lotan-9fmf` (`3698ca8d`) | none | `openspec/specs/lotan/configuration/spec.md` |
| `IT-ISO-05` | **Multi-repo outside-repo supervisor auto-scope:** Invoke `lotan supervisor run` from a non-Git temp cwd with two repos in `~/.lotan/repos.json` and one Hub client → supervisor discovers all targets, loads each repo's layered config independently, and fingerprints plugins cleanly. | `lotan-9fmf` (`3698ca8d`) | `bd`, `pi` | `openspec/specs/lotan/cli/spec.md` |

### Seam 5 — Security Trust Boundaries, Stealth Mode, Sandbox Masking & Forge Guard (`seam_trust_test.go`, 5 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-TRUST-01` | **Default-deny committed `.agents/lotan.toml` & `[providers.*]` refusal:** Place non-allowlisted keys (`[server]`, `[supervisor.*]`, `[worker] command`, `[worker.env]`, `[providers.*]` in committed `tiers.toml`) inside a repo's committed config → `lotan config`, `lotan tick`, and `lotan supervisor plugins` refuse before decode with exit `2`, naming the key and never the value. | `lotan-ffta.1` (`8dce8202`) | none | `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/tiers/spec.md` |
| `IT-TRUST-02` | **Stealth mode zero-commit & committed-policy isolation:** `lotan init --stealth` modifies zero tracked repo files, places rendered assets in private home root, and ignores hostile committed `.agents/lotan.toml` completely. | `lotan-sv0`, `lotan-ffta.1` | none | `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/configuration/spec.md` |
| `IT-TRUST-03` | **Worktree `copy_paths` containment & git-ref injection refusal:** Symlink escape or `..` traversal in `copy_paths` and malicious `base_ref`/branch names are refused cleanly before touching files outside repo root. | `lotan-ffta.1` (`8dce8202`) | `bd` | `openspec/specs/lotan/worker/spec.md` |
| `IT-TRUST-04` | **Sandbox fail-closed & admin/worker token masking:** Requesting an unavailable sandbox backend refuses worker start (never runs unsandboxed); sandbox proxy bridge (`_sandbox-proxy-bridge`) routes allowed HTTP and masks `[server] token_file`, `admin_token_file`, and `LOTAN_HUB_ADMIN_TOKEN_FILE` while refusing them in `allow_credential_paths`. | `lotan-ffta.2` (`30d54719`), `lotan-sf8w` | none (real `lotan` binary) | `openspec/specs/lotan/worker/spec.md`, `openspec/specs/lotan/configuration/spec.md` |
| `IT-TRUST-05` | **Fine-grained PAT compatibility across scheduler + supervisor forge:** Strict `gh` shim fails with HTTP 403 if any argv requests `statusCheckRollup`; both scheduler PR/CI checks (`lotan tick`) and supervisor Renovate/closeout flows complete using `gh run list --commit` + commit statuses. | `lotan-zr5x` (`84bac15e`) | `bd`, `gh`, `headless` | `openspec/specs/lotan/forge/spec.md` |

### Seam 6 — Provider 429 Stall/Attribution, Agy Fallback Latch & Reload Safety (`seam_throttle_test.go`, 4 journeys)
| ID | Journey & Observable Assertions | Regression Class | Shims | Binding (`SpecRef` / `Invariant`) |
|---|---|---|---|---|
| `IT-THR-01` | **Own-pane HTTP 429 monthly-allowance hold vs. subagent/tool-output 429 immunity:** Static pane ending in Google AI Ultra monthly 429 holds `google-ai-ultra` and routes next spawn to healthy `anthropic`; a Gemini 429 printed in mid-screen tool output of an `anthropic` pane does NOT hold `anthropic`. | `lotan-qrev` (`62f0720e`) | `bd`, `hc` | `openspec/specs/lotan/throttling/spec.md` |
| `IT-THR-02` | **Automatic `agy` fallback latch & status projection:** Exhaustion latch written to `~/.lotan/agy-fallback.json` (via `flock`) switches routing to `agy` when `agy` is on `PATH`, fails closed when absent, and surfaces in `lotan fallback status --json` and `lotan --json status`. | `lotan-831o` (`a768b382`) | `bd`, `hc`, `agy` | `openspec/specs/lotan/throttling/spec.md`, `openspec/specs/lotan/harness/spec.md` |
| `IT-THR-03` | **Multi-provider tier ladder & orchestrator floor across harnesses:** Non-Pi harnesses (`claude`, `codex`) resolve `{model}`/`{effort}` from tier ladder, refuse orchestrator downgrade to mechanical tier, and record resolved `model`/`effort`/`provider` in `run.spawned`. | `lotan-66x4`, `lotan-n1ss` | `bd`, `headless` | `openspec/specs/lotan/tiers/spec.md`, `openspec/specs/lotan/harness/spec.md` |
| `IT-THR-04` | **Conductor reload fail-closed preflight:** Point reload watcher at an invalid/crashing candidate binary → conductor refuses re-exec, logs one refusal, keeps existing loop alive, and never kills live worker panes. | Fail-closed reload invariant | `bd`, `headless` | `Invariant: "resilience:reload-fail-closed"` |

**Total Tier-1 count: 33 journeys** (centered inside the `25–45` target; `17` below soft warn `50`, `27` below hard ceiling `60`).

---

## 3. Tier-2 Live Integration Suite (`//go:build integration_live`)

Designed here and delivered in non-blocking Wave 4 (`0.14.x` / `lotan-trusted` nightly):

- `internal/itest/live/seam_dolt_live_test.go`: Starts a real ephemeral local Dolt SQL server (or `bd dolt` against temp data dir), tests real `bd create`/`claim`/`close` + `lotan tracker commit` server-shape durability + `internal/doltbeads` direct SQL selection from real `lotan-server` worker-mode dispatch.
- `internal/itest/live/seam_mux_live_test.go`: Exercises real `tmux` (and real `herdr-core` when `hc` is present on `lotan-trusted`) pane spawn, `DumpScreen`, `WriteChars`, `herdr.space` labeling, orphan adoption, and process-group teardown.
- `internal/itest/live/seam_sandbox_live_test.go`: Runs real compiled `lotan worker` under live `bwrap` (Linux) / `sandbox-exec` (macOS), proving `~/.lotan` denial, credential-file masking, `.git/hooks` write denial, and loopback proxy relay.
- `internal/itest/live/seam_postgres_live_test.go`: Exercises real `lotan-server` + `hubstore` migrations and concurrent lease fencing against `LOTAN_TEST_POSTGRES_DSN`.

**Skip discipline:** Locally, missing binaries/DSNs call `t.Skipf(...)` clearly; in nightly CI (`LOTAN_ITEST_LIVE_STRICT=1`), a missing required capability fails loudly instead of silently turning green.

---

## 4. Spec-Driven Traceability, Drift Detection & Structural Auto-Guards (`internal/itaudit`)

### 4.1 In-Code Go Scenario Metadata Contract (`internal/itest/registry.go`)
```go
package itest

type Scenario struct {
	ID             string   // Unique: "IT-<SEAM>-<NN>"
	Boundary       string   // conductor | hub | supervisor | isolation | trust | throttle | live
	SpecRefs       []string // Exact: "openspec/specs/lotan/<cap>/spec.md#<Requirement Title>"
	Invariant      string   // Required iff SpecRefs is empty; prefix in {wiring,concurrency,isolation,resilience,compat}:
	RegressionBead string   // Optional: e.g. "lotan-sf8w"
	MaxDuration    time.Duration // Default & cap: 15s (Tier 1)
}
```
- `itest.Register(t, s)` validates `ID`, enforces `len(SpecRefs) > 0 || Invariant != ""`, creates a bounded child `context.Context` (`<=15s`), and registers a `t.Cleanup` failing the test if wall-clock execution exceeded `MaxDuration` (unless running under `-race` with a documented `2x` race headroom multiplier, still bounded by the 60s suite budget).
- `itest.Quarantine(t, itest.QuarantineSpec{Bead: "lotan-...", Expires: "YYYY-MM-DD", Reason: "..."})` skips the scenario ONLY if `time.Now().UTC()` is on or before `Expires`; after `Expires` it fails loudly with `"quarantine expired"`.

### 4.2 `internal/itaudit` Static Checks (`mise run go:it:audit`)
Implemented as a zero-dependency Go AST + git-diff tool (`go run ./internal/itaudit -repo-root . [-diff-base <ref>] [-json]`), exiting `0` (clean), `1` (findings), or `2` (usage/repo error):

1. **Scenario metadata & binding check:**
   - Parses all `itest.Register(t, itest.Scenario{...})` / `Register(t, Scenario{...})` calls across `internal/itest/*_test.go` and `internal/itest/live/*_test.go` via `go/parser` directly (independent of host build tags).
   - Verifies unique `ID`, valid `Boundary`, and either valid `SpecRefs` or allowlisted `Invariant` prefix.
   - Indexes every `### Requirement: <Title>` heading across `openspec/specs/lotan/*/spec.md`. Every `SpecRef` MUST resolve to an existing file and exact normalized requirement heading; any broken/dangling `SpecRef` is an **error (exit 1)**.
2. **Spec-delta drift check (active when `-diff-base <ref>` is set, e.g., `origin/${GITHUB_BASE_REF}` in `ci.yml`):**
   - Computes `git diff -U0 <base>...HEAD -- openspec/specs/lotan/` and maps changed line hunks to their enclosing `### Requirement: <Title>` spans.
   - Also scans any active delta files modified in `<base>...HEAD` under `openspec/changes/*/specs/lotan/*/spec.md` for `## REMOVED Requirements` and `## MODIFIED Requirements`.
   - **REMOVED requirement still referenced by an IT scenario:** **error (exit 1)** — scenario must be retired or rebound in the same PR.
   - **MODIFIED requirement whose bound IT scenario file was NOT modified in `<base>...HEAD`:** emits a `spec-drift` **error (exit 1)** naming the exact `IT-*` ID(s) and file path(s), UNLESS the scenario's `Register(...)` call carries a review acknowledgement comment `// itaudit:drift-reviewed=<change-or-pr>` updated in the PR diff. This guarantees zero deadlocks when an existing IT already covers the modified requirement while leaving an auditable diff trail!
3. **Anti-bloat, timing & hygiene checks:**
   - **Scenario count budget (Tier 1):** target `25–45`; emits warning when count `> 50`; fails **exit 1** when count `> 60`.
   - **No fixed `time.Sleep`:** AST walk over `internal/itest/**/*.go` fails **exit 1** on any `time.Sleep` call outside `harness_test.go`'s `WaitFor` poll helper.
   - **Quarantine bounds:** AST walk over `itest.Quarantine(...)` / `Quarantine(...)` calls fails **exit 1** if `Bead` does not match `^lotan-[a-z0-9.]+$`, if `Expires` is malformed, expired, or more than 30 days ahead.
   - **Orphan & unused fixtures:** Fails **exit 1** if any file in `internal/itest/testdata/` (excluding `README.md`) is unreferenced by any `*_test.go` in `internal/itest/`.
4. **Structural CI Auto-Guards (zero-drift completeness):**
   - **Built-in supervisor plugins:** Cross-checks `config.BuiltinSupervisorPlugins()` names in `internal/config/` against `internal/itaudit/manifests.go` (every plugin must map to an `IT-SUP-*` ID, complementing `supervisorrun.ValidateRunnerWiring` and `internal/cli/supervisor_contract_test.go`).
   - **Hub HTTP routes & gRPC RPCs:** Parses `m.HandleFunc("<METHOD> <PATH>", ...)` in `internal/hubserver/http.go` and `rpc <Name>(...)` in `proto/lotan/hub/v1/hub.proto`; every route/RPC MUST appear in `internal/itaudit/manifests.go` with its auth tier (`public|worker|admin`) and either a bound `IT-*` ID or an explicit `unit-only:<reason>` waiver. Both **missing** entries and **stale** entries (removed routes still listed) fail **exit 1**.
   - **CLI top-level commands:** Parses `commandHandlers(...)` map keys in `internal/cli/dispatch.go:21-48` by resolving package-level string `const` declarations across `internal/cli/*.go`, and accounts for the hidden `_sandbox-proxy-bridge` pre-dispatch in `internal/cli/main.go:216`; every top-level command MUST appear in `internal/itaudit/manifests.go` as `it:<IT-ID>`, `offline-audited`, or `unit-only:<reason>`. Missing or stale entries fail **exit 1**.
   - **Trust-boundary config keys:** Parses `committableKeys` in `internal/config/enterprise.go` and verifies top-level `Config` structs in `internal/config/` against local-only trust-boundary classifications in `manifests.go` (any new top-level `Config` table not explicitly classified fails **exit 1**).
   - **`conductor.Seams` sweep guard (`internal/cli/seam_sweep_guard_test.go`):** Runs in `go:test`, parsing `type Seams struct` in `internal/conductor/conductor.go` and scanning **all** non-test `internal/cli/*.go` files (covering bindings across `fleet.go:475-514`, `usage_wiring.go:618-623`, and `conduct*.go`) to prove every exported field is bound, with a stale-checked exemption list holding only `CgroupRoot` and `Now` (`Clock` is already bound at `fleet.go:508`). Also updates `docs/scheduler-go-internals.md` to match real guard paths and removes the stale `internal/testutil/pkgdoc_guard_test.go` reference at line 179.
   - **Fine-grained PAT guard (`internal/supervisorforge/pat_guard_test.go`):** Runs in `go:test`, AST-scanning non-comment Go code (`parser.ParseFile` with mode `0`, inspecting `*ast.BasicLit` and `*ast.Ident`) across all non-test `.go` files to forbid `statusCheckRollup` (avoiding comments like `internal/supervisorforge/github.go:26` and prose in `.lotan/skills/*.md` per `docs/testing.md`, with anti-vacuity anchor files and synthetic violation tests).

---

## 5. Freshness & Anti-Bloat Governance Integration

1. **`docs/testing.md`:** Add `## Integration testing policy` defining Tier-1 (`//go:build integration`) vs. Tier-2 (`//go:build integration_live`), mandatory `SpecRef` or `Invariant` binding, PR budgets (`<=60s` total, `<=15s`/scenario, `25–45` target / `50` warn / `60` ceiling), no-`time.Sleep`, quarantine expiry rules (`<=30d` + bug bead), and active retirement on behavior removal/supersession.
2. **`.lotan/personas/sdet.md`:**
   - Remove stale `tevel` text (`#[cfg(test)] pub mod test`, `pytest`, `agent_guidelines`/`infra_tests` 300s/600s ceilings, Rust crate `tests/`).
   - Replace with Lotan boundaries: inline unit tests (`mise run go:test`), Tier-1 integration journeys (`internal/itest/`, `mise run go:test:it`, 60s SLA), Tier-2 live journeys (`internal/itest/live/`), and `mise run go:it:audit`.
   - Add explicit cross-component seam check (`internal/{scheduler,conductor,cli,hub*,supervisor*,drain*,worktrees*,config,sandbox,tracker,forge,supervisorforge}/`, `proto/`, `openspec/specs/lotan/`): verify `IT Impact` coverage, structural manifests, and retirement of superseded tests.
3. **`.lotan/personas/test-verifier.md`:**
   - Preserve the strict rule for untouched *unit* tests, while adding one narrow anti-bloat rule: when a diff adds/modifies integration tests OR modifies a cross-component seam, `test-verifier` **MAY** emit `must-fix` to retire or consolidate **superseded or strictly redundant pre-existing integration tests (or overlapping heavy in-process tests) in the same subsystem**.
   - Require every added/modified IT to carry a valid `SpecRef` or `Invariant` and stay at journey altitude (combinatorics belong in unit tests).
4. **`.beads/formulas/lotan-research.formula.toml` & `.lotan/skills/lotan-research.md`:**
   - Require `design.md` to include an `## IT Impact` section explicitly listing scenarios to `add`, `update`, `retire`, or `none (<reason>)`.
5. **`.beads/formulas/lotan-build.formula.toml` & `.beads/formulas/lotan-build-direct.formula.toml`:**
   - Add `sdet` to the `Persona:` lines of `lotan-build.review-gate` (`lotan-build.formula.toml:142`) and `lotan-build-direct.review-verify` (`lotan-build-direct.formula.toml:115`).
   - Add a fast diff-gated seam check (modeled on `docs-arch-update`'s fast no-op): if `git diff --name-only origin/${LOTAN_PR_BASE_BRANCH:-main}...HEAD` touches cross-component seam paths or `openspec/specs/lotan/`, spawn `sdet` for whole-branch seam verification — and, **when `internal/itest` and `internal/itaudit` exist in the repository** (keeping bundled `payload.tar.gz` formulas portable to consumer repos), run `mise run go:test:it` and `mise run go:it:audit`; otherwise record `it_seam_touched=false` and skip with zero overhead.
6. **`.lotan/skills/lotan-it-audit.md` (new read-only pre-minor-release skill):**
   - Compliant YAML frontmatter (`name: lotan-it-audit`, third-person description `<=350` chars with explicit anti-trigger exclusion, no sibling collision) so `mise run go:skills:lint` passes cleanly (and if `skill-test-suite`'s `--require-evals` has landed before `T3.2`, include a minimal compliant `evals/evals.json`).
   - Read-only procedure: run `mise run go:it:audit -- -json` (or `go run ./internal/itaudit -repo-root . -json`), run `go test -tags integration -race -count=1 -v -json ./internal/itest/...` to profile per-scenario durations, inspect active quarantines, identify unit-vs-IT overlap and deprecated-config coverage, and emit a concrete `retire` / `consolidate` / `fix` report before cutting each minor release.
   - Re-render `.agents/skills/`, `.agents/agents/`, `.lotan/agy-agents/` via `mise run go:adapters:render`.

---

## 6. Wave 0 Concrete Remediation Targets

### 6.1 Spec Baseline Reconciliation (`T0.1`)
Verified against `git log` and `bd list`:
- **17 already-shipped unarchived changes to reconcile & archive** (in chronological merge order so later canonical requirements are never clobbered by earlier ones, and preserving already-archived `2026-12-18-supervisor-complete-backings` and `2026-12-18-architecture-documenter`):
  1. `repo-cicd` (`lotan-kwt`, closed)
  2. `agentic-benchmark-suite` (`lotan-ziz`, closed; adds `lotan/bench`)
  3. `multi-provider-model-flipping` (`lotan-66x4`, merged `68a65c97`, 7/7 children closed)
  4. `untrusted-repo-trust-boundary` (`lotan-ffta.1`, merged `8dce8202`, 5/5 children closed — map pre-rebrand `specs/shachar/*` deltas into `openspec/specs/lotan/*`)
  5. `harden-os-sandbox-confinement` (`lotan-ffta.2`, merged `30d54719`, 7/7 children closed — map pre-rebrand `specs/shachar/*` deltas into `openspec/specs/lotan/*`)
  6. `rebrand-to-lotan` (`lotan-8vc.1`, closed)
  7. `research-auto-drain-epic` (`lotan-25eq`, merged `072a6ceb`, 5/5 children closed)
  8. `supervisor-alert-watch` (`lotan-d0b6`, merged `36afde65`, 7/7 children closed)
  9. `supervisor-renovate-epics` (`lotan-3ewp`, merged `68899c7e`, 5/5 children closed)
  10. `supervisor-plugins` (`lotan-e0jw`, merged `a1361bf2`, 5/5 children closed)
  11. `managed-drain-supervisor` (`lotan-hk8y`, closed, merged `083babb4`)
  12. `supervisor-runtime` (`lotan-hss0`, closed, merged `df0b9cfc`)
  13. `agy-acp-provider-fallback` (`lotan-831o`, merged `4ebb50ac` + `a768b382`, 7/7 children closed)
  14. `supervisor-alerts-oidc-auth` (`lotan-q1ss`, closed, merged `612550c7`)
  15. `deterministic-supervisor-flows` (`lotan-jyi3`, closed, merged `9dfbe38a`)
  16. `hub-bead-dispatch` (`lotan-tx9z`, closed, merged `d8ff1344`)
  17. `video-generation-skills` (`lotan-t753`, merged `be58b95f`, 6/6 children closed)
- **1 truly open / unshipped change — LEAVE UNTOUCHED:** `skill-test-suite` (`lotan-t51w` open, `lotan-t51w.9` in progress, not yet merged to `main`).
- **Restore `openspec/specs/lotan/README.md`:** Commit `5bde5398` accidentally truncated `README.md` from 157 lines to 5 lines; restore the full domain registry from `5bde5398~1`, reapply the `supervisor-complete-backings` and `architecture-documenter` entries, and record the 17 archived deltas. *(The new `lotan/testing` domain entry is added in `T3.3` when `openspec/specs/lotan/testing/spec.md` is published.)*

### 6.2 Active `nightly_go_race` & `lotan-r1ny` Fixes (`T0.2`)
1. **`internal/hubclient/hubclient_test.go` (`DATA RACE` at `:249` vs `:139` & `:296-298`):** `TestClientPushesStateAndAnswersHubRequests` and `TestClientRelaysSupervisorActions` mutate `f.beads.Records` / `f.beads.ChildrenByParent` while the background `hubclient.Run` loop reads `f.beads` via `src.Compose`. Fix by protecting `beads.Fake` map accesses (or using a mutex-safe test wrapper / seeding before `f.run()`), verified with `go test -race -count=5 ./internal/hubclient/...`.
2. **3 `internal/cli` container `git rev-parse exited 128` failures** (`TestAlertSourceOIDCProjectsNamesNeverValues` at `supervisor_cmd_test.go:790`, `TestSupervisorRunAttachRoundTrip` at `supervisor_run_test.go:148`, `TestSupervisorAttachWithoutRunnerFails` at `supervisor_run_test.go:233`): All three invoke `runCapture` without `--repo` while `cwd` is the outer checkout under a disposable `HOME`, triggering Git `safe.directory` refusal inside `lotan-trusted` containers. Fix by passing `--repo <tempRepo>` (from `homeGitRepo(t)`) or `t.Chdir(tempRepo)` so these tests never depend on outer checkout Git ownership.
3. **`internal/headless/headless.go` + `headless_test.go:161` (`TestHeadlessClosePaneTerminatesTheProcessGroup` 10s timeout):** In container PID namespaces without a reaping PID 1, a killed grandchild becomes a zombie (`Z` state in `/proc/<pid>/stat`), for which `syscall.Kill(pid, 0)` still returns `nil`. Fix `alive(pid)` on Linux to treat zombie state `Z` as dead, and update `headless_test.go` to check process liveness (not zombie-blind `Kill(pid, 0)`).
4. **`internal/supervisorrun/hub_bridge.go` (`lotan-r1ny`, 10/200 `-race` flake in `TestBridgeSurvivesHubWithoutSupervisorConnectAndBadToken`):** Do not publish an unconfirmed stream handle to `Heartbeat()` before the hub handshake succeeds (or treat transport EOF on an unconfirmed/reconnecting stream as disconnected no-op), verified with `go test -race -count=50 -run TestBridgeSurvivesHubWithoutSupervisorConnectAndBadToken ./internal/supervisorrun/...`.

---

## 7. Overlap Deduplication Plan

As each Wave-2 Tier-1 seam lands, audit and slim/retire strictly redundant heavy in-process tests in `internal/cli` (currently `355.8s` under `-race`) — `internal/scheduler` was audited during discovery (`focus_tick_test.go` holds 5 fast in-memory fake tests with no real-git overlap), so deduplication targets heavy `internal/cli` overlap while preserving fast unit tests and distinct behavioral equivalence classes (`docs/testing.md` Criterion #5):

- **Seam 1 (`T2.1`):** Retire `internal/cli/refresh_hold_integration_test.go` once `IT-COND-04` covers real-binary + real-git refresh hold end-to-end.
- **Seam 2 (`T2.2`):** Audit `internal/cli/hub_worker_test.go` and `internal/cli/hub_client_test.go`; keep fast config/refusal unit tests (`TestLoopHubWorkerModeRefusesToStartWithoutAHubOrSharedTracker`, `TestTickRefusesInAHubWorkerRepository`) and retire overlapping multi-component loopback relay duplicates covered by `IT-HUB-01..06`.
- **Seam 3 (`T2.3`):** Audit `internal/cli/supervisor_flows_test.go` (specifically `TestSupervisorRunSchedulesEnabledFlows` which currently waits `FlowPollInterval + 15s`!) and heavy end-to-end portions of `internal/cli/supervisor_run_test.go`; keep fast unit/refusal cases and retire overlapping full-loop slow polls once `IT-SUP-01..07` cover them.
- **Seam 4 (`T2.4`):** Audit `internal/cli/drain_daemon_cmd_test.go` and `internal/cli/up_cmd_test.go`; keep fast flag/JSON unit tests, consolidate multi-step daemon lifecycle overlap into `IT-ISO-03`.
- **Seam 5 (`T2.5`):** Audit the 4 redundant `go build ../../cmd/lotan` calls in `internal/cli/worker_cmd_test.go` (×3) and `internal/cli/sandbox_proxy_bridge_test.go` (×1); move full-binary proxy/lifecycle assertions to `IT-TRUST-04` and share a single cached binary (or unit seam) for remaining fast unit tests in `worker_cmd_test.go`.

---

## 8. CI & `mise` Topology

### `.config/mise/conf.d/go.toml`
- `go:test:it`: `depends = ["go:generate"]`, runs `go test -tags integration -race -count=1 -timeout 90s ./internal/itest/...`.
- `go:test:it:flake`: `depends = ["go:generate"]`, runs `go test -tags integration -race -count=3 -timeout 240s ./internal/itest/...`.
- `go:test:it:live`: `depends = ["go:generate"]`, runs `go test -tags integration_live -count=1 -timeout 15m ./internal/itest/live/...`.
- `go:it:audit`: `depends = ["go:generate"]`, runs `go run ./internal/itaudit -repo-root {{config_root}}`.

### `.github/workflows/ci.yml`
- **`go-lint` job:** Add `mise run go:it:audit` (on `pull_request` events, invoke `go run ./internal/itaudit -repo-root . -diff-base "origin/${GITHUB_BASE_REF}"` so spec-delta drift checks run automatically; on `push` to `main`, run without `-diff-base`).
- **New parallel `go-integration` job:** `ubuntu-latest`, `timeout-minutes: 15`, shares the `go-test` cache pattern, sets `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0="$GITHUB_WORKSPACE"`, runs `mise run go:test:it` (with wall-clock budget check `<=60s` for the test execution step after `go:generate`).
- **Required `ci` aggregator job:** Add `go-integration` to `needs:` and require `GO_INTEGRATION == success`.

### `.github/workflows/nightly_tests.yml`
- Keep `nightly_go_race` and `nightly_go_repro`.
- Add `nightly_go_it_flake` (Wave 3, `v0.14.0`): runs `mise run go:test:it:flake` (`-count=3 -race`, 20m timeout, `lotan-trusted`).
- Add `nightly_go_it_live` (Wave 4, non-blocking for `v0.14.0`): runs `LOTAN_ITEST_LIVE_STRICT=1 mise run go:test:it:live` on `lotan-trusted` with live Dolt, Postgres, `tmux`/`herdr-core`, and `bwrap`.

---

## 9. Failure Modes, Testing Strategy & `IT Impact`

### Failure modes & mitigations
- **Flaky async timing under `-race`:** Mitigated by banning fixed `time.Sleep`, enforcing `WaitFor` condition loops, running `-race` on every PR and `-count=3 -race` nightly, and requiring bug-bead + 30-day expiry on any `Quarantine(...)`.
- **False-positive spec-drift deadlock on typo/prose edits:** Mitigated by hunk-level spec diffing plus the explicit `// itaudit:drift-reviewed=<change-or-pr>` acknowledgement on `Register(...)` when an existing IT already satisfies the modified requirement.
- **Process/port leaks from compiled binaries:** Mitigated by ephemeral `:0` listeners, process-group `Setpgid: true` + `SIGTERM`/`SIGKILL` cleanup in `t.Cleanup`, and per-test `t.TempDir()` isolation.
- **CI runtime regression:** Mitigated by single-compile `TestMain`, parallel `t.Parallel()` scenarios, deduplicating slow `internal/cli` overlap, and hard `60s` total / `15s` per-scenario budgets.

### Testing strategy (per `docs/testing.md`)
- `internal/itaudit` is tested via fast unit tests over synthetic `fstest.MapFS` trees and temp git repos proving every positive and negative detection rule (anti-vacuity: broken `SpecRef`, `MODIFIED`/`REMOVED` spec drift + `drift-reviewed` acknowledgement, count warn/fail thresholds, `time.Sleep` ban, expired/malformed quarantine, orphan fixtures, missing & stale manifest entries).
- `internal/cli/seam_sweep_guard_test.go` and `internal/supervisorforge/pat_guard_test.go` include anti-vacuity mutation tests over synthetic modules proving removal of a binding or reintroduction of `statusCheckRollup` trips the guard.
- Every Tier-1 journey asserts observable black-box outcomes (exit codes, HTTP/gRPC responses, journals, git refs, `runtime-state.json`, process isolation, secret redaction), never internal struct fields or documentation prose.

### IT Impact
- **Add:** 33 Tier-1 scenarios (`IT-COND-01..06`, `IT-HUB-01..06`, `IT-SUP-01..07`, `IT-ISO-01..05`, `IT-TRUST-01..05`, `IT-THR-01..04`) in `internal/itest/`, plus 4 Tier-2 live suites in `internal/itest/live/` (Wave 4).
- **Update:** Existing overlapping tests in `internal/cli/` per Section 7.
- **Retire:** Strictly superseded heavy in-process duplicates (e.g., `internal/cli/refresh_hold_integration_test.go`, redundant `go build` loops in `internal/cli/worker_cmd_test.go`, and slow poll duplicates in `internal/cli/supervisor_flows_test.go`) as their replacing Tier-1 journeys land.
