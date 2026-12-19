# Design: Supervisor Renovate Watch & Research Epic Auto-Close (`supervisor-renovate-epics`)

## Architecture Overview

This change adds two additive capabilities to Lotan's supervisor surface without introducing new Go dependencies, modifying wire contracts, or depending on `supervisor-alert-watch` (`lotan-d0b6`) or `research-auto-drain-epic` (`lotan-25eq`):

1. **Local-only `[supervisor.renovate]` configuration (`internal/config`):** Adds `SupervisorRenovate` under `config.Supervisor` (created if absent, extended additively if `lotan-d0b6` lands first). Excluded from `committableKeys` (`internal/config/enterprise.go:169`), layered from `~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml` → `$LOTAN_CONFIG` → `--config`, exposed in `lotan config` JSON, and readable outside any repo via `config.LoadSupervisorRenovate(home)`.
2. **Read-only CLI (`internal/cli/supervisor_cmd.go`):** Extends `lotan supervisor` verb dispatch with `renovate [--json]` (`schema: "lotan.supervisor.renovate/v1"`), resolving user-global or repo-layered effective settings and `state_file` without creating files.
3. **Optional hidden Renovate skill (`.lotan/skills/lotan-supervisor-renovate.md`):** Ships a core skill with `disable-model-invocation: true` (0 bytes passive session context; rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md`). `.lotan/skills/lotan-supervisor.md` gates loading on `lotan --repo <root> supervisor renovate --json` (`active: true`) and never loads it when disabled.
4. **Research epic auto-close (`.lotan/skills/lotan-supervisor.md`):** Extends the existing "Proactive epic closeout" section with two concise rules covering (a) OpenSpec-held finished research epics without an `epic/<id>` branch (auto-archive via PR on `main` so the scheduler closes the epic) and (b) non-drained finished research epics (close directly via `bd close` once all children are closed and any `openspec_change` is archived on `origin/main`).

---

## 1. Go Configuration Schema, Layering & Validation

### Types (`internal/config/supervisor.go`, wired in `internal/config/types.go`)

Designed to compose cleanly with `supervisor-alert-watch` regardless of landing order (if `Supervisor` already exists in `supervisor.go`, add `Renovate` alongside `Alerts`; if this lands first, create `supervisor.go` with `Supervisor{Renovate}`):

```go
type Supervisor struct {
	Renovate SupervisorRenovate `toml:"renovate"`
}

type SupervisorRenovate struct {
	Enabled             bool       `toml:"enabled"`
	PollIntervalMinutes int        `toml:"poll_interval_minutes"`
	AutoMergeMajors     bool       `toml:"auto_merge_majors"`
	MergeMethod         string     `toml:"merge_method"`
	MaxFixAttempts      int        `toml:"max_fix_attempts"`
	Authors             StringList `toml:"authors"`
	Labels              StringList `toml:"labels"`
}
```

### Defaults (`DefaultSupervisor`, `DefaultSupervisorRenovate`)

- `Enabled`: `false`
- `PollIntervalMinutes`: `15`
- `AutoMergeMajors`: `false`
- `MergeMethod`: `"squash"`
- `MaxFixAttempts`: `2`
- `Authors`: `[]string{"renovate[bot]"}`
- `Labels`: `[]string{}` (empty = match any PR by configured `authors`; when non-empty, require at least one matching label)
- `Config.Supervisor` is initialized to `DefaultSupervisor()` in `DefaultConfig(repoRoot)`.

### Trust Boundary & Layered Decoding (`internal/config/enterprise.go`, `internal/config/decode.go`, `internal/config/load.go`)

- **Local-only enforcement:** `supervisor` is NOT in `committableKeys` (`internal/config/enterprise.go:169`). `refuseCommittedNonAllowlisted` refuses any `[supervisor]` or `[supervisor.renovate]` key in `.agents/lotan.toml` (table, dotted key, or inline table) before decode, naming the key and local layer without echoing values.
- **Layering:** Standard BurntSushi primitive decoding into `cfg.Supervisor` (`{"supervisor", &cfg.Supervisor}` in `layerDestinations`) preserves untouched lower-layer scalar fields when a higher layer overrides only a subset (e.g., global `~/.lotan/config.toml` sets `enabled = true, poll_interval_minutes = 15`; per-repo `~/.lotan/repos/<key>/config.toml` sets `enabled = false` or `auto_merge_majors = true`).
  - If `decodeSupervisor` already exists (from `lotan-d0b6`), decode `renovate` primitive directly into `&cfg.Supervisor.Renovate` alongside `alerts`.

### Validation Rules (`validateSupervisorRenovate`, called from `validateEnterprise` in `internal/config/load.go`)

Every refusal names the offending dotted key:
- `supervisor.renovate.poll_interval_minutes`: integer `1..1440`.
- `supervisor.renovate.merge_method`: one of `"squash"`, `"merge"`, `"rebase"`.
- `supervisor.renovate.max_fix_attempts`: integer `0..10` (`0` = escalate immediately on CI failure without filing fix beads).
- `supervisor.renovate.authors`: non-empty list; every entry non-empty with no whitespace or control characters.
- `supervisor.renovate.labels`: every entry non-empty with no control characters.

### Standalone Loader & State Path (`internal/config/supervisor.go`)

- `LoadSupervisorRenovate(home string) (SupervisorRenovate, error)`: mirrors `LoadServer(home)` (`internal/config/server.go:68`) — reads `~/.lotan/config.toml` via `readUserGlobalLayer` (`0600`, regular, owner-owned, single-link, non-symlink), decodes `[supervisor]`, rejects unknown keys under `supervisor.renovate` (without failing on sibling `[supervisor.alerts]` if present), and runs `validateSupervisorRenovate`. Absent file or absent `[supervisor.renovate]` returns `DefaultSupervisorRenovate(), nil`.
- Pure path helpers rooted under `fspath.PrivateRootUnder(home)`:
  - `SupervisorDir(home string) string` → `<home>/.lotan/supervisor`
  - `SupervisorRenovateStatePath(home string) string` → `<home>/.lotan/supervisor/renovate-state.json`

### `lotan config` JSON (`internal/cli/config_cmd.go`)

- Expose `Supervisor configSupervisorDocument` (`json:"supervisor"`) on `configDocument` with `Renovate configSupervisorRenovateDocument` (`json:"renovate"`), ensuring `authors` and `labels` render as non-nil JSON arrays (`[]`, never `null`).
- Update the four `TestConfigGolden` fixtures under `internal/cli/testdata/golden/TestConfigGolden/` to include the default `"supervisor"` block.

---

## 2. CLI Contract (`internal/cli/supervisor_cmd.go`)

### `lotan supervisor` Verb Dispatch

Extend `runSupervisorSubcommand` (`internal/cli/supervisor_cmd.go:31`) to dispatch `heartbeat` and `renovate` (preserving any `alerts` verb if `lotan-d0b6` is already present), and update `supervisorUsage` and `internal/cli/argv.go`.

### `lotan supervisor renovate [--json]`

- Accepts both global `lotan --json supervisor renovate` and subcommand `lotan supervisor renovate --json`, plus global `--repo`, `--config`, `--state-dir`. Strictly read-only (creates no files or directories).
- **Scope resolution:**
  - If `--repo`, `$LOTAN_REPO`, `--config`, or `$LOTAN_CONFIG` is set, OR `runGit` (`git rev-parse --show-toplevel`, reusing `internal/cli`'s `stubGit` test seam) succeeds from cwd: load full layered config via `resolveConfig(opts)`, set `scope = "repo"`, `repo_root = cfg.RepoRoot`.
  - Otherwise (outside git with no repo/config flags): load user-global config via `config.LoadSupervisorRenovate(home)`, set `scope = "user"`, `repo_root = ""`.
- **JSON contract (`schema: "lotan.supervisor.renovate/v1"`):**
  ```json
  {
    "schema": "lotan.supervisor.renovate/v1",
    "scope": "repo",
    "repo_root": "/abs/path/to/repo",
    "enabled": true,
    "active": true,
    "state_file": "/abs/home/.lotan/supervisor/renovate-state.json",
    "poll_interval_minutes": 15,
    "auto_merge_majors": false,
    "merge_method": "squash",
    "max_fix_attempts": 2,
    "authors": ["renovate[bot]"],
    "labels": []
  }
  ```
  - `active` is `enabled && len(authors) > 0` (always equals `enabled` for valid config, matching `lotan supervisor alerts --json`'s `active` gate convention).
- **Text output (without `--json`):**
  - When `!active`: `renovate: disabled` and `state: <state_file>`.
  - When `active`: `renovate: enabled (poll <M>m, merge <method>, auto_merge_majors=<bool>, max_fix_attempts=<N>, authors=<csv>)` and `state: <state_file>`.
- **Exit codes:** `0` on success; `2` (`exitError`/`exitUsage`) on bad flags or invalid/refused config.

---

## 3. Supervisor State File (`~/.lotan/supervisor/renovate-state.json`)

Owned by the hidden Renovate skill (never committed to any repo):

```json
{
  "schema_version": 1,
  "updated_at": "2026-12-16T06:00:00Z",
  "repos": {
    "/abs/path/to/repo": {
      "last_polled_at": "2026-12-16T06:00:00Z",
      "prs": {
        "142": {
          "head_sha": "abc1234",
          "rebase_requested_for_sha": "",
          "fix_attempts": 1,
          "fix_bead_id": "lotan-9abc",
          "notified_major_sha": ""
        }
      }
    }
  }
}
```

- **Permissions & atomicity:** Directory `0700`, file `0600`, written atomically via temp file + `mv` in the same directory.
- **Cold start & corruption:** Absent file starts clean (polls immediately on first cycle). Corrupt JSON is moved aside to `renovate-state.json.corrupt-<utc-ts>`, warned once, and re-initialized; open-bead dedup (`bd list --label renovate-fix --status open,in_progress,blocked --json`) prevents duplicate bead filings even across state loss.
- **Pruning:** Closed/merged PR numbers are pruned from `repos[root].prs` on each poll.

---

## 4. Hidden Secondary Skill (`.lotan/skills/lotan-supervisor-renovate.md`)

- **Frontmatter:**
  - `name: lotan-supervisor-renovate`
  - `description:` concise third-person description naming trigger ("Watch Renovate dependency PRs for managed repos: trigger rebases, dispatch fix beads on failing checks, and merge green updates per [supervisor.renovate] settings") and exclusion ("Not for direct model invocation; load only when lotan supervisor renovate --json reports active: true.").
  - `disable-model-invocation: true`
- **Adapter:** Rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md` via `mise run go:adapters:render` (automatically inherits `disable-model-invocation: true`, adding **0 bytes** to passive session context).
- **Canonical XML sections** (`internal/skillstd/standards.toml`): `<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, kept well under 250 body lines.
- **Workflow per managed repo where `lotan --repo <root> supervisor renovate --json` reports `active: true`:**
  1. **Rate-limited poll:** Skip repo if `now - repos[root].last_polled_at < poll_interval_minutes`. Otherwise list open PRs via `gh pr list --repo <owner/name> --state open --json number,title,body,author,labels,headRefName,headRefOid,mergeable,mergeStateStatus,isDraft,statusCheckRollup,url` and filter to PRs whose `author.login` is in `authors` (and, when `labels` is non-empty, carrying at least one configured label), skipping draft PRs and PRs labelled `needs-human`.
  2. **Major-version classification (fail-safe):** Classify a PR as **major** if ANY of the following holds:
     - Title contains `!:`, `(major)`, or `update major` (case-insensitive);
     - Labels contain `major` or `type/major` (case-insensitive);
     - Renovate PR body table shows a semver major bump (`X.y.z` → `(X+1).0.0` or `vX` → `v(X+1)` where `X >= 1`);
     - The PR is a grouped update whose body does not clearly establish all changes are minor/patch/digest/lockfile/pin-only.
     When ambiguous, treat as **major** (fail-safe: never silently auto-merge when `auto_merge_majors == false`).
  3. **Guardrails check:** Inspect target repo `[guardrails]` (`lotan --repo <root> config`) and PR changed files (`gh pr view <N> --json files`). If the PR touches paths/labels covered by `never_unattended` (or secrets/security policy/destructive infra), do NOT auto-merge or auto-drain — notify the human once per `headRefOid`.
  4. **Conflicts / behind `main` (`mergeable == "CONFLICTING"` or `mergeStateStatus == "BEHIND"`):**
     - If `rebase_requested_for_sha != headRefOid` and the PR body contains Renovate's rebase checkbox (`- [ ] <!-- rebase-check -->`), toggle it to `- [x] <!-- rebase-check -->` via `gh pr edit <N> --body-file -`, record `rebase_requested_for_sha = headRefOid`, and wait for Renovate to push a fresh SHA before taking further action.
     - If Renovate already rebased this SHA (or no rebase checkbox exists) and the PR still conflicts, treat it as a failing PR (Step 5).
  5. **Failing CI checks (any required/rollup check failed/errored on `headRefOid` — applies to BOTH non-major and major PRs so major PRs become green for human review):**
     - First check for an existing open/in-progress/blocked fix bead in `<root>` (`bd list --label renovate-fix --status open,in_progress,blocked --json` matching `PR #<N>` or branch `<headRefName>`). If one exists, do not file a duplicate; let it run (or unblock it via normal supervisor mandate).
     - If `fix_attempts >= max_fix_attempts` (or `max_fix_attempts == 0`): add label `needs-human` (best-effort) or record escalated SHA and surface the PR + failing run URL to the human.
     - Otherwise file a `no-spec` bead in `<root>` (`bd create --title "fix(deps): repair failing checks on Renovate PR #<N>" --type bug --labels "no-spec,renovate-fix" --priority 2`) whose description includes the PR URL, `headRefName`, `headRefOid`, failing check log tail, and explicit instruction to push fix commits directly onto the Renovate PR branch `<headRefName>` (never opening a competing PR).
     - Auto-drain it as a one-bead drain: `lotan --repo <root> drain add <bead-id> --note "renovate: PR #<N> (<headRefName>)"`.
     - Increment `fix_attempts` and record `fix_bead_id` in `renovate-state.json`.
  6. **Green CI (`mergeable == "MERGEABLE"`, `mergeStateStatus == "CLEAN"`, all checks passing on `headRefOid`):**
     - If non-major OR `auto_merge_majors == true`: run `gh pr merge <N> --<merge_method> --match-head-commit <headRefOid>` (never without `--match-head-commit`).
     - If major AND `auto_merge_majors == false`: if `notified_major_sha != headRefOid`, notify the human concisely that major Renovate PR `#<N>` is green and ready for manual merge approval, and record `notified_major_sha = headRefOid`.
  7. **Summary table (omitted when quiet):** Emit a compact `Renovate` table (`| Repo | PR | Kind | Action | Notes |`) in wake/10m summaries only when Renovate activity occurred.

---

## 5. Research Epic Auto-Close & `lotan-supervisor.md` Integration

`.lotan/skills/lotan-supervisor.md` is currently **221 lines** (`target_body_lines_max = 250` in `internal/skillstd/standards.toml`). Keep total net additions **≤ 18 lines** (staying ≤ 239 lines, leaving headroom for `supervisor-alert-watch`):

1. **Renovate gate (in `<workflow>` under `Watching & hygiene`, ~3 lines):**
   - On startup and each 10m cycle, per managed repo, check `lotan --repo <root> supervisor renovate --json`; read and follow [`lotan-supervisor-renovate`](./lotan-supervisor-renovate.md) ONLY when `active: true`.
2. **Research epic auto-close without confirmation (in `<workflow>` under `Proactive epic closeout`, ~10 lines):**
   - **OpenSpec-held epic without an `epic/<id>` branch:** When `lotan --repo <root> status` / `holds` / `held_epics` shows a finished epic (all children closed) held on `openspec change <name> is still active on origin/main` and no `epic/<id>` branch exists ahead of `origin/main`, spawn a single-flight background `release-mechanic` subagent (no human confirmation) to create a branch off `origin/main`, run `python3 .lotan/scripts/openspec_archive.py archive --repo <tmp> --change <name> --epic <epic>` (escalating `delta-spec-unsynced` to `technical-writer` / owning engineer, never blindly `--skip-spec-sync`), open a PR to `main`, drive CI green (max 3 fix rounds), and merge per `terminal_gate` (`merged-pr` → `gh pr merge --squash --match-head-commit`). Once merged, the scheduler releases the OpenSpec hold and closes the epic automatically.
   - **Non-drained finished research epics:** On startup/10m hygiene, for any open epic carrying `metadata.openspec_change` that is NOT in an active drain, if every child bead is `closed`, run the OpenSpec archive PR path above if `openspec/changes/<name>/` is still active on `origin/main`; once archived (or already absent), close the epic directly via `bd close <epic> --reason "All child tasks complete and OpenSpec archived"` without asking the human.
   - **Preserve `release_pr_merge`:** Keep existing `release_pr_merge == "human"` confirmation behavior untouched for Release Please PRs.
3. **Clarify `<stop-conditions>` (~1 line):** Note that the "Do NOT auto-file bug beads" rule applies to workflow gate friction, not to configured Renovate CI fix beads under `./lotan-supervisor-renovate.md`.

---

## 6. Failure Modes & Mitigations

| Failure mode | Behavior / Mitigation |
| --- | --- |
| Committed `.agents/lotan.toml` sets `[supervisor.renovate]` | `refuseCommittedNonAllowlisted` fails `config.Load` before decode naming the key and local layer without echoing values. |
| Per-repo config disables global `[supervisor.renovate]` | `~/.lotan/repos/<key>/config.toml` with `enabled = false` overrides global `enabled = true`; `lotan --repo <root> supervisor renovate --json` reports `active: false` and the supervisor skips that repo. |
| Ambiguous or grouped Renovate PR title/body when `auto_merge_majors = false` | Fail-safe classification treats ambiguous PRs as major and notifies human instead of auto-merging. |
| Renovate pushes new commit while supervisor is merging | `--match-head-commit <headRefOid>` aborts the merge safely; next poll re-evaluates the new SHA. |
| Fix bead fails repeatedly on a breaking dependency update | Capped at 1 active `renovate-fix` bead per PR and `max_fix_attempts` (default `2`), then labelled/escalated to human. |
| Research epic finishes without `epic/<id>` branch and OpenSpec archive fails `delta-spec-unsynced` | `release-mechanic` escalates delta-spec sync to `technical-writer` / owning engineer rather than passing `--skip-spec-sync` blindly. |
| Corrupt `~/.lotan/supervisor/renovate-state.json` | Quarantined to `.corrupt-<ts>`, warned once, re-initialized; `bd list --label renovate-fix` still prevents duplicate bead creation. |

---

## 7. Behavior-Driven Testing Strategy

Per `AGENTS.md`, test observable behavior through public interfaces and native static validators — zero prose assertions, zero config-inventory tests, fakes only in `fake*.go`:

- **`internal/config`:** Behavioral tests for built-in defaults (`enabled = false`, `poll_interval_minutes = 15`, `auto_merge_majors = false`, `merge_method = "squash"`, `max_fix_attempts = 2`, `authors = ["renovate[bot]"]`, `labels = []`), committed-layer refusal (table, dotted key, inline table), user-global + per-repo partial override layering (e.g., per-repo `enabled = false` or `auto_merge_majors = true` preserving global fields), invalid values (`poll_interval_minutes`, `merge_method`, `max_fix_attempts`, empty `authors`, unknown keys), and `LoadSupervisorRenovate` private-file enforcement (`0600`, non-symlink, missing-file defaults, sibling `[supervisor.alerts]` tolerance).
- **`internal/cli`:** Behavioral tests for `lotan supervisor renovate --json` and text output in both repo scope (layered per-repo override) and outside-git user scope (`stubGit`), active vs disabled output, config-error exit `2`, and updated `TestConfigGolden` fixtures.
- **Native static validators:** `mise run go:generate`, `mise run go:adapters:render`, `mise run go:adapters:check`, `mise run go:skills:lint` (validates frontmatter, canonical XML sections, body line budget ≤ 250, owned-pair `disable-model-invocation: true`), `mise run go:context:lint` (verifies 0 passive bytes added), `mise run go:lint`, `mise run repo:lint`, and `mise run go:test`.
