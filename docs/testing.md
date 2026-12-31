# Testing Policy

## Behavior-driven testing policy

This is the binding test policy for every suite in the repository and for every
persona that plans, writes, or reviews tests.

### Core philosophy

Tests exist to protect observable, meaningful system behavior from regression.
They do not exist to prove that code, files, configuration, or documentation
exist.

**Test behavior, not implementation. Test outcomes, not artifacts. Test
contracts, not structure.**

### Test admission criteria

A new or modified test MUST satisfy all of the following:

1. It protects an identifiable behavioral requirement, supported contract,
   system invariant, or confirmed regression.
2. Its failure represents a realistic defect that would meaningfully affect a
   consumer or the system.
3. It verifies an observable outcome rather than an incidental implementation
   detail.
4. It provides meaningful assurance not already supplied by existing tests or
   native validation mechanisms.
5. It operates at the lowest-cost testing boundary that adequately protects the
   behavior.
6. It provides sufficient long-term value to justify its permanent maintenance
   cost.

### Prohibited testing

Do not write tests that merely:

- assert that documentation, Markdown files, or other static artifacts exist;
- assert that documentation contains specific text, headings, or formatting;
- assert that static JSON, YAML, TOML, or configuration files contain specific
  values;
- assert private implementation details when an observable contract can be
  tested instead;
- stub or mock the exact seam the test claims to prove when a hermetic real
  boundary exists (anti-over-mocking / real-seam rule: mock or shim only
  external boundaries that cannot run hermetically in the test tier).

### Bounded QA regression graduation

Exploratory probes executed by `qa-breaker` remain ephemeral in `$TMPDIR` with
zero committed tests when no defect is found. When `qa-breaker` confirms a
`must-fix` defect, the owning engineer fixes it and adds **1–3 minimal
behavioral regression tests per broken invariant (hard ceiling 5 per change)**,
all subject to the admission criteria above, the anti-over-mocking rule, and
`test-verifier` approval.

## Integration testing policy

Unit tests (`mise run go:test`) stay the default boundary. Integration tests are
reserved for **journeys across a seam** — a real compiled `lotan` or
`lotan-server` process talking to real Git, SQLite, loopback HTTP/gRPC, and typed
shims for external tools — where behavior only emerges from the composition.
Combinatorics, error-message permutations, and single-package logic belong in
unit tests (admission criterion 5).

### Two tiers

| Tier | Build tag | Location | Run with | Gate |
| --- | --- | --- | --- | --- |
| 1 — hermetic | `//go:build integration` | `internal/itest/*_test.go` (`package itest_test`) | `mise run go:test:it` | every PR (`-race`) |
| 2 — live | `//go:build integration_live` | `internal/itest/live/*_test.go` (`package itestlive_test`) | `mise run go:test:it:live` | nightly on trusted runners |

- **Tier 1** is hermetic: a private `HOME`, a real Git repo plus bare `origin`, a
  real SQLite `hubstore`, binaries compiled once in `TestMain`, and external
  tools (`bd`, `gh`, `hc`, `pi`, `agy`) replaced by typed shims (in-process
  Unix-socket shims for short-lived CLIs and re-exec shims for interactive
  harnesses). It never needs the network or a host dependency.
- **Tier 2** drives real external services (`bd`/Dolt, `tmux`/`herdr-core`,
  `bwrap`/Seatbelt, Postgres via `LOTAN_TEST_POSTGRES_DSN`). A missing
  capability is a clean `t.Skipf` locally and a failure when
  `LOTAN_ITEST_LIVE_STRICT=1`.
- Bare `go test ./...` compiles neither tier. `internal/itest` and
  `internal/itaudit` are the only places that own this machinery; do not import
  `internal/testutil` or `fake*.go` from the `itest` package itself.

### Running Tier 2 locally

```sh
mise run go:test:it:live                            # skip what is missing
LOTAN_ITEST_LIVE_STRICT=1 mise run go:test:it:live  # fail on what is missing
```

| Journey | Needs on `PATH` / in the environment | Strict mode |
| --- | --- | --- |
| `IT-LIVE-01` `bd`/Dolt hub dispatch | `dolt`, `bd` (run with an empty `HOME`: a version-manager shim with no version selected counts as missing) | required |
| `IT-LIVE-02` pane contract | `tmux`; `hc` (herdr-core) for the second leg | `tmux` required; the `hc` leg always skips when absent |
| `IT-LIVE-03` worker sandbox | `bwrap` (plus `pasta` for the `network = "isolated"` leg) on Linux, `sandbox-exec` on macOS | required for the host OS; skips on other OSes |
| `IT-LIVE-04` Postgres hub store | `LOTAN_TEST_POSTGRES_DSN=postgres://...` | required |
| `IT-LIVE-05` RC sandbox qualification | `LOTAN_TEST_POSTGRES_DSN`, `dolt`, `bd` | required |
| `IT-LIVE-06` v0.19.0 & v0.21.0 -> current upgrade, rollback and self-release child calls | `LOTAN_ITEST_V0190_BIN=<path to lotan-0.19.0-linux-amd64>` (SHA-256 `18854f40...275b`) and `LOTAN_ITEST_V0210_BIN=<path to lotan-0.21.0-linux-amd64>` (SHA-256 `d365121c...4452`); linux/amd64 only | required on linux/amd64; skips on other platforms |

Every journey runs privately. Each one has its own `HOME`, Dolt data directory,
tmux socket and hc runtime directory. The Postgres journey works in a scratch
schema that it drops afterwards, so the DSN may name a shared database. One way to
get a local Postgres is
`docker run -d --rm -e POSTGRES_PASSWORD=pg -p 127.0.0.1:55432:5432 postgres:16-alpine`
with `LOTAN_TEST_POSTGRES_DSN=postgres://postgres:pg@127.0.0.1:55432/postgres?sslmode=disable`.

`IT-LIVE-06` drives the published v0.19.0 and v0.21.0 binaries, never binaries
built from the tags. It fails, strict or not, when either variable names a
binary whose `--version` does not match. Fetch and verify the assets outside
the checkout:

```sh
dir=$(mktemp -d)
gh release download v0.19.0 --repo tehomio/lotan --pattern 'lotan-0.19.0-linux-amd64*' --dir "$dir"
gh release download v0.21.0 --repo tehomio/lotan --pattern 'lotan-0.21.0-linux-amd64*' --dir "$dir"
(cd "$dir" && sha256sum -c lotan-0.19.0-linux-amd64.sha256 && sha256sum -c lotan-0.21.0-linux-amd64.sha256)
chmod +x "$dir/lotan-0.19.0-linux-amd64" "$dir/lotan-0.21.0-linux-amd64"
LOTAN_ITEST_V0190_BIN="$dir/lotan-0.19.0-linux-amd64" \
  LOTAN_ITEST_V0210_BIN="$dir/lotan-0.21.0-linux-amd64" \
  LOTAN_ITEST_LIVE_STRICT=1 \
  mise run go:test:it:live -- -run TestUpgradeLive
```

The journey serves the current tree, built as release `0.21.0`, through a fake
`gh` first on its `PATH`. Every leg runs in a private `HOME`, `XDG_STATE_HOME`,
`XDG_CONFIG_HOME`, `PI_CODING_AGENT_DIR` and `TMPDIR`.

`TestMain` builds the binaries under the user cache directory, not under `/tmp`,
because `bwrap` hides `/tmp` from the sandboxed agent. The nightly
`nightly_go_it_live` job (`.github/workflows/nightly_tests.yml`) installs `tmux`,
`bwrap` and pinned `dolt`/`bd`, fetches the pinned v0.19.0 asset on x86_64,
starts a Postgres service and runs the suite strictly.

### Registration and binding

Every scenario is registered with `itest.Register(t, itest.Scenario{...})`
(`internal/itest/registry.go`) after `t.Parallel()`. A scenario carries:

- a unique `ID` (`IT-<SEAM>-<NN>`) and a `Boundary` (`conductor`, `hub`,
  `supervisor`, `isolation`, `trust`, `throttle`, or `live` for Tier 2);
- **`SpecRefs`** (`openspec/specs/lotan/<path>/spec.md#<Requirement Title>`,
  where `<path>` is one or more `/`-separated kebab-case segments, e.g.
  `cli/release`) naming the exact `### Requirement:` heading it protects, **or**
  an **`Invariant`** (`wiring:`, `concurrency:`, `isolation:`, `resilience:`,
  `compat:` plus a name) when no requirement fits. One of the two is mandatory;
- optionally a `RegressionBead` and a `MaxDuration`.

Keep the `Scenario` literal a plain composite literal: `mise run go:it:audit`
(`internal/itaudit`) parses the source, independent of build tags, resolves
`SpecRefs` against canonical specs and active `openspec/changes/<change>/specs/`
deltas (excluding `archive/` and `## REMOVED Requirements` sections), and fails
on a missing binding, a `SpecRef` that no longer resolves, or a duplicate ID.

### Budgets

- **Runtime:** Tier 1 stays within a **60s** wall-clock budget on PR CI
  (`go:test:it` runs `-race`; CI prebuilds the `-race` `lotan`,
  `lotan-server`, seam server and seam lotan binaries plus the non-race
  `shimclient` and release-identical `lotan-server` and `lotan` via
  `LOTAN_ITEST_BIN`/`LOTAN_SERVER_ITEST_BIN`/`LOTAN_SEAM_SERVER_ITEST_BIN`/
  `LOTAN_SEAM_LOTAN_ITEST_BIN`/`LOTAN_SEAM_LOTAN_NEXT_ITEST_BIN`/
  `LOTAN_ITEST_SHIM_BIN`/`LOTAN_RELEASE_SERVER_ITEST_BIN`/
  `LOTAN_RELEASE_LOTAN_ITEST_BIN` in the compile step so the budget measures
  suite execution, not linking). The budget is the `[devops.suites.tier1-integration]` SLO in
  `.agents/lifecycle.toml` (`max_duration_seconds = 60`, `p90_seconds = 45`,
  `max_test_seconds = 30`). The `go-integration` job runs the suite as
  `GO_TEST_FLAGS="-json -timeout 150s" mise run go:test:it` into
  `$RUNNER_TEMP/itest.jsonl` (a failing test fails the job after its output is
  printed), records it with `lotan devops record` and runs `lotan devops
  check`, whose SLO breach is only a warning annotation because it cannot see
  the runner's speed. A later wall-clock gate step runs a parallel before/after
  probe (`nproc` Python workers, each spawning `200` `git --version` processes,
  writing/renaming/reading/unlinking `3000` small files without `fsync`, and
  committing `8000` SQLite WAL transactions with `PRAGMA synchronous=OFF` and
  no `wal_checkpoint(TRUNCATE)`), compares the mean probe wall time to a
  provisional `ref_ms = 500`, clamps `slowness = probe / ref_ms` to **1x–2x**,
  and computes `normalized = elapsed / slowness` (falling back to the pre-suite
  reading with a warning if the post-suite probe fails). It logs (and appends
  to `$GITHUB_STEP_SUMMARY`) the `spawn`/`file`/`sqlite` breakdown plus the
  runner's DMI vendor/product and image identity. **Runner-speed normalization
  is not proven:** a pure-CPU loop missed slow Azure runners and retrying on
  the same runner only repeated the slowness (lotan-7ns3e, lotan-lnyvm); on PR
  #866 (all 4 vCPU, all tests green), AWS `m8id.xlarge` ran **54–56s** raw (5
  runs) while Azure `"Virtual Machine"` ran **66–108s** raw across at least two
  sub-classes; with the `5086f5ec` probe (run `51725281645`), Azure alone
  normalized to **33–52s** vs AWS **51s** and the fsync-SQLite phase varied
  **154–487ms** on Azure; the `22cef899` probe (`git --version`, no `fsync`,
  SQLite `synchronous=OFF`, provisional `ref_ms=500`) has only one run so far
  (`51733628795`: Azure 103s raw, probe 1011ms = spawn 317 / file 325 / sqlite
  341, clamped x2.00, normalized 51s) and back-computes to only **±10–14%** on
  the earlier data, so neither `ref_ms=500` nor the probe weights are
  validated. Accordingly, the gate **warns** above **60s** raw and **warns
  only** above **75s** normalized; the **150s** raw hard stop (also the
  `go test -timeout` that catches hangs) is the **only failing limit**, while
  real slowdowns are caught by the hub's change-point detector watching
  `tier1-integration` via `lotan devops record/check`. Proving normalization
  across runner classes and any return to a failing normalized ceiling are
  tracked in follow-up bead `lotan-904fs`. The gate runs after the record step,
  so a slow run is still recorded. When the `LOTAN_DEVOPS_INGEST_URL` and
  `LOTAN_DEVOPS_INGEST_TOKEN` secrets exist (never on a fork PR) the report is
  also pushed to the hub, whose change-point detector watches the run history
  for slower drifts.
  Each scenario has a **15s** ceiling enforced by `Register` (doubled under
  `-race`; a `live` scenario may ask for up to 5 minutes). Scenarios run in
  parallel on isolated `Env`s; a scenario's subtests run sequentially (no
  `t.Parallel()` inside `t.Run`), because the budget clock starts at `Register`
  and a queued parallel subtest would spend it waiting for a `-parallel` slot.
- **Count:** target **25–45** Tier-1 scenarios; `go:it:audit` warns above **50**
  and fails above **60**. A scenario that cannot justify its slot is retired,
  not added alongside.
- **Fixtures:** every file under `internal/itest/testdata/` (except its
  `README.md`) must be referenced by a test; orphans fail the audit.

### Test seams of lotan-server

A scenario that needs to control the hub's time, the release controller
cadence, the reported version, the release claim route's OIDC keys, the
watcher coordinator tick cadence (`LOTAN_SEAM_WATCHER_TICK`), or the notifier
loopback allow-address (`LOTAN_SEAM_NOTIFIER_ALLOW_ADDR`) starts
`bins.SeamServer` (`Env.StartSeamServer`), the test-only main
`internal/itest/seamserver`. It passes `hubcmd.Main` constructor options and
reads its own `LOTAN_SEAM_*` environment. The clock is real time plus an
offset that the test only ever advances, written to a file, so it stays
continuous across a server restart. It reaches release control only;
hubserver, the dispatcher and the release pipeline keep real time. The
released `lotan-server` has no such switch: no flag, environment variable or
configuration key. `TestHarnessReleaseServerHasNoSeamSwitch` proves this on a
binary built exactly as the release builds it (`bins.ReleaseServer`).

A scenario whose host follows the hub (`[update] follow = "hub"`) runs a
private copy of `bins.SeamLotan` or `bins.SeamLotanNext`. These are the
test-only main `internal/itest/seamlotan`, stamped as releases
`seamLotanVersion` and `seamLotanNextVersion`, and the copy is what the
follower swaps. Never point a follower at the shared `bins.Lotan`. The test
main passes `cli.WithFollowInterval` to `cli.MainWith` from its own
`LOTAN_SEAM_FOLLOW_INTERVAL`, so the follow steps run every few milliseconds
instead of every `update.FollowInterval`. The released `lotan` reads no such
switch. `TestHarnessReleaseLotanHasNoSeamSwitch` proves it on a binary built
as the release builds it (`bins.ReleaseLotan`). The `gh` shim serves the
releases a follower lists and downloads (`GhState.Releases`).

### No fixed sleeps

`time.Sleep` is forbidden anywhere under `internal/itest/`, enforced by
`go:it:audit`. Wait for an observable condition with `WaitFor(t, timeout, desc,
cond)` from `harness_test.go` (Tier 2: `live_harness_test.go`, which polls on a
timer, not a sleep). A flaky scenario is
fixed by waiting on the right signal, never by lengthening a delay.

### Quarantine

A known-flaky scenario may be time-boxed with
`itest.Quarantine(t, itest.QuarantineSpec{Bead: "lotan-...", Expires:
"YYYY-MM-DD", Reason: "..."})`. It needs a `lotan-*` bug bead, a reason, and an
expiry no more than **30 days** out. The scenario is skipped through the expiry
day, then **fails closed** with `quarantine expired`; `go:it:audit` rejects an
expired, malformed, or over-long quarantine. Renewing means fixing or re-justifying
the flake, not silently extending the date.

### Freshness and retirement

- A change that adds, removes, or modifies behavior at a seam says so in its
  design under `## IT Impact` (`add`, `update`, `retire`, or `none (<reason>)`).
- Run `go run ./internal/itaudit -repo-root . -diff-base origin/<base>` (CI does
  this on PRs): a `MODIFIED` requirement fails with `spec-drift` unless a bound
  `IT-*` file is changed in the branch diff (for example by adding or updating the
  `// itaudit:drift-reviewed=<change-or-pr>` note on its `Register` call); a `REMOVED` requirement still
  referenced by a scenario fails until the scenario is retired or rebound.
- **Retirement rule:** when a journey supersedes a heavier in-process test, or
  the behavior it protects is removed or replaced, delete the superseded test in
  the same change. Keep the fast unit and refusal tests; remove only strictly
  redundant overlap. `test-verifier` and `sdet` may flag a stale or redundant
  integration test in the same subsystem as `must-fix`.
- Before each minor release, the read-only `lotan-it-audit` skill reviews the
  suite for retire/consolidate/fix candidates.

## Spec-to-test traceability (`[spec_tests]` and `lotan spec check`)

`itest.Register` binds Go integration journeys to requirements. The same two
directions hold for tests in any language through the lifecycle `[spec_tests]`
table, which this repository enables in `.agents/lifecycle.toml`:

```toml
[spec_tests]
enabled = true
spec_glob = "openspec/specs/lotan/**/spec.md"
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

The five `test_globs` cover every CI-gated behavioral suite: Go unit and
integration tests, the Lotan harness `node:test` suites, and the Hub UI Vitest
and Playwright specs, so a requirement binds at whichever boundary verifies it
most cheaply. `coverage_mode = "all"` holds every canonical requirement to a
binding or a waiver, not just the ones a branch touches.

`test_globs` is required when `enabled` is true; `run_command` and
`check_command` are optional single-line commands that `lotan` config resolution
never runs itself (a Build or Epic Acceptance gate runs them); the globs and
`waiver_file` are clean repository-relative paths. The full key list and
layering are in
[`scheduler-lifecycle-selection.md`](./scheduler-lifecycle-selection.md#the-acceptance-and-spec_tests-tables).

### Binding a test to a requirement

A requirement is the `### Requirement: <Title>` heading of a spec under
`spec_glob` (or of an active change's delta spec). A test file under
`test_globs` names it by `<spec file>#<Title>` in one of:

- `itest.Register(t, itest.Scenario{SpecRefs: [...]})` in Go (read from the
  syntax tree, as `go:it:audit` does);
- a source comment in any language, `@spec-ref: <spec file>#<Title>`, in a `//`,
  `#`, `/* */`, `--` or `<!-- -->` comment: a Python, TypeScript, Rust or SQL test
  binds the same way;
- `@spec-waiver: <spec file>#<Title> | <reason>`, which declares that the
  requirement has no test here and says why (a waiver without a reason is a
  finding);
- `@spec-drift-reviewed: <change-or-pr>`, which records that a test bound to a
  `MODIFIED` requirement was reviewed against the new text without editing it
  (the same role as `// itaudit:drift-reviewed=` for Go).

Bind truthfully: put `@spec-ref:` (or a `SpecRefs` entry) above a test that
genuinely exercises the requirement's behavior at its lowest-cost boundary, the
way this file asks for any test. A test that only shares a word with the
requirement, or asserts checked-in prose or config, is not a binding; write the
missing behavioral test instead. A test may bind several requirements, and a
requirement may name several tests.

### Waivers

Waivers that are not about one test go in the `waiver_file`, one `[[waiver]]`
per requirement with an exact `spec_ref` and a non-empty `reason`. A waiver is
allowed only when no Go, TypeScript or Hub UI test could verify the
requirement. Its `reason` starts with one of five categories and names the
concrete verifier that checks the requirement instead:

| Category | Use it for | Example verifier |
| --- | --- | --- |
| `external-repo:` | behavior verified in another repository or upstream project | the tehomio/tevel Grafana stack; an upstream extension release |
| `ci-workflow:` | a rule a CI workflow or CI-run mise task enforces itself | `.github/workflows/ci.yml`; `mise run go:adapters:check` |
| `repro-or-container:` | reproducible-build and container-image contracts | `mise run go:repro`; the `server-image` CI job |
| `skill-eval:` | skill, workflow, persona or formula prose | `lotan skill eval`; `mise run go:skills:lint` |
| `meta-or-one-time-migration:` | governance, release-process or one-time migration rules with no runtime surface | PR review; the attended rollout checklist |

Live Go, TypeScript or Hub UI runtime behavior is never waived, even when its
test is hard to write. Do not write a Go journey over workflow YAML or skill
prose to avoid a waiver either: that is a prohibited prose test.

### `lotan spec check`

```sh
lotan spec check [--diff-base <ref>] [--all] [--require-every-spec] \
  [--spec-glob <glob>] [--test-glob <glob>]... [--waiver-file <path>] [--json]
mise exec -- go run ./cmd/lotan spec check --diff-base origin/main
```

It reads files and git history only and emits `lotan.spec.check/v1` with
`--json`. CLI override flags (`--spec-glob`, repeatable `--test-glob`,
`--waiver-file`) take precedence over `[spec_tests]` and enable the check even
without `.agents/lifecycle.toml`. With `[spec_tests]` disabled and no strict
or override flag it reports the check as skipped and exits `0`. Otherwise it
checks both directions:

- **Test to spec:** a reference naming no requirement (`dangling-ref`), a waiver
  without a reason (`invalid-waiver`), and a test still bound to a `REMOVED`
  requirement, or to a `MODIFIED` one from an unchanged file with no drift-review
  note (`spec-drift`).
- **Spec to test:** duplicate normalized `### Requirement:` headings within one
  canonical spec file are always a `duplicate-requirement` error regardless of
  `coverage_mode` or `--diff-base`. A requirement with neither a binding nor a
  waiver (`uncovered-requirement`) is a finding for the requirements the diff
  against `--diff-base` adds or modifies (`coverage_mode = "diff"`, the default;
  the base defaults to `[worktree] base_ref`) or for every requirement
  (`coverage_mode = "all"`, or `--all`). With `require_every_spec` (or
  `--require-every-spec`) a spec file with no binding at all and an unwaived
  requirement is an `uncovered-spec-file`.
- **Planning deltas:** both coverage modes, and the drift rules, see only
  canonical spec files under `spec_glob`. An unarchived delta under
  `openspec/changes/<change>/specs/` describes work not built yet, so it is not
  counted: a planning-only PR that lands a prospective change exits `0` before
  any test exists (the same boundary `go:it:audit` draws), `--all` neither
  reports its requirements nor drops the canonical ones it REMOVES, and a spec
  file declared only by such a delta is not an `uncovered-spec-file`. Active
  deltas are still indexed, so a `@spec-ref` to one resolves rather than
  dangling. The rules bind when the change syncs or archives into
  `openspec/specs/`, which is when the change's epic must bind or waive them.

Exit `0` is clean or skipped, `1` findings, `2` an invalid flag, configuration or
git error. CI runs it in `go-lint` with `--diff-base origin/<base>` on pull
requests (drift is diff-scoped) and without one on `main`, next to
`go:it:audit`. With `coverage_mode = "all"` every canonical requirement must be
bound or waived on every run, so a change that adds or modifies a requirement
binds or waives it in the same change, and
`lotan spec check --all --require-every-spec --json` exits `0` with no findings.

### `lotan spec` standards, lint, audit, and export-checker

Alongside `spec check`, `lotan spec` provides offline commands for OpenSpec
structural standards and standalone checker export:

```sh
lotan spec standards [--standards <file>] [--json]
lotan spec lint <path> [--spec-glob <glob>] [--json]
lotan spec audit <path> [--standards <file>] [--spec-glob <glob>] [--waiver-file <path>] [--rubric] [--json]
lotan spec export-checker [--out <path>] [--force] [--check] [--init-config] [--json]
```

- `spec standards` prints the active standards manifest (`lotan.spec.standards/v1`)
  merged with `.agents/spec-standards.toml` (or `--standards`).
- `spec lint` checks the 7 locked structural error rules (`lotan.spec.lint/v1`).
- `spec audit` runs locked and advisory rules against the resolved overlay,
  audits waiver categories, and optionally attaches rubric criteria with
  `--rubric` (`lotan.spec.audit/v1`). This repository runs it in CI via
  `mise run go:specs:lint`.
- `spec export-checker` writes the embedded zero-dependency Python 3.11+
  checker to `scripts/spec_check.py` (refusing overwrite without `--force` and
  refusing path traversal), drift-checks it with `--check` (exit `0` match, `1`
  missing/drifted), and scaffolds `openspec/spec-check.toml` plus a copy-paste
  GitHub Actions snippet with `--init-config` without touching `.github/`
  (`lotan.spec.export-checker/v1`).

### Dual-mode enforcement and the standalone checker

Spec-to-test enforcement runs in two modes that agree on the schema
(`lotan.spec.check/v1`), the annotation grammar and the rules:

- **Lotan mode** (a `lotan` binary on `PATH`): the Build and Epic Acceptance
  gates run `[spec_tests].check_command` when it is set (a single-line command
  that `lotan` config resolution never runs itself; set it to an alternate
  checker such as `python3 scripts/spec_check.py --diff-base origin/main`),
  else `lotan spec check --diff-base origin/<base>`, plus `run_command` when
  set. Both only run with `[spec_tests].enabled = true`.
- **Standalone mode** (no `lotan`): the gates look for and run
  `python3 scripts/spec_check.py --diff-base origin/<base>`.
  `lotan spec export-checker` writes that zero-dependency Python 3.11+ script
  (it also carries the structural lint and `--lint-only`/`--no-lint`/`--json`),
  and `--init-config` adds `openspec/spec-check.toml` (`spec_glob`,
  `test_globs`, `coverage_mode`, `require_every_spec`, `lint`,
  `waiver_categories`) so a repository without Lotan enforces the same rules in
  CI. `lotan spec export-checker --check` fails (exit `1`) when the committed
  copy is missing or drifted from the embedded one.

`.agents/spec-standards.toml` is the optional repository overlay for
`lotan spec standards` and `lotan spec audit` (`lotan spec lint` does not load
it): it may tighten limits, promote or suppress
unlocked warnings and customize `waiver_categories`, never relax a locked rule.
IT-COND-11 exercises `spec audit`, `export-checker --init-config`/`--check` and
the exported `scripts/spec_check.py --json` end to end on a temp repository.
