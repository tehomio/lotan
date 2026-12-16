# Design: Unified Supervisor Plugin System (`supervisor-plugins`)

## Architecture Overview

This change unifies all supervisor optional workflows — the 2 existing plugins (`alerts`, `renovate`), 5 newly extracted built-in plugins (`closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`), and user-defined custom plugins (`[supervisor.plugins.<name>]`) — behind one local-only configuration model, one descriptor registry, one read-only CLI inspection surface, and one automatic skill-fingerprinting + soft-refresh mechanism:

1. **Unified plugin registry & config (`internal/config/supervisor.go`, `internal/config/supervisor_plugins.go`):** All 7 built-in plugins and `[supervisor.plugins.<name>]` live under `config.Supervisor`, default to `enabled = false`, are excluded from `committableKeys` (`internal/config/enterprise.go:169`), and are exposed through a single `BuiltinSupervisorPlugins()` descriptor table and `LoadSupervisor(home)` user-global loader.
2. **Unified & per-plugin CLI (`internal/cli/supervisor_cmd.go`, `internal/cli/config_cmd.go`):** Adds `lotan supervisor plugins [--json]` (`lotan.supervisor.plugins/v1`) and dispatches all 7 built-in verbs (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`) through a shared read-only scope-resolution helper.
3. **Auto-fingerprinting & soft refresh (`internal/prompts/prompts.go`, `internal/supervisor/brief.go`):** Replaces the hardcoded `lotan-supervisor-alerts` file list in `resolveSupervisorSkill` with dynamic discovery over `lotan-supervisor*.md`, `lotan-supervisor*/references/*.md`, 3-layer overlays, and enabled custom plugin skill files; updates `supervisor.Notice()` to point at `lotan supervisor plugins --json`.
4. **Slimmed core skill & 5 new hidden skills (`.lotan/skills/lotan-supervisor*.md`):** Moves the 5 extracted workflows into `disable-model-invocation: true` core skills and replaces separate gate paragraphs in `lotan-supervisor.md` with one `lotan supervisor plugins --json` gate.

---

## 1. Built-in Plugin Registry & Descriptor Model (`internal/config`)

### Canonical Built-in Plugin Table

Sorted alphabetically by config key (`Name`) for deterministic JSON and text output:

| `Name` (TOML key) | `CLIVerb` | `SkillName` / `SkillRel` | `Schema` | `StateFile` |
| --- | --- | --- | --- | --- |
| `alerts` | `alerts` | `lotan-supervisor-alerts` / `.lotan/skills/lotan-supervisor-alerts.md` | `lotan.supervisor.alerts/v1` | `~/.lotan/supervisor/alerts-state.json` |
| `closeout` | `closeout` | `lotan-supervisor-closeout` / `.lotan/skills/lotan-supervisor-closeout.md` | `lotan.supervisor.closeout/v1` | `""` |
| `deploy` | `deploy` | `lotan-supervisor-deploy` / `.lotan/skills/lotan-supervisor-deploy.md` | `lotan.supervisor.deploy/v1` | `""` |
| `host_hygiene` | `host-hygiene` | `lotan-supervisor-host-hygiene` / `.lotan/skills/lotan-supervisor-host-hygiene.md` | `lotan.supervisor.host-hygiene/v1` | `""` |
| `renovate` | `renovate` | `lotan-supervisor-renovate` / `.lotan/skills/lotan-supervisor-renovate.md` | `lotan.supervisor.renovate/v1` | `~/.lotan/supervisor/renovate-state.json` |
| `self_release` | `self-release` | `lotan-supervisor-self-release` / `.lotan/skills/lotan-supervisor-self-release.md` | `lotan.supervisor.self-release/v1` | `""` |
| `vault` | `vault` | `lotan-supervisor-vault` / `.lotan/skills/lotan-supervisor-vault.md` | `lotan.supervisor.vault/v1` | `""` |

### Descriptor API (`internal/config/supervisor_plugins.go`)

```go
// SupervisorPluginDescriptor describes one built-in supervisor plugin.
type SupervisorPluginDescriptor struct {
	Name      string // TOML key under [supervisor], e.g. "self_release"
	CLIVerb   string // CLI verb under `lotan supervisor`, e.g. "self-release"
	SkillName string // core skill stem, e.g. "lotan-supervisor-self-release"
	SkillRel  string // ".lotan/skills/lotan-supervisor-self-release.md"
	Schema    string // "lotan.supervisor.self-release/v1"
	StateFile func(home string) string // nil when stateless
	Enabled   func(Supervisor) bool
	Active    func(Supervisor) bool
}

func BuiltinSupervisorPlugins() []SupervisorPluginDescriptor
func LookupBuiltinSupervisorPlugin(nameOrVerb string) (SupervisorPluginDescriptor, bool)
```

- `Active` semantics:
  - `alerts`: `s.Alerts.Enabled && hasEnabledAlertSource(s.Alerts)`
  - `renovate`: `s.Renovate.Enabled && len(s.Renovate.Authors) > 0`
  - `closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`: `Enabled`
- Keeping the descriptor table in `internal/config` gives `internal/cli` and `internal/config` one source of truth with zero circular dependencies.

---

## 2. Configuration Schema, Layering & Validation (`internal/config`)

### Top-level `Supervisor` Struct (`internal/config/supervisor.go`)

```go
type Supervisor struct {
	Alerts      SupervisorAlerts                  `toml:"alerts"`
	Renovate    SupervisorRenovate                `toml:"renovate"`
	Closeout    SupervisorCloseout                `toml:"closeout"`
	Deploy      SupervisorDeploy                  `toml:"deploy"`
	SelfRelease SupervisorSelfRelease             `toml:"self_release"`
	Vault       SupervisorVault                   `toml:"vault"`
	HostHygiene SupervisorHostHygiene             `toml:"host_hygiene"`
	Plugins     map[string]SupervisorCustomPlugin `toml:"plugins"`
}
```

### Existing Built-in Plugins (Folded In Unchanged)

- **`SupervisorAlerts` (`[supervisor.alerts]`):** Unchanged fields, defaults (`enabled = false`, `poll_interval_seconds = 600`, `lookback_hours = 24`, `drain_mode = "auto"`, `sources = {}`), merging, and validation (`internal/config/supervisor.go:59-140`).
- **`SupervisorRenovate` (`[supervisor.renovate]`):** Unchanged fields, defaults (`enabled = false`, `poll_interval_minutes = 15`, `auto_merge_majors = false`, `merge_method = "squash"`, `max_fix_attempts = 2`, `authors = ["renovate[bot]"]`, `labels = []`), and validation (`internal/config/supervisor.go:36-57`).

### 5 New Built-in Plugin Schemas & Defaults

```go
type SupervisorCloseout struct {
	Enabled                bool `toml:"enabled"`                     // default false
	MaxRebaseRounds        int  `toml:"max_rebase_rounds"`           // 1..10, default 3
	MaxFixRounds           int  `toml:"max_fix_rounds"`              // 0..10, default 3
	AutoCloseResearchEpics bool `toml:"auto_close_research_epics"`   // default true
	ReleasePleaseWaitMins  int  `toml:"release_please_wait_minutes"` // 1..30, default 5
}

type SupervisorDeploy struct {
	Enabled         bool   `toml:"enabled"`          // default false
	RequireApproval bool   `toml:"require_approval"` // default true
	Persona         string `toml:"persona"`          // default "release-mechanic"
}

type SupervisorSelfRelease struct {
	Enabled         bool   `toml:"enabled"`          // default false
	SourceRepo      string `toml:"source_repo"`      // default "" (current repo if it contains cmd/lotan)
	TagPrefix       string `toml:"tag_prefix"`       // default "v"
	RequireApproval bool   `toml:"require_approval"` // default false
}

type SupervisorVault struct {
	Enabled                 bool `toml:"enabled"`                   // default false
	RenewIntervalMinutes    int  `toml:"renew_interval_minutes"`    // 1..1440, default 10
	EscalateInteractiveAuth bool `toml:"escalate_interactive_auth"` // default true
}

type SupervisorHostHygiene struct {
	Enabled       bool   `toml:"enabled"`         // default false
	TmpDir        string `toml:"tmp_dir"`         // default "/tmp"
	PrunePercent  int    `toml:"prune_percent"`   // 1..99, default 70
	AlertPercent  int    `toml:"alert_percent"`   // 1..99, >= prune_percent, default 80
	MinAgeMinutes int    `toml:"min_age_minutes"` // 1..10080, default 120
}
```

### Custom Plugin Schema (`[supervisor.plugins.<name>]`)

```go
type SupervisorCustomPlugin struct {
	Enabled bool           `toml:"enabled"` // default false
	Skill   string         `toml:"skill"`   // path to .md skill file (required when enabled)
	When    string         `toml:"when"`    // optional trigger summary
	Notes   string         `toml:"notes"`   // optional operator notes
	Config  map[string]any `toml:"config"`  // optional freeform TOML table
}
```

### Trust Boundary, Layering & Unknown Keys

- **Local-only enforcement:** `supervisor` remains excluded from `committableKeys` (`internal/config/enterprise.go:169`). Because `knownBelow` (`internal/config/decode.go:253`) walks `map` fields into their element type and stops at `any`, `refuseCommittedNonAllowlisted` refuses every key under `[supervisor.<builtin>]` and `[supervisor.plugins.<name>.*]` (table, dotted key, or inline table) in committed `.agents/lotan.toml` before decode, naming the key and local layer without echoing values.
- **Layer merging (`decodeSupervisor`):**
  - Each built-in plugin table decodes into its struct field (preserving omitted lower-layer scalars; `alerts.sources` preserves its name-by-name and field-by-field merge).
  - `plugins` merges by plugin name: if `<name>` already exists from `~/.lotan/config.toml`, clone its `Config` map, decode only the keys present in the higher layer via `decodeFields`, and merge top-level keys of `config` (higher layer overrides matching keys while preserving untouched keys). This allows defining `[supervisor.plugins.foo]` globally (`skill = "..."`, `enabled = false`) and toggling `enabled = true` per repo.
- **Validation (`validateSupervisor`):** Every refusal names the offending dotted key and never echoes paths, patterns, or freeform values:
  - `closeout`: `max_rebase_rounds` in `1..10`, `max_fix_rounds` in `0..10`, `release_please_wait_minutes` in `1..30`.
  - `deploy`: `persona` matches `^[a-z0-9][a-z0-9-]{0,63}$`.
  - `self_release`: `source_repo` (when non-empty) passes `validateAlertPath` (non-empty, no control chars, no `~user`); `tag_prefix` non-empty, no whitespace/control chars, valid git ref prefix (passes `badRefName(prefix + "0.0.0") == ""`).
  - `vault`: `renew_interval_minutes` in `1..1440`.
  - `host_hygiene`: `tmp_dir` non-empty, absolute or `~/...`, no control chars; `prune_percent` in `1..99`; `alert_percent` in `1..99` and `>= prune_percent`; `min_age_minutes` in `1..10080`.
  - `plugins.<name>`:
    - `<name>` matches `^[a-z0-9][a-z0-9._-]{0,63}$` and does NOT collide with any built-in `Name`, built-in `CLIVerb`, `"plugins"`, or `"heartbeat"`.
    - `skill`: required when `enabled == true`; when non-empty, passes `validateAlertPath` and must end with `.md`.
    - `when`, `notes`: no control characters (`hasControl`), max 1024 bytes each.
- **Unified standalone loader (`LoadSupervisor(home string) (Supervisor, error)`):**
  - Opens `~/.lotan/config.toml` through `readUserGlobalLayer` (`0600`, regular, owner-owned, single-link, non-symlink).
  - Missing file or absent `[supervisor]` returns `DefaultSupervisor(), nil`.
  - Decodes `[supervisor]` via `decodeSupervisor`, rejects any unknown key under `supervisor.*`, and runs `validateSupervisor`.
  - `LoadSupervisorAlerts(home)` and `LoadSupervisorRenovate(home)` remain scoped to their own subtable's unknown keys and validation (so sibling tables under `[supervisor]` remain tolerated by those legacy standalone loaders and `TestLoadSupervisorRenovate/sibling_alerts_table_tolerated` stays green), while all new CLI commands and `lotan supervisor plugins` use `LoadSupervisor(home)`.

---

## 3. CLI Contract (`internal/cli/supervisor_cmd.go`, `internal/cli/config_cmd.go`)

### Verb Dispatch

`runSupervisorSubcommand` dispatches:
- `heartbeat` → `runSupervisorHeartbeat` (unchanged)
- `plugins` → `runSupervisorPlugins`
- Built-in plugin verbs (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`) → `runSupervisorBuiltinPlugin(verb, ...)`
- `-h`, `--help` → `supervisorUsage(stdout)`

All plugin commands (`plugins` and the 7 built-in verbs):
- Are strictly read-only (create no files or directories).
- Accept both `lotan --json supervisor <verb>` and `lotan supervisor <verb> --json`, plus global `--repo`, `--config`, `--state-dir`.
- Resolve scope identically via `supervisorInRepoScope(opts)`: inside a git repo or with `--repo`/`--config` → `resolveConfig(opts)` (`scope: "repo"`, `repo_root: cfg.RepoRoot`); otherwise → `config.LoadSupervisor(home)` (`scope: "user"`, `repo_root: ""`).
- Exit `0` on success, `2` (`exitError`/`exitUsage`) on bad flags, invalid config, or committed-layer refusal.

### Unified `lotan supervisor plugins --json` (`schema: "lotan.supervisor.plugins/v1"`)

```json
{
  "schema": "lotan.supervisor.plugins/v1",
  "scope": "repo",
  "repo_root": "/abs/path/to/repo",
  "plugins": [
    {
      "name": "alerts",
      "kind": "builtin",
      "cli_verb": "alerts",
      "enabled": false,
      "active": false,
      "skill": ".lotan/skills/lotan-supervisor-alerts.md",
      "state_file": "/abs/home/.lotan/supervisor/alerts-state.json",
      "config": {
        "poll_interval_seconds": 600,
        "lookback_hours": 24,
        "drain_mode": "auto",
        "max_drain_priority": null,
        "sources": []
      }
    },
    {
      "name": "closeout",
      "kind": "builtin",
      "cli_verb": "closeout",
      "enabled": true,
      "active": true,
      "skill": ".lotan/skills/lotan-supervisor-closeout.md",
      "config": {
        "max_rebase_rounds": 3,
        "max_fix_rounds": 3,
        "auto_close_research_epics": true,
        "release_please_wait_minutes": 5
      }
    },
    {
      "name": "custom-ops",
      "kind": "custom",
      "enabled": true,
      "active": true,
      "skill": "/abs/home/.lotan/custom/custom-ops.md",
      "when": "each 10m cycle",
      "notes": "verify backup freshness",
      "config": { "bucket": "ops-backups" }
    }
  ]
}
```

- **Ordering:** Built-in plugins first (alphabetical by `name`), followed by custom plugins (alphabetical by `name`).
- **Custom plugin `skill` resolution:** Expand `~` via `fspath.ExpandUser`; if relative and `scope == "repo"`, resolve against `repo_root` (`filepath.Join(repoRoot, skill)`). `active` for a custom plugin is `enabled && skill != ""`.
- **Text output:** One scrubbed line per plugin (`<name> [<kind>]: enabled|disabled (active|inactive) skill=<path>`).

### Dedicated Per-Plugin `lotan supervisor <verb> --json` Schemas

- **`alerts` (`lotan.supervisor.alerts/v1`)** and **`renovate` (`lotan.supervisor.renovate/v1`)**: Preserved 100% verbatim for backwards compatibility.
- **`closeout` (`lotan.supervisor.closeout/v1`):** `schema`, `scope`, `repo_root`, `enabled`, `active`, `skill`, `max_rebase_rounds`, `max_fix_rounds`, `auto_close_research_epics`, `release_please_wait_minutes`.
- **`deploy` (`lotan.supervisor.deploy/v1`):** `schema`, `scope`, `repo_root`, `enabled`, `active`, `skill`, `require_approval`, `persona`.
- **`self-release` (`lotan.supervisor.self-release/v1`):** `schema`, `scope`, `repo_root`, `enabled`, `active`, `skill`, `source_repo` (expanded; falls back to `repo_root` when empty in repo scope), `tag_prefix`, `require_approval`.
- **`vault` (`lotan.supervisor.vault/v1`):** `schema`, `scope`, `repo_root`, `enabled`, `active`, `skill`, `renew_interval_minutes`, `escalate_interactive_auth`.
- **`host-hygiene` (`lotan.supervisor.host-hygiene/v1`):** `schema`, `scope`, `repo_root`, `enabled`, `active`, `skill`, `tmp_dir` (expanded), `prune_percent`, `alert_percent`, `min_age_minutes`.

### `lotan config` JSON (`internal/cli/config_cmd.go`)

Extend `configSupervisorDocument` to include `closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`, and `plugins` (non-nil `{}` when empty, non-nil `config: {}` per custom plugin). Update the four `TestConfigGolden` fixtures under `internal/cli/testdata/golden/TestConfigGolden/`.

---

## 4. Auto-Fingerprinting & Soft Refresh (`internal/prompts`, `internal/supervisor`)

### `resolveSupervisorSkill` (`internal/prompts/prompts.go:272`)

Replace the hardcoded `lotan-supervisor-alerts` list with automatic discovery:

1. **Core bodies (`<coreRoot>/.lotan/skills/`):** Read directory `<coreRoot>/.lotan/skills/` (non-fatal if absent) and include every entry where `strings.HasPrefix(name, "lotan-supervisor") && strings.HasSuffix(name, ".md")` and `fspath.IsRegularFile(path)` is true (follows symlinks on core bodies, matching existing behavior).
2. **Core references (`<coreRoot>/.lotan/skills/lotan-supervisor*/references/`):** For every directory entry under `<coreRoot>/.lotan/skills/` whose name starts with `"lotan-supervisor"`, enumerate immediate regular `.md` leaves under `<entry>/references/` via `appendCoreReferenceLeaves` (no symlink traversal, read via `readCoreReference`).
3. **3-layer overlays:** Across `overlay.Layers(globalDir, repoRoot, repoHomeDir)` (skipping `.agents/overlay` when `cfg.Repo.Mode == config.RepoModeStealth`), discover matching `skills/lotan-supervisor*.md` (regular non-symlink via `os.Lstat` + `readCoreReference`) and `skills/lotan-supervisor*/references/*.md`. When a layer contributes at least one file, include `<layer.Root>/overlay.toml` if regular.
4. **Enabled custom plugin skill files:** For each entry in `cfg.Supervisor.Plugins` where `p.Enabled && p.Skill != ""`:
   - Expand `~` via `fspath.ExpandUser`; if relative, join with `cfg.RepoRoot`; clean path.
   - If `fspath.IsRegularFile(resolved)` is true, add to `files` (read via `readRegularFile` with `O_NONBLOCK` and 16 MiB cap). Disabled custom plugins are not fingerprinted so editing an unused custom skill does not spam live supervisors.
5. Deduplicate by `f.path`, sort byte-wise by `f.path`, hash `path || bytes || \x00` with SHA-256. Return `"", nil` when `len(files) == 0`. `Prompts.SupervisorSkill` stays independent of `Prompts.Supervisor` (never triggers `[compact]` resets).

### Generalized Soft-Refresh Notice (`internal/supervisor/brief.go:57`)

Update `Notice(digest string)` to:
```
lotan: supervisor skill updated (<digest12>) — soft refresh in place: re-read .lotan/skills/lotan-supervisor.md and re-run lotan supervisor plugins --json (do not reset context)
```
Preserves the exact security invariant: fixed static text plus 12 lowercase hex digits only; no plugin names, paths, or config values ever reach `WriteChars`.

---

## 5. Skill Contract & Slimmed `lotan-supervisor.md`

### Built-in Plugin Skill Contract (All 7 Built-in Skills)

- Path: `.lotan/skills/lotan-supervisor-<cli-verb>.md`
- Frontmatter: `name`, concise third-person `description` with negative trigger ("Not for direct model invocation; load only when `lotan supervisor plugins --json` or `lotan supervisor <verb> --json` reports `active: true`."), and `disable-model-invocation: true`.
- Structure: Canonical XML sections (`<when-to-use>`, `<inputs>`, `<workflow>`, `<outputs>`, `<stop-conditions>`, optional `<references>`), body ≤ 250 lines.
- Adapter: Rendered to `.agents/skills/lotan-supervisor-<cli-verb>/SKILL.md` by `mise run go:adapters:render`, inheriting `disable-model-invocation: true` (**0 passive context bytes**).
- The 5 new skills:
  1. `lotan-supervisor-closeout.md` — Single-flight background `release-mechanic` closeout for `epic/<id>` PRs (OpenSpec archive, rebase capped at `max_rebase_rounds`, Conventional Commit title, `terminal_gate` + CI fix loop capped at `max_fix_rounds`, Release Please PR handling with `release_please_wait_minutes`), plus research epics without an `epic/<id>` branch and non-drained finished research epics (gated on `auto_close_research_epics`).
  2. `lotan-supervisor-deploy.md` — Background `persona` subagent running `lotan-deploy` `prepare`, single approval prompt when `require_approval: true`, detached worktree execution and live verification, bead closure & downstream unblock.
  3. `lotan-supervisor-self-release.md` — Unblocking `lotan` patch releases from `source_repo` (containing `cmd/lotan`) when `RELEASE_HOLD` is absent at target SHA, tagging `<tag_prefix>X.Y.Z` (asking human first if `require_approval: true`), waiting for `release.yml`, checksum install + `lotan init --user --yes` + `verify`, confirming re-exec of every local conductor PID, clearing waiting runs.
  4. `lotan-supervisor-vault.md` — Vault session keepalive on `renew_interval_minutes` cadence (`vault token renew` / `vault token lookup`), re-auth or human escalation when interactive auth is required and `escalate_interactive_auth: true`, never logging or echoing tokens.
  5. `lotan-supervisor-host-hygiene.md` — Single-owner-per-host `tmp_dir` cleanup: prune dead temp/pytest dirs untouched > `min_age_minutes` when usage > `prune_percent` (never touching bind-mounted container dirs), alert human > `alert_percent`.
- Existing `lotan-supervisor-alerts.md` and `lotan-supervisor-renovate.md` receive a minimal update referencing `lotan supervisor plugins --json` alongside their dedicated commands.

### Slimmed `.lotan/skills/lotan-supervisor.md`

Retains only core floor-manager behavior (~120–140 lines, well under the 250-line budget):
- **Instances:** discovery (`GET /api/v1/clients`, `~/.lotan/repos/<key>/`) and explicit targeting (`--repo`, `git -C`, `ssh`).
- **Plugin gate & soft refresh:** On startup and each 10-minute cycle, run `lotan supervisor plugins --json` (and `lotan --repo <root> supervisor plugins --json` per managed instance). For every entry with `active: true`, read and follow its `skill` file using its `config` (or `lotan supervisor <cli_verb> --json`); skip and never load any plugin with `active: false`. On `lotan: supervisor skill updated (<digest>)` or `prompts_supervisor_skill` / `supervisorSkillFingerprint` change, soft-refresh in place (re-read `lotan-supervisor.md`, re-run `lotan supervisor plugins --json`, load/unload plugin skills; never reset context).
- **Core unblock mandate:** diagnose, clear stale exhaustions, unstick wedged branches (cap 1 clean reset) & hung panes, answer routine pane questions, admit upstream blockers.
- **Watching & heartbeat:** background SSE / `reports.jsonl` watcher, 10-minute timer, hub bearer auth, best-effort `lotan supervisor heartbeat`, background long waits, clean primary checkouts.
- **Outputs & stop conditions:** periodic 10m drain status + usage table, conditional plugin activity summaries, hand-off summaries, and stop conditions (noting that plugin-authorized actions follow their active plugin skill).

---

## 6. Failure Modes & Security Boundaries

| Failure mode | Behavior / Mitigation |
| --- | --- |
| Committed `.agents/lotan.toml` sets any `[supervisor.<builtin>]` or `[supervisor.plugins.<name>]` | `refuseCommittedNonAllowlisted` refuses the layer before decode (exit `2`), naming the key and local layer without echoing values. |
| Custom plugin name collides with a built-in plugin or CLI verb (e.g. `alerts`, `self-release`, `plugins`, `heartbeat`) | `validateSupervisor` refuses the config naming `supervisor.plugins.<name>`. |
| Custom plugin enabled without `skill` or with non-`.md` / `~user` / control-char path | `validateSupervisor` refuses the config naming `supervisor.plugins.<name>.skill`. |
| Custom plugin `skill` points to a FIFO, device node, or >16 MiB file | `prompts.Resolve` reads through `readRegularFile` (`O_NONBLOCK` + 16 MiB cap); never hangs a tick. |
| Untrusted text in custom plugin `notes`/`when`/`skill` reaching pane briefs | `supervisor.Notice()` emits only fixed text + 12-char hex digest; `lotan supervisor plugins` text output scrubs terminal escapes via `term.ScrubTerminalText`. |
| Unconfigured repo after upgrade (5 extracted workflows now default off) | Clean opt-in behavior: `lotan supervisor plugins --json` reports `enabled: false, active: false`, zero unexpected deploys/merges/releases/cleanups occur until the operator opts in locally. |

---

## 7. Behavior-Driven Testing Strategy

Per `AGENTS.md` and `docs/testing.md`, test observable behavior through public interfaces and native static validators — zero prose assertions, zero static config-inventory tests, test fakes in `fake*.go` only:

- **`internal/config`:**
  - Built-in defaults for all 7 plugins (`enabled = false` and exact default field values) and empty `Plugins` map.
  - Committed-layer refusal (table, dotted key, inline table) for each new built-in plugin and `[supervisor.plugins.<name>]` (including nested `config.*`).
  - Two-layer local override merging (`~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml`) for built-in plugins and custom plugins (including partial `config` map key merging).
  - Validation refusals for out-of-range/invalid fields on all 5 new built-ins, custom plugin name collisions with built-ins/verbs, missing `skill` when enabled, bad `skill` suffix/path, control characters in `when`/`notes`.
  - `LoadSupervisor(home)` private-file enforcement (`0600`, regular, owner-owned, non-symlink), absent-file defaults, unknown-key refusal, and `BuiltinSupervisorPlugins()` / `LookupBuiltinSupervisorPlugin()` contract.
- **`internal/cli`:**
  - `lotan supervisor plugins --json` and text output in both repo scope (with per-repo overrides and custom plugins) and outside-git user scope (`stubGit`), verifying schema `lotan.supervisor.plugins/v1`, ordering, `active` flags, expanded paths, read-only behavior, and exit `2` on invalid/committed config.
  - Per-plugin `lotan supervisor <verb> --json` and text output for all 5 new verbs (`closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`) plus regression coverage for `alerts` and `renovate`.
  - Updated `TestConfigGolden` fixtures.
- **`internal/prompts` & `internal/supervisor`:**
  - `prompts.ResolveAt` auto-discovers `lotan-supervisor*.md` (including new built-in skills and `lotan-supervisor-renovate.md`), `lotan-supervisor*/references/*.md`, 3-layer overlays (skipping `.agents/overlay` in stealth), and enabled custom plugin skill files (ignoring disabled custom plugins), while keeping `Prompts.Supervisor` unchanged.
  - `supervisor.Notice()` emits the generalized `lotan supervisor plugins --json` text and rejects non-hex digests.
- **Native static validators:** `mise run go:generate`, `mise run go:adapters:render`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:context:lint` (verifying 0 passive bytes for all 7 built-in plugin skills and `lotan-supervisor.md` ≤ 250 lines), `mise run go:lint`, `mise run repo:lint`, and `mise run go:test`.
