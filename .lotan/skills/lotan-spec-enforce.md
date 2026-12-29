---
name: lotan-spec-enforce
description: Configure and run bidirectional spec-to-test traceability enforcement in Lotan-managed or standalone non-Lotan repositories, binding tests truthfully or justifying waivers under allowed categories. Invoke through lotan-spec-author; not for authoring specs or rubric audits.
disable-model-invocation: true
---

<when-to-use>

[`lotan-spec-author`](./lotan-spec-author.md) routed a request to wire up,
troubleshoot or run bidirectional spec-to-test traceability in either a
Lotan-managed or standalone non-Lotan repository.

</when-to-use>

<workflow>

1. **Select the enforcement mode:**
   - **Lotan-managed repo (`lotan` on `PATH`):** configure `[spec_tests]`
     (`enabled = true`, `spec_glob`, `test_globs`, `waiver_file`, optional
     `check_command` or `run_command`) in `.agents/lifecycle.toml` (or the
     user-local repo overlay for stealth repos), or pass standalone flags
     (`--spec-glob`, repeatable `--test-glob`, `--waiver-file`). Run
     `[spec_tests].check_command` when set, else `lotan spec check --diff-base
     origin/<base>` (add `--all` or `--require-every-spec` for full coverage).
   - **Standalone / stealth / non-Lotan repo:** scaffold the zero-dependency
     Python 3.11+ checker and config with `lotan spec export-checker
     --init-config` (writes `scripts/spec_check.py` and
     `openspec/spec-check.toml` and prints a copy-paste CI snippet without
     editing `.github/`; pass `--force` only to overwrite intentionally, and
     `lotan spec export-checker --check` to detect script drift). Run `python3
     scripts/spec_check.py --diff-base origin/<base>` (or `--all`).
2. **Bind tests truthfully:** attach `@spec-ref: <spec-file>#<Requirement Title>`
   comments (or Go `itest.Register` `SpecRefs`) only to behavioral tests that
   genuinely exercise the requirement's observable contract and fail if it
   breaks. On modified specs whose existing bound tests remain valid, stamp
   `@spec-drift-reviewed: <change-or-pr>`.
3. **Justify waivers strictly:** add a `[[waiver]]` entry in `waiver_file` (or
   inline `@spec-waiver:`) only when automated testing in this repo is genuinely
   infeasible, starting every reason with an allowed `waiver_categories` token
   from `lotan spec standards` (for example `external-repo:`, `ci-workflow:`,
   `infra-or-deploy:`, `non-runtime-doc:`, `meta-or-migration:`). Never waive
   testable runtime behavior or leave a reason blank.
4. **Verify exit 0:** re-run the active checker (`--json` emits
   `lotan.spec.check/v1`) until exit 0 with zero `dangling-ref`,
   `uncovered-requirement`, `duplicate-requirement`, `spec-drift` or
   `invalid-waiver` findings.

</workflow>

<stop-conditions>

- `lotan spec export-checker` refuses to overwrite an existing file or rejects
  a path outside the repo (exit 2): report stderr verbatim and stop; never
  overwrite without explicit intent.
- An uncovered requirement is testable runtime behavior with no valid waiver
  category: write or request a real behavioral test instead of fabricating a
  waiver or hollow assertion.
- The checker exits 2 (bad config, invalid glob or git error): report stderr
  verbatim and stop.

</stop-conditions>
