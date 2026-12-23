# Tasks: Legacy Spec Coverage Backfill & Strict Full-Repo Traceability (`legacy-spec-coverage-backfill`)

> **Sequencing requirement:** This epic (`lotan-sfys`) MUST depend on `lotan-64ns` (`epic-acceptance-and-scope-integrity`, which depends on `lotan-3f9v`) closing first, so `internal/spectrace`, `lotan spec check`, `[spec_tests]` in `.agents/lifecycle.toml`, `.agents/spec-waivers.toml`, and `IT-HUB-10`/`IT-COND-07`/`IT-COND-08`/`IT-ISO-06` are already present on `main`.

Tasks execute in **3 sequential waves (9 packages total)** with strict file- and directory-disjointness across all 7 parallel Wave-1 packages:
- **Wave 0 (`expand-spec-tests-globs`):** expands `[spec_tests] test_globs` in `.agents/lifecycle.toml` while keeping `coverage_mode = "diff"`, so every Wave-1 PR genuinely validates `@spec-ref:` annotations via `lotan spec check` in CI and locally.
- **Wave 1 (7 parallel packages, all `depends_on: [expand-spec-tests-globs]`):** ONLY edit test files inside their own disjoint directories (never `.agents/spec-waivers.toml`, `.agents/lifecycle.toml`, `openspec/specs/**`, or `internal/itest/**`), recording any strictly-allowlisted candidate waivers (or newly confirmed-dead headings with live-code proof) in bead completion notes.
- **Wave 2 (`converge-waivers-deltas-and-flip-all`, `depends_on:` all 7 Wave-1 packages):** consolidates waivers, applies stale-spec OpenSpec deltas, flips `coverage_mode = "all"` in `.agents/lifecycle.toml`, updates `docs/testing.md` and `openspec/specs/lotan/README.md`, and gates on all CI checks.

## Wave 0 — Multi-Boundary Glob Enablement

- [ ] 0.1 `expand-spec-tests-globs` (`junior-engineer`): Expand `[spec_tests] test_globs` in `.agents/lifecycle.toml` to the 5 CI-gated behavioral globs while keeping `coverage_mode = "diff"`.

## Wave 1 — Parallel File-Disjoint Capability Backfill

- [ ] 1.1 `backfill-admission-worker` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing unit tests for `admission` and `worker` specs (plus `forge` review-loop tests in `internal/scheduler/`).
- [ ] 1.2 `backfill-cli` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing unit tests for `cli` spec.
- [ ] 1.3 `backfill-config-throttling-journal-forge` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing unit tests for `configuration`, `throttling`, `journal`, and `forge` specs.
- [ ] 1.4 `backfill-observability-harness` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing Go/TS (`node:test`) tests for `observability` and `harness` specs.
- [ ] 1.5 `backfill-hub-backend-bench` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing Go unit tests for `web` backend, `supervisor-server-actions`, and `bench` specs.
- [ ] 1.6 `backfill-hubui-tests` (`ux-designer`, depends on: 0.1): Backfill `@spec-ref:` links and missing Hub UI Vitest and Playwright tests for `web` and `bench` specs.
- [ ] 1.7 `backfill-payload-tiers-testing` (`mid-engineer`, depends on: 0.1): Backfill `@spec-ref:` links and missing Go unit tests for `payload`, `tiers`, and `testing` specs.

## Wave 2 — Convergence & Strict Full-Repo Flip

- [ ] 2.1 `converge-waivers-deltas-and-flip-all` (`senior-engineer`, depends on: 1.1–1.7): Sync OpenSpec deltas, consolidate strict allowlisted waivers in `.agents/spec-waivers.toml`, flip `[spec_tests] coverage_mode = "all"`, update `docs/testing.md` and `openspec/specs/lotan/README.md`, and verify all CI gates.

```yaml
packages:
  - id: expand-spec-tests-globs
    title: Expand [spec_tests] test_globs to multi-boundary CI suites in diff mode (Wave 0)
    owner: junior-engineer
    depends_on: []
    files:
      - .agents/lifecycle.toml
    spec: |
      Update `[spec_tests]` in `.agents/lifecycle.toml` so `lotan spec check` scans all 5
      CI-gated behavioral test suites while keeping `coverage_mode = "diff"`,
      `require_every_spec = true`, `run_command = "mise run go:test:it"`, and
      `waiver_file = ".agents/spec-waivers.toml"`:
      - Set `test_globs = ["internal/**/*_test.go", ".lotan/harness/lotan/test/*.test.ts",
        "internal/hubui/web/test/*.test.ts", "internal/hubui/web/test/*.test.tsx",
        "internal/hubui/web/e2e/*.spec.ts"]`.
      - Run `lotan spec check --diff-base origin/main --require-every-spec --json` to confirm
        zero false positives across existing test files (specifically verifying that
        `internal/spectrace` scans comments only and does not trip on fixture string literals in
        `internal/spectrace/*_test.go` or `internal/cli/spec_cmd_test.go`; if a scanner false
        positive is observed, escalate/block immediately rather than weakening `test_globs`).
    acceptance_tests: |
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` or false-positive findings across all 5 `test_globs`.
      - `mise run go:test` passes for `./internal/lifecycleconfig/...` and `./internal/cli/...`.

  - id: backfill-admission-worker
    title: Backfill @spec-ref links and missing unit tests for admission and worker specs
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/acceptance/*_test.go
      - internal/archive/*_test.go
      - internal/balance/*_test.go
      - internal/beads/*_test.go
      - internal/closeout/*_test.go
      - internal/conductor/*_test.go
      - internal/doltbeads/*_test.go
      - internal/drains/*_test.go
      - internal/election/*_test.go
      - internal/fleets/*_test.go
      - internal/hcrpc/*_test.go
      - internal/headless/*_test.go
      - internal/health/*_test.go
      - internal/herdr/*_test.go
      - internal/herdrapp/*_test.go
      - internal/herdrcore/*_test.go
      - internal/hubdispatch/*_test.go
      - internal/multiplexer/*_test.go
      - internal/process/*_test.go
      - internal/prompts/*_test.go
      - internal/refresh/*_test.go
      - internal/refreshhold/*_test.go
      - internal/reload/*_test.go
      - internal/runrecord/*_test.go
      - internal/sandbox/*_test.go
      - internal/scheduler/*_test.go
      - internal/selection/*_test.go
      - internal/terminate/*_test.go
      - internal/tmux/*_test.go
      - internal/worker/*_test.go
      - internal/worktrees/*_test.go
      - internal/zellij/*_test.go
    spec: |
      Audit every uncovered `### Requirement:` heading in `openspec/specs/lotan/admission/spec.md`
      (57 post-64ns) and `openspec/specs/lotan/worker/spec.md` (77 live after excluding `A scheduler
      pane can mirror its swap into another worktree`, scheduled for removal in Wave 2):
      1. Read each requirement and its `#### Scenario:` clauses, find the existing Go unit test in
         the owned directories that genuinely verifies that observable behavior, and add
         `// @spec-ref: openspec/specs/lotan/<cap>/spec.md#<Exact Title>` immediately above the
         test function. Never rubber-stamp an unrelated helper test.
      2. For genuine behavioral gaps with no existing test—specifically including `worker/spec.md`
         `Workflow claim labels the hc terminal` and `Workflow claim hc label is independent of
         herdr` (`.lotan/scripts/bead_tracker.py` `hc_label` behavior, testable hermetically via a
         temp `bd`/`hc` stub on `PATH` from `internal/herdrcore/bead_tracker_hc_test.go` without
         altering `.lotan/scripts/bead_tracker.py`)—write concise, behavior-driven Go unit tests
         complying with `docs/testing.md`.
      3. Also link `forge/spec.md#Automated PR review-comment feedback loop (`auto` | `ask` |
         `manual`)` and `forge/spec.md#Untrusted review-feedback document schema
         (`lotan.review-feedback/v1`)` inside `internal/scheduler/reviewloop_test.go` if not
         already fully bound in `internal/itest/` or `internal/forge/`.
      4. Do NOT edit `.agents/spec-waivers.toml`, `.agents/lifecycle.toml`, `openspec/specs/**`,
         or `internal/itest/**`. Record any strictly-allowlisted candidate waivers (only the 5
         allowlisted categories) or any newly discovered confirmed-dead headings (with file:line
         evidence) in the bead completion notes for Wave 2.
    acceptance_tests: |
      - `mise run go:test:race` passes across all owned packages (`./internal/acceptance/...`,
        `./internal/archive/...`, `./internal/balance/...`, `./internal/beads/...`,
        `./internal/closeout/...`, `./internal/conductor/...`, `./internal/doltbeads/...`,
        `./internal/drains/...`, `./internal/election/...`, `./internal/fleets/...`,
        `./internal/hcrpc/...`, `./internal/headless/...`, `./internal/health/...`,
        `./internal/herdr/...`, `./internal/herdrapp/...`, `./internal/herdrcore/...`,
        `./internal/hubdispatch/...`, `./internal/multiplexer/...`, `./internal/process/...`,
        `./internal/prompts/...`, `./internal/refresh/...`, `./internal/refreshhold/...`,
        `./internal/reload/...`, `./internal/runrecord/...`, `./internal/sandbox/...`,
        `./internal/scheduler/...`, `./internal/selection/...`, `./internal/terminate/...`,
        `./internal/tmux/...`, `./internal/worker/...`, `./internal/worktrees/...`,
        `./internal/zellij/...`).
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings across all added `@spec-ref:` comments.
      - Every live requirement in `admission/spec.md` and `worker/spec.md` is either already
        IT-bound, annotated with `@spec-ref:`, or documented in bead notes with allowlisted
        justification.

  - id: backfill-cli
    title: Backfill @spec-ref links and missing unit tests for cli spec
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/adherence/*_test.go
      - internal/baseline/*_test.go
      - internal/cli/*_test.go
      - internal/compact/*_test.go
      - internal/contextaudit/*_test.go
      - internal/contexteval/*_test.go
      - internal/contextlint/*_test.go
      - internal/contextstd/*_test.go
      - internal/contexttest/*_test.go
      - internal/drainctl/*_test.go
      - internal/drainstatus/*_test.go
      - internal/personastd/*_test.go
      - internal/repos/*_test.go
      - internal/researchstd/*_test.go
      - internal/service/*_test.go
      - internal/skillaudit/*_test.go
      - internal/skilleval/*_test.go
      - internal/skilllint/*_test.go
      - internal/skillmeta/*_test.go
      - internal/skillstd/*_test.go
      - internal/skilltest/*_test.go
      - internal/supervisor/*_test.go
      - internal/supervisorflows/*_test.go
      - internal/supervisorrun/*_test.go
      - internal/tracker/*_test.go
      - internal/trackerbridge/*_test.go
      - internal/update/*_test.go
      - internal/worktreesweep/*_test.go
    spec: |
      Audit every uncovered `### Requirement:` heading in `openspec/specs/lotan/cli/spec.md`
      (99 live post-64ns after excluding `` `web` runs the fleet console `` and `` `web` arguments
      and failures ``, scheduled for removal in Wave 2):
      1. Link each live requirement via `// @spec-ref: openspec/specs/lotan/cli/spec.md#<Exact
         Title>` to the existing behavioral Go unit test in the owned directories that verifies it
         (including linking `` `lotan focus` is removed `` to
         `internal/cli/admission_cmd_test.go` `TestFocusCommandIsRemoved` and
         `internal/cli/drain_cmd_test.go` `TestFocusIsRemovedInEveryMode`).
      2. Write concise, behavior-driven unit tests for any live CLI requirement that lacks real
         assertion coverage.
      3. Do NOT edit `.agents/spec-waivers.toml`, `.agents/lifecycle.toml`, `openspec/specs/**`,
         or `internal/itest/**`. Record any strictly-allowlisted candidate waivers or newly
         confirmed-dead headings (with file:line proof) in bead completion notes for Wave 2.
    acceptance_tests: |
      - `mise run go:test:race` passes across `./internal/adherence/...`, `./internal/baseline/...`,
        `./internal/cli/...`, `./internal/compact/...`, `./internal/context*`,
        `./internal/drainctl/...`, `./internal/drainstatus/...`, `./internal/personastd/...`,
        `./internal/repos/...`, `./internal/researchstd/...`, `./internal/service/...`,
        `./internal/skill*`, `./internal/supervisor/...`, `./internal/supervisorflows/...`,
        `./internal/supervisorrun/...`, `./internal/tracker/...`, `./internal/trackerbridge/...`,
        `./internal/update/...`, `./internal/worktreesweep/...`.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings; 100% of live `cli/spec.md` requirements covered by existing
        ITs, new/existing `@spec-ref:` unit tests, or allowlisted notes.

  - id: backfill-config-throttling-journal-forge
    title: Backfill @spec-ref links and missing unit tests for configuration, throttling, journal, and forge specs
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/budget/*_test.go
      - internal/config/*_test.go
      - internal/events/*_test.go
      - internal/forge/*_test.go
      - internal/github/*_test.go
      - internal/hubforge/*_test.go
      - internal/journal/*_test.go
      - internal/lifecycleconfig/*_test.go
      - internal/limits/*_test.go
      - internal/model/*_test.go
      - internal/notify/*_test.go
      - internal/oidcclient/*_test.go
      - internal/pressure/*_test.go
      - internal/statemigration/*_test.go
      - internal/store/*_test.go
      - internal/supervisorforge/*_test.go
      - internal/throttle/*_test.go
      - internal/usage/*_test.go
      - internal/usagewriter/*_test.go
    spec: |
      Audit every uncovered `### Requirement:` heading in:
      - `openspec/specs/lotan/configuration/spec.md` (78 live post-64ns after excluding `Console
        table`, scheduled for removal in Wave 2)
      - `openspec/specs/lotan/throttling/spec.md` (30)
      - `openspec/specs/lotan/journal/spec.md` (22)
      - `openspec/specs/lotan/forge/spec.md` (5 — link GitHub/GHES adapter, pure-Go server forge,
        and feedback schema/loop requirements owned in `internal/forge`, `internal/github`,
        `internal/hubforge`, `internal/supervisorforge`)
      1. Add truthful `// @spec-ref:` comments immediately above the Go unit test functions that
         genuinely exercise each requirement's observable contract.
      2. Add concise behavioral unit tests for any live uncovered requirement in these four specs.
      3. Record strictly-allowlisted `meta-or-one-time-migration:` candidates (specifically
         `configuration/spec.md#The committed policy stays loadable by the previous binary (R3)`
         and `configuration/spec.md#Attended migration of legacy Lotan configuration and state`) in
         bead completion notes for Wave 2 rather than editing `.agents/spec-waivers.toml`.
    acceptance_tests: |
      - `mise run go:test:race` passes across `./internal/budget/...`, `./internal/config/...`,
        `./internal/events/...`, `./internal/forge/...`, `./internal/github/...`,
        `./internal/hubforge/...`, `./internal/journal/...`, `./internal/lifecycleconfig/...`,
        `./internal/limits/...`, `./internal/model/...`, `./internal/notify/...`,
        `./internal/oidcclient/...`, `./internal/pressure/...`, `./internal/statemigration/...`,
        `./internal/store/...`, `./internal/supervisorforge/...`, `./internal/throttle/...`,
        `./internal/usage/...`, `./internal/usagewriter/...`.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings; 100% of live requirements across `configuration`,
        `throttling`, `journal`, and `forge` covered or documented with allowlisted waivers.

  - id: backfill-observability-harness
    title: Backfill @spec-ref links and missing Go/TS tests for observability and harness specs
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/harness/*_test.go
      - internal/journalotel/*_test.go
      - internal/netutil/*_test.go
      - internal/redact/*_test.go
      - internal/sessiontrace/*_test.go
      - internal/telemetry/*_test.go
      - .lotan/harness/lotan/test/*.test.ts
    spec: |
      Audit every uncovered `### Requirement:` heading in `openspec/specs/lotan/observability/spec.md`
      (96) and `openspec/specs/lotan/harness/spec.md` (12):
      1. Link Go telemetry, session trace, journal-to-OTLP mirror, redaction, harness helper, and
         HTTP proxy/CA requirements via `// @spec-ref:` in `internal/{harness,telemetry,
         sessiontrace,journalotel,netutil,redact}/*_test.go`.
      2. Link TypeScript Lotan Pi harness extension requirements (both `harness/spec.md` and the
         harness-extension span/metric/local-log/gRPC/disabled-marker requirements in
         `observability/spec.md`) via `// @spec-ref:` in `.lotan/harness/lotan/test/*.test.ts`
         (`node:test` suites).
      3. Add concise behavioral Go or TypeScript `node:test` tests for any genuinely uncovered
         runtime requirement.
      4. Record strictly-allowlisted `meta-or-one-time-migration:` candidates (specifically
         `observability/spec.md#Observability public surfaces change only through this
         specification` and `harness/spec.md#Clean stock readiness and attended rollout`, plus
         `Harness extensions are used unpatched` if non-runtime) in bead completion notes for
         Wave 2. Do NOT edit `.agents/spec-waivers.toml`, `openspec/specs/**`, or `internal/itest/**`.
    acceptance_tests: |
      - `mise run go:test:race` passes for `./internal/harness/...`, `./internal/telemetry/...`,
        `./internal/sessiontrace/...`, `./internal/journalotel/...`, `./internal/netutil/...`,
        `./internal/redact/...`.
      - `mise run harness-telemetry:lint && mise run harness-telemetry:test` pass cleanly.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings; 100% of live `observability/spec.md` and `harness/spec.md`
        requirements covered or documented with allowlisted waivers.

  - id: backfill-hub-backend-bench
    title: Backfill @spec-ref links and missing Go unit tests for hub web backend, supervisor-server-actions, and bench specs
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/bench/*_test.go
      - internal/blastradius/*_test.go
      - internal/evalcore/*_test.go
      - internal/hubclient/*_test.go
      - internal/hubcloseout/*_test.go
      - internal/hubcmd/*_test.go
      - internal/hubdeploy/*_test.go
      - internal/hubserver/*_test.go
      - internal/hubstore/*_test.go
      - internal/hubsupervisor/*_test.go
      - internal/hubvault/*_test.go
      - internal/hubversion/*_test.go
      - internal/openspecarchive/*_test.go
      - internal/pricing/*_test.go
      - internal/releasetrain/*_test.go
      - internal/webview/*_test.go
    spec: |
      Audit every uncovered Go-backend `### Requirement:` heading in:
      - `openspec/specs/lotan/web/spec.md` (all live Go `internal/webview`, `internal/hubclient`,
        and `internal/hubserver` requirements; excludes the 4 `lotan web` requirements removed in
        Wave 2 and the React/Playwright UI requirements covered by `backfill-hubui-tests`)
      - `openspec/specs/lotan/supervisor-server-actions/spec.md` (all 17 post-3f9v/64ns reqs)
      - `openspec/specs/lotan/bench/spec.md` (all 7 reqs, Go CLI/engine/SQLite/relay portion)
      1. Add truthful `// @spec-ref:` annotations above existing Go unit tests in the owned
         packages and add concise unit tests for any genuinely uncovered backend behavior.
      2. Record strictly-allowlisted candidate waivers in bead completion notes for Wave 2:
         - `repro-or-container:` for
           ``web/spec.md#Distroless `lotan-server` container image with `git`, CA roots, and read-only rootfs contract``
           (citing `.github/workflows/ci.yml` `server-image` Docker smoke job).
         - `skill-eval:` for `supervisor-server-actions/spec.md#Read-only diagnostic subagent
           alert triage and durable escalation recording` (from `lotan-3f9v`, citing
           `lotan-supervisor` / `lotan-supervisor-alerts` skill evals).
      3. Never touch `internal/hubui/` (owned exclusively by `backfill-hubui-tests`).
    acceptance_tests: |
      - `mise run go:test:race` passes across `./internal/bench/...`, `./internal/blastradius/...`,
        `./internal/evalcore/...`, `./internal/hubclient/...`, `./internal/hubcloseout/...`,
        `./internal/hubcmd/...`, `./internal/hubdeploy/...`, `./internal/hubserver/...`,
        `./internal/hubstore/...`, `./internal/hubsupervisor/...`, `./internal/hubvault/...`,
        `./internal/hubversion/...`, `./internal/openspecarchive/...`, `./internal/pricing/...`,
        `./internal/releasetrain/...`, `./internal/webview/...`.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings; 100% of Go-backend requirements across `web`,
        `supervisor-server-actions`, and `bench` covered or documented with allowlisted waivers.

  - id: backfill-hubui-tests
    title: Backfill @spec-ref links and missing Hub UI Vitest and Playwright tests for web and bench specs
    owner: ux-designer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/hubui/web/test/*.test.ts
      - internal/hubui/web/test/*.test.tsx
      - internal/hubui/web/e2e/*.spec.ts
    spec: |
      Audit every Hub Web UI `### Requirement:` heading in `openspec/specs/lotan/web/spec.md` and
      `openspec/specs/lotan/bench/spec.md` (using exact verbatim Markdown headings, including
      backticks):
      - `web/spec.md`:
        - ``Native Supervisor screen in `hubui` ``
        - `Hub self-release control action and deploy blast-radius approval cards`
        - `Hub dispatch HTTP+SSE API and dashboard views`
        - `Hub Web UI workspace navigation, theme toggle, and command palette`
        - `Hub Web UI wires existing session, client, supervisor, and drain routes`
        - `Accessible confirmation dialogs for destructive Hub UI actions`
        - `Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart`
        - ``Deterministic Playwright and WCAG 2.2 AA verification suite (`mise run hubui:verify`)``
        - `Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding` (UI
          branding portion)
      - `bench/spec.md`: `Read-Only Hub Inspection Relay & UI` (UI tab + HTTP 501 inline
        degradation in `internal/hubui/web/test/benchmarks.test.tsx`).
      1. Add truthful `// @spec-ref: openspec/specs/lotan/<cap>/spec.md#<Exact Title>` comments
         above the Vitest (`internal/hubui/web/test/*.test.ts{,x}`) and Playwright
         (`internal/hubui/web/e2e/*.spec.ts`) tests that genuinely verify each requirement.
      2. Add concise behavioral Vitest or Playwright assertions for any Hub UI requirement lacking
         real coverage; preserve WCAG 2.2 AA compliance and zero console errors.
      3. Touch ONLY files under `internal/hubui/web/test/` and `internal/hubui/web/e2e/` (zero Go
         files, zero `.agents/` files).
    acceptance_tests: |
      - `mise run hubui:build && mise run hubui:test && mise run hubui:verify` pass cleanly with
        zero axe-core WCAG 2.2 AA violations and clean browser console.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings across `internal/hubui/web/{test,e2e}/`.

  - id: backfill-payload-tiers-testing
    title: Backfill @spec-ref links and missing Go unit tests for payload, tiers, and testing specs
    owner: mid-engineer
    depends_on:
      - expand-spec-tests-globs
    files:
      - internal/activation/*_test.go
      - internal/adaptercheck/*_test.go
      - internal/adapters/*_test.go
      - internal/assetroots/*_test.go
      - internal/catalog/*_test.go
      - internal/install/*_test.go
      - internal/itaudit/*_test.go
      - internal/overlay/*_test.go
      - internal/payload/*_test.go
      - internal/payload/archive/*_test.go
      - internal/payload/gen/*_test.go
      - internal/personaaudit/*_test.go
      - internal/personaeval/*_test.go
      - internal/personalint/*_test.go
      - internal/personatest/*_test.go
      - internal/spectrace/*_test.go
      - internal/tiers/*_test.go
    spec: |
      Audit every uncovered `### Requirement:` heading in `openspec/specs/lotan/payload/spec.md`
      (25 post-64ns), `openspec/specs/lotan/tiers/spec.md` (12), and
      `openspec/specs/lotan/testing/spec.md` (9 post-64ns):
      1. Link runtime payload (`internal/payload/archive`, `internal/payload/gen`), adapter
         rendering, overlay, stealth-root, tier-ladder, catalog, activation, persona suite,
         `itaudit`, and `spectrace` requirements via `// @spec-ref:` above verifying Go unit tests
         in the owned packages.
      2. Add concise behavioral Go unit tests for any live runtime requirement lacking direct
         assertion coverage (never writing prohibited prose/inventory tests per `docs/testing.md`).
      3. Record strictly-allowlisted candidate waivers in bead completion notes for Wave 2:
         - `repro-or-container:` for `payload/spec.md#A bare Go build is unsupported` and
           `payload/spec.md#Generated artifacts are byte-identical per commit` (citing
           `mise run go:repro` and `go:generate`).
         - `skill-eval:` for hidden/workflow/debranding skill requirements in `payload/spec.md`
           that are verified by `mise run go:skills:lint` + `lotan skill eval` rather than Go
           runtime code (list each exact heading and its verifying skill/eval suite).
    acceptance_tests: |
      - `mise run go:test:race` passes across `./internal/activation/...`,
        `./internal/adaptercheck/...`, `./internal/adapters/...`, `./internal/assetroots/...`,
        `./internal/catalog/...`, `./internal/install/...`, `./internal/itaudit/...`,
        `./internal/overlay/...`, `./internal/payload/...`, `./internal/payload/archive/...`,
        `./internal/payload/gen/...`, `./internal/personaaudit/...`, `./internal/personaeval/...`,
        `./internal/personalint/...`, `./internal/personatest/...`, `./internal/spectrace/...`,
        `./internal/tiers/...`.
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0` with
        zero `dangling-ref` findings; 100% of live `payload`, `tiers`, and `testing` requirements
        covered or documented with allowlisted waivers.

  - id: converge-waivers-deltas-and-flip-all
    title: Sync OpenSpec deltas, consolidate strict waivers, and flip coverage_mode to all (Wave 2)
    owner: senior-engineer
    depends_on:
      - backfill-admission-worker
      - backfill-cli
      - backfill-config-throttling-journal-forge
      - backfill-observability-harness
      - backfill-hub-backend-bench
      - backfill-hubui-tests
      - backfill-payload-tiers-testing
    files:
      - .agents/lifecycle.toml
      - .agents/spec-waivers.toml
      - openspec/specs/lotan/testing/spec.md
      - openspec/specs/lotan/cli/spec.md
      - openspec/specs/lotan/configuration/spec.md
      - openspec/specs/lotan/web/spec.md
      - openspec/specs/lotan/worker/spec.md
      - openspec/specs/lotan/README.md
      - docs/testing.md
      - internal/itest/seam_conductor_test.go
    spec: |
      1. Sync all 5 OpenSpec deltas from `openspec/changes/legacy-spec-coverage-backfill/specs/`
         into canonical `openspec/specs/lotan/{testing,cli,configuration,web,worker}/spec.md`
         (removing the 8 confirmed-dead headings and updating `testing/spec.md` to
         `coverage_mode = "all"` + multi-boundary `test_globs` + 5-category waiver allowlist).
         If any Wave-1 package documented additional confirmed-dead headings with live-code proof,
         verify and include them in the matching delta and canonical spec before proceeding.
      2. Update `openspec/specs/lotan/README.md`:
         - Remove the nonexistent `tests/python/agents/lotan_stock_smoke/` path from `lotan/harness`.
         - Replace deleted `internal/web/` and `internal/cli/web_cmd.go` under `lotan/web` with
           `internal/hubserver/` and `internal/hubui/`.
         - Record `legacy-spec-coverage-backfill` under `lotan/testing` (and cleaned-up domains).
      3. Consolidate `.agents/spec-waivers.toml` from all Wave-1 bead notes alongside
         `lotan-64ns`'s existing `dashboard` (21) and `testing` (2) waivers:
         - Strictly enforce the 5-category allowlist (`external-repo:`, `ci-workflow:`,
           `repro-or-container:`, `skill-eval:`, `meta-or-one-time-migration:`) with concrete
           verifier pointers.
         - Reject any candidate waiver for live Go/TS/UI runtime behavior—add the missing
           behavioral test or `@spec-ref:` link instead. If any residual fix touches
           `internal/hubui/web/`, route it to `ux-designer` rather than editing `internal/hubui/`
           as `senior-engineer`.
      4. Flip `[spec_tests] coverage_mode = "all"` in `.agents/lifecycle.toml` (retaining the 5
         multi-boundary `test_globs` set in Wave 0, `enabled = true`,
         `spec_glob = "openspec/specs/lotan/*/spec.md"`, `run_command = "mise run go:test:it"`,
         `require_every_spec = true`, and `waiver_file = ".agents/spec-waivers.toml"`).
      5. Update `internal/itest/seam_conductor_test.go` (`IT-COND-07`): ensure `IT-COND-07` covers
         the `MODIFIED` `testing/spec.md` requirement (including `coverage_mode = "all"` and
         multi-glob scanning) or carries `// itaudit:drift-reviewed=legacy-spec-coverage-backfill`,
         keeping Tier-1 scenario count at 40 (inside 25–45 target) and wall-clock `<=60s`.
      6. Update `docs/testing.md` to document multi-boundary `test_globs`, `coverage_mode = "all"`,
         truthful `@spec-ref:` authoring standards, and the 5-category strict waiver allowlist.
      7. Run `lotan spec check --all --require-every-spec --json` and resolve any remaining
         `uncovered-requirement` or `dangling-ref` finding until exit code is `0` with 0 findings.
    acceptance_tests: |
      - `lotan spec check --all --require-every-spec --json` exits `0` with 0 findings
        (`requirements_total == requirements_covered + requirements_waived`).
      - `lotan spec check --diff-base origin/main --require-every-spec --json` exits `0`.
      - `mise run go:generate && mise run go:test:race` passes.
      - `mise run go:test:it` passes (`<=45` Tier-1 scenarios, `<=60s` wall-clock under `-race`).
      - `LOTAN_ITAUDIT_DIFF_BASE=origin/main mise run go:it:audit` exits `0` with 0 warnings.
      - `mise run harness-telemetry:test && mise run hubui:test && mise run hubui:verify` pass.
      - `mise run go:lint && mise run repo:lint && mise run go:context:lint` pass.
consolidation_docs: []
requires_deploy: false
```
