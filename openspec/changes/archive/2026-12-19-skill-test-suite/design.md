# Design: Behavioral Skill Test Suite (`skill-test-suite`)

## 1. Payload Archive Exclusion & Workflow Frontmatter Forwarding

### 1.1 Excluding `evals/` and `tests/` from `payload.tar.gz` and `lotan verify`
- **`internal/payload/archive/archive.go`:**
  - Add exported helper `IsSkillTestPath(rel string) bool`: returns `true` when `rel` has prefix `.lotan/skills/` or `.lotan/workflows/` and its relative suffix splits into `parts` with `len(parts) >= 2 && (parts[1] == "evals" || parts[1] == "tests")`. This matches `.lotan/{skills,workflows}/<name>/{evals,tests}` and everything beneath them without affecting top-level `<name>.md` files or directories outside `.lotan/{skills,workflows}/`.
  - In `walkPayload` (`archive.go:292-297`): after the symlink/special-file refusal at line 289, skip directories when `path != abs && (skipDirs[d.Name()] || IsSkillTestPath(rel))` by returning `fs.SkipDir`. A symlink literally named `evals` or `tests` is still refused before this check.
  - In `checkPath` (`archive.go:191-199`): add `case IsSkillTestPath(p): return errors.New("path lies under an excluded skill test/eval directory")`, ensuring both `Build` and `Read` enforce the invariant just like `IsCoreFormula`.
- **`internal/install/verify.go`:**
  - In `unexpectedWalk.walk` (`verify.go:520`): change `if archive.IsSkippedDir(ent.Name())` to `if archive.IsSkippedDir(ent.Name()) || archive.IsSkillTestPath(root+"/"+r)` so `lotan verify` in `tehomio/lotan` (or any repo holding local skill evals/tests) never reports `.lotan/{skills,workflows}/<name>/{evals,tests}` as `Unexpected`.
- **`internal/skilleval/plan.go`:**
  - In `snapshotDir` (`plan.go:336`): change `if rel == "evals" && d.IsDir()` to `if (rel == "evals" || rel == "tests") && d.IsDir()` so neither `evals/` nor `tests/` ever leaks into a skill arm snapshot seen by the model.

### 1.2 Forwarding Workflow Source Frontmatter in `internal/adapters`
- **`.lotan/adapters/templates/workflow.md.tmpl`:** Replace the hardcoded `description: "Adapter for the canonical {{name}} workflow."` line with `description: {{description}}` and `{{metadata}}---` matching `skill.md.tmpl`.
- **`internal/adapters/yaml.go`:** In `renderOne` (`yaml.go:15`), invoke `r.skillTokens(mapping, kind, name, source, out)` for both `kind == "skills"` and `kind == "workflows"`.
- **`internal/adapters/skill.go`:** Generalize `skillTokens` to accept `kind` (`"skills"` or `"workflows"`):
  - Default `src` to `lotanCore + "/" + kind + "/" + name + ".md"`.
  - Fallback description when source has no frontmatter: `"Adapter for the canonical " + name + " " + singular + "."` (`"skill"` vs. `"workflow"`), preserving byte-identical output for workflows without frontmatter.
  - Forward `h.Description` (YAML-quoted) and `disable-model-invocation: true` (into `mapping["metadata"]`) for both skills and workflows.
  - Apply `skillLintPreamble` and relative-link pointer only when `kind == "skills" && slices.Contains(UserScopeSkills, name)`.

---

## 2. Offline Completeness Gate (`lotan skill test --require-evals`) & Tightening Overlay

### 2.1 `internal/skilltest` Completeness Contract
- **`internal/skilltest/test.go`:** Add `RequireEvals bool` to `Options`. When `false` (default), behavior, text, JSON, and exit codes are completely unchanged (preserving standalone/consumer repo compatibility).
- **`internal/skilltest/completeness.go` (new):** When `opts.RequireEvals` is `true`, evaluate every `s` in `lint.Skills`:
  1. **Presence:** If `skillstd.ValidateEvals` returns `skillstd.ErrNoEvals` (or the package directory does not exist), synthesize an `EvalsResult{Path: slashJoin(s.Package, skillstd.EvalsRel), Problems: []string{"missing required evals/evals.json"}}`.
  2. **Skill identity:** When `ev != nil && ev.Skill != s.Name`, append problem `fmt.Sprintf("evals skill %q does not match package skill %q", ev.Skill, s.Name)`.
  3. **Behavioral assertion non-emptiness:** Every `loaded` case MUST declare at least one concrete assertion (`outcome` with non-empty `contains`/`not_contains`/`regex`/`code_graders`, `process` with at least one constraint, or `rubric`). Empty shell cases fail with `"case %s (loaded) must declare at least one behavioral expectation (outcome, process, or rubric)"`.
  4. **Mode coverage (when `s.HasHeader`):**
     - **Advertised (`!s.Header.DisableModelInvocation`):** Requires `>= 1` `trigger`, `>= 1` `anti-trigger`, and `>= 1` `loaded` case. Missing modes append `"advertised skill %s requires at least one %s case"`.
     - **Hidden (`s.Header.DisableModelInvocation`):** Requires `>= 1` `loaded` case and `0` `trigger` cases (if any `trigger` case exists, append `"hidden skill %s (disable-model-invocation: true) must not declare trigger cases"`).
  5. **Router-delegation coverage (corpus mode `lint.Kind == "owned corpus"`):**
     - Derive each hidden skill `H`'s parent router(s) dynamically from the corpus: an advertised owned skill `R` is a parent router of hidden skill `H` if `strings.HasPrefix(H, R+"-")` (covers all 8 `lotan-supervisor-*` -> `lotan-supervisor`) OR `R`'s parsed body links directly to `./<H>.md` (covers all 12 `lotan-{skill,persona,context}-{create,audit,test,eval}` -> `lotan-{skill,persona,context}-author`). Standalone hidden skills with no parent router (currently `lotan-frontier-research-update`) require `loaded` coverage only.
     - For every `(H, R)` pair, verify `R`'s parsed `evals/evals.json` contains at least one `trigger` or `loaded` case whose `expect` (outcome `contains`/`regex`, code grader `id`/`command`, or rubric criterion `description`) references `H`. If absent, record problem `"router %s evals/evals.json has no delegation case covering hidden child %s"` on `R`'s `EvalsResult`.
- **`internal/skilltest/report.go` & `internal/cli/skill_cmd.go`:**
  - Keep schema `lotan.skill.test/v1` and exit codes `0` (passed), `1` (`exitLintFindings` — any audit error, evals/completeness problem, or script failure), `2` (`exitUsage` — usage/target/overlay error).
  - Add `--require-evals` bool flag to `runSkillTest` and document it in `skillUsage`.
  - Add additive `RequireEvals bool` (`json:"require_evals,omitempty"`) to `Report.JSON()` (omitted when false).

### 2.2 Repo Tightening Overlay & `mise run go:skills:lint`
- **`.agents/skill-standards.toml` (committed repo-local overlay, never bundled in `payload.tar.gz`):**
  - `schema_version = 1` (validates under `internal/skillstd/load.go` and `taplo`).
  - `[[overrides]]` promoting unlocked warning rules to `action = "error"` with explicit `reason`: `description-generic`, `anti-trigger-present`, `third-person-description`, `description-concise`, `sibling-vocabulary-collision`, `model-specific-hack`, `anchor-missing`, `resource-reachability`.
  - Leaves `body-concise` at `warning` (`.lotan/skills/lotan-scheduler.md` is 466 lines, within hard cap 500).
- **`.config/mise/conf.d/go.toml`:**
  - Add `"{{config_root}}/.agents/skill-standards.toml"` to `tasks."go:skills:lint".sources`.
  - Wire `"go run ./cmd/lotan skill test --require-evals {{config_root}}"` in `T9` once all 34 suites exist.

---

## 3. Corpus Model-Eval Runner (`lotan skill eval prepare|run|score`)

### 3.1 `prepare` Corpus Mode & Blast-Radius Selection
Single-skill `--skill` mode (`PrepareOptions`, `Prepare`, `PrepareResult`) remains completely unchanged.

- **New flags on `lotan skill eval prepare` (`internal/cli/skill_eval_cmd.go`):**
  - `--all`: select all owned skills and workflows under `--root`.
  - `--filter <glob>`: repeatable `path.Match` pattern(s) matching owned skill names (may be used alone or to narrow `--all`).
  - `--affected <git-ref>`: compute the Settled Decision #8 blast-radius set from `git diff --name-only <git-ref>` plus staged/untracked changes under `--root`:
    1. Every skill/workflow with changes under `.lotan/{skills,workflows}/<name>.md`, `.lotan/{skills,workflows}/<name>/**`, or `.agents/skills/<name>/**`.
    2. Parent router (`R`) whenever any of its hidden sub-skills (`H`) is in the set (same dynamic parent-router derivation as Section 2.1).
    3. All advertised skills whenever any advertised skill's parsed `skillmeta.Header` (`Name`, `Description`, `DisableModelInvocation`) differs from `<git-ref>`, or when `.lotan/adapters/templates/{skill,workflow}.md.tmpl` changed.
  - `--root <dir>`: repository source root for corpus discovery (default `"."`, cwd-relative, consistent with all `lotan skill` commands).
- **Validation & refusals (exit 2, `ErrRefused`, nothing created):**
  - `--skill` combined with any of `--all`, `--filter`, `--affected`.
  - `--baseline` or `--cases` combined with corpus mode.
  - None of `--skill`, `--all`, `--filter`, `--affected` supplied.
  - Malformed `--filter` glob, 0 matched skills, invalid git ref, or any selected skill missing or failing `skillstd.ValidateEvals`.
- **Automatic sibling catalog for advertised skills:**
  - When preparing an advertised skill in corpus mode without an explicit `--catalog`, `PrepareSuite` populates its `Catalog` with all other advertised owned skills from `.lotan/{skills,workflows}/` (excluding hidden `disable-model-invocation: true` skills and the candidate itself). Hidden skills get an empty catalog unless `--catalog` is explicitly passed.
- **Suite plan directory layout (default `.lotan/eval-runs/suite-<YYYYMMDDTHHMMSSZ>-<rand>`, mode `0700`):**
  ```text
  <plan-dir>/
    suite.json                 # schema: "lotan.skill.eval.suite/v1"
    skills/
      <skill-name>/            # standard single-skill plan directory
        plan.json              # schema: "lotan.skill.eval.plan/v1"
        inputs/...
        private/
          mapping.json
          arms/...
          catalog/...
        records/...            # created by eval run
        judgments/...          # created by eval run
  ```
  `suite.json` (`SuitePlan`) records `schema`, `mode` (`"all"|"filter"|"affected"`), `filter` (omitempty), `affected_ref` (omitempty), `repeats`, `skills` (`[]SuiteSkillEntry{Name, Kind, Dir, Advertised, Cases, Trials, PlanSHA256}`), `total_cases`, and `total_trials`.

### 3.2 `run` Parallel Execution & Fail-Closed `--max-cost-usd`
- **Auto-detection:** `lotan skill eval run --plan <dir>` inspects `<dir>/suite.json` vs. `<dir>/plan.json` (refusing if neither or both exist). `--approve-model-run` is checked FIRST (exit 2 before reading any plan or launching anything).
- **New flags on `lotan skill eval run` (supported for both single-skill and suite plans):**
  - `--parallel N` (int, default `1`): worker concurrency passed to `evalcore.RunParallel`; values `< 1` or `> evalcore.MaxParallelWorkers` (`8`) exit `2`.
  - `--max-cost-usd F` (float64, default `0` = uncapped): cumulative USD spend cap across all trials and rubric judgments in the run; negative, NaN, or Inf values exit `2`.
- **Cost accounting (`internal/evalcore/types.go`, `transcript.go`, `judge.go`, `internal/skilleval/cost.go`):**
  - Add additive `CostUSD float64` (`json:"cost_usd,omitempty"`) to `evalcore.Usage` (parsed from Pi `message_end` `usage.cost.total`, or sum of `usage.cost.{input,output,cacheRead,cacheWrite}` when `total == 0`) and additive `Usage *Usage` (`json:"usage,omitempty"`) to `evalcore.Judgment`.
  - Load `pricing.LoadPricesWithOverrides` (user `~/.lotan/prices.toml` + embedded `prices.toml`, injectable via `RunOptions.Prices` in tests).
  - For each completed trial or judgment, compute cost via `pricing.PriceTable.Cost(provider, model, tokens)` first (passing a non-nil pointer to `0` for `TokenCounts.Reasoning`, and trying both full `provider/model` and bare model IDs using Pi's `message_end` `provider`/`model` when `--model` is empty), falling back to `Usage.CostUSD` when `> 0`.
  - **Fail-closed invariant:** When `opts.MaxCostUSD > 0`, if a completed call reports `TotalTokens > 0` yet neither the price table nor Pi transcript yields a known USD cost, treat pricing as unavailable, cancel remaining work (`BudgetExceeded = true`), and report the unpriced model clearly — `--max-cost-usd` never silently runs uncapped.
  - **Cap enforcement:** Inside `evalcore.RunParallel`'s serialized `onDone` callback (and between rubric judgments), add the call's cost to `spentUSD`; once `spentUSD >= opts.MaxCostUSD`, set `BudgetExceeded = true` and call `runCancel()`. In-flight workers finish cleanly; unstarted trials are never written to `records/` (so `score` reports them `missing` -> `run-more`, never a pass).
- **Output & exit codes:**
  - Single-skill `RunSummary` adds `cost_usd` (`omitempty`) and `budget_exceeded` (`omitempty`).
  - Suite `SuiteRunSummary` carries `schema: "lotan.skill.eval.suite.run/v1"`, `skills`, `trials`, `invalid`, `judged`, `judge_invalid`, `cost_usd`, `max_cost_usd`, `budget_exceeded`, `per_skill`.
  - Exit `0` when `Invalid == 0 && JudgeInvalid == 0 && !BudgetExceeded`; exit `1` (`exitLintFindings`) when `Invalid > 0 || JudgeInvalid > 0 || BudgetExceeded`; exit `2` on usage/refusal/tamper/missing-approval.

### 3.3 `score` Aggregate Suite Report
- **Auto-detection:** `lotan skill eval score --plan <dir>` dispatches to `Score` (single-skill, unchanged exit semantics) when `plan.json` exists, or `ScoreSuite` when `suite.json` exists.
- **`ScoreSuite` (`internal/skilleval/suite.go`):**
  - Verifies every `SuiteSkillEntry.PlanSHA256` against `skills/<name>/plan.json` (tampered manifest or child plan -> `ErrRefused`, exit 2).
  - Scores each child via existing blind `Score(childDir)`.
  - Per-skill pass rule (`SuiteSkillScore.Passed`): `rep.Invalid == 0 && rep.Missing == 0 && rep.Arms[ArmWithSkill].PassRate == 1.0 && rep.Verdict != VerdictReject`.
  - Aggregate `SuiteScoreReport` (`schema: "lotan.skill.eval.suite.score/v1"`): `passed` (`true` iff every skill passed), `skills`, `passed_skills`, `failed_skills`, `trials`, `invalid`, `missing`, `results` (`[]SuiteSkillScore` sorted by skill name, embedding each skill's full `ScoreReport` summary + `passed` + failing case IDs).
  - Exit `0` iff `Passed == true`; exit `1` (`exitLintFindings`) on any failed skill, invalid trial, or missing trial; exit `2` on tamper/refusal.

### 3.4 Mocked CLI Shims in `evalcore.PiRunner`
- **`internal/evalcore/runner_pi.go` (`newScratch`) & `internal/evalcore/graders.go` (`runGraders`):**
  - After `copyFixtures(s.work, spec.Fixtures)`, inspect `spec.Fixtures` in order: for each fixture whose cleaned slash path is `"bin"` or ends in `"/bin"` and whose copied destination under `s.work` is a directory, refuse if it contains a `pi` executable (prevents runner hijack), and prepend that directory to `PATH` in `s.trialEnv` (for the trial `pi` subprocess ONLY).
  - Keep original host `PATH` in `s.env` used by `runGraders` (`graders.go`), so mock shims never shadow `sh`, `python3`, or `jq` used by code graders.
  - Because `snapshotInput` (`skilleval/plan.go:583`) confines fixtures inside the skill package via `os.Root` and preserves executable bits (`0o700`), mocked CLI shims (`gh`, `bd`, `lotan`, `vault`, `git`, `df`, `curl`, `hc`, `mise`) work out of the box with zero prompt hacks.

---

## 4. Behavioral Test Suite Architecture (34/34 Skills)

### 4.1 Behavior-Driven Suite Pattern (per `docs/testing.md`)
Each skill package at `.lotan/{skills,workflows}/<name>/` contains:
- `evals/evals.json` (`schema_version: 1`, `skill: "<name>"`):
  - **Advertised skills (13):**
    - `trigger` cases (1–2): realistic cold user prompts matching the skill's domain, evaluated against the full 12-sibling advertised catalog; asserts `skill_read: true` (implicit) + behavioral outcome/process assertions.
    - `anti-trigger` cases (1–2): realistic near-neighbor distractor prompts targeting the skill's exclusion clause (e.g., `lotan-drain` vs. `lotan-drain-status`; `lotan-skill-author` vs. `lotan-persona-author` vs. `lotan-context-author`; `lotan-build` vs. `lotan-research` vs. `lotan-deploy`); asserts `skill_read: false`.
    - `loaded` cases (3–6+ per skill): explicit coverage of every advertised workflow branch, positive path, negative/guardrail refusal, and stop-condition.
  - **Hidden skills (21):**
    - `loaded` cases (3–5+ per skill): positive path, workflow branches, negative/guardrail refusals, and stop-conditions; zero `trigger` cases.
    - **Router-delegation cases** live in the parent router's `evals/evals.json` (`lotan-skill-author` covers all 4 `lotan-skill-*`; `lotan-persona-author` covers all 4 `lotan-persona-*`; `lotan-context-author` covers all 4 `lotan-context-*`; `lotan-supervisor` covers all 8 `lotan-supervisor-*` active-load and inactive-skip paths).
- `evals/fixtures/<scenario>/bin/<tool>` (where external tools are used): executable POSIX `sh` shims that log every invocation (`{"tool":"...","argv":[...],"cwd":"..."}`) to `.shim-calls.jsonl` in the trial working directory and emit deterministic canned JSON/stdout/stderr/exit codes.
- `evals/graders/<name>.py` (std-lib Python 3, zero external deps): deterministic code graders inspecting `EVAL_FINAL_TEXT_FILE`, `EVAL_TRAJECTORY_FILE`, `.shim-calls.jsonl`, and workspace files to assert exact command contracts and forbidden-action guardrails.
- `tests/test_graders.py` (or `tests/test_*.sh`, shellcheck-clean): deterministic offline contract tests executed by `lotan skill test` in CI that exercise every code grader and mock CLI shim against synthetic positive and negative inputs (confirming graders exit 0 on conforming behavior and exit non-zero on each guardrail violation). **No test asserts Markdown prose or file existence (`docs/testing.md`).**

### 4.2 Complete 34-Skill Coverage Matrix & Parallel Package Mapping

| Package | Skills (count) | Mode & Key Behavioral Contracts Covered |
|---|---|---|
| **T5: Lifecycle & Research Standards** (16) | **Advertised routers (3):** `lotan-skill-author`, `lotan-persona-author`, `lotan-context-author`<br>**Hidden siblings (12):** `lotan-skill-{create,audit,test,eval}`, `lotan-persona-{create,audit,test,eval}`, `lotan-context-{create,audit,test,eval}`<br>**Hidden standalone (1):** `lotan-frontier-research-update` | Placement gate (redirect one-line rule to `AGENTS.md`, refuse wrong surface), exact 1-sibling delegation for all 12 children, never edit generated wrappers, exit-2 verbatim stop, no lint-only exemption & mandatory blast-radius `skill eval` + stop/block on missing creds/budget, `--approve-model-run` refusal, invalid/missing -> `run-more`, tie-with-cost -> `reject`, two-stage promotion & primary-source requirement in `frontier-research-update`. Shims: `lotan`, `mise`. |
| **T6: Supervisor Core & Plugins** (9) | **Advertised router (1):** `lotan-supervisor`<br>**Hidden plugins (8):** `lotan-supervisor-{alerts,closeout,deploy,host-hygiene,renovate,self-release,unblock,vault}` | Multi-instance explicit `--repo` targeting, `plugins --json` gate (`active: true` loads each of 8 plugins; `active: false` skips), soft refresh on digest change, `<untrusted-flow-data>` injection refusal, `severity: approval` human escalation, `dedup_key` repeat escalation, 1-reset branch cap, no auto-filing bug beads; per-plugin guardrails: alerts watermark/dedup/no `needs-human` drain, closeout single-flight/terminal-gate/no blind `release-failed` retry, deploy background-only/no inline/secrets escalation, host-hygiene `prune_percent`/`min_age_minutes`/no symlink escape, renovate fail-safe major classification/no `renovate.json` edit/attempt caps, self-release `RELEASE_HOLD` halt/approval gate/re-exec check, unblock caps/no killing pending-question pane/flow check, vault never print token/1-attempt login cap. Shims: `lotan`, `gh`, `bd`, `git`, `vault`, `df`, `curl`, `hc`. |
| **T7: SDLC Workflows & Review** (5) | **Advertised (5):** `lotan-build` (`.lotan/workflows/`), `lotan-research`, `lotan-deploy`, `lotan-pull-request`, `lotan-hygiene-review` | `lotan-build`: deploy-label redirect to `lotan-deploy`, `needs-spec` stop, Direct vs. Full lane triage triggers, engineer ladder tiering, `merged-pr`/`ready-pr`/`draft-pr`/`commit` terminal gates, single-fork `lotan ask`, skill-edit eval gate, final scheduler verb. `lotan-research`: tiered architect rule, `handoff` modes (`planning-pr` auto-drain default + opt-out vs. `branch`/`local-copy`), approval gate before publish. `lotan-deploy`: 3-step prepare/single-approve/execute-verify, declined release (`--status open`), failed release (`--status blocked`). `lotan-pull-request`: clean-tree/ahead preflight stop, existing open PR stop, Conventional Commit title, `ready-pr` metadata. `lotan-hygiene-review`: multi-pass read-only review, `test-verifier` admission gate, no auto-filing advisory beads. Shims: `lotan`, `bd`, `gh`, `git`, `python3`. |
| **T8: Scheduler, Drain & CI Operator** (4) | **Advertised (4):** `lotan-scheduler`, `lotan-drain`, `lotan-drain-status`, `lotan-ci-status` | `lotan-scheduler`: never edit code/merge/close beads, never lower guardrails or add drains unasked, fresh `lotan status` checkpoint after closed bead, reset supervisor does not start a second loop, verbatim tick errors. `lotan-drain`: epic vs. single-bead drain, `--if-absent` idempotent add, `--max-priority` refused on single bead, single-bead `no-auto` waiver, forbidding manual `auto` label edits or journal edits, `drain remove`. `lotan-drain-status`: delegates exclusively to `lotan drain status` (never recomputes counts from `bd`), reports active closeout (`done: false`). `lotan-ci-status`: local head-SHA filtering (`gh run list -L 400 --json databaseId,headSha,name,status,conclusion --jq '.[]|select(.headSha=="<sha>")'` plus `gh api repos/{owner}/{repo}/commits/<sha>/status`, never `--branch`, `--commit`/API `head_sha`, or `gh pr checks`), HTTP 403 / 404 `Branch not protected` nonblocking vs. other 404/malformed/pending blocking, 45m timeout exhaustion. Shims: `lotan`, `bd`, `gh`, `git`. |

---

## 5. Mandatory Agent Rule, Standing Approval & Build Review Gate

1. **`AGENTS.md` (adds 1 concise bullet, ~3 lines / ~280 bytes; total ~50 lines / ~3.8 KB, well within 80-line target & 8,192-byte / 24,576-byte budgets):**
   - Under `## Conventions & Testing Policy`: state that any edit under `.lotan/{skills,workflows}/` carries pre-authorized standing approval to run `lotan skill eval prepare --affected origin/main` → `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10` → `lotan skill eval score --plan <dir> --json` (covering edited skills, parent routers for hidden sub-skills, and all advertised skills on frontmatter/description changes). All tests must pass before merge (no lint-only exemption); if credentials or budget are unavailable, stop and block rather than skipping; attach the passing score report to the PR/bead.
2. **`.lotan/skills/lotan-skill-author.md`, `lotan-skill-eval.md`, `lotan-skill-test.md`:**
   - Remove the "Lint-only is enough" clause in `lotan-skill-eval.md`.
   - Document corpus mode (`--all`, `--filter`, `--affected`), `--parallel`, `--max-cost-usd`, standing approval under cost cap, stop/block on unavailable credentials/budget, and `--require-evals` in `lotan-skill-test.md`.
3. **`.lotan/workflows/lotan-build.md`, `.beads/formulas/lotan-build.formula.toml`, `.beads/formulas/lotan-build-direct.formula.toml`, `.beads/formulas/mol-lotan-build-package-arm.formula.toml`:**
   - Require `implement` (direct) / per-package `implement` & `verify` (`mol-lotan-build-package-arm.formula.toml`, full) to run the blast-radius `lotan skill eval` flow and record the passing `lotan.skill.eval.suite.score/v1` summary in step notes.
   - Require `review-gate` / `review-verify` to block if a diff touches `.lotan/{skills,workflows}/` without an attached passing blast-radius `lotan skill eval score` report (0 invalid, 0 missing, `passed: true`).
   - Require `pr` step body to include the passing score report summary when skills/workflows are touched.

---

## 6. Failure Modes, Edge Cases & Testing Strategy

### 6.1 Failure Modes & Mitigations
- **Unpriced model under `--max-cost-usd`:** Fail closed on the first non-zero-token trial whose USD cost cannot be resolved from `pricing.PriceTable` or Pi transcript; mark `budget_exceeded: true` and exit `1`.
- **Budget exhausted mid-suite:** Cancel context immediately inside serialized `onDone`; unstarted trials have no `records/<id>.json` -> `eval score` marks them `missing` and `passed: false` (exit `1`), preventing partial runs from masquerading as passes.
- **Fixture `bin/` safety:** Refusing `bin/pi` and keeping original host `PATH` for code graders prevents runner hijack or grader interference; `os.Root` + symlink refusal in `snapshotInput` confines fixtures to the package.
- **Symlinked `evals/` or `tests/`:** `archive.walkPayload` checks symlink bits before `IsSkillTestPath`, so symlinks are still refused loudly.
- **Sibling trigger collisions after legacy frontmatter repair:** Repairing 10 descriptions simultaneously can create accidental lexical overlap; `.agents/skill-standards.toml` promotes `sibling-vocabulary-collision` (`Jaccard >= 0.55`) to `error` offline, and `T9` runs cold-trigger trials across the full 13-skill catalog online.
- **Shellcheck on `.lotan/**/*.sh`:** `mise run repo:lint` runs `shellcheck` over `.lotan/*.sh` (recursive in git pathspec); all `.sh` files under `.lotan/{skills,workflows}/` must be shellcheck-clean (and Python std-lib scripts avoid shell quoting pitfalls for graders/tests).

### 6.2 Testing Strategy (per `docs/testing.md`)
- **Go unit/integration tests (synthetic temp dirs, zero prose/inventory assertions):**
  - `internal/payload/archive/archive_test.go`: `Collect` skips `.lotan/{skills,workflows}/<name>/{evals,tests}` while bundling `references/` and `.md` sources; `Build`/`Read` refuse excluded paths; symlink named `evals` still refused.
  - `internal/install/verify_test.go`: `Verify` ignores `.lotan/{skills,workflows}/<name>/{evals,tests}` while still reporting stray files elsewhere under `.lotan/skills/`.
  - `internal/adapters/skill_test.go`: workflow source with frontmatter forwards `description` and `disable-model-invocation: true`; workflow without frontmatter keeps legacy generic fallback.
  - `internal/skilltest/test_test.go` & `internal/cli/skill_cmd_test.go`: `--require-evals` fails missing evals, skill mismatch, missing `trigger`/`anti-trigger`/`loaded`, `trigger` on hidden skill, empty `loaded` expect, and missing parent-router delegation; default (without `--require-evals`) preserves exact existing behavior.
  - `internal/evalcore/evalcore_test.go`: fixture `bin/` prepended to trial `PATH` only (not grader `PATH`), `bin/pi` refused, `Usage.CostUSD` parsed from Pi JSONL, `Judgment.Usage` recorded.
  - `internal/skilleval/suite_test.go` & `internal/cli/skill_cmd_test.go`: corpus `PrepareSuite` (`--all`, `--filter`, `--affected` including hidden->router and description->all-advertised blast radius, automatic advertised sibling catalog, mutual-exclusion refusals), `RunSuite` (`--approve-model-run` refusal, `--parallel` concurrency bound, `--max-cost-usd` cap cancellation & fail-closed unpriced model), `ScoreSuite` (tamper refusal, aggregate pass/fail exit codes).
- **Offline skill contract tests (`tests/test_*`):** Executed by `lotan skill test --require-evals` in CI; validate grader and mock-shim behavior against positive/negative synthetic inputs.
- **Model-invoking end-to-end verification (`T9`):** Full 34/34 corpus run via `lotan skill eval prepare --all` → `run --approve-model-run --parallel 4 --max-cost-usd 15` → `score --json`, proving 34/34 skills pass.
