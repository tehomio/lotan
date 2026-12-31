---
name: lotan-spec-audit
description: Audit canonical OpenSpec specifications against the versioned spec standards and grade all six rubric criteria, using lotan spec audit or the standalone scripts/spec_check.py fallback. Invoke through lotan-spec-author; not for authoring new specs or setting up traceability checks.
disable-model-invocation: true
---

<when-to-use>

[`lotan-spec-author`](./lotan-spec-author.md) routed a specification review, or
changes under `openspec/specs/` need a deterministic standards verdict and
rubric check before merge.

</when-to-use>

<workflow>

1. **Run the audit:** when `lotan` is on `PATH`, run `lotan spec audit --rubric
   --json <path>` (a repository root or one `spec.md`; add `--standards <file>`,
   `--spec-glob <glob>` or `--waiver-file <path>` when needed). When `lotan` is
   absent, run `python3 scripts/spec_check.py --lint-only --json` (adding
   `--strict-warnings` to treat advisory warnings as errors). Exit 0 is clean or
   warnings only, 1 error findings, 2 usage or a refused overlay.
2. **Resolve machine findings:** fix every **error** (`sections-required`,
   `requirement-title-unique`, `scenario-required`, `links-valid`, `path-leak`,
   `secret-leak`, `path-kebab-case`, plus any rule promoted by
   `.agents/spec-standards.toml`) at its source and re-run. For **warnings**
   (`rfc2119-keyword`, `scenario-markers-bold`, `requirement-length`,
   `spec-monolith-size`, `taxonomy-depth`, `taxonomy-leaf-only`, `readme-bloat`,
   `waiver-category`), fix each or record why it stays. An overlay may tighten
   limits or promote/suppress unlocked warnings, never relax a locked error.
3. **Grade all six rubric criteria** pass, concern or fail with a one-line
   reason citing concrete spec text: `ears-clarity`, `requirement-atomicity`,
   `contract-not-implementation`, `scenario-completeness`, `domain-cohesion` and
   `truthful-test-binding`.
4. **Report** the exit status, summary counts (`specs_total`,
   `requirements_total`, `scenarios_total`, `errors`, `warnings`), unfixed
   warnings and all six rubric grades.

</workflow>

<stop-conditions>

- Exit 2 (usage error, invalid path or refused overlay): report stderr verbatim
  and stop; never grade by hand instead.
- Neither `lotan` nor `scripts/spec_check.py` is available: report the missing
  checker and stop.
- The same error survives two edits: stop and report the rule and text.

</stop-conditions>
