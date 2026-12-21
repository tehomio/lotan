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
  tools (`bd`, `gh`, `hc`, `pi`, `agy`) replaced by typed re-exec shims. It never
  needs the network or a host dependency.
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

Every journey runs privately. Each one has its own `HOME`, Dolt data directory,
tmux socket and hc runtime directory. The Postgres journey works in a scratch
schema that it drops afterwards, so the DSN may name a shared database. One way to
get a local Postgres is
`docker run -d --rm -e POSTGRES_PASSWORD=pg -p 127.0.0.1:55432:5432 postgres:16-alpine`
with `LOTAN_TEST_POSTGRES_DSN=postgres://postgres:pg@127.0.0.1:55432/postgres?sslmode=disable`.
`TestMain` builds the binaries under the user cache directory, not under `/tmp`,
because `bwrap` hides `/tmp` from the sandboxed agent. The nightly
`nightly_go_it_live` job (`.github/workflows/nightly_tests.yml`) installs `tmux`,
`bwrap` and pinned `dolt`/`bd`, starts a Postgres service and runs the suite
strictly.

### Registration and binding

Every scenario is registered with `itest.Register(t, itest.Scenario{...})`
(`internal/itest/registry.go`) after `t.Parallel()`. A scenario carries:

- a unique `ID` (`IT-<SEAM>-<NN>`) and a `Boundary` (`conductor`, `hub`,
  `supervisor`, `isolation`, `trust`, `throttle`, or `live` for Tier 2);
- **`SpecRefs`** (`openspec/specs/lotan/<cap>/spec.md#<Requirement Title>`) naming
  the exact `### Requirement:` heading it protects, **or** an **`Invariant`**
  (`wiring:`, `concurrency:`, `isolation:`, `resilience:`, `compat:` plus a name)
  when no requirement fits. One of the two is mandatory;
- optionally a `RegressionBead` and a `MaxDuration`.

Keep the `Scenario` literal a plain composite literal: `mise run go:it:audit`
(`internal/itaudit`) parses the source, independent of build tags, and fails on a
missing binding, a `SpecRef` that no longer resolves, or a duplicate ID.

### Budgets

- **Runtime:** Tier 1 stays within a **60s** wall-clock budget on PR CI
  (`go:test:it` runs `-race`). Each scenario has a **15s** ceiling enforced by
  `Register` (doubled under `-race`; a `live` scenario may ask for up to 5
  minutes). Scenarios run in parallel on isolated `Env`s; a scenario's
  subtests run sequentially (no `t.Parallel()` inside `t.Run`), because the
  budget clock starts at `Register` and a queued parallel subtest would spend
  it waiting for a `-parallel` slot.
- **Count:** target **25–45** Tier-1 scenarios; `go:it:audit` warns above **50**
  and fails above **60**. A scenario that cannot justify its slot is retired,
  not added alongside.
- **Fixtures:** every file under `internal/itest/testdata/` (except its
  `README.md`) must be referenced by a test; orphans fail the audit.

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
