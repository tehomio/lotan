---
name: lotan-it-audit
description: Audit the scheduler integration test suite before cutting a minor release and report retire, consolidate or fix candidates, read-only. Not for writing or changing tests, per-PR review (sdet and test-verifier cover that), or repos without internal/itest and internal/itaudit.
disable-model-invocation: true
---

# IT audit — pre-minor-release integration suite review

<when-to-use>

A human or release flow asks for an integration test audit before a minor
release. Load it only when `internal/itest/` and `internal/itaudit/` both exist
in the checkout; otherwise report that there is nothing to audit and stop. The
policy is in [`docs/testing.md`](../../docs/testing.md#integration-testing-policy).

</when-to-use>

<workflow>

Read-only: run checks and read files, never edit tests, specs, or the tree.

1. **Run the audit.** `mise run go:it:audit` (or `go run ./internal/itaudit
   -repo-root . -json`); with the previous release tag, add `-diff-base
   <tag>` so spec drift since the release surfaces. Record every finding by
   rule (`scenario-metadata`, `spec-ref`, `spec-drift`, `scenario-budget`,
   `no-sleep`, `quarantine`, `orphan-fixture`, `manifest`) and the Tier-1
   scenario count against the 25–45 target, 50 warn and 60 fail thresholds.
2. **Profile durations.** `go test -tags integration -race -count=1 -v -json
   ./internal/itest/...`; list the slowest scenarios, any over 10s (the ceiling
   is 15s) and any failure. Compare the total with the 60s Tier-1 budget.
3. **Inspect quarantines.** Grep `itest.Quarantine(` under `internal/itest/`;
   report each bead, expiry and whether the bead is still open (`bd show`).
   Flag any expiring before the release.
4. **Find overlap.** For each scenario, read its `SpecRefs` or `Invariant` and
   look for heavier in-process tests in `internal/cli/` or the owning package
   that a journey now supersedes, and for scenarios that exercise the same
   behavior class. Note requirements removed or reworded in
   `openspec/specs/lotan/` since the last tag whose bound scenario did not
   change.
5. **Report** each candidate with its evidence and a verdict:
   - `retire`: behavior removed or fully superseded;
   - `consolidate`: overlapping journeys or redundant heavy unit duplicates;
   - `fix`: flaky, slow, drifted or unbound scenarios.

</workflow>

<outputs>

One report: audit result and exit code, scenario count and total wall-clock,
the slowest five scenarios, active quarantines, then the `retire` /
`consolidate` / `fix` list, each as `<ID or file> — <verdict> — <evidence>`.
Say `No findings.` when every check is clean.

</outputs>

<stop-conditions>

- Never modify files, tests, specs, beads or git history; hand the list to the
  requester.
- Never raise a quarantine expiry or waive a finding yourself.
- A command that cannot run (missing toolchain, failed `go:generate`) is
  reported with its error; never substitute a guess for its result.

</stop-conditions>
