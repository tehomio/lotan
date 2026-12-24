---
name: lotan-hygiene-review
description: Performs a single-round, read-only pre-PR bug and hygiene review of the branch diff, including test-admission checks. Use before a pull request or as the Build review step. Not for implementing fixes, opening the PR, or style nitpicks.
---

# Hygiene & Bug Review

<when-to-use>

No formula — invoke standalone before a PR, or as the `review-verify` /
`review-gate` step in `lotan-build`. One lean, single-round pre-PR review
on `git diff <base>...HEAD`, where `<base>` is the run's base ref (`[worktree] base_ref`, default `origin/main`).
Catch real bugs, regressions, broken contracts, and prohibited tests without
turning style preferences into merge blockers or noise beads.

</when-to-use>

<workflow>

## Rebase carry-forward

After syncing a reviewed branch with `<base>`, run:

```sh
python3 .lotan/scripts/review_carry_forward.py --repo <checkout> --reviewed <passed-sha>
```

- **Exit 0 (`clean`):** prior review stands — do not re-review.
- **Exit 1 (`review`):** review ONLY the reported `integration_tree..HEAD`
  diff and `conflicted_files` paths, never the whole branch.
- **Exit 2:** review the full branch diff.

## Roles (max 1 round)

Spawn each applicable persona directly with the diff and touched-file context:

1. **`review-senior-engineer` (always)** — audit the diff against the **full**
   bead description and acceptance criteria (`bd show <bead>` when a bead is in
   context, or the stated goal) for **blocking correctness and scope issues**:
   - Real logic bugs, regressions, data loss, race conditions, missing error
     propagation, or broken public/internal contracts
   - **Scope omissions or unapproved deferrals:** any omitted in-scope
     requirement, silently narrowed acceptance criterion, or unapproved deferral
     (including required work tucked into `Advisory notes`) is **blocking
     (`must-fix`)** — **never** `advisory`
   - Changes that violate an explicit requirement in `AGENTS.md` or break an
     existing documented invariant
   - Missing required canonical doc updates (`docs/<domain>.md`, `docs/infrastructure.md`, `docs/secrets.md`)
2. **`test-verifier` (mandatory whenever any test is added or modified)** —
   enforce [`docs/testing.md`](../../docs/testing.md#behavior-driven-testing-policy)
   admission criteria on every added or modified test. **Blocking** on
   unjustified or prohibited tests (testing prose/Markdown, static config
   literals, raw implementation internals, or framework/dependency behavior).
   Delete, consolidate, or rewrite offending tests.
3. **`sdet` (on observable behavior changes)** — confirm behavioral tests
   cover the changed behavior adequately (zero new tests is valid when
   non-behavioral or already covered).
4. **`review-appsec` (conditional — ONLY when diff matches
   `lifecycle.security_trigger.value`)** — check the diff paths against
   `lifecycle.security_trigger.value` (via `lotan --repo <worktree> --json
   status | jq .lifecycle.security_trigger.value` or `python3
   .lotan/scripts/blast_radius.py`).
   When `security_trigger.value` is empty/absent or no diff path matches, record
   `appsec_triggered=false` and do **not** spawn `review-appsec` (fast no-op).
   When one or more paths match, record `appsec_triggered=true` and spawn
   `review-appsec` — **blocking (`must-fix`) ONLY on concrete exploitable flaws**
   (auth/authz bypass, injection, SSRF, path traversal, privilege escalation,
   raw secret echo/leak); defense-in-depth hardening is **advisory only**.

## Resolution and output

1. Fix all **blocking** findings on the branch now, re-run the lifecycle
   `test`, `format` and `lint` gates (`lotan --json status | jq
   .lifecycle.quality_gates.value`), and commit.
2. Output a concise report:
   - `Blocking`: fixed list (or `None — review passed.`)
   - `Advisory notes (for PR body)`: 0–5 concise bullets (`file:line` + note)
     or `None.`

</workflow>

<stop-conditions>

## Advisory-only signals (NEVER block, NEVER auto-file beads)

These hygiene signals and hypothetical edge cases are **advisory only**:

- Cyclomatic complexity (> 10), nesting depth (> 3), or large `match` blocks
- Single-call wrapper/abstraction candidates
- File length thresholds (`.rs` > 400 L, YAML/TOML > 250 L, proto > 300 L)
- Parameter count (> 5), boolean flags, minor naming/doc nits, or unlikely
  edge cases outside the change's contract

**Hard rules for advisory items:**
- **NEVER block** the review or PR on an advisory item.
- **NEVER classify** an omitted in-scope requirement, silently narrowed
  acceptance criterion, or unapproved deferral as advisory — those are always
  **blocking (`must-fix`)**.
- **NEVER auto-file beads** for advisory items or minor follow-ups.
- Put worthwhile ones as brief bullets under
  `## Advisory notes` in the PR body for the human reviewer.

</stop-conditions>
