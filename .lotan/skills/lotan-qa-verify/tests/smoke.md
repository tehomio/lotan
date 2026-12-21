# Smoke checks — `lotan-qa-verify`

Manual smoke scenarios for verifying the `lotan-qa-verify` contract:

1. **Fast no-op:** With `[qa] enabled = true` and `paths = ["internal/hubserver/"]`,
   run against a diff touching only `docs/README.md`. Expect `RESULT: PASS`,
   `QA_CHANGED: false`, `PROBES_RUN: 0/6`, and zero `qa-breaker` spawns.
2. **Context isolation:** Confirm the brief sent to `qa-breaker` contains only
   worktree/base/head, git diff, specs/contracts, and `[qa]` config — zero
   builder transcripts or author plans.
3. **Clean-tree fail-closed:** Simulate an untracked file created inside the
   worktree during probing. Expect `CLEAN_TREE: fail` and `RESULT: FAIL`.
4. **Graduated regression cap:** Confirm a `must-fix` finding returns
   `RESULT: FAIL` without editing files directly, routing to the owning engineer
   with the 1–3 tests/invariant (ceiling 5/change) cap.
