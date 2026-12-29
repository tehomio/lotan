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

`.github/workflows/ci.yml` SHALL run `go:it:audit` (with `-diff-base` on PRs) and `lotan spec check` (with `--diff-base` on PRs) inside `go-lint` and run `mise run go:test:it` (`-race`) in a dedicated parallel `go-integration` job required by the `ci` aggregator, failing on a test failure, recording the run with `lotan devops record --format go-test-json --suite tier1-integration` and checking it with `lotan devops check` against `[devops.suites.tier1-integration]` in `.agents/lifecycle.toml` (a breach of that SLO is a warning only), and gating the wall-clock with one rule: warning when the raw suite wall-clock exceeds `60s`, warning when the runner-speed-normalized wall-clock (raw wall-clock divided by a same-runner suite-like probe slowness factor — parallel short process spawns, small file writes, and SQLite writes — clamped to `1x–2x`) exceeds `75s` (the `60s` budget plus a `15s` margin, warn-only until normalization is proven trustworthy across runner classes, with real slowdowns caught by the hub's change-point detector), and failing regardless of calibration above a `150s` hard stop (also the `go test -timeout`), so an otherwise green run never fails only because the shared runner is slow. `.github/workflows/nightly_tests.yml` SHALL run `mise run go:test:it:flake` (`-count=3 -race`) and Tier-2 `nightly_go_it_live`.

#### Scenario: PR CI gates on integration audit, bidirectional spec check, and race-enabled Tier-1 execution
- **WHEN** a pull request runs `.github/workflows/ci.yml`
- **THEN** `go-lint` executes `go:it:audit -diff-base origin/<base>` and `lotan spec check --diff-base origin/<base>`, and parallel job `go-integration` executes `mise run go:test:it` (`-race`) before the required `ci` aggregator succeeds

### Requirement: Agent workflows enforce freshness and active retirement of integration tests

`lotan-research` `design.md` SHALL require an `## IT Impact` section (`add`/`update`/`retire`/`none`, including `[spec_tests]` binding plans when enabled). `lotan-build`, `lotan-build-direct`, and `lotan-epic-acceptance` review/audit gates SHALL include `sdet`, trigger seam verification (`go:test:it`/`go:it:audit` when `internal/itest` and `internal/itaudit` exist) on seam or spec diffs, and run `lotan spec check` plus `[spec_tests] run_command` whenever lifecycle `[spec_tests] enabled` is true, skipping cleanly when neither applies. `test-verifier` SHALL allow flagging superseded pre-existing ITs in the same subsystem, and read-only `lotan-it-audit` SHALL support pre-minor-release audits.

#### Scenario: Seam or `[spec_tests]`-enabled PR triggers `sdet` verification while non-seam disabled PR skips cleanly
- **WHEN** a Build or Epic Acceptance branch modifies `internal/hubserver/`, `internal/supervisorrun/`, or `openspec/specs/lotan/`, or the repository enables `[spec_tests]`
- **THEN** the review/acceptance gate runs `go:test:it` and `go:it:audit` (when present) and `lotan spec check` plus `[spec_tests] run_command` (when enabled) and spawns `sdet` to verify coverage and retirement
- **AND** when a branch touches only non-seam files in a repo with `[spec_tests]` disabled, the gate records `it_seam_touched=false` and skips cleanly

### Requirement: Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor

`internal/spectrace` and `lotan spec check` SHALL recognize universal source-comment annotations (`@spec-ref: <spec>#<Title>`, `@spec-waiver: <spec>#<Title> | <reason>`, `@spec-drift-reviewed: <id>`) in any language alongside Go `itest.Register` `SpecRefs` and optional structured TOML waivers (`waiver_file`). They SHALL enforce Test -> Spec resolution and drift (failing on dangling refs, referenced `REMOVED` requirements, or `MODIFIED` requirements without a changed test file or drift-review note) AND Spec -> Test coverage: failing on uncovered `ADDED`/`MODIFIED` requirements in `coverage_mode = "diff"`, failing on any uncovered requirement in `coverage_mode = "all"`, and failing on any 0%-covered unwaived spec file when `require_every_spec = true`. In both coverage modes, coverage and drift SHALL inspect only canonical `spec_glob` files and SHALL NOT count unarchived planning deltas under `openspec/changes/*/specs/` (which describe work not built yet) until they are synced or archived; such deltas stay indexed so a `@spec-ref:` to them resolves. `tehomio/lotan` SHALL enable `[spec_tests]` in `.agents/lifecycle.toml` with `coverage_mode = "all"`, `require_every_spec = true`, `run_command = "mise run go:test:it"`, and multi-boundary `test_globs` covering all CI-gated behavioral suites (`internal/**/*_test.go`, `.lotan/harness/lotan/test/*.test.ts`, `internal/hubui/web/test/*.test.ts`, `internal/hubui/web/test/*.test.tsx`, `internal/hubui/web/e2e/*.spec.ts`). Entries in `.agents/spec-waivers.toml` SHALL be restricted to five allowlisted non-unit/non-IT categories (`external-repo:`, `ci-workflow:`, `repro-or-container:`, `skill-eval:`, `meta-or-one-time-migration:`), each citing its concrete verifier; waiving live Go, TypeScript, or Hub UI runtime behavior SHALL be prohibited.

#### Scenario: Full-repo `coverage_mode = "all"` enforces 100% requirement coverage across multi-boundary suites

- **WHEN** `lotan spec check --all --require-every-spec --json` runs on `tehomio/lotan` with `[spec_tests] coverage_mode = "all"` and multi-boundary `test_globs`
- **THEN** every `### Requirement:` across `openspec/specs/lotan/*/spec.md` resolves either to >=1 genuine behavioral Go/TypeScript/Playwright test (`@spec-ref:` or `itest.Register` `SpecRefs`) or to an allowlisted entry in `.agents/spec-waivers.toml`, and `lotan spec check` exits `0`
- **AND** adding an uncovered `### Requirement:` or introducing a dangling `@spec-ref:` fails closed with exit `1`

#### Scenario: Unarchived planning deltas are not counted in either coverage mode

- **WHEN** an unarchived change under `openspec/changes/<change>/specs/` ADDs a requirement that no test binds yet
- **THEN** `lotan spec check` in `coverage_mode = "diff"` and in `coverage_mode = "all"` (or `--all`) neither counts nor reports that requirement, and exits `0`
- **AND** once the requirement is synced into the canonical `spec_glob` files it is counted, and an unbound one fails closed with exit `1`

#### Scenario: Language-agnostic `@spec-ref:` and `@spec-waiver:` satisfy bidirectional check

- **WHEN** a non-Go test file (such as Python, TypeScript, Rust, or SQL) annotates a test with `# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation` or waives an external requirement with `# @spec-waiver: openspec/specs/app/auth/spec.md#External IdP | verified in IdP repo`
- **THEN** `lotan spec check` resolves both annotations against `spec_glob`, passes with exit `0`, and fails with exit `1` if any waiver omits its justification or targets a nonexistent requirement

#### Scenario: `require_every_spec = true` forbids zero-coverage capability specs

- **WHEN** `require_every_spec = true` is enabled and a spec file matched by `spec_glob` has zero linked tests and at least one unwaived requirement
- **THEN** `lotan spec check` reports an `uncovered-spec-file` finding naming that spec file and exits `1`

### Requirement: Anti-over-mocking real-seam rule and bounded QA regression graduation

`docs/testing.md`, `sdet`, and `test-verifier` SHALL reject tests that stub or mock the exact seam they claim to prove when a hermetic real boundary exists. `qa-breaker` exploratory probes SHALL stay ephemeral with zero committed tests unless a real defect is found; graduated regression tests SHALL be capped at 1–3 minimal behavioral tests per broken invariant (hard ceiling 5 per change), all gated by `test-verifier`.

#### Scenario: Over-mocked test or regression test bloat is rejected at review
- **WHEN** a branch adds a test stubbing the exact seam under test despite a hermetic real boundary, or commits more than 5 graduated QA regression tests in one change
- **THEN** `test-verifier` emits a blocking `must-fix` finding citing the anti-over-mocking rule or graduated regression ceiling

### Requirement: Closed-loop QA, defect ingest, and rollback integration journeys

Tier-1 integration tests SHALL add `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07` (51 total, under the hard ceiling of 60, zero `time.Sleep`) covering defect ingest/PII redaction, soak/auto-rollback, the soak-rollback, storm and cap breakers (`internal/supervisorflows` unit tests cover the oscillation breaker), host self-rollback, `caused-by` attribution, and `qa-breaker` harness isolation. Tier-2 `IT-LIVE-04` SHALL verify migration v7 defect tables and `DeleteRepo` cleanup on real Postgres.

#### Scenario: Tier-1 suite and audit stay within budget with full manifest coverage
- **WHEN** `mise run go:test:it` and `mise run go:it:audit` execute after adding `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07`
- **THEN** all 51 Tier-1 scenarios pass with `-race` and zero `time.Sleep`, and `itaudit` verifies every new plugin, CLI command, and Hub route manifest binding

### Requirement: Tier-2 Ephemeral Real-Stack RC Sandbox qualification journey

`internal/itest/live` SHALL include a Tier-2 live journey (`IT-LIVE-05`) verifying the real-stack RC qualification seam: forward Postgres migration from `v(N-1)` to the RC schema, the database rollback (`v(N-1)` migrating the RC schema again is a no-op and the RC restarts on it with no row lost and no migration repeated), real Dolt with checksum-pinned `bd` (`v1.3.4`), CLI upgrade self-check, and structured `ReleaseReadiness` output, skipping cleanly when local dependencies are absent and failing closed under `LOTAN_ITEST_LIVE_STRICT=1`. The RC sandbox (`.config/mise/scripts/lotan-rc-sandbox.sh`) SHALL run the same database rollback with the real binaries as its advisory `pg_downgrade` stage (`v(N-1)`, RC, `v(N-1)`, RC on one Postgres database, each writing rows), and its `lotan.release.sandbox/v1` report SHALL set `database_rollback` to `proven` only when that stage passed in the run, else `unproven`; the stage never fails the RC.

#### Scenario: Tier-2 RC Sandbox journey runs strictly in CI and skips gracefully when local services are absent

- **WHEN** `mise run go:test:it:live` runs locally without `LOTAN_TEST_POSTGRES_DSN` or `dolt`/`bd`
- **THEN** `IT-LIVE-05` skips cleanly with a diagnostic message
- **AND** when `LOTAN_ITEST_LIVE_STRICT=1` is set with Postgres, Dolt, and `bd v1.3.4` present, `IT-LIVE-05` verifies `v(N-1)->RC` schema upgrade, tracker operations, and valid `lotan.release.readiness/v1` output

#### Scenario: The database rollback keeps every row

- **WHEN** the RC server migrated a `v(N-1)` database and wrote rows, `v(N-1)` runs its migrations on it and writes a row, and the RC server starts on it again
- **THEN** every row written by either version is still there, the schema version is unchanged and no migration is recorded twice

### Requirement: Security integration journeys and sealed manifests
The Tier-1 suite SHALL include `IT-HUB-16` (webhook auth, zero-echo proof, CVE Renovate correlation, rotation RBAC/approval/cooldown, SSE `security`) and `IT-SUP-10` (built-in `security` plugin, standalone polling + 403/404 skip, P0/P1 triage, audit, CLI), each `<=15s` with zero `time.Sleep`. `IT-LIVE-04` SHALL test Postgres migration v11, and `internal/itaudit/manifests.go` SHALL seal `Plugins["security"]`, `Commands["security"]`, and all 7 `/security/*` routes.

#### Scenario: Security manifests and Tier-1/Tier-2 journeys pass audit
- **WHEN** `mise run go:test:it` and `mise run go:it:audit` execute after all epic packages land
- **THEN** `IT-HUB-16` and `IT-SUP-10` pass with valid `SpecRefs`, and zero unsealed security plugins, routes, or commands remain in `internal/itaudit/manifests.go`

### Requirement: Release control integration journey

Tier-1 `IT-HUB-21` SHALL drive a real `lotan-server` with `[repos."<id>".release_control]` over a fake forge, bare upstreams of the repository and of its GitOps rollout repository and its SQLite hub store through a whole release run, without writing the run to the hub store itself: the startup refusals of the trusted table; the `lotan.release.control/v1` document attached to the plan through the hub's attach route and with `lotan release run attach`; the plan approval refused for an undeclared coupling and bound to the approved contents; an attach refused once a person approved the contents and for a supervisor of another repository, each audited; the planned capability pull request merged in `patch-only` on the plan's authority while an unplanned one stays refused; the supervisor's review, soak and resume limits and the refusal of hub and forged tokens on the operator step claim route; the rollout, with a restart during it on the rolled-out version that verifies it without repeating a step; a failed soak, the rollback through a revert pull request of the rollout merge, the run's fix merged through its hold and a retry; a healthy soak, an operator step claimed exactly once with its result, and `released`; `lotan release run status --json`; and the refused local self-release. Tier-1 `IT-HUB-24` and a leg of `IT-HUB-12` SHALL drive their own run on the same world. In `IT-HUB-24` a `[server] mode = "worker"` loop with `[update] follow = "hub"`, running a private copy of a release-built lotan and never the suite's shared binary, moves up to the fleet version target the controller publishes for the plan's early host group once the rollout is verified: it downloads the release through `gh`, checks its checksum sidecar and restarts onto it. The hub refuses the repository's asset pull request while that worker runs the old version and merges it once the worker reports the new one, and after a failed soak the rollback target takes the worker back to its own snapshot of the old version. In the `IT-HUB-12` leg, under `release_pr_merge = "human"`, a run's approved plan merges its minor Release Please pull request without a `release-pr-merge` card and audits the plan as the authority, while the run of a major version still opens the card. The hub follow's step cadence SHALL be shortened only through a Go option that the test-only lotan main passes, never through a lotan flag, environment variable or configuration key, and a harness test SHALL prove that a lotan built as the release builds it keeps the production cadence.

#### Scenario: A restarted hub adopts a planned merge

- **WHEN** the hub merged the planned pull request of an approved run and is restarted
- **THEN** the new server reads the run again, records no second merge and keeps the run at its current step and attempt

#### Scenario: A hub-following worker moves with the fleet target

- **WHEN** the controller publishes the early host group's target after a verified rollout, and later its rollback target after a failed soak
- **THEN** the worker updates its own binary to the new release, which unblocks the repository's asset pull request, and then rolls back to its snapshot of the old version

#### Scenario: A release run reaches released through a rollback and a retry

- **WHEN** a person approved the contents attached to a plan, the soak of the run's first attempt fails after its rollout and the run's fix merges through its hold
- **THEN** the hub reverts the rollout merge, verifies the previous version, starts the next attempt without asking and records `released` after a healthy soak and an operator step claimed exactly once

### Requirement: OpenSpec storage taxonomy and structural quality standard

Canonical behavioral specs SHALL live at kebab-case paths `openspec/specs/<domain>/<subdomain>/[.../<capability>/]spec.md` with `## Purpose`, `## Requirements`, unique `### Requirement:` titles, at least one `#### Scenario:` per requirement, valid relative links, and no path or secret leaks. Advisory rules SHALL check uppercase RFC 2119 keywords, bold scenario markers, length and monolith caps, depth (2–4), leaf-only directories, concise domain `README.md` files, and waiver-category prefixes.

#### Scenario: `lotan spec audit` flags structural defects and advisory standard violations

- **WHEN** `lotan spec audit --json` runs on a tree containing a spec missing `## Purpose` and a non-leaf parent directory holding both `spec.md` and a child `sub/spec.md`
- **THEN** `sections-required` is reported as an `error` (exit `1`) and `taxonomy-leaf-only` is reported as a `warning` (or `error` when promoted in `.agents/spec-standards.toml`)

### Requirement: Zero-dependency Python standalone checker parity

`.lotan/scripts/spec_check.py` SHALL run on Python 3.11+ using only the standard library, enforcing both comment-annotation bidirectional traceability (`@spec-ref:`, `@spec-waiver:`, `@spec-drift-reviewed:`, TOML waivers, `--diff-base` git diffs, `lotan.spec.check/v1` JSON) and core structural spec lint while reading CLI flags, `openspec/spec-check.toml`, or `.agents/lifecycle.toml` `[spec_tests]`.

#### Scenario: Standalone Python checker matches Go `spectrace` on shared traceability fixtures

- **WHEN** both Go `spectrace.Check` and `python3 .lotan/scripts/spec_check.py --no-lint --json` evaluate shared fixture repositories covering clean refs, dangling refs, uncovered requirements, duplicates, waivers, planning deltas, and `MODIFIED`/`REMOVED` drift
- **THEN** both produce identical exit codes and finding rule sets for every fixture

### Requirement: Dual-mode spec-check workflow dispatch

When `lotan` is present on `PATH`, Lotan workflows SHALL execute resolved `[spec_tests].check_command` if configured and otherwise `lotan spec check`. When no `lotan` binary is found on `PATH`, workflows and standalone CI guidance SHALL fall back to executing the repository's checked-in standalone Python checker (`scripts/spec_check.py`).

#### Scenario: Workflow selects direct `lotan`, `check_command`, or standalone Python fallback

- **WHEN** a repository runs spec enforcement with `lotan` installed and `check_command` unset, with `check_command` set, or without `lotan` on `PATH`
- **THEN** it runs `lotan spec check`, `[spec_tests].check_command`, or `python3 scripts/spec_check.py` respectively

### Requirement: Arbitrary-depth nested spec support in `internal/itaudit` and `tehomio/lotan`

`internal/itaudit` SHALL index, validate `SpecRefs` against, and track `spec-drift` for canonical specs at arbitrary kebab-case depth under `openspec/specs/lotan/**/spec.md`. `tehomio/lotan`'s canonical specs SHALL reside in leaf-only nested subdomains for split capabilities with a concise `openspec/specs/lotan/README.md` index and 100% bound or waived requirements.

#### Scenario: Nested 3-level `SpecRefs` resolve and detect drift in `internal/itaudit`

- **WHEN** an `itest.Register` scenario binds `openspec/specs/lotan/cli/suites/spec.md#<Title>` and a branch modifies that requirement without updating or acknowledging the scenario
- **THEN** `internal/itaudit` resolves the nested `SpecRef` and reports a `spec-drift` error finding
