# Design: Session Handoff Skill (`lotan-session-handoff`)

## Architecture Overview

This change adds an end-to-end, user-scope-only, harness-portable session handoff workflow with bounded storage hygiene across four loosely coupled layers:

1. **Core Skill & Reference** (`.lotan/skills/lotan-session-handoff.md` + `references/template.md` + behavioral `evals/` and `tests/`): instructs interactive agents on Pi, Claude, Codex, and Antigravity how to create, resume, and prune handoff packets with live drift checks, secret hygiene, anti-telephone re-verification, and propose-only memory reconciliation.
2. **User-Scope-Only Distribution, Verification & Skill Tooling** (`internal/adapters/{skill,render}.go`, `internal/install/{scope,verify}.go`, `internal/skilllint/owned.go`, `internal/skillaudit/checks.go`, `.lotan/harness/lotan/src/skill-discovery.ts`): introduces `adapters.UserOnlySkills` so target repositories receive zero repo-scope files and zero repo passive bytes, while user-scope installs (`lotan init --user` / `lotan update --user`) publish `~/.lotan/skills/lotan-session-handoff.md` + `references/`, the private Pi wrapper `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` (offered by Pi both inside and outside Lotan repos unless shadowed), and the Antigravity/Gemini plugin wrapper `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md`.
3. **Deterministic Bead-Close Cleanup** (`.lotan/scripts/bead_tracker.py`): runs a best-effort, non-fatal post-close sweep deleting matching active and archived handoffs strictly inside `~/.lotan/handoffs/` whose YAML frontmatter `bead:` matches the closed bead ID exactly.
4. **Automatic Archived-Handoff TTL Hygiene** (`internal/config/disk.go`, `internal/cli/config_cmd.go`, `internal/disk/handoff.go`, `internal/disk/manager.go`, `internal/sessiontrace/disk_metrics.go`): adds local-only `[disk] handoff_archive_max_days` (default `30`, `0` disables) and wires `CategoryHandoffArchive` (`"handoff_archive"`) into `lotan disk`, `lotan disk gc [--apply]`, scheduled `CheckAndReclaim`, and OTel disk reclaim counters.

---

## Component 1: Skill & Reference Design

### 1.1 Source & Passive Budget

- **File:** `.lotan/skills/lotan-session-handoff.md` (canonical payload source in `tehomio/lotan`; installed to `~/.lotan/skills/lotan-session-handoff.md` in user scope; **never** installed or rendered into target repositories).
- **Frontmatter:**
  ```yaml
  ---
  name: lotan-session-handoff
  description: Creates, resumes, or prunes session handoff documents when switching context, rotating agents, or picking up prior work, with live state checks and proposed memory updates. Not for scheduler forced-handoff notices, Pi compaction hooks, or git commits.
  ---
  ```
  - Passively advertised in user scope (`disable-model-invocation` omitted).
  - Description is 250 characters (<= 350 char budget; ~250 user-scope passive bytes; **0 repo-scope passive bytes** in `lotan context audit`), third-person, includes an explicit anti-trigger clause, and uses vocabulary disjoint from all existing advertised skills (Jaccard well below 0.50).
- **Body structure:** <= 250 lines (target ~160–200 lines) using the canonical XML section set from `internal/skillstd/standards.toml`: `<when-to-use>`, `<inputs>` (optional), `<workflow>`, `<outputs>` (optional), `<stop-conditions>`, and `<references>` (optional), placing secret-hygiene, anti-telephone, memory-reconciliation, and path-containment guardrails inside `<workflow>` and `<stop-conditions>`. Links `./lotan-session-handoff/references/template.md` in one hop.

### 1.2 Companion Reference (`.lotan/skills/lotan-session-handoff/references/template.md`)

Contains the canonical handoff packet template and copy-paste templates:
- **YAML frontmatter schema** (parsed by both agents and `.lotan/scripts/bead_tracker.py`):
  ```yaml
  ---
  schema_version: 1
  created_at: "YYYY-MM-DDTHH:MM:SSZ"
  project: "<project-slug>"
  repo_root: "<abs-path>"
  cwd: "<abs-path>"
  branch: "<branch-or-detached>"
  head_sha: "<git-sha>"
  bead: "<bead-id>"          # optional; include only when working in a bead context
  pr: "<pr-number-or-url>"   # optional; omit when absent
  topic: "<kebab-topic>"
  ---
  ```
- **Required markdown sections:**
  1. Metadata summary (UTC timestamp, repo/cwd, branch, HEAD SHA, active bead/PR).
  2. Initial task & scope.
  3. Decisions & hard constraints.
  4. Accomplished work (explicitly separating **verified** vs **unverified** items).
  5. Ordered priority list for the next agent (`1.`, `2.`, ...).
  6. Memory reconciliation (propose-only by default): **Stale memories** (store, identifier, contradicting live evidence, exact remediation action such as `bd forget ...` or file edit) and **Durable new memories** (proposed entry + target store).
- **Conditional markdown sections (omit when empty):**
  - Live workspace / git snapshot (`git status --short`, dirty files, stashes, unpushed commits).
  - Ruled-out approaches / dead ends (preventing the next agent from repeating failed investigations).
  - Pass-by-reference file anchors (`path:line` and symbol names; never dump full file contents).
  - Verification state & exact re-run commands.
  - Open questions, blockers, and explicit assumptions.
- **Bootstrap prompt template** (short copy-pasteable message pointing the fresh agent at the written path and instructing a `lotan-session-handoff` resume).
- **Active bead pointer template** (concise comment appended via `bd comment <bead-id>` when working in a bead run).

### 1.3 Skill Workflows & Guardrails

1. **Create (outgoing handoff):**
   - Run live read-only checks (`git rev-parse --show-toplevel`, `git rev-parse --abbrev-ref HEAD`, `git rev-parse HEAD`, `git status --short`, `git diff --stat`; plus `bd show <bead>` / `bd memories` only when `bd` is installed and available).
   - **Anti-telephone rule:** When the current session itself started from an earlier handoff, re-verify live git, file, and bead state directly rather than paraphrasing prior handoff prose.
   - **Secret hygiene:** Never copy raw tokens, API keys, passwords, private keys, cookies, `Authorization` headers, or `.env` values into the handoff file, bead comment, or bootstrap prompt. Reference credentials by env-var name or path only.
   - **Adaptive path & permissions:** Honor any explicit user-supplied output path; otherwise compute `~/.lotan/handoffs/<project-slug>/<YYYYMMDD-HHMMSS>-<topic>.md` (`<project-slug>` sanitized from repo basename or cwd basename outside git), creating parent directories with mode `0700` and the file with mode `0600` without following symlinks.
   - **Unwritable fallback:** If writing fails (permissions, read-only mount, sandbox, or symlink refusal), report the exact error visibly and print the complete self-contained handoff document in chat.
   - **Active bead comment:** When a bead is active and `bd` is writable, append a concise summary + handoff path pointer to the bead comments (`bd comment <bead>`); if `bd` is missing or read-only, note that gracefully and proceed.
   - **Memory reconciliation:** Propose-only by default; execute `bd remember` / `bd forget` / doc edits only if the user explicitly asked for or confirmed mutations.
   - Emit the short copy-pasteable bootstrap prompt for the fresh agent.
2. **Resume (incoming pickup):**
   - Locate the handoff file (explicit user path, or newest active `.md` under `~/.lotan/handoffs/<project-slug>/` excluding `archive/`).
   - Read the handoff completely before modifying any file.
   - Run live read-only drift checks (`git status --short`, branch, `HEAD` vs `head_sha`, and `bd show <bead>` if `bead:` is set and `bd` is available) and report any drift before editing.
   - Surface proposed memory reconciliations for explicit user confirmation (never apply silently).
   - **Archive on pickup:** Create `<handoff-dir>/archive/` (`0700`, refusing symlinks) and move the consumed handoff file into `<handoff-dir>/archive/<filename>`. If the move fails, report the failure visibly and continue.
   - Confirm or begin Priority #1 (pausing to confirm first if drift invalidates Priority #1).
3. **Cleanup / Prune:**
   - Scan `~/.lotan/handoffs/` (current project by default, or all projects if asked), strictly refusing symlinks and path traversal outside `~/.lotan/handoffs/`.
   - List active and archived `.md` files with age, topic, and `bead:` frontmatter.
   - Flag deletion candidates: archived files matching the age/scope request, and active files whose referenced `bead:` is `closed` (checked via `bd show <id> --json` when available) or older than the stale threshold.
   - Preview exact candidate paths, ages, and reasons before deleting; delete regular `.md` files strictly inside `~/.lotan/handoffs/` (never following symlinks) only after explicit user confirmation, or directly when the user already named exact file(s) or an explicit age window.

---

## Component 2: User-Scope-Only Adapter, Install, Verification, Skill Tooling, and Harness Wiring

### 2.1 `internal/adapters/skill.go` & `internal/adapters/render.go`

- **`UserOnlySkills` registry (`internal/adapters/skill.go`):**
  - Add `const SessionHandoffSkill = "lotan-session-handoff"`.
  - Add `var UserOnlySkills = []string{SessionHandoffSkill}`.
  - Add exported predicates:
    - `IsUserOnlySkill(name string) bool` (`slices.Contains(UserOnlySkills, name)`).
    - `IsUserOnlySkillPath(p string) bool` (returns `true` for `.lotan/skills/<name>.md`, exact directory `.lotan/skills/<name>`, and prefix `.lotan/skills/<name>/...` for any `name` in `UserOnlySkills`).
- **Repo-scope adapter skip (`internal/adapters/render.go`):**
  - In `discover(entries, kind)` (`render.go:350`): when `kind == "skills" && IsUserOnlySkill(name)`, skip `name`.
  - Because `Render`, `RenderWithOverride`, `RenderRepo`, `RenderRepoLayered`, and `RenderStealth` all enumerate skills through `discover`, zero repo wrappers are emitted under `.agents/skills/`, `.claude/skills/`, `.codex/skills/`, or stealth rendered roots for any `UserOnlySkills` entry.
- **User-scope Pi private wrappers (`internal/adapters/skill.go`):**
  - Append `SessionHandoffSkill` to `UserScopeSkills` (17 entries total: 16 authoring/lifecycle skills + `lotan-session-handoff`). `RenderUserSkills(entries)` renders `.lotan/pi-resources/skills/<name>/SKILL.md` directly via `r.renderOne` (independent of repo `discover`).
  - **Separate `skillLintPreamble` from `UserScopeSkills`:** keep `relLink(out, src)` for ALL `UserScopeSkills` (so `.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md` links `[.lotan/skills/lotan-session-handoff.md](../../../skills/lotan-session-handoff.md)` and passes `lotan skill lint`), while gating `mapping["preamble"] = skillLintPreamble` on `!IsUserOnlySkill(name)` so `lotan-session-handoff` never asks non-Lotan harnesses to run `lotan skill lint` on every handoff.
- **User-scope Gemini/Antigravity plugin wrappers (`internal/adapters/skill.go`):**
  - Generalize `RenderUserGeminiSupervisorSkills(entries)` to `RenderUserGeminiSkills(entries)` (all callers are internal: `internal/install/scope.go`, `internal/install/expected_test.go`, `internal/adapters/skill_test.go`).
  - Select flat `.lotan/skills/<name>.md` entries where `name == "lotan-supervisor"`, `strings.HasPrefix(name, "lotan-supervisor-")`, or `IsUserOnlySkill(name)`.
  - Emit `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` with `mapping["pointer"] = "\`~/.lotan/skills/" + name + ".md\`"` and empty preamble, forwarding `description` and `disable-model-invocation` from source frontmatter.

### 2.2 `internal/install/scope.go` & `internal/install/verify.go`

- **`internal/install/scope.go` (`expectedEntries`):**
  - `ScopeUser`: calls `adapters.RenderUserGeminiSkills(es)`; retains all payload entries (including `.lotan/skills/lotan-session-handoff.md` and `.lotan/skills/lotan-session-handoff/references/template.md`), plus 17 `RenderUserSkills` private Pi wrappers, plus `RenderUserGeminiSkills`, `RenderUserGeminiAgents`, and `RenderUserPiAgents`.
  - `ScopeRepo`: excludes BOTH `IsHarnessPath(e.Path)` AND `adapters.IsUserOnlySkillPath(e.Path)` from the copied payload entries. Combined with `discover` skipping `UserOnlySkills`, `ScopeRepo` (`lotan init --yes`, `lotan update --assets-only`, `lotan init --stealth`) installs and renders **zero** files for `lotan-session-handoff`.
- **`internal/install/verify.go`:**
  - `ScopeUser`: `archive.Roots` already contains `.lotan/harness/gemini/plugins/lotan` (covering `skills/lotan-session-handoff/SKILL.md` for missing/modified/stray checks) and `obsoleteAdapters` already scans `adapters.UserSkillWrapperPattern` (`.lotan/pi-resources/skills/{name}/SKILL.md`).
  - `ScopeRepo`:
    - In a consumer repository (`!IsPayloadSource(t.Root)`), `.lotan/skills/lotan-session-handoff*` is not expected, so `verify` exits `0` when absent and flags any stray copy as `Unexpected`.
    - In the `tehomio/lotan` source checkout itself (`IsPayloadSource(t.Root) == true`), `.lotan/skills/lotan-session-handoff.md` and `.lotan/skills/lotan-session-handoff/references/template.md` live in `.lotan/skills/` as canonical payload sources. In `unexpectedUnder` / `unexpectedWalk`, pass `skipUserOnly := t.Scope == ScopeRepo && IsPayloadSource(t.Root)` and check `w.skipUserOnly && adapters.IsUserOnlySkillPath(...)` in **both** the directory-walk branch (`unexpectedWalk.walk` before descending into `.lotan/skills/<name>`) and `unexpectedAsset` (for `.lotan/skills/<name>.md` and leaf files), preventing false `Unexpected` findings in `tehomio/lotan` while still flagging strays in consumer repos.

### 2.3 Skill Lint, Audit, Test, Eval & Context Audit for User-Only Sources

- **`internal/skilllint/owned.go`:**
  - `lintOwnedPair(p)` (`owned.go:75`): when `p.kind == "skills" && adapters.IsUserOnlySkill(p.name) && p.wrapper == ""` (linting the `tehomio/lotan` source checkout or `.lotan/skills/lotan-session-handoff.md` directly, where no `.agents/skills/lotan-session-handoff/SKILL.md` exists):
    - Skip `t.lintWrapper(p)` (no false `wrapper-missing` error).
    - Validate the canonical source's YAML frontmatter directly with `t.checkHeader(rel, p.name, data)` (enforcing valid frontmatter, matching `name`, description length <= 350, etc.), guard `body == nil` (falling back to `data` when frontmatter failed to parse), then run `t.checkLength(d)`, `t.lintMarkdown(d)` (which already invokes `checkLeaks` — no separate `checkLeaks` call), and `t.checkResources(rel, targets, resourceDirs(pkg))`.
    - Append `Skill{Name: p.name, Owned: true, Path: rel, Wrapper: "", Header: source, HasHeader: sourceOK, Body: body, BodyOffset: d.offset, Doc: d.md, Size: len(data), Package: pkg}` to `t.report.Skills`.
  - When `p.wrapper != ""` (linting an installed user-scope private wrapper `~/.lotan/pi-resources/skills/lotan-session-handoff/SKILL.md`, as in `TestUserScopeInstalledLifecycleWrappersLintClean`), the existing paired wrapper+source path runs unchanged!
  - `OwnedAdvertised(root)` (`owned.go:144`): for `p.kind == "skills" && adapters.IsUserOnlySkill(p.name)`, when neither `.agents/skills/<name>/SKILL.md` nor `.lotan/pi-resources/skills/<name>/SKILL.md` exists, fall back to reading the canonical source `.lotan/skills/<name>.md` frontmatter (with `Path: p.canonical()`). This keeps `lotan-session-handoff` inside `skillaudit`'s sibling Jaccard collision check.
- **`internal/skillaudit/checks.go`:**
  - Update `advertisedPath(s skilllint.Skill)` (`checks.go:53`) from `if s.Owned { return s.Wrapper }` to `if s.Owned && s.Wrapper != "" { return s.Wrapper }` so any description finding on a wrapper-less user-only source reports `s.Path` (`.lotan/skills/lotan-session-handoff.md`) rather than `""`.
- **`internal/skilltest/completeness.go`:**
  - Already consumes `lint.Skills` (`s.Package`, `s.Name`, `s.HasHeader`, `s.Header.DisableModelInvocation`). Because `lintOwnedPair` populates all fields from the source's frontmatter, `lotan skill test --require-evals .` works unchanged and enforces `trigger`, `anti-trigger`, and `loaded` coverage in `.lotan/skills/lotan-session-handoff/evals/evals.json`.
- **`internal/skilleval/` (`suite.go`, `plan.go`, `affected.go`):**
  - `discoverCorpus` (`suite.go:200`) scans `.lotan/{skills,workflows}/*.md` (skipping only `adapters.IsExcluded`), `materializeOwned` (`plan.go:443`) reads the source's own frontmatter first before falling back to a wrapper, and `affectedSkills` / `headerAt` (`affected.go:102,131`) read source frontmatter first. Thus `lotan skill eval prepare --affected origin/main`, `run`, and `score` all work out of the box with zero wrapper required!
- **`internal/contextaudit/rollup.go`:**
  - Scans only `.agents/skills` and `.claude/skills`, so a user-only skill automatically contributes **0 repo passive bytes** with zero code changes.

### 2.4 `.lotan/harness/lotan/src/skill-discovery.ts`

- Export `export const SESSION_HANDOFF_SKILL = "lotan-session-handoff";`.
- Export `export const USER_ONLY_SKILLS = [SESSION_HANDOFF_SKILL];` (mirroring `adapters.UserOnlySkills`).
- Keep `LIFECYCLE_SKILLS` as the full 17 user-scope Pi wrappers (mirroring `adapters.UserScopeSkills`, appending `SESSION_HANDOFF_SKILL`).
- Add helper `hasSkillWrapperInAncestors(cwd: string, name: string): boolean` walking `resolve(cwd)` up to filesystem root checking `existsSync(join(dir, ".agents", "skills", name, "SKILL.md"))`.
- Update `discoverAuthoringSkill(cwd, home, damaged)`:
  - Compute `const inRepo = inRepoScope(cwd, resolve(home));`.
  - Select candidate list: `const candidates = inRepo ? USER_ONLY_SKILLS : LIFECYCLE_SKILLS;`.
  - For each `canonical` in `candidates`:
    - Skip if `existsSync(join(home, ".agents", "skills", canonical, "SKILL.md"))` (user override).
    - If `inRepo` (i.e. a user-only skill offered inside a repo), ALSO skip if `hasSkillWrapperInAncestors(cwd, canonical)` (prevents duplication if a repo manually defines `.agents/skills/lotan-session-handoff/SKILL.md`).
    - Validate `privateWrapperPath(home, canonical)` via `wrapperProblem` (`GENERATED_MARKER`, regular file <= 64 KiB, `~/.lotan/skills/<name>.md` exists) and offer if valid.
- Result: Pi discovers `lotan-session-handoff` both **outside** and **inside** Lotan repositories with zero repo files and zero duplicate skill entries.

---

## Component 3: Deterministic Bead-Close Cleanup (`.lotan/scripts/bead_tracker.py`)

### 3.1 Trigger & Non-Fatal Contract

- In `close(repo: Path, bead: str, reason: str, note_file: Path | None = None)` (`bead_tracker.py:382-398`), after `_write_or_reread` confirms the bead is closed and `replicate(...)` completes, call `_cleanup_bead_handoffs(bead)`.
- Wrap the entire cleanup inside a broad `try ... except Exception` boundary so cleanup failures **never** alter `close`'s exit code (`EXIT_OK` / `EXIT_UNREPLICATED`) or fail a workflow merge.
- Result JSON (`close` output) adds:
  - `"handoffs_removed": [str, ...]` when at least one matching file was deleted;
  - `"handoff_cleanup_errors": [str, ...]` (scrubbed via `_scrub`) when any containment refusal or I/O error occurred.
  Omitting both keys when empty keeps existing output minimal and backwards-compatible.

### 3.2 Containment & Stdlib-Only Frontmatter Parsing

- **Handoffs root:** `Path.home() / ".lotan" / "handoffs"` (honors `$HOME` for hermetic testing).
- **Pre-checks:**
  - If `handoffs_root` does not exist (`FileNotFoundError`), return `([], [])`.
  - Verify neither `Path.home() / ".lotan"` nor `handoffs_root` is a symlink (`is_symlink()`) and that `handoffs_root` is a real directory; otherwise return an error string without touching any file.
  - Record `root_real = Path(os.path.realpath(handoffs_root))`.
- **Bounded two-level scan (never follows symlinks, never recurses arbitrarily):**
  - Iterate direct children of `handoffs_root` via `os.scandir`: accept only real non-symlink directories (`entry.is_dir(follow_symlinks=False)`).
  - For each project directory `proj`, inspect two candidate directories:
    1. `proj` itself (active handoffs)
    2. `proj / "archive"` if `lstat` confirms it is a real non-symlink directory.
  - In each directory, iterate `os.scandir`: accept only entries whose name ends with `.md` and `entry.is_file(follow_symlinks=False)`.
  - Defense-in-depth containment: verify `Path(os.path.realpath(entry.path)).is_relative_to(root_real)` before opening or unlinking.
- **No-follow bounded read + stdlib YAML frontmatter parser (`_read_frontmatter_bead(path: str) -> str | None`):**
  - Open with `os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))` and read at most `8192` bytes (`UTF-8` with `errors="replace"`). `ELOOP` (symlink swap race) returns `None` cleanly.
  - Require line 1 to be `---` (after stripping `\r\n`).
  - Scan subsequent lines until a closing `---` or `...` line.
  - Match top-level `bead:` scalar (`^bead[ \t]*:[ \t]*(.*)$`): unquote `"..."` or `'...'`, else strip inline comments (` #...` / `\t#...`) and whitespace.
  - Match strictly by exact equality `parsed_bead == bead`.
- **Deletion:** `os.unlink(entry.path)` (ignoring `FileNotFoundError`; catching `OSError` per file into `errors` so one unwritable file never stops cleanup of other matching files).

---

## Component 4: `[disk] handoff_archive_max_days` & `internal/disk/handoff.go`

### 4.1 Configuration & Trust Boundary

- **`internal/config/disk.go`:**
  - Add `HandoffArchiveMaxDays int \`toml:"handoff_archive_max_days"\`` to `config.Disk` (placed beside `ArchiveMaxDays` / `ArchiveMaxGiB`).
  - `DefaultDisk()`: `HandoffArchiveMaxDays: 30`.
  - `validateDisk(d Disk)`: add `{"handoff_archive_max_days", d.HandoffArchiveMaxDays}` to the non-negative int validation loop (`< 0` fails naming `disk.handoff_archive_max_days`; `0` disables TTL pruning).
- **`internal/config/enterprise.go`:**
  - `committableKeys` remains default-deny and omits all `disk.*` keys. `refuseCommittedNonAllowlisted` refuses `[disk] handoff_archive_max_days` in committed `.agents/lotan.toml` before decode with exit code `2`, naming the file, key, and local layer without echoing the value.
- **`internal/cli/config_cmd.go` & golden files:**
  - Add `HandoffArchiveMaxDays int \`json:"handoff_archive_max_days"\`` in `configDiskDocument` in the matching field position so `configDiskDocument(cfg.Disk)` projects `.disk.handoff_archive_max_days`.
  - Update `internal/cli/testdata/golden/TestConfigGolden/*.golden` with `"handoff_archive_max_days": 30`.

### 4.2 Disk Engine (`internal/disk/handoff.go`, `cache.go`, `manager.go`)

- **Category constant (`internal/disk/cache.go`):**
  - `CategoryHandoffArchive = "handoff_archive"`.
- **Telemetry allowlist (`internal/sessiontrace/disk_metrics.go`):**
  - Add `"handoff_archive"` to `validDiskCategory` so `lotan.disk.reclaimed_bytes` records bytes reclaimed from archived handoffs rather than silently dropping the category.
- **New file `internal/disk/handoff.go`:**
  - `HandoffArchiveOptions { HandoffsDir string; MaxDays int; DryRun bool; Now time.Time }`.
  - `InspectHandoffArchive(ctx context.Context, handoffsDir string) (CategoryReport, error)`:
    - Read-only byte total of regular `.md` files strictly inside `<handoffsDir>/<project>/archive/` (never counting active unarchived files in `<handoffsDir>/<project>/`, non-`.md` files, subdirectories, or symlinks).
    - Missing `handoffsDir` -> `Skipped: true, SkipReason: "not present"`. Symlink or non-directory `handoffsDir` -> `Skipped: true, SkipReason: "not a real directory"`.
  - `PruneHandoffArchive(ctx context.Context, opts HandoffArchiveOptions) (CategoryReport, error)`:
    - Uses `os.Lstat` on `opts.HandoffsDir`, each `<project>` entry, each `<project>/archive` directory, and each `<file>.md` leaf, skipping any symlink (`ModeSymlink != 0`) or non-regular file and verifying `filepath.EvalSymlinks` containment within the resolved `opts.HandoffsDir` root.
    - **Never inspects or deletes files directly in `<handoffsDir>/<project>/`** (active unarchived handoffs are strictly untouched).
    - When `opts.MaxDays == 0`: measures `BytesBefore`/`BytesAfter`, removes `0` items.
    - When `opts.MaxDays > 0`: `cutoff := now.AddDate(0, 0, -opts.MaxDays)`. Every regular `.md` file inside `<project>/archive/` with `fi.ModTime().Before(cutoff)` is counted (and unlinked when `!opts.DryRun`, re-checking `os.Lstat` immediately before `os.Remove` to prevent symlink swap races).
    - Collects per-file removal errors without halting remaining files, returning `errors.Join(...)` if any failed.
- **Wiring (`internal/disk/manager.go`):**
  - Add optional `HandoffsDir string` on `ManagerConfig` and helper `m.handoffsDir()` returning `m.cfg.HandoffsDir` if set else `filepath.Join(m.homeDir(), ".lotan", "handoffs")` when `homeDir() != ""`.
  - `Manager.Inspect`: append `InspectHandoffArchive(ctx, m.handoffsDir())` after `InspectArchive`.
  - `Manager.executeReclaimOrder`: invoke `PruneHandoffArchive(ctx, HandoffArchiveOptions{HandoffsDir: m.handoffsDir(), MaxDays: m.cfg.Disk.HandoffArchiveMaxDays, DryRun: dryRun, Now: now})` right after `PruneArchive`, so `lotan disk gc`, `lotan disk gc --apply`, and scheduled `CheckAndReclaim` all share the single implementation under `~/.lotan/disk-gc.lock`.

---

## Failure Modes & Security Invariants

| Boundary | Threat / Failure Mode | Defense / Handling |
| --- | --- | --- |
| Repo-scope install | Target repos polluted with personal handoff skill or passive bytes | `adapters.UserOnlySkills` skipped in `adapters.discover` and `install.ExpectedEntries(ScopeRepo)`; 0 repo files and 0 repo passive bytes. |
| Pi discovery inside repos | Duplicate skill entry if a repo manually adds `lotan-session-handoff` | `skill-discovery.ts` checks `hasSkillWrapperInAncestors(cwd, name)` and `~/.agents/skills/<name>/SKILL.md` before offering. |
| Handoff creation | Secret/token leakage into `~/.lotan/handoffs/` or bead comments | Skill guardrail prohibits copying raw tokens/keys/env values; `0700` dirs / `0600` files; eval grader checks redaction. |
| Handoff creation | Unwritable `~/.lotan/handoffs/` (sandbox / read-only FS / symlink) | Visible error reported; complete self-contained handoff printed in chat. |
| Handoff resume | Stale handoff / drifted repo or closed bead | Mandatory live read-only checks (`git status`, branch/HEAD, `bd show`) before editing; visible drift warning. |
| Handoff resume | Archive move failure on pickup | Visible warning reported; agent proceeds with Priority #1 rather than failing silently. |
| Skill prune & `bead_tracker.py` & `internal/disk` | Symlink escape or `..` path traversal outside `~/.lotan/handoffs/` | `lstat` / `O_NOFOLLOW` / `follow_symlinks=False` + realpath containment; symlinks are refused/skipped and targets are never touched. |
| `internal/disk` TTL GC | Accidental deletion of active unarchived handoffs | `PruneHandoffArchive` only scans `<handoffsDir>/<project>/archive/*.md`; active `<project>/*.md` files are never candidates. |
| `bead_tracker.py close` | Cleanup error breaks workflow close | Cleanup wrapped in non-fatal `try/except`; exit code remains solely determined by `bd close` + replication. |
| `bead_tracker.py close` | False-positive deletion of another bead's handoff | Exact YAML frontmatter `bead:` scalar string equality; files without frontmatter or with different/prefix IDs are untouched. |
| Committed `.agents/lotan.toml` | Repo lowers workstation TTL or sets `[disk] handoff_archive_max_days` | Default-deny `committableKeys` refuses `disk.handoff_archive_max_days` before decode with exit `2`, naming key and local layer without value. |

---

## Testing Strategy (`docs/testing.md`)

All tests verify observable behavioral contracts (zero prose-matching or static config-inventory tests):

1. **User-only infrastructure, adapter, install, lint & Pi harness unit tests (`T3`):**
   - `internal/adapters/skill_test.go`: `Render` skips `UserOnlySkills`; `RenderUserGeminiSkills` renders supervisor skills + `UserOnlySkills` (`lotan-session-handoff`) at `.lotan/harness/gemini/plugins/lotan/skills/lotan-session-handoff/SKILL.md` with `~/.lotan/skills/lotan-session-handoff.md` pointer and no `disable-model-invocation`.
   - `internal/install/expected_test.go` & `verify_test.go`: update `TestExpectedEntriesRepoScopeExcludesHarnessPathsKeepsEverythingElse` and `TestExpectedEntriesSupersetOfNonHarnessPayloadSortedNoDuplicates` to exclude `IsHarnessPath(e.Path) || adapters.IsUserOnlySkillPath(e.Path)`; verify `ScopeUser` carries user-only sources + Gemini plugin wrapper and `ScopeRepo` carries none; verify `Verify(ScopeRepo)` flags stray user-only skill files in consumer repos and skips them in `IsPayloadSource` source checkouts.
   - `internal/skilllint/lint_test.go` & `internal/skillaudit/audit_test.go`: user-only skill source without `.agents/skills/<name>/SKILL.md` lints cleanly (enforcing source frontmatter, links, resources, no `wrapper-missing`), participates in `OwnedAdvertised` sibling Jaccard checks, and reports findings on `.lotan/skills/<name>.md`; installed private wrapper at `.lotan/pi-resources/skills/<name>/SKILL.md` still lints as a full owned pair.
   - `.lotan/harness/lotan/test/skill-discovery.test.ts`: `mise run harness-telemetry:test` proves `lotan-session-handoff` is offered outside repos AND inside Lotan repos (while the 16 repo-installed lifecycle skills are suppressed inside repos), and is suppressed when shadowed by `<repo>/.agents/skills/lotan-session-handoff/SKILL.md` or `~/.agents/skills/lotan-session-handoff/SKILL.md`.
2. **Skill authoring, `UserScopeSkills` registration, linting, audit & behavioral evals (`T4`):**
   - `internal/adapters/skill_test.go` & `internal/install/expected_test.go`: `RenderUserSkills` renders `lotan-session-handoff` with relative link (`../../../skills/lotan-session-handoff.md`) and NO `skillLintPreamble`; `ScopeUser` includes `.lotan/skills/lotan-session-handoff.md`, `references/template.md`, the private Pi wrapper, and the Gemini plugin wrapper while `ScopeRepo` carries none of them.
   - `lotan skill audit .lotan/skills/lotan-session-handoff.md`, `mise run go:skills:lint` (`--require-evals`), `mise run go:adapters:check` (zero repo wrapper), `mise run go:context:lint` (zero repo passive bytes), and `TestUserScopeInstalledLifecycleWrappersLintClean` (user-scope Pi wrapper lints clean).
   - `evals/evals.json` covering `trigger`, `anti-trigger`, and `loaded` (create, resume + drift + archive-on-pickup, cleanup/prune + closed-bead flagging + symlink refusal, secret hygiene, propose-only memory reconciliation, bead comment via fake `bd` shim, unwritable-path fallback).
   - Offline deterministic grader tests in `.lotan/skills/lotan-session-handoff/tests/test_handoff_graders.py` run by `lotan skill test --require-evals`.
   - Standing-approval model-invoking `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, and `score --plan <dir> --json` (must pass with `passed: true`, 0 invalid, 0 missing).
3. **Bead-close cleanup subprocess tests (`T2`):**
   - `internal/tracker/bead_tracker_script_test.go`: default `HOME` in `run()` to a per-test `t.TempDir()` (overridable via `extraEnv`) so `Path.home()` stays hermetic and never inspects the operator's real `~/.lotan/handoffs`; test real `python3` execution of `.lotan/scripts/bead_tracker.py close` proving active + archived deletion, quoted/unquoted frontmatter, exact ID matching (prefix IDs preserved), non-frontmatter/non-`.md` preservation, symlink/traversal refusal, and non-fatal behavior on errors.
4. **Disk config, handoff TTL & telemetry unit tests (`T1`):**
   - `internal/config/disk_test.go`, `internal/disk/handoff_test.go`, `internal/disk/manager_test.go`, `internal/sessiontrace/disk_metrics_test.go`, and `internal/cli/testdata/golden/TestConfigGolden/*.golden`.

## IT Impact

- **Update `IT-THR-05`** (`internal/itest/seam_throttle_test.go`, `TestITThrDiskInspectAndReclaim`): seed `~/.lotan/handoffs/proj/` in the existing isolated `HOME` with one aged archived `.md` file (older than `handoff_archive_max_days`), one aged active unarchived `.md` file, and one symlinked file inside `archive/` pointing to an outside sentinel file. Assert across the real compiled `lotan disk --json`, `lotan disk gc --json`, and `lotan disk gc --apply --json` CLI seam that:
  1. `lotan disk --json` reports `handoff_archive` bytes read-only without deleting anything;
  2. `lotan disk gc --json` plans pruning of the 1 aged archived regular `.md` file without mutating disk;
  3. `lotan disk gc --apply --json` deletes only the aged archived regular `.md` file while leaving the active unarchived `.md` file and the symlink target intact.
- **No new Tier-1 scenario added** (preserves Tier-1 scenario count and <60s CI budget; `IT-THR-05` adds <5ms).
- **`IT-TRUST-01` unchanged (zero spec drift):** `openspec/specs/lotan/configuration/spec.md#Local-only security trust boundary` is not modified because its default-deny rule already covers all `disk.*` keys (tested in `IT-TRUST-01` via `disk.tmp_dir` and unit-tested for `disk.handoff_archive_max_days` in `internal/config/disk_test.go`). None of the modified or added spec requirements are referenced by any other `IT-*` scenario.
