# lotan/testing Specification

## Purpose
The scheduler integration test suite and its governance: the build-tag-isolated Tier-1 hermetic and Tier-2 live tiers, the scenario-to-spec binding registry, the `go:it:audit` spec-drift and budget engine, the structural seam guards, the CI and nightly gates, and the agent workflow rules that keep integration tests fresh and actively retired.

## Requirements

### Requirement: Tier-1 hermetic integration tests are build-tag isolated and run compiled binaries

Tier-1 tests SHALL live in `internal/itest/*_test.go` (`package itest_test`, `//go:build integration`), leaving bare `go test ./...` untouched, with shared `itest` metadata helpers (`//go:build integration || integration_live`, `//shachar:testonly`, stdlib-only). `TestMain` SHALL compile `cmd/lotan` and `cmd/lotan-server` once per run (propagating `-race`) over real SQLite, loopback HTTP/gRPC/WS, Git worktrees, and `flock`, stubbing only external edges.

#### Scenario: Bare unit test run excludes integration tiers
- **WHEN** `go test -count=1 ./...` runs without integration build tags
- **THEN** zero tests in `internal/itest/` or `internal/itest/live/` compile or execute

#### Scenario: Tier-1 suite runs hermetically with compiled binaries and race detection
- **WHEN** `mise run go:test:it` runs on a checkout with no external Dolt, GitHub, Vault, or multiplexer daemons
- **THEN** `TestMain` compiles `cmd/lotan` and `cmd/lotan-server` once with `-race`, executes all Tier-1 journeys in parallel against isolated homes and loopback ports, and exits `0`

### Requirement: Tier-2 live integration tests exercise real external dependencies

Tier-2 live integration tests SHALL live under `internal/itest/live/` behind `//go:build integration_live` and exercise real `bd`/Dolt, real `herdr-core`/`tmux`, real OS sandboxes (`bwrap`/Seatbelt), and real Postgres `hubstore` (`LOTAN_TEST_POSTGRES_DSN`). Missing local dependencies SHALL skip cleanly, while `LOTAN_ITEST_LIVE_STRICT=1` in nightly CI SHALL fail closed.

#### Scenario: Local run skips missing dependencies while strict nightly mode fails closed
- **WHEN** `mise run go:test:it:live` runs without `LOTAN_ITEST_LIVE_STRICT=1` and a live dependency is absent
- **THEN** the affected test skips with a diagnostic naming the missing dependency
- **AND** when `LOTAN_ITEST_LIVE_STRICT=1` is set and a required dependency is absent, the test fails

### Requirement: Every integration scenario declares a verified spec or invariant binding

Every integration scenario SHALL register via `itest.Register(t, itest.Scenario{...})` with a unique `ID`, valid `Boundary`, and either exact `SpecRefs` (`openspec/specs/lotan/<cap>/spec.md#<Requirement Title>`) or an allowlisted `Invariant` (`wiring:*`, `concurrency:*`, `isolation:*`, `resilience:*`, `compat:*`). `mise run go:it:audit` SHALL validate all bindings offline and exit `1` on missing or dangling references.

#### Scenario: Missing or dangling spec binding fails audit
- **WHEN** a scenario omits both `SpecRefs` and `Invariant`, or references a renamed or deleted `### Requirement:` heading in `openspec/specs/lotan/`
- **THEN** `mise run go:it:audit` reports the scenario ID and file path and exits `1`

### Requirement: Spec deltas surface bound integration scenarios for update or retirement

When invoked with `-diff-base <git-ref>`, `go run ./internal/itaudit` SHALL inspect changed requirement sections under canonical `openspec/specs/lotan/` (ignoring unarchived planning deltas under `openspec/changes/*/specs/lotan/` until they are synced or archived). `REMOVED` requirements still referenced by scenarios SHALL fail exit `1`, and `MODIFIED` requirements SHALL fail exit `1` unless a bound IT file changed or carries `// itaudit:drift-reviewed=<change-or-pr>`.

#### Scenario: Modified or removed requirement surfaces linked integration scenarios
- **WHEN** a branch modifies a `### Requirement:` section in `openspec/specs/lotan/<cap>/spec.md` without modifying a bound `IT-*` file or adding `// itaudit:drift-reviewed=<change-or-pr>`
- **THEN** `go run ./internal/itaudit -repo-root . -diff-base origin/main` reports a `spec-drift` finding naming each affected scenario ID and exits `1`
- **AND** removing a referenced requirement fails exit `1` until the scenario is retired or rebound

### Requirement: Structural composition and contract auto-guards prevent silent seam drift

The repository SHALL enforce automated structural guards: `internal/cli/seam_sweep_guard_test.go` SHALL verify every `conductor.Seams` field is bound across non-test `internal/cli/*.go` (with stale-checked exemptions); `internal/itaudit` manifests SHALL cover every built-in supervisor plugin, Hub HTTP route, Hub RPC, CLI command, and trust-boundary config table; and `internal/supervisorforge/pat_guard_test.go` SHALL forbid `statusCheckRollup` in non-comment Go AST code/literals.

#### Scenario: Unregistered route, command, unbound seam, or stale waiver fails CI
- **WHEN** a contributor adds a Hub HTTP route, Hub RPC, top-level CLI command, or `conductor.Seams` field without registering or binding it
- **THEN** `mise run go:it:audit` or `mise run go:test` fails naming the missing symbol or route
- **AND** a stale manifest entry or stale seam exemption whose target was removed or bound also fails

#### Scenario: Reintroducing statusCheckRollup in Go code fails fine-grained PAT guard
- **WHEN** any non-test Go file introduces `statusCheckRollup` in a non-comment identifier or string literal
- **THEN** `internal/supervisorforge/pat_guard_test.go` fails `mise run go:test` naming the offending file and line
- **AND** explanatory Go comments documenting why `statusCheckRollup` is avoided do not trip the guard

### Requirement: Tier-1 suite enforces runtime, count, sleep, quarantine, and fixture budgets

Tier-1 execution SHALL stay `<=60s` wall-clock on PR CI with a `<=15s` per-scenario deadline enforced by `itest.Register`. Tier-1 scenario count SHALL target `25–45`, warn above `50`, and fail `go:it:audit` above `60`. Fixed `time.Sleep` outside `harness_test.go`'s `WaitFor`, unused `internal/itest/testdata/` files, and `itest.Quarantine(...)` calls lacking a valid `lotan-*` bead or with expired/`>30d` dates SHALL fail exit `1`.

#### Scenario: Budget overage, forbidden sleep, or orphan fixture fails audit
- **WHEN** Tier-1 scenarios exceed `60`, an IT file calls `time.Sleep` outside `WaitFor`, or an unreferenced file exists in `internal/itest/testdata/`
- **THEN** `mise run go:it:audit` reports the specific violation and exits `1`

#### Scenario: Expired quarantine fails loudly instead of silently skipping
- **WHEN** a scenario calls `itest.Quarantine(t, itest.QuarantineSpec{Bead: "lotan-abc", Expires: "<past-date>"})`
- **THEN** running the test fails immediately with an expired-quarantine error and `mise run go:it:audit` exits `1`

### Requirement: CI and nightly workflows gate PRs on Tier-1 race runs and audit

`.github/workflows/ci.yml` SHALL run `go:it:audit` (with `-diff-base` on PRs) inside `go-lint` and run `mise run go:test:it` (`-race`) in a dedicated parallel `go-integration` job required by the `ci` aggregator. `.github/workflows/nightly_tests.yml` SHALL run `mise run go:test:it:flake` (`-count=3 -race`) and Tier-2 `nightly_go_it_live`, with no new `lotan` CLI subcommand introduced.

#### Scenario: PR CI gates on both integration audit and race-enabled Tier-1 execution
- **WHEN** a pull request runs `.github/workflows/ci.yml`
- **THEN** `go-lint` executes `go:it:audit -diff-base origin/<base>` and parallel job `go-integration` executes `mise run go:test:it` (`-race`) before the required `ci` aggregator succeeds

### Requirement: Agent workflows enforce freshness and active retirement of integration tests

`lotan-research` `design.md` SHALL require an `## IT Impact` section (`add`/`update`/`retire`/`none`). `lotan-build` and `lotan-build-direct` review gates SHALL include `sdet` and trigger seam verification (plus `go:test:it`/`go:it:audit` when `internal/itest` and `internal/itaudit` exist) on seam or spec diffs, skipping non-seam diffs. `test-verifier` SHALL allow flagging superseded pre-existing ITs in the same subsystem, and read-only `lotan-it-audit` SHALL support pre-minor-release audits.

#### Scenario: Seam-touching PR triggers sdet review while non-seam PR skips cleanly
- **WHEN** a Build branch modifies `internal/hubserver/`, `internal/supervisorrun/`, or `openspec/specs/lotan/`
- **THEN** the review gate runs `go:test:it` and `go:it:audit` and spawns `sdet` to verify seam coverage and test retirement
- **AND** when a branch touches only non-seam files, the gate records `it_seam_touched=false` and skips the IT seam spawn

### Requirement: Anti-over-mocking real-seam rule and bounded QA regression graduation

`docs/testing.md`, `sdet`, and `test-verifier` SHALL reject tests that stub or mock the exact seam they claim to prove when a hermetic real boundary exists. `qa-breaker` exploratory probes SHALL stay ephemeral with zero committed tests unless a real defect is found; graduated regression tests SHALL be capped at 1–3 minimal behavioral tests per broken invariant (hard ceiling 5 per change), all gated by `test-verifier`.

#### Scenario: Over-mocked test or regression test bloat is rejected at review
- **WHEN** a branch adds a test stubbing the exact seam under test despite a hermetic real boundary, or commits more than 5 graduated QA regression tests in one change
- **THEN** `test-verifier` emits a blocking `must-fix` finding citing the anti-over-mocking rule or graduated regression ceiling

### Requirement: Closed-loop QA, defect ingest, and rollback integration journeys

Tier-1 integration tests SHALL add `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07` (44 total, within the 25–45 target, zero `time.Sleep`) covering defect ingest/PII redaction, soak/auto-rollback, all four breakers, host self-rollback, `caused-by` attribution, and `qa-breaker` harness isolation. Tier-2 `IT-LIVE-04` SHALL verify migration v7 defect tables and `DeleteRepo` cleanup on real Postgres.

#### Scenario: Tier-1 suite and audit stay within budget with full manifest coverage
- **WHEN** `mise run go:test:it` and `mise run go:it:audit` execute after adding `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07`
- **THEN** all 44 Tier-1 scenarios pass with `-race` and zero `time.Sleep`, and `itaudit` verifies every new plugin, CLI command, and Hub route manifest binding
