# Design: Legacy Spec Coverage Backfill & Strict Full-Repo Traceability (`coverage_mode = "all"`)

## Sequencing & Baseline

`lotan-sfys` is sequenced strictly **after** `lotan-64ns` (`epic-acceptance-and-scope-integrity`, itself sequenced after `lotan-3f9v` `server-supervisor-alerts`):
- **HEAD baseline (`40c1c628`):** 586 `### Requirement:` headings across 16 capability specs; 63 bound in `internal/itest/` across 34 Tier-1 + 4 Tier-2 scenarios; 523 uncovered.
- **Post-`lotan-3f9v` + `lotan-64ns` baseline:** 603 `### Requirement:` headings (`supervisor-server-actions` +7, `cli` +3, `configuration` +3, `admission` +2, `payload` +1, `testing` +1); 40 Tier-1 scenarios (`IT-HUB-08..10`, `IT-COND-07..08`, `IT-ISO-06` added); 23 requirements explicitly waived in `.agents/spec-waivers.toml` (21 in `dashboard/spec.md`, 2 in `testing/spec.md`); ~485–500 legacy individual requirements uncovered across the 15 in-repo specs.
- **Post-`lotan-sfys` target:** 595 live canonical `### Requirement:` headings (603 minus 8 confirmed-dead `REMOVED` headings), **100% covered or strictly waived** under `[spec_tests] coverage_mode = "all"` (`lotan spec check --all --require-every-spec --json` exits `0`), while Tier-1 integration scenarios remain at **40** (within `25–45` target and `<=60s` PR CI `-race` wall-clock).

---

## Key Architectural Decisions

### 1. Multi-Boundary `test_globs` Alignment with `docs/testing.md`

`docs/testing.md` establishes that **unit tests are the default boundary** and Tier-1 integration tests are reserved exclusively for multi-process journeys across seams (capped at `25–45` target, `50` warn, `60` fail, `<=60s` wall-clock). Packing ~500 legacy requirements into `internal/itest/` would either blow the Tier-1 budget or force ~350–400 unit-tested requirements into `.agents/spec-waivers.toml`, sacrificing bidirectional Test -> Spec drift protection across Go unit, TypeScript harness, and React/Playwright UI tests.

Instead, `.agents/lifecycle.toml` configures `[spec_tests]` to index every CI-gated behavioral test suite in the repository while keeping `run_command` fast:

```toml
[spec_tests]
enabled = true
spec_glob = "openspec/specs/lotan/*/spec.md"
test_globs = [
  "internal/**/*_test.go",
  ".lotan/harness/lotan/test/*.test.ts",
  "internal/hubui/web/test/*.test.ts",
  "internal/hubui/web/test/*.test.tsx",
  "internal/hubui/web/e2e/*.spec.ts",
]
run_command = "mise run go:test:it"
coverage_mode = "all"
require_every_spec = true
waiver_file = ".agents/spec-waivers.toml"
```

- **Why each glob is safe and CI-gated (`.github/workflows/ci.yml`):**
  - `internal/**/*_test.go` — gated by `go-test` (`mise run go:test`) and `go-integration` (`mise run go:test:it`, which covers `internal/itest/**/*_test.go` via both Go `itest.Register` `SpecRefs` and `@spec-ref:` comments).
  - `.lotan/harness/lotan/test/*.test.ts` — 38 `node:test` suites gated by `web-and-harness` (`mise run harness-telemetry:test`). Covers `lotan/harness` and the harness-extension sections of `lotan/observability`.
  - `internal/hubui/web/test/*.test.ts{,x}` & `internal/hubui/web/e2e/*.spec.ts` — 9 Vitest suites (`mise run hubui:test`) and 4 Playwright + axe-core WCAG 2.2 AA specs (`mise run hubui:verify`) gated by `web-and-harness`. Covers Hub UI sections of `lotan/web` and `lotan/bench`.
- **Separation of concerns with `internal/itaudit`:** `mise run go:it:audit` continues to independently govern Tier-1 seam budgets (`25–45` target, `<=60s`), `no-sleep`, quarantines, fixtures, and structural route/RPC/CLI/plugin/config-table manifests. `lotan spec check` governs bidirectional requirement-level Spec <-> Test traceability across all behavioral boundaries.
- **Why `run_command` remains `"mise run go:test:it"`:** PR CI, Build (`quality_gates`), and Epic Acceptance already execute `go:test`, `hubui:test`, `hubui:verify`, and `harness-telemetry:test` independently; keeping `run_command = "mise run go:test:it"` avoids duplicating multi-minute test matrices inside `sdet` while `lotan spec check` statically audits all 5 globs in `<1s`.

### 2. Truthful `@spec-ref:` Authoring & Gap-Closing Standard

To prevent rubber-stamped annotations:
1. **Verify before linking:** Before placing `// @spec-ref: openspec/specs/lotan/<cap>/spec.md#<Exact Title>` immediately above a Go `func Test...` or TS `describe`/`it`/`test` block, the implementer MUST read both the full `### Requirement:` body (including its `#### Scenario:` clauses) and the test assertions to confirm the test genuinely exercises the observable behavior—not merely calls a related helper.
2. **Place at the lowest-cost boundary:** Link single-package parsing, layering, folding, validation, and rendering rules to their existing Go unit or TS `node:test` suites; link UI interaction/accessibility requirements to Hub UI Vitest/Playwright specs; reserve `internal/itest/` `SpecRefs` for behaviors that truly emerge across compiled-binary seams.
3. **Close genuine behavioral gaps:** Where no existing test verifies a live requirement (for example, `worker/spec.md#Workflow claim labels the hc terminal` and `worker/spec.md#Workflow claim hc label is independent of herdr` in `.lotan/scripts/bead_tracker.py`, which currently have no automated behavioral test), write a hermetic, behavior-driven unit or TS test following `docs/testing.md` (without altering `.lotan/scripts/bead_tracker.py` unless a real defect is found) rather than waiving it.
4. **Never test prohibited artifacts:** Never write Go/TS tests asserting prose wording, Markdown headings, CI YAML structure, or static TOML values (`docs/testing.md:36-46`); use the strict waiver allowlist instead.

### 3. Strict Five-Category Waiver Allowlist (`.agents/spec-waivers.toml`)

Every entry in `.agents/spec-waivers.toml` MUST use exact `spec_ref` matching (no wildcards, enforced by `internal/spectrace`) and start its `reason` with one of five allowlisted prefixes plus a concrete verifier pointer:

| Prefix | Permitted Scope | Required Verifier Pointer | Expected Entries |
|---|---|---|---|
| `external-repo:` | Surfaces whose implementation lives outside `tehomio/lotan` | Target repo & stack (e.g. `tehomio/tevel` Grafana Terraform) | 21 (`dashboard/spec.md`, already added in `lotan-64ns`) |
| `ci-workflow:` | GitHub Actions workflow / CI job orchestration rules | Workflow file & job name (e.g. `.github/workflows/ci.yml`, `nightly_tests.yml`) | 1 (`testing/spec.md` CI/nightly req, already in `lotan-64ns`) |
| `repro-or-container:` | Build reproducibility, bare-build refusal, or container image contracts | `mise` task or CI job (e.g. `mise run go:repro`, `.github/workflows/ci.yml` `server-image`) | ~3 (`payload/spec.md` L87, L96; `web/spec.md` L344) |
| `skill-eval:` | Skill/workflow prompt posture, hidden skill delegation, and agent workflow rules | `lotan skill eval` / `mise run go:skills:lint` + skill name | ~10–12 (`testing/spec.md` L80 already in `lotan-64ns`; `payload/spec.md` hidden/debranding skills; `supervisor-server-actions` `lotan-3f9v` diagnostic subagent skill req) |
| `meta-or-one-time-migration:` | Meta-governance statements and historical one-time operator migrations/rollouts | Rationale explaining why no ongoing runtime invariant exists | ~4 (`observability/spec.md` L13; `configuration/spec.md` L143, L300; `harness/spec.md` L86) |

**Prohibited:** Waiving any live Go, TypeScript, or Hub UI runtime behavior (e.g. `unit-tested:`, `legacy-untested:`, `todo:`). The convergence package reviews every candidate waiver from Wave-1 bead notes against this allowlist and rejects any runtime behavior back to tests.

### 4. Confirmed-Dead Legacy Requirements (`REMOVED` Deltas)

Read-only verification against `internal/cli/dispatch.go`, `internal/config/`, `internal/itaudit/manifests.go`, `internal/activation/activate_test.go`, and the repository tree confirmed **8 dead requirements** whose implementations were previously deleted:

| Spec File | Exact `### Requirement:` Heading (Verified Line) | Evidence of Prior Removal |
|---|---|---|
| `openspec/specs/lotan/cli/spec.md` | `` `web` runs the fleet console `` (`L282`) | `web` absent from `internal/cli/dispatch.go`; `internal/web/` deleted; replaced by `lotan-server` |
| `openspec/specs/lotan/cli/spec.md` | `` `web` arguments and failures `` (`L296`) | Same — standalone `lotan web` subcommand removed |
| `openspec/specs/lotan/configuration/spec.md` | `Console table` (`L152`) | `[web]` absent from `internal/config/` and `internal/itaudit/manifests.go:ConfigTables` |
| `openspec/specs/lotan/web/spec.md` | `One view of the shared state dir` (`L8`) | Specifies deleted `lotan web` `GET /` & `[web] refresh_seconds`; replaced by `lotan-server` + `internal/hubui` |
| `openspec/specs/lotan/web/spec.md` | `The console acts only through the journal` (`L107`) | Specifies unauthenticated `lotan web` with only 2 journal writes; superseded by `lotan-server` auth & hub actions |
| `openspec/specs/lotan/web/spec.md` | `Host allowlist on actions` (`L116`) | Specifies `POST /actions/*` HTTP `421` & `[web] hosts`; deleted with `lotan web` |
| `openspec/specs/lotan/web/spec.md` | `Same-origin mutations` (`L130`) | Specifies `lotan web` `POST /actions/*` Origin guard; superseded by `lotan-server` `SameSite=Strict` cookie + bearer auth + WS `Origin` guard |
| `openspec/specs/lotan/worker/spec.md` | `A scheduler pane can mirror its swap into another worktree` (`L533`) | `mirror-settings` absent from `internal/cli/dispatch.go`; `.pi/settings.same-family.json` retired (`internal/activation/activate_test.go:19,40`) |

**Explicitly retained (NOT removed):**
- `cli/spec.md:731` (`` `lotan focus` is removed ``) explicitly specifies both migrate-phase deprecation behavior and post-contract removal, and is verified in `internal/cli/admission_cmd_test.go` (`TestFocusCommandIsRemoved`) and `internal/cli/drain_cmd_test.go` (`TestFocusIsRemovedInEveryMode`); retained and linked to those tests.
- `web/spec.md:17,36,47,56,70,79,88,149` remain live in `internal/webview/`, `internal/hubclient/`, `internal/hubserver/`, and `IT-HUB-04`.
- `worker/spec.md:491,514,557` were already updated by `multi-provider-model-flipping` and `loop-no-rebase-main-sync` and remain live.
- `openspec/specs/lotan/README.md` drops the nonexistent `tests/python/agents/lotan_stock_smoke/` path from `lotan/harness` and replaces deleted `internal/web/` and `internal/cli/web_cmd.go` under `lotan/web` with `internal/hubserver/` and `internal/hubui/`.
- If a Wave-1 audit uncovers any additional genuinely dead requirement (e.g. an obsolete legacy multi-fleet heading whose code no longer exists), the Wave-1 engineer records the exact heading and live-code proof in bead notes for Wave 2 (`converge-waivers-deltas-and-flip-all`) to reconcile cleanly—Wave-1 packages never edit `openspec/specs/` or `.agents/spec-waivers.toml` directly, preserving strict parallel file disjointness.

---

## Parallel Decomposition & Conflict-Free Ownership

The epic executes in **3 sequential waves (9 packages total)** so that Wave-1 PRs get real `lotan spec check` dangling-ref validation in CI while preserving 100% file and directory disjointness across all parallel worktrees:

1. **Wave 0 (`expand-spec-tests-globs`, 1 prerequisite package):**
   - Expands `.agents/lifecycle.toml` `[spec_tests] test_globs` to the 5 multi-boundary globs while keeping `coverage_mode = "diff"` and `run_command = "mise run go:test:it"`.
   - Because `lotan spec check` has no `--test-globs` override flag, expanding `test_globs` first ensures every Wave-1 PR automatically runs `lotan spec check --diff-base origin/main` across all 5 globs in CI and locally, catching any malformed or dangling `@spec-ref:` immediately (and immediately exercising `internal/spectrace` self-scanning on `internal/spectrace/*_test.go` and `internal/cli/spec_cmd_test.go` to confirm comment-only scanning does not false-positive on test fixture string literals).
2. **Wave 1 (7 strictly file- and directory-disjoint parallel packages, all `depends_on: [expand-spec-tests-globs]`):**
   - `internal/scheduler/`, `internal/conductor/`, `internal/archive/` (run archiver), `internal/beads/`, `internal/doltbeads/`, `internal/hcrpc/`, `internal/acceptance/` belong exclusively to `backfill-admission-worker`.
   - `internal/cli/`, `internal/tracker/`, `internal/trackerbridge/`, `internal/skill*`, `internal/context*` belong exclusively to `backfill-cli`.
   - `internal/config/`, `internal/lifecycleconfig/`, `internal/throttle/`, `internal/usage/`, `internal/events/`, `internal/journal/`, `internal/store/`, `internal/model/`, `internal/forge/`, `internal/github/`, `internal/hubforge/`, `internal/supervisorforge/` belong exclusively to `backfill-config-throttling-journal-forge`.
   - `internal/telemetry/`, `internal/sessiontrace/`, `internal/journalotel/`, `internal/harness/`, `internal/netutil/`, `internal/redact/`, and `.lotan/harness/lotan/test/` belong exclusively to `backfill-observability-harness` (covering both `harness/spec.md` and harness-extension requirements in `observability/spec.md`).
   - `internal/webview/`, `internal/hubserver/`, `internal/hubclient/`, `internal/hubstore/`, `internal/hubsupervisor/`, `internal/hubdeploy/`, `internal/hubcloseout/`, `internal/hubvault/`, `internal/hubversion/`, `internal/hubcmd/`, `internal/releasetrain/`, `internal/openspecarchive/`, `internal/blastradius/`, `internal/bench/`, `internal/evalcore/`, `internal/pricing/` belong exclusively to `backfill-hub-backend-bench`.
   - `internal/hubui/web/test/` and `internal/hubui/web/e2e/` belong exclusively to `backfill-hubui-tests` (owned by `ux-designer` per `.agents/lifecycle.toml` `[ux] paths = ["internal/hubui/"]`, touching zero Go files).
   - `internal/payload/`, `internal/payload/archive/` (payload archiver), `internal/payload/gen/`, `internal/adapters/`, `internal/adaptercheck/`, `internal/overlay/`, `internal/assetroots/`, `internal/install/`, `internal/activation/`, `internal/tiers/`, `internal/catalog/`, `internal/persona*` (including `personaeval`), `internal/itaudit/`, `internal/spectrace/` belong exclusively to `backfill-payload-tiers-testing`.
3. **Wave 2 (`converge-waivers-deltas-and-flip-all`, 1 final convergence package depending on all 7 Wave-1 packages):**
   - Sole owner of `.agents/spec-waivers.toml`, canonical `openspec/specs/lotan/**`, `docs/testing.md`, `internal/itest/**`, and the final `coverage_mode = "all"` flip in `.agents/lifecycle.toml` (sequenced after Wave 0 and Wave 1, so zero parallel conflict on `.agents/lifecycle.toml`).
   - If Wave-2 verification surfaces any residual Hub UI test fix under `internal/hubui/web/`, it routes that fix to `ux-designer` rather than editing `internal/hubui/` as `senior-engineer`.

---

## Testing Strategy

- **Go unit & guard tests (`mise run go:test:race`):** Run by each Go Wave-1 package on its affected packages and across `./...` in Wave 2.
- **TypeScript harness tests (`mise run harness-telemetry:test`):** Run by `backfill-observability-harness` and Wave 2.
- **Hub Web UI tests & WCAG verification (`mise run hubui:test && mise run hubui:verify`):** Run by `backfill-hubui-tests` (`ux-designer`) and Wave 2.
- **Bidirectional full-repo traceability (`lotan spec check --all --require-every-spec --json` & `--diff-base origin/main`):** Enforced as the final Wave-2 merge gate (`exit_code == 0`, `requirements_total == requirements_covered + requirements_waived`, zero `dangling-ref`, zero `uncovered-requirement`, zero `spec-drift`).
- **Integration suite & audit (`mise run go:test:it` & `LOTAN_ITAUDIT_DIFF_BASE=origin/main mise run go:it:audit`):** Verified in Wave 2 to confirm zero budget regression (`<=45` Tier-1 scenarios, `<=60s` wall-clock, zero warnings).

## IT Impact

- **Tier-1 integration scenarios (`internal/itest/`):** **`none`** (or **`update` SpecRefs only** in Wave 2 if an already-exercised seam behavior in `IT-*` lacks an explicit `SpecRef`). Zero new Tier-1 scenarios are added and zero are retired; total Tier-1 count remains **40** (post-`lotan-64ns`), cleanly inside `docs/testing.md`'s `25–45` target, `10` below the `50` warning threshold, `20` below the `60` hard ceiling, and within the `60s` PR CI `-race` wall-clock budget.
- **Traceability (`[spec_tests]`):**
  - Expands `test_globs` in `.agents/lifecycle.toml` to all 5 CI-gated behavioral globs (`internal/**/*_test.go`, `.lotan/harness/lotan/test/*.test.ts`, `internal/hubui/web/test/*.test.ts`, `internal/hubui/web/test/*.test.tsx`, `internal/hubui/web/e2e/*.spec.ts`).
  - Flips `coverage_mode` from `"diff"` to `"all"` while retaining `require_every_spec = true`, `run_command = "mise run go:test:it"`, and `waiver_file = ".agents/spec-waivers.toml"`.
  - Binds the `MODIFIED` `lotan/testing` requirement (`Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor`) to `IT-COND-07` (updating `internal/itest/seam_conductor_test.go` with `// itaudit:drift-reviewed=legacy-spec-coverage-backfill` or extending its `coverage_mode = "all"` assertion so both `go:it:audit` and `lotan spec check --diff-base origin/main` pass cleanly with zero `spec-drift`).
  - Removes 8 confirmed-dead headings across `cli`, `configuration`, `web`, and `worker` (verified to have zero references in `internal/itest/`), so zero `REMOVED`-ref failures occur.
