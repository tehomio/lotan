# Tasks: Session Handoff Skill (`lotan-session-handoff`)

## Dependency Graph

- **Wave 1 (parallel, 100% file-disjoint):**
  - `T1` (`[disk] handoff_archive_max_days`, `internal/disk/handoff.go`, telemetry `handoff_archive` category, `lotan config` projection, and `IT-THR-05` update)
  - `T2` (deterministic bead-close handoff cleanup in `.lotan/scripts/bead_tracker.py` + Go subprocess tests)
  - `T3` (user-only skill infrastructure across `internal/adapters`, `internal/install`, `internal/skilllint`, `internal/skillaudit`, and Pi `.lotan/harness/lotan/src/skill-discovery.ts`)
- **Wave 2 (depends on `T3`; runs in parallel with `T1` and `T2`):**
  - `T4` (author `.lotan/skills/lotan-session-handoff.md`, `references/template.md`, behavioral `evals/` + offline `tests/`, register `SessionHandoffSkill` in `adapters.UserScopeSkills`, and run standing-approval `lotan skill eval` — depends on `T3` so `go:adapters:check`, `go:skills:lint`, `go:context:lint`, and `verify` handle user-only skills cleanly without any repo `.agents/skills/` wrapper)
- **Wave 3 (depends on `T1`, `T2`, `T4`):**
  - `T5` (consolidation, docs sync, `## OpenSpec archive`, and full repository verification)

## Task List

- [ ] 1.1 **T1: Add local-only `[disk] handoff_archive_max_days`, `internal/disk/handoff.go`, telemetry category, and `IT-THR-05` coverage** (`persona:mid-engineer`, `needs: []`)
  - **Files:** `internal/config/disk.go`, `internal/config/disk_test.go`, `internal/cli/config_cmd.go`, `internal/cli/testdata/golden/TestConfigGolden/synthesised-layer.golden`, `internal/cli/testdata/golden/TestConfigGolden/telemetry-from-environment-layer.golden`, `internal/cli/testdata/golden/TestConfigGolden/telemetry-routing-and-disabled.golden`, `internal/cli/testdata/golden/TestConfigGolden/worker-command-from-environment.golden`, `internal/disk/cache.go`, `internal/disk/handoff.go`, `internal/disk/handoff_test.go`, `internal/disk/manager.go`, `internal/disk/manager_test.go`, `internal/sessiontrace/disk_metrics.go`, `internal/sessiontrace/disk_metrics_test.go`, `internal/itest/seam_throttle_test.go`
  - **Summary:**
    - Add `HandoffArchiveMaxDays int \`toml:"handoff_archive_max_days"\`` to `config.Disk` (default `30`; `0` disables; `< 0` refused naming `disk.handoff_archive_max_days`; stays excluded from `committableKeys` so committed `.agents/lotan.toml` refuses it before decode with exit `2`). Add matching JSON field to `configDiskDocument` in `internal/cli/config_cmd.go` and update the 4 `TestConfigGolden` golden files.
    - Add `CategoryHandoffArchive = "handoff_archive"` to `internal/disk/cache.go` and allow `"handoff_archive"` in `validDiskCategory` (`internal/sessiontrace/disk_metrics.go`).
    - Implement `InspectHandoffArchive` and `PruneHandoffArchive` in `internal/disk/handoff.go`, scanning strictly regular `.md` files inside `<handoffsDir>/<project>/archive/`, refusing symlinks and traversal via `os.Lstat` + resolved-root containment, never touching active unarchived handoff files under `<handoffsDir>/<project>/` or non-`.md` files. Wire optional `HandoffsDir` override + default `~/.lotan/handoffs` into `Manager.Inspect` and `Manager.executeReclaimOrder` (`internal/disk/manager.go`).
    - Add unit tests in `internal/config/disk_test.go`, `internal/disk/handoff_test.go`, `internal/disk/manager_test.go`, and `internal/sessiontrace/disk_metrics_test.go`.
    - Update `IT-THR-05` (`internal/itest/seam_throttle_test.go`) to seed `~/.lotan/handoffs/proj/` with an aged archived `.md` file, an aged active `.md` file, and a symlink inside `archive/`, verifying `lotan disk --json`, `lotan disk gc --json`, and `lotan disk gc --apply --json` end-to-end.
  - **Acceptance criteria:**
    - `mise run go:generate && go test -count=1 ./internal/config/... ./internal/disk/... ./internal/sessiontrace/... ./internal/cli/...` passes.
    - `mise run go:it:audit && go test -tags=integration -race -run TestITThrDiskInspectAndReclaim ./internal/itest/...` passes.
    - `mise run go:lint` passes with zero issues.

- [ ] 1.2 **T2: Add deterministic, non-fatal bead-close handoff cleanup in `.lotan/scripts/bead_tracker.py`** (`persona:mid-engineer`, `needs: []`)
  - **Files:** `.lotan/scripts/bead_tracker.py`, `internal/tracker/bead_tracker_script_test.go`
  - **Summary:**
    - Implement `_read_frontmatter_bead(path)` (stdlib Python only, no PyYAML; `os.open` with `O_NOFOLLOW`, bounded 8 KiB read, parses `---` YAML frontmatter scalar `bead:` handling unquoted, single-quoted, and double-quoted values) and `_cleanup_bead_handoffs(bead)` in `.lotan/scripts/bead_tracker.py`.
    - Scan strictly `<HOME>/.lotan/handoffs/<project>/` (active) and `<HOME>/.lotan/handoffs/<project>/archive/` (archived) for regular `.md` files (`follow_symlinks=False` + realpath containment under `~/.lotan/handoffs/`); delete files whose frontmatter `bead:` matches `bead` by exact string equality. Refuse symlinks on `.lotan`, `handoffs`, project dirs, `archive` dirs, and leaf files without touching targets.
    - Call `_cleanup_bead_handoffs(bead)` from `close(...)` inside a non-fatal `try/except` after close+replication; attach `"handoffs_removed"` and/or `"handoff_cleanup_errors"` (scrubbed) to the returned JSON only when non-empty, never changing `close`'s exit code.
    - Add subprocess behavioral tests in `internal/tracker/bead_tracker_script_test.go` covering active + archived deletion, quoted/unquoted frontmatter, exact ID matching (prefix IDs preserved), non-frontmatter/non-`.md` preservation, symlink/traversal refusal, and non-fatal behavior on errors.
  - **Acceptance criteria:**
    - `python3 -m py_compile .lotan/scripts/bead_tracker.py` exits `0`.
    - `go test -count=1 ./internal/tracker/...` passes including all new bead-close handoff cleanup cases.
    - `mise run repo:lint` passes.

- [ ] 1.3 **T3: Implement user-only skill support across adapters, install/verify, skill lint/audit, and Pi `skill-discovery.ts`** (`persona:mid-engineer`, `needs: []`)
  - **Files:** `internal/adapters/skill.go`, `internal/adapters/render.go`, `internal/adapters/skill_test.go`, `internal/install/scope.go`, `internal/install/verify.go`, `internal/install/expected_test.go`, `internal/install/verify_test.go`, `internal/skilllint/owned.go`, `internal/skilllint/lint_test.go`, `internal/skillaudit/checks.go`, `internal/skillaudit/audit_test.go`, `.lotan/harness/lotan/src/skill-discovery.ts`, `.lotan/harness/lotan/test/skill-discovery.test.ts`
  - **Summary:**
    - In `internal/adapters/skill.go` and `render.go`: add `SessionHandoffSkill = "lotan-session-handoff"`, `UserOnlySkills = []string{SessionHandoffSkill}`, `IsUserOnlySkill`, and `IsUserOnlySkillPath`; skip `IsUserOnlySkill` in `discover` for `kind == "skills"` so repo/stealth renders never emit repo wrappers for user-only skills; keep `relLink` for all `UserScopeSkills` while gating `skillLintPreamble` on `!IsUserOnlySkill(name)`; generalize `RenderUserGeminiSupervisorSkills` to `RenderUserGeminiSkills` rendering supervisor skills plus `UserOnlySkills` at `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` with `` `~/.lotan/skills/<name>.md` `` pointer. (Leave `SessionHandoffSkill` out of `UserScopeSkills` until `T4` adds `.lotan/skills/lotan-session-handoff.md` so `TestUserScopeInstalledLifecycleWrappersLintClean` stays green in `T3`.)
    - In `internal/install/scope.go` and `verify.go`: call `adapters.RenderUserGeminiSkills(es)` in `ScopeUser`; exclude `adapters.IsUserOnlySkillPath(e.Path)` from `ScopeRepo` expected entries; in `Verify(ScopeRepo)`, skip `adapters.IsUserOnlySkillPath` under `unexpectedUnder` only when `IsPayloadSource(t.Root)` is true (while flagging strays in consumer repos).
    - In `internal/skilllint/owned.go` and `internal/skillaudit/checks.go`: allow user-only sources (`p.kind == "skills" && adapters.IsUserOnlySkill(p.name) && p.wrapper == ""`) to lint and audit directly from `.lotan/skills/<name>.md` frontmatter without requiring `.agents/skills/<name>/SKILL.md`, include them in `OwnedAdvertised` fallback for sibling Jaccard checks, and guard `advertisedPath` on `s.Wrapper != ""`.
    - In `.lotan/harness/lotan/src/skill-discovery.ts`: export `SESSION_HANDOFF_SKILL` and `USER_ONLY_SKILLS`, append `SESSION_HANDOFF_SKILL` to `LIFECYCLE_SKILLS`, add `hasSkillWrapperInAncestors`, and offer `USER_ONLY_SKILLS` even when `inRepoScope(cwd, home)` is true unless shadowed by `<ancestor>/.agents/skills/<name>/SKILL.md` or `~/.agents/skills/<name>/SKILL.md`.
    - Add unit tests across `skill_test.go`, `expected_test.go`, `verify_test.go`, `lint_test.go`, `audit_test.go`, and `skill-discovery.test.ts`.
  - **Acceptance criteria:**
    - `mise run go:generate && mise run go:adapters:check && mise run harness-telemetry:test` pass.
    - `go test -count=1 ./internal/adapters/... ./internal/install/... ./internal/skilllint/... ./internal/skillaudit/... ./internal/cli/...` passes.
    - `mise run go:skills:lint && mise run go:context:lint && mise run go:lint` pass.

- [ ] 1.4 **T4: Author user-only `lotan-session-handoff` skill, reference template, behavioral evals, wire `UserScopeSkills`, and run standing-approval `lotan skill eval`** (`persona:mid-engineer`, `needs: [T3]`)
  - **Files:** `.lotan/skills/lotan-session-handoff.md`, `.lotan/skills/lotan-session-handoff/references/template.md`, `.lotan/skills/lotan-session-handoff/evals/evals.json`, `.lotan/skills/lotan-session-handoff/evals/fixtures/**`, `.lotan/skills/lotan-session-handoff/evals/graders/*.py`, `.lotan/skills/lotan-session-handoff/tests/test_handoff_graders.py`, `internal/adapters/skill.go`, `internal/install/expected_test.go`
  - **Summary:**
    - Author `.lotan/skills/lotan-session-handoff.md` (passively advertised; third-person `description` <= 350 chars with anti-trigger and no Jaccard collision; body <= 250 lines with canonical XML sections; 1-hop link to `./lotan-session-handoff/references/template.md`) covering create (live probes, anti-telephone rule, secret hygiene, `0700`/`0600` default path `~/.lotan/handoffs/<project-slug>/<YYYYMMDD-HHMMSS>-<topic>.md` honoring explicit paths, unwritable fallback to chat, bootstrap prompt, active bead comment, propose-only memory reconciliation), resume (live drift checks before edits, surface memory proposals without auto-applying, move consumed handoff to `<handoff-dir>/archive/` with visible error on move failure, begin/confirm Priority #1), and cleanup/prune (list by age, flag archived and closed-bead/stale active files, preview before deleting strictly inside `~/.lotan/handoffs/` refusing symlinks/traversal).
    - Author `.lotan/skills/lotan-session-handoff/references/template.md` with YAML frontmatter schema (including optional `bead:`), full curated required + conditional markdown sections, bootstrap prompt template, bead comment template, and memory reconciliation proposal template.
    - Append `SessionHandoffSkill` to `adapters.UserScopeSkills` in `internal/adapters/skill.go` and assert in `internal/install/expected_test.go` that `ScopeUser` includes `.lotan/skills/lotan-session-handoff.md`, `references/template.md`, the private Pi wrapper, and the Gemini plugin wrapper, while `ScopeRepo` carries none of them (zero `.agents/skills/lotan-session-handoff/` files).
    - Author `evals/evals.json` (`schema_version: 1`) with `trigger`, `anti-trigger`, and `loaded` cases covering create, resume, cleanup/prune, secret hygiene, propose-only memory reconciliation, unwritable fallback, and symlink refusal; provide fixture `bin/` shims (never `bin/pi`), stdlib Python graders (`evals/graders/*.py`), and offline deterministic contract tests (`tests/test_handoff_graders.py`).
    - Run standing-approval model-invoking `lotan skill eval` (`prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, `score --plan <dir> --json`) and attach the passing score report to the PR/bead.
  - **Acceptance criteria:**
    - No `.agents/skills/lotan-session-handoff/` directory exists; `mise run go:generate && mise run go:adapters:check && mise run go:skills:lint && mise run go:context:lint` exit `0` with zero errors/warnings and `0` repo passive bytes for `lotan-session-handoff`.
    - `go test -count=1 ./internal/adapters/... ./internal/install/... ./internal/cli/...` passes (including `TestUserScopeInstalledLifecycleWrappersLintClean` and `TestExpectedEntriesIsScopeAware`).
    - `go run ./cmd/lotan skill test --require-evals .` exits `0` with all offline `tests/test_handoff_graders.py` passing.
    - `lotan skill eval score --plan <dir> --json` exits `0` with `"passed": true`, `0` invalid trials, and `0` missing trials (score report attached to PR/bead).

- [ ] 1.5 **T5: Consolidation, documentation sync, and OpenSpec archive** (`persona:junior-engineer`, `needs: [T1, T2, T4]`)
  - **Files:** `openspec/changes/session-handoff-skill/**`, `openspec/changes/archive/**`, `openspec/specs/lotan/payload/spec.md`, `openspec/specs/lotan/harness/spec.md`, `openspec/specs/lotan/configuration/spec.md`, `openspec/specs/lotan/throttling/spec.md`, `openspec/specs/lotan/cli/spec.md`, `openspec/specs/lotan/observability/spec.md`, `openspec/specs/lotan/README.md`, `docs/scheduler-payload.md`
  - **Summary:**
    - Update `docs/scheduler-payload.md` to document `adapters.UserOnlySkills` (`lotan-session-handoff`: user-scope only, omitted from repo scope) alongside `adapters.UserScopeSkills` (17 Pi user-scope wrappers) and the Gemini plugin skills (`~/.gemini/config/plugins/lotan/skills/`).
    - Archive `openspec/changes/session-handoff-skill/` into `openspec/changes/archive/<YYYY-MM-DD>-session-handoff-skill/`, syncing every spec delta cleanly into `openspec/specs/lotan/{payload,harness,configuration,throttling,cli,observability}/spec.md` and appending the `session-handoff-skill` delta notes to `openspec/specs/lotan/README.md`.
    - Run full repository verification gates.
  - **## OpenSpec archive**
    - Archive `openspec/changes/session-handoff-skill/` with `openspec archive session-handoff-skill --yes` (or equivalent verified spec sync + directory move) so zero active change remains under `openspec/changes/session-handoff-skill/` and `openspec validate --strict` passes.
  - **Acceptance criteria:**
    - `openspec/changes/session-handoff-skill/` is archived under `openspec/changes/archive/<YYYY-MM-DD>-session-handoff-skill/` and all 6 domain specs + `openspec/specs/lotan/README.md` are synced.
    - `mise run go:generate && mise run go:test && mise run go:lint && mise run go:adapters:check && mise run go:skills:lint && mise run go:context:lint && mise run harness-telemetry:test && mise run go:it:audit && mise run go:test:it && mise run repo:lint` all exit `0`.
