# Design: `agy` Fallback Worktree Resolution & User-Scope Agent Parity (`agy-fallback-worktree-resolution`)

## Architecture Overview

This design resolves `google-ai-ultra` → `agy` fallback delegation across consumer git worktrees, stealth repositories, and user-scope sessions by unifying four layers:

```text
  lotan init/update/verify --user (ScopeUser)
    ├── ~/.gemini/config/plugins/lotan/agents/agy-<name>.md   (17 canonical, body inlined)
    └── $PI_CODING_AGENT_DIR/agents/lotan/<name>.md           (17 canonical, body inlined)

  lotan activate --user
    └── merges ONLY subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}
        into $PI_CODING_AGENT_DIR/settings.json (preserves defaultProvider/Model, packages, etc.)

  lotan init/update/verify (ScopeRepo) + mise run go:adapters:render
    ├── .agents/agy-agents/agy-<name>.md                      (tracked; worktree-safe; overlay add/append/override)
    ├── .agents/agents.json -> {"entries":[{"path":".agents/agy-agents"}]}
    └── retires generated legacy .lotan/agy-agents/agy-*.md   (marker-verified O_NOFOLLOW)

  Pi worker pane (reviewer-routing.ts)
    ├── reviewerBindings & persona defs: cwd -> $LOTAN_RENDERED_ROOT -> $PI_CODING_AGENT_DIR
    ├── launch.mjs: cwd/.lotan -> $LOTAN_ASSETS_ROOT/.lotan -> $LOTAN_REPO/.lotan -> ~/.lotan
    ├── personas: 4 review + 12 build canonical + dynamic overlay roles (skipped in LOTAN_STEALTH=1)
    ├── fail-closed agy gate: ~/.gemini/config/plugins/lotan/agents/ | ~/.gemini/config/agents/
    │                         | non-escaping realpath(cwd/.agents/agents.json entries)
    ├── blocking single-call agy rewrite: { async: false, tasks: [{ agent, task }] } (pi-subagents 0.91.0)
    └── launch.mjs -> `lotan tiers resolve --agy <persona> --json` (Go internal/tiers, 4-layer + stealth)
                   -> `agy --agent agy-<persona> --model <m> --effort <e> -p <prompt> --output-format json`
```

---

## Component Contracts

### 1. Split-Root, 4-Layer, and Stealth `agy-tiers.toml` Resolution (`internal/tiers/load.go`, `internal/tiers/agy.go`)

Currently `LoadLayered` (`internal/tiers/load.go:127-134`) only initializes `l.agy` when `opts.RepoRoot != ""` and stores only `opts.CoreRoot`, so `loadAgy` (`internal/tiers/agy.go:47`) reads both `.lotan/adapters/agy-tiers.toml` and `.agents/agy-tiers.toml` from `CoreRoot` and skips `agy` entirely in stealth/user scope.

- Export `const AgyOverridePath = ".agents/agy-tiers.toml"` (currently unexported `agyOverridePath` at `internal/tiers/agy.go:18`).
- Replace `agyState.root` (`internal/tiers/agy.go:20-26`) with all four layer directories:
  ```go
  type agyState struct {
      coreRoot    string
      globalDir   string
      repoRoot    string
      repoHomeDir string
      once        sync.Once
      ladder      *Ladder
      err         error
  }
  ```
- In `LoadLayered` (`internal/tiers/load.go:127-134`): whenever `opts.CoreRoot != ""`, resolve `absCore` (and `absRepo` when `opts.RepoRoot != ""`) and attach `l.agy = &agyState{coreRoot: absCore, globalDir: opts.GlobalDir, repoRoot: absRepo, repoHomeDir: opts.RepoHomeDir}`. Do **not** short-circuit when `opts.RepoRoot == ""` so stealth (`CoreRoot = ~/.lotan/user-assets`, `RepoRoot = ""`) and user scope (`CoreRoot = ~`, `RepoRoot = ""`) still load core and trusted home `agy-tiers.toml` layers.
- In `(*Ladder).loadAgy(s *agyState)` (`internal/tiers/agy.go:43-74`): read and merge up to four layers in precedence order (matching `tiers.toml`):
  1. `<coreRoot>/.lotan/adapters/agy-tiers.toml` (only this layer permits `named_agents`, stripped after decode).
  2. `<globalDir>/agy-tiers.toml` when `globalDir != ""` (opened via `readPrivate` / `fspath.OpenPrivateRegular`: `0600`, owned by user, no symlinks/hardlinks; `ENOENT` skipped; unsafe fails closed).
  3. `<repoRoot>/.agents/agy-tiers.toml` when `repoRoot != ""` (skipped in stealth and user scope).
  4. `<repoHomeDir>/agy-tiers.toml` when `repoHomeDir != ""` (opened via `readPrivate`).
- `tiers.Load(root)` (`CoreRoot: root, RepoRoot: root`) remains 100% backward compatible.

---

### 2. User-Scope Inlined Gemini & Pi Persona Agents and `agy` Overlay Composition (`internal/adapters/`, `internal/overlay/`, `internal/install/`)

#### 2.1 Overlay Composition Marker Helper (`internal/overlay/overlay.go`)
Add `HasCompositionMarker(content []byte) bool` beside `CompositionMarker` (`internal/overlay/overlay.go:46-52`), reporting whether `content` contains `"<!-- lotan-overlay-append: "` or `"<!-- lotan-overlay-override: "`.

#### 2.2 User-Scope Inlined Persona Renderers (`internal/adapters/user_agents.go`)
Add exported path helpers and pure render functions parallel to `RenderUserGeminiSupervisorSkills` (`internal/adapters/skill.go:54-59,169-214`):
```go
const (
    UserGeminiAgentsRoot = ".lotan/harness/gemini/plugins/lotan/agents"
    UserPiAgentsRoot     = ".lotan/harness/pi/agents/lotan"
)

func UserGeminiAgentPath(name string) string { return UserGeminiAgentsRoot + "/agy-" + name + ".md" }
func UserPiAgentPath(name string) string     { return UserPiAgentsRoot + "/" + name + ".md" }

func RenderUserGeminiAgents(entries []archive.Entry) ([]archive.Entry, error)
func RenderUserPiAgents(entries []archive.Entry) ([]archive.Entry, error)
```
- **Synthetic-fixture guard:** Both functions first verify `entries` contains `ConfigPath` (`.lotan/adapters/adapter.toml`) and at least one canonical `.lotan/personas/<name>.md` entry before calling `newRenderer(entries, nil)`, returning `(nil, nil)` otherwise (preserving minimal synthetic fixtures in `internal/install/*_test.go`).
- **`RenderUserGeminiAgents`:** Returns `(nil, nil)` if `r.patterns["agy"] == ""`. For each sorted canonical persona `name` in `sources["personas"]` (excluding `lotan-research`, which is a skill, not a persona):
  - Renders the `agy` YAML frontmatter (`name: "agy-<name>"`, YAML-quoted `description`, `model` alias from `named_agents` / `"inherit"`, role-appropriate `tools` matching `addAgy`), `GeneratedMarker`, and `contextBriefSection`.
  - Strips `pointerLine` and appends `\n\n` + `stripFrontmatter(r.byPath[".lotan/personas/"+name+".md"])` + `\n`.
  - Emits at `UserGeminiAgentPath(name)` → installed by `ScopeUser` at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md`.
- **`RenderUserPiAgents`:** For each sorted canonical persona `name` in `sources["personas"]`:
  - Calls `r.renderOne("personas", name, "", UserPiAgentPath(name))` (producing full Pi YAML frontmatter `name`, `description`, `model`, `thinking`, `excludeTools`, `GeneratedMarker`, `## Context brief`, `## Tool binding`, `## Step protocol`).
  - Strips `pointerLine` (`Read .lotan/personas/<name>.md now and follow it exactly.`) and appends `\n\n` + `stripFrontmatter(r.byPath[".lotan/personas/"+name+".md"])` + `\n`.
  - Emits at `UserPiAgentPath(name)` → installed by `ScopeUser` at `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` (recursively discovered by `pi-subagents`, overridden by project `.agents/agents/<name>.md`, never touching user-owned `$PI_CODING_AGENT_DIR/agents/*.md`).
- **Why inlining:** Every `.lotan/personas/*.md` is 1.8–5.0 KB (50 KB across all 17). `agy --agent` only loads the selected agent's body into system prompt context (zero passive bloat for other agents). Inlining eliminates an extra `read_file` turn, works identically under `lotan init --user` AND stealth-only `lotan init --stealth` (where `StealthTarget` has `Scope: ScopeUser` with `Root: ~/.lotan/user-assets` and never populates `~/.lotan/personas/`), and avoids any workspace-root `read_file` issues in consumer worktrees without `.lotan/`.

#### 2.3 Repo-Scope `agy` `append`/`override` Overlay Composition (`internal/adapters/overlay.go`)
- In `addOverlay` (`internal/adapters/overlay.go:147-178`): when `asset.Kind == overlay.Persona && asset.Mode() != overlay.ModeAdd && r.patterns["agy"] != ""`, in addition to recording `composed[asset.Destination]` (`.agents/agents/<name>.md`), also record `agyComposed[agyDest]` where `agyDest = strings.Replace(r.patterns["agy"], "{name}", asset.Name, 1)`.
- Add `r.composeAgy(dest string, steps []overlay.Asset, assets overlay.Overlay) error`: finds the rendered `agy` entry in `r.out`, strips `pointerLine` from its header (keeping its YAML frontmatter, `GeneratedMarker`, and `## Context brief`), resolves the base persona body (from `r.byPath[".lotan/personas/"+name+".md"]` or an earlier layer's `add` overlay source), applies each `append`/`override` step with `overlay.CompositionMarker`, and replaces `r.out[i].Content`.
- Read-only review tool safety (`addAgy` granting only `[read_file, list_dir, grep_search, find_by_name]` when `role == "review"`) is preserved unconditionally.

#### 2.4 Moving Repo-Scope `agy` Agents to Tracked `.agents/agy-agents/` & Retiring Legacy `.lotan/agy-agents/`
- `.lotan/adapters/adapter.toml:7`: change `personas = ".lotan/agy-agents/agy-{name}.md"` to `personas = ".agents/agy-agents/agy-{name}.md"`.
- `.lotan/adapters/templates/agy-persona.md.tmpl`: add optional `{{source_fallback}}` on the pointer line:
  ```markdown
  Read `{{source}}`{{source_fallback}} now and follow it exactly.{{context_brief}}
  ```
  In `addAgy` (`internal/adapters/render.go:397-436`), set `source_fallback` to `" (or \`~/.lotan/personas/" + name + ".md\` if \`.lotan/\` is absent in a worktree)"` when `strings.HasPrefix(source, lotanCore+"/personas/")` (empty for overlays and `lotan-research`). Because `pointerLine` (`^Read .* now and follow it exactly\.\n\n?`) still matches, `composeAgy` strips it cleanly; in `absolutePointers` (`internal/adapters/overlay.go:114-125`, stealth mode), strip the ` (or \`~/.lotan/... worktree)` suffix when rewriting `.lotan/` to `<coreRoot>/.lotan/` so stealth pointers remain clean absolute paths. Synthetic test templates omitting `{{source_fallback}}` continue to work because `renderTemplate` (`internal/adapters/yaml.go:57-69`) ignores unused mapping keys.
- **User-scope install, destinations & verify wiring (`internal/install/scope.go`, `internal/install/harness.go`, `internal/install/verify.go`):**
  - `expectedEntries(ScopeUser)` appends `adapters.RenderUserGeminiAgents(es)` and `adapters.RenderUserPiAgents(es)` alongside `RenderUserSkills` and `RenderUserGeminiSupervisorSkills`.
  - Both prefixes lie under `.lotan/harness/{gemini,pi}/`, so `IsHarnessPath` is `true` (owned unconditionally by user scope, created with `0700` dirs via `O_NOFOLLOW`, never counted toward `Installed`, never touched by `ScopeRepo`).
  - `Target.HarnessDestinations()` (`internal/install/harness.go:186-198`): when `t.Scope == ScopeUser && t.Harness.Pi != ""`, append `HarnessDestination{Root: adapters.UserPiAgentsRoot, Path: t.Path(adapters.UserPiAgentsRoot)}` (deduplicated before sorting) so `lotan init --user` plans, reports, and `--json` `harness` arrays explicitly name `.lotan/harness/pi/agents/lotan -> $PI_CODING_AGENT_DIR/agents/lotan` alongside `.lotan/harness/gemini/plugins/lotan` (which already covers its `agents/` subtree) and `.lotan/harness/pi/extensions/lotan`. Update `internal/install/gemini_test.go` (`len(dests) == 3`, sorted).
  - `verifyWith` (`internal/install/verify.go:154-162`): `.lotan/harness/gemini/plugins/lotan` is already in `archive.Roots` (so `unexpectedUnder` already audits `~/.gemini/config/plugins/lotan/agents/`). Because `.lotan/harness/pi/agents/lotan` is dynamically rendered (not a checked-in payload root), add `unexpectedUnder(t, adapters.UserPiAgentsRoot, expected, &tracking)` when `t.Scope == ScopeUser`, auditing `$PI_CODING_AGENT_DIR/agents/lotan/` exclusively without ever reading sibling `$PI_CODING_AGENT_DIR/agents/*.md`.
- **Legacy `.lotan/agy-agents/` detection & clean retirement (`internal/install/verify_adapters.go`, `internal/install/legacy_agy.go`, `internal/install/reconcile.go`, `internal/install/overlay_formulas.go`, `internal/update/publish.go`):**
  - In `obsoleteAdapters` (`internal/install/verify_adapters.go:34-41`, `ScopeRepo`): append retired pattern `".lotan/agy-agents/agy-{name}.md"` (deduplicated) so `lotan verify` reports leftover marker-bearing `.lotan/agy-agents/agy-*.md` as `Unexpected` (never judging unmarked files or symlinks).
  - Add `retireLegacyAgyAgents(t Target, before Report, replacements map[string]archive.Entry, allow func(string) bool, rep *ReconcileReport) error` in `internal/install/legacy_agy.go`:
    - Iterates `Unexpected` assets in `before.Assets` matching `.lotan/agy-agents/agy-<name>.md` whose replacement `.agents/agy-agents/agy-<name>.md` exists in `replacements` and `Matches` on disk. When `allow != nil`, skips any path where `!allow(a.Path)`.
    - Walks `.lotan/agy-agents` with `walkNoFollow`, opens the leaf with `O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC`, verifies regular file + `adapters.HasGeneratedMarker` + pinned `(Dev, Ino, Ctim)` before `unix.Unlinkat` (mirroring `legacy_personas.go`), appends the path to `rep.Retired` (NOT `rep.Removed`, which `init_cmd.go:385-387` reserves for `"removed retired overlay formula:"`, whereas `init_cmd.go:391-393` renders `rep.Retired` as `"retired     " + p`), removes every retired path from `rep.Unexpected` directly inside `retireLegacyAgyAgents` (working identically for both `fresh == true` and `fresh == false` in `reconcile.go:271-277`), sorts `rep.Retired`, and best-effort removes `.lotan/agy-agents` with `unix.Unlinkat(..., unix.AT_REMOVEDIR)` when empty.
    - Called with `allow = nil` from `finishReconcile` (`reconcile.go`, covering `Install`, `Reconcile`, and the detached temp worktree in `PublishRepoAssets` where `stage` already runs `git rm --cached --ignore-unmatch` on `rep.Retired`), and called with `allow = local` (guarded on `local != nil`) from `reconcileLocal` (`overlay_formulas.go`) so `ReconcileLocal` NEVER unlinks git-tracked `.lotan/agy-agents/` files in a primary checkout.
    - Leaves unmarked user files untouched and never blocks reconciliation (unlike `.pi/agents/`, `.lotan/agy-agents/` does not shadow `.agents/agy-agents/`).
  - In `internal/update/publish.go`:
    - In `publisher.reconcileLocal` (`publish.go:247-266`): include corresponding legacy `.lotan/agy-agents/agy-<name>.md` paths (derived from `.agents/agy-agents/agy-<name>.md` entries) in the `p.ignored(t.Root, paths)` query. Because `git check-ignore` never matches git-tracked paths, `local(path)` returns `true` exclusively for gitignored/untracked legacy `.lotan/agy-agents/agy-*.md` (enabling split-install consumer repos like `zaphon`/`tevel` to retire them in place without ever touching tracked files).
    - In `mergeReports` (`publish.go:342-352`): fold `local.Retired` into `out.Retired` (`out.Retired = append(slices.Clone(published.Retired), local.Retired...)`; `sort.Strings(out.Retired)`).
- **Persona linter & adaptercheck (`internal/personalint/lint.go`, `internal/personalint/owned.go`, `internal/adaptercheck/main.go`):**
  - `internal/personalint/lint.go:108-115` (`ownedTarget`): add `{".agents/agy-agents/", "agy-"}` ahead of `{".lotan/agy-agents/", "agy-"}`.
  - `internal/personalint/owned.go:286` (`lintRendered`): accept either `` bytes.Contains(data, []byte("`"+source+"`")) `` OR `overlay.HasCompositionMarker(data)` so composed `append`/`override` persona adapters (Pi and Agy) pass `lotan persona lint`.
  - `internal/adaptercheck/main.go:211` already scans `.lotan/agy-agents/agy-{name}.md` as a legacy managed pattern, so `mise run go:adapters:render` automatically reaps committed `.lotan/agy-agents/agy-*.md` in `lotan` itself and renders `.agents/agy-agents/agy-*.md` + `.agents/agents.json`.

---

### 3. User-Scope Pi Settings Activation: `lotan activate --user` (`internal/activation/`, `internal/cli/activate_cmd.go`)

#### 3.1 Pure Renderer (`internal/activation/render.go`)
Add `RenderUser(in Inputs) ([]byte, error)`:
- Resolves `names := in.Ladder.PersonaNames()`, `roles`, `providers := uniqueSorted(in.Ladder.Providers())`, and `defaultProvider` via `synthesizeProfile(in.Ladder, names)` (ignoring `in.Profile`).
- Decodes `in.Settings` via `existingSettings(in.Settings)` (`decodeOrdered` in `pyjson.go`, preserving key ordering and every top-level key such as `defaultProvider`, `defaultModel`, `packages`, `extensions`, `enabledModels`, `theme`, and every unrelated key inside `subagents`). Refuses non-object JSON or non-object `subagents`.
- Sets **only** three keys under `subagents`:
  - `subagents.agentOverrides` (using `defaultProvider`)
  - `subagents.agentOverridesByProvider` (all bound providers + `anthropic-account-2..10` mirrors)
  - `subagents.reviewerBindings` (all review personas across all bound providers)
- **Explicitly omits** `defaultProvider`, `defaultModel`, and `subagents.modelScope` so operator defaults and personal user agents under `~/.pi/agent/agents/*.md` are never overwritten or blocked by strict `modelScope`.
- Still validates `ValidatePersonaFloors` and `OrchestratorFloor` on the resolved provider bindings before returning rendered bytes.

#### 3.2 User-Scope Activator (`internal/activation/user.go`)
```go
type UserOptions struct {
    HomeDir string // optional override; empty resolves ~ via fspath
    PiDir   string // optional override; empty uses PI_CODING_AGENT_DIR (if abs) else <HomeDir>/.pi/agent
}

type UserResult struct {
    Settings string // resolved <PiDir>/settings.json
    Changed  bool
}

func ActivateUser(opts UserOptions) (UserResult, error)
```
- Resolves `HomeDir` and `PiDir` via `fspath.ResolvePrefix` (matching `internal/install/harness.go:108-119`).
- Finds user core root: `<HomeDir>` if `<HomeDir>/.lotan/adapters/adapter.toml` is a regular file, else `<HomeDir>/.lotan/user-assets` if `<HomeDir>/.lotan/user-assets/.lotan/adapters/adapter.toml` is a regular file; otherwise returns an error telling the operator to run `lotan init --user` (or `lotan init --stealth`).
- Loads the user-scope ladder via `tiers.LoadLayered(tiers.LoadOptions{CoreRoot: coreRoot, GlobalDir: filepath.Join(home, ".lotan")})` (loads core defaults + optional `0600` `~/.lotan/tiers.toml` + optional `~/.lotan/overlay/`; reads no repository files).
- Reads `<PiDir>/settings.json` via `unix.Open(..., unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)`:
  - `ENOENT` → `settingsData = nil`.
  - Symlink (`ELOOP`) or non-regular file → refusal error; nothing written.
  - Malformed JSON → refusal error; existing file untouched.
- Calls `RenderUser`. If `settingsData != nil && bytes.Equal(rendered, settingsData)`, returns `UserResult{Settings: settingsFile, Changed: false}, nil`.
- Creates `<PiDir>` without following symlinks (`fspath.OpenChildDir` walk from `/` with mode `0700`, refusing symlinks or missing home) and writes atomically via `fspath.WriteFileAt` preserving existing mode (`&^ 0o022`) or `0600` for a new file.

#### 3.3 CLI Wiring (`internal/cli/activate_cmd.go`)
- Add `--user` boolean flag (reusing `addScopeFlag(fs)`) AND declare `asJSON := opts.json; fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")` on the subcommand flag set (matching `fallback_cmd.go:137-140`, required because `newGlobalFlags` sets `SetInterspersed(false)` so `--json` after `activate` would otherwise exit `2`).
- Grammar: `lotan [--json] activate [--user] [--json] [profile]`.
- Behavior:
  - `lotan activate <profile>` (repo scope, unchanged; requires exactly 1 positional `<profile>`; refuses `--json` when `!userScope` with exit `2` and `--json applies to \`activate --user\` only`).
  - `lotan activate --user [--json]` (user scope; refuses any positional argument with exit `2`; supports `--json` before or after `activate`, emitting `{"schema":"lotan.activate.user/v1","settings":...,"changed":...}` or one-line stdout `activated user settings: wrote <path>` / `user settings already current: <path>`).

---

### 4. Go Single-Source-of-Truth Tier Resolver: `lotan tiers resolve` (`internal/cli/tiers_cmd.go`, `.lotan/scripts/antigravity_delegate/launch.mjs`)

#### 4.1 CLI Contract (`internal/cli/tiers_cmd.go`, `dispatch.go`, `argv.go`, `admission_cmd.go`)
- Register `tiersSubcommand = "tiers"` in `commandHandlers`, `offlineCommands` (`true` — zero telemetry startup cost on every subagent spawn!), `argv.go` `usage()`, `admission_cmd.go` `admissionRootUsage` `{...}` choice list (pinned 1-to-1 by `TestAdmissionRootUsageListsEverySubcommand` in `internal/cli/program_name_test.go:46-66`), and `internal/itaudit/manifests.go`.
- Declare `asJSON := opts.json; fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")` on `tiers resolve`'s flag set (matching `fallback_cmd.go:137-140`) so `--json` works both before `tiers` and after `tiers resolve` despite `SetInterspersed(false)`.
- Grammar:
  ```text
  lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family FAMILY] [--provider PROVIDER] [--user] [--json] <persona>
  ```
- Validation (exit `2` on usage error):
  - Unknown verb or missing/extra positional arguments.
  - Invalid `<persona>` (must match `^[a-z0-9][a-z0-9-]*$`).
  - `--family` without `--agy`, or `--provider` with `--agy`.
  - `--user` combined with explicit `--repo`.
- **Root & Stealth Resolution:**
  1. **`--user`:** `CoreRoot` = `home` (else `~/.lotan/user-assets`), `GlobalDir` = `~/.lotan`, `RepoRoot = ""`, `RepoHomeDir = ""`.
  2. **Stealth (`LOTAN_STEALTH == "1"` or resolved repo config sets `[repo] mode = "stealth"`):**
     - `RepoRoot = ""` (**never** reads checkout `.agents/tiers.toml`, `.agents/agy-tiers.toml`, or `.agents/overlay/`).
     - `CoreRoot` = `$LOTAN_ASSETS_ROOT` (when set and contains `.lotan/adapters/adapter.toml`) else `~/.lotan/user-assets` (else `home`).
     - `GlobalDir` = `~/.lotan` (tolerating unreadable `~/.lotan` if `LOTAN_STEALTH == "1"` inside a sandbox where `CoreRoot` was explicitly passed via `$LOTAN_ASSETS_ROOT`).
     - `RepoHomeDir` = `layout.RepoDir` when resolvable and readable.
  3. **Normal / Consumer Worktree (not stealth):**
     - Workspace `repoRoot`: explicit `--repo` if given; else `git rev-parse --show-toplevel` of `cwd` (so linked worktrees honor branch-local `.agents/{tiers,agy-tiers,overlay}`); else `$LOTAN_REPO` if set; else `""` (outside a git repo → user-scope fallback!).
     - `CoreRoot` = first candidate containing `.lotan/adapters/adapter.toml`:
       1. `repoRoot` (when non-empty)
       2. `$LOTAN_REPO` (primary checkout when in a consumer worktree)
       3. `filepath.Dir(layout.GitCommonDir)` (primary checkout discovered from git common dir when `$LOTAN_REPO` is unset)
       4. `$LOTAN_ASSETS_ROOT`
       5. `home` (`~/.lotan/adapters/...`)
       6. `filepath.Join(home, ".lotan", "user-assets")`
     - `GlobalDir` = `~/.lotan`, `RepoHomeDir` = `layout.RepoDir` (when `repoRoot != ""`).
- **Resolution & Validation:**
  - Calls `tiers.LoadLayered(opts)` and `adapters.ValidatePersonaFloors(ladder)` (and `ladder.ValidateAgy()` when `--agy`).
  - With `--agy`: picks `family` (`--family` or `ladder.AgyDefaultFamily()`), resolves `ladder.AgyBinding(persona, family)` (refusing unknown persona, empty family, missing binding, or invalid model/effort with exit `1`).
  - Without `--agy`: picks `provider` (`--provider` or `ladder.DefaultProvider()`), resolves `ladder.Persona(persona).Bindings[provider]` (exit `1` on unknown persona/provider).
- **Output:**
  - `--json` (schema `"lotan.tiers.resolve/v1"`):
    ```json
    {"schema":"lotan.tiers.resolve/v1","persona":"mid-engineer","tier":"balanced","target":"agy","family":"gemini","model":"gemini-4-neon-medium","effort":"medium"}
    ```
    (For Pi target: `"target":"pi","provider":"anthropic",...`, omitting `"family"`.)
  - Text: `<persona> (<tier>): <family|provider> <model> / <effort>\n`.

#### 4.2 `launch.mjs` Migration & `resolve.py` Retirement (`.lotan/scripts/antigravity_delegate/`)
- Update `.lotan/scripts/antigravity_delegate/launch.mjs`:
  - Replace `spawnSync("python3", [join(here, "resolve.py"), process.cwd(), persona], { encoding: "utf8" })` with:
    ```js
    const binding = spawnSync("lotan", ["tiers", "resolve", "--agy", persona, "--json"], { encoding: "utf8" });
    ```
  - Validate `binding.error == null && binding.status === 0`, parse JSON, assert `typeof model === "string" && model.trim() !== ""` and `typeof effort === "string" && effort.trim() !== ""`.
  - Keep `LOTAN_AGY_TASK_V2:` base64url envelope validation, `LOTAN_PI_AGY_PARENT_SESSION`, `LOTAN_PI_AGY_PERSONA`, `TRACEPARENT`, and `agy --agent agy-<persona> --model <model> --effort <effort> -p <prompt> --output-format json` unchanged.
- Delete `.lotan/scripts/antigravity_delegate/resolve.py` (no remaining callers anywhere in the repository; aligns with `openspec/specs/lotan/tiers/spec.md`: "the tier ladder has no Python reader"). `.lotan/scripts/antigravity_delegate/index.mjs` already delegates to `launch.mjs` and requires no structural change.

---

### 5. Lotan Pi Extension Routing (`reviewer-routing.ts`)

All changes live in `.lotan/harness/lotan/src/reviewer-routing.ts` (and `.lotan/harness/lotan/test/reviewer-routing.test.ts`):

1. **Canonical + dynamic overlay persona sets:**
   - Update `DELEGABLE_BUILD_PERSONAS` to all 12 canonical non-orchestrator author personas: adding `"architecture-documenter"`, `"ux-designer"`, `"video-producer"`.
   - Add `readOverlayPersonaRoles(cwd, env, home)`: reads `~/.lotan/overlay/overlay.toml` and (only when `env.LOTAN_STEALTH !== "1"`) `<cwd>/.agents/overlay/overlay.toml` (bounded <= 64 KiB, regular files, non-throwing). Parses `[personas.<name>]` tables, keeping `add`-mode entries (default when `mode` omitted) with valid `^[a-z0-9][a-z0-9-]*$` names excluding `"build-orchestrator"` and `"lotan-research"`. Adds `role = "review"` entries to the session's `reviewSet` and `role = "author"` entries to `buildSet`.
   - In `fallbackRoute` (`reviewer-routing.ts:580`), replace static `BUILD_SET.has(t.persona)` with the per-session dynamic `buildSet.has(t.persona)` so `add`-mode overlay `author` personas take the build branch instead of falling through to the review branch.
2. **Three-tier fallback (`cwd` → stealth → user scope):**
   - Add `home?: () => string` to `ReviewerRoutingDeps` (defaulting to `os.homedir`) so unit tests never read the host's real `~/.gemini` or `~/.pi`.
   - `piAgentDir(env, home)`: returns `env.PI_CODING_AGENT_DIR` when non-empty & absolute, else `join(home, ".pi", "agent")`.
   - `readReviewerBindings(cwd, env, home, reviewSet)`: checks `[join(cwd, ".pi", "settings.json"), env.LOTAN_RENDERED_ROOT ? join(env.LOTAN_RENDERED_ROOT, ".pi", "settings.json") : undefined, join(piAgentDir(env, home), "settings.json")]`, using the first file carrying valid non-empty `subagents.reviewerBindings` (accepting all personas in `reviewSet`, including overlay review personas).
   - `readPersonaDefinition(cwd, persona, env, home)`: searches `[join(cwd, ".agents", "agents"), join(cwd, ".pi", "agents"), env.LOTAN_RENDERED_ROOT ? join(env.LOTAN_RENDERED_ROOT, ".agents", "agents") : undefined, join(piAgentDir(env, home), "agents", "lotan")]` in order.
   - `findLaunchPath(cwd, env, home)`: searches `launch.mjs` in order: `cwd/.lotan` (and legacy `cwd/.shachar`), `$LOTAN_ASSETS_ROOT/.lotan`, `$LOTAN_REPO/.lotan`, `~/.lotan`.
3. **Fail-closed `agy` agent discovery gate (`discoverAgyPersonas(cwd, candidates, home)`):**
   - Collects discoverable `agy-<p>.md` directories that `agy` v1.6.1 will actually load from `cwd`:
     1. `join(home, ".gemini", "config", "plugins", "lotan", "agents")` (regular readable file check)
     2. `join(home, ".gemini", "config", "agents")` (regular readable file check)
     3. Workspace `<cwd>/.agents/agents.json` entries (when JSON parses with array `entries`): compute `realCwd = realpathSync(cwd)`; for each entry `path`, resolve `dir = resolve(cwd, entry.path)` and `realDir = realpathSync(dir)`; **reject** if `realDir !== realCwd && !realDir.startsWith(realCwd + sep)` (mirroring `agy`'s `customization.go:776` workspace containment check!). Within an accepted `realDir`, accept `agy-<p>.md` only if it is a regular file whose `realpathSync` also remains inside `realCwd`.
   - Registers `lotan-agy-<p>` ONLY for personas in `reviewSet ∪ buildSet` (excluding `build-orchestrator` and `lotan-research`) present in at least one accepted directory. When `launch.mjs` is missing or no agent is discoverable (e.g., before `lotan update --user` or inside a sandbox masking `~/.gemini`), zero `lotan-agy-*` agents register and calls stay safely on Pi/Claude.
4. **`pi-subagents 0.91.0` blocking single-call rewrite:**
   - Replace `input.workflow = "parallel"; input.args = { tasks: [...] };` (`reviewer-routing.ts:624-629`) with:
     ```ts
     if (blockingAgy) {
       input.tasks = [{ agent: input.agent, task: input.task }];
       delete input.agent;
       delete input.task;
     }
     ```
   - Update `agyEligible` (`reviewer-routing.ts:575`) from `Object.hasOwn(input, "args")` to `Object.hasOwn(input, "tasks")`.
   - `fitsWorkflowInput` already sizes `{ tasks: input.tasks, task: input.task }` against `WORKFLOW_INPUT_MAX_BYTES` (`16 KiB`).

---

### 6. `lotan fallback status` Diagnostics (`internal/cli/fallback_cmd.go`)

- Add `EffectiveReason string` (`json:"effective_reason,omitempty"`) to `agyFallbackPayload`.
- Pass `outsideRepo bool` (`layout.GitCommonDir == ""`) into `newAgyFallbackPayload` / `readAgyFallbackPayload`.
- When `(p.Active || p.Forced) && !p.Effective`, set `p.EffectiveReason` by priority:
  1. `u.APIMode()` → `"api-billing-mode"` (`API billing mode`)
  2. `u.AgyFallback == config.UsageAgyFallbackOff` → `"policy-off"` (`[usage] agy_fallback = "off"`)
  3. `!slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra)`:
     - `outsideRepo` → `"outside-repo-unconfigured"` (`google-ai-ultra not in [usage] auth_keys for this directory; pass --repo <target>`)
     - else → `"provider-unconfigured"` (`google-ai-ultra not in [usage] auth_keys`)
  4. `!agyAvailable` → `"agy-unavailable"` (`agy binary not on PATH`)
- When `p.Effective` is `true` OR `(!p.Active && !p.Forced)`, `p.EffectiveReason` stays `""` (omitted from JSON).
- In `renderAgyFallback`, render `  effective: false (<human text>)` when `p.EffectiveReason != ""`.

---

## Security, Failure Modes & Migration Notes

- **Untrusted-repo trust boundary preserved:** Under `LOTAN_STEALTH=1` or `[repo] mode = "stealth"`, both `lotan tiers resolve` (`internal/tiers`) and `reviewer-routing.ts` skip checkout `.agents/tiers.toml`, `.agents/agy-tiers.toml`, and `.agents/overlay/overlay.toml`. Home tier layers (`~/.lotan/{tiers,agy-tiers}.toml`, `~/.lotan/repos/<key>/{tiers,agy-tiers}.toml`) are read via `fspath.OpenPrivateRegular` (`0600`, owned, no symlink/hardlink).
- **Symlink safety everywhere:**
  - `lotan init/update --user` installs Gemini plugin agents and Pi agents through `O_NOFOLLOW` + `0700` dirs + atomic rename.
  - `lotan activate --user` refuses symlinked or non-regular `$PI_CODING_AGENT_DIR/settings.json` and corrupt JSON, leaving existing settings untouched.
  - `reviewer-routing.ts` mirrors `agy`'s `realpath` workspace containment check so symlinked `.lotan/agy-agents` never triggers broken `agy` spawns.
  - Legacy `.lotan/agy-agents/` retirement verifies `O_NOFOLLOW`, regular file, `GeneratedMarker`, and pinned `(Dev, Ino, Ctim)` before unlinking, leaving unmarked user files untouched.
- **OS Sandbox safety preserved:** `internal/sandbox/sandbox.go` continues masking `~/.gemini` and `~/.lotan`. Because `reviewer-routing.ts` checks file readability fail-closed, sandboxed workers gracefully skip `lotan-agy-*` registration and run subagents on Pi/Claude unless the operator explicitly opts in via `allow_credential_paths`.
- **Zero-downtime rollout / upgrade sequence:**
  1. Operator upgrades `lotan` binary and runs `lotan update --user` (or `ReleaseWatch` reconciles user scope): immediately installs inlined `~/.gemini/config/plugins/lotan/agents/agy-*.md`, `$PI_CODING_AGENT_DIR/agents/lotan/*.md`, updated `launch.mjs`, and updated Lotan Pi extension. Consumer repo worktrees immediately work via user-scope plugin agents before any consumer repo merges an asset PR!
  2. Operator optionally runs `lotan activate --user` once for user-scope Pi `subagents` bindings (`$PI_CODING_AGENT_DIR/settings.json`).
  3. On `lotan update` in each consumer repo, `PublishRepoAssets` opens an asset PR adding tracked `.agents/agy-agents/agy-*.md` and updating `.agents/agents.json` to `.agents/agy-agents`, while `reconcileLocal` cleans up gitignored legacy `.lotan/agy-agents/agy-*.md` in the primary checkout so `lotan verify` exits `0`.

---

## Behavioral Testing Strategy (`docs/testing.md`)

- **`internal/tiers` (`agy_test.go`, `load_test.go`):** Split `(CoreRoot, RepoRoot)` loading, stealth (`RepoRoot == ""`) ignoring `.agents/agy-tiers.toml`, trusted `0600` home `agy-tiers.toml` layering, and fail-closed refusal of mode-`0644`/symlinked home `agy-tiers.toml`.
- **`internal/adapters` (`user_agents_test.go`, `append_override_test.go`):** `RenderUserGeminiAgents` & `RenderUserPiAgents` inlined bodies (no repo-relative `.lotan/personas/` pointers, review read-only tools vs author tools, `lotan-research` excluded from user persona agents, synthetic-fixture no-op); `append`/`override` persona overlay composition into `.agents/agy-agents/agy-<name>.md` alongside `.agents/agents/<name>.md`; worktree fallback pointer in repo-scope `agy` adapters stripped in stealth `RenderStealth`.
- **`internal/install` (`expected_test.go`, `verify_test.go`, `verify_adapters_test.go`):** User-scope expected set includes Gemini plugin agents & Pi `agents/lotan/` agents; `verify --user` catches stray files under `~/.gemini/config/plugins/lotan/agents/` and `$PI_CODING_AGENT_DIR/agents/lotan/` while leaving sibling user-owned `$PI_CODING_AGENT_DIR/agents/custom.md` untouched; repo-scope `verify` + `reconcile` + `reconcileLocal` detect and retire generated `.lotan/agy-agents/agy-*.md` once `.agents/agy-agents/agy-*.md` matches, leaving unmarked files intact.
- **`internal/activation` & `internal/cli` (`user_test.go`, `activate_cmd_test.go`, `tiers_cmd_test.go`, `fallback_cmd_test.go`):** `lotan activate --user` merges only `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}` preserving existing keys (`defaultProvider`, `defaultModel`, `packages`, `extensions`, unrelated `subagents` keys), omits `modelScope`, is idempotent, refuses symlinks & corrupt JSON, respects `PI_CODING_AGENT_DIR` & stealth `~/.lotan/user-assets` fallback; `lotan tiers resolve` covers `--agy`, `--family`, `--provider`, `--user`, linked worktree without `.lotan/` honoring branch `.agents/agy-tiers.toml` & `.agents/overlay/`, stealth ignoring checkout `.agents/*`, floor refusal, exit `0`/`1`/`2`; `lotan fallback status` covers `effective_reason` across outside-repo, unconfigured repo, API mode, `policy = "off"`, and missing `agy`.
- **`.lotan/harness/lotan/test/reviewer-routing.test.ts`:** All 12 canonical build personas (`architecture-documenter`, `ux-designer`, `video-producer` included), dynamic repo/global overlay `author` & `review` personas (skipped under `LOTAN_STEALTH=1`), 3-tier fallback (`cwd` → stealth → user scope), fail-closed `agy` discovery gate (plugin, user dir, non-escaping workspace `.agents/agents.json`, symlink escape rejected, missing agents staying on Pi/Claude), blocking single-call rewrite to `{ async: false, tasks: [{ agent, task }] }`, and `launch.mjs` calling `lotan tiers resolve --agy`.

---

## IT Impact

- **Update** `internal/itest/seam_throttle_test.go` (`IT-THR-02` / `TestITThrAgyFallbackLatch`):
  - Keep all existing latch concurrency, conductor rotation, `agy`-off-PATH fail-closed, and manual on/off assertions intact.
  - Extend `IT-THR-02` with real compiled `lotan` checks across the modified seams (no new Tier-1 scenario slot added; stays well within the 15s per-scenario / 41-scenario count budgets):
    1. Run `lotan fallback status --json` from `$HOME` (outside any git repo) while the latch is active and assert `active: true`, `effective: false`, `effective_reason: "outside-repo-unconfigured"`; and inside the repo without `agy` on `PATH` assert `effective_reason: "agy-unavailable"`.
    2. Create a linked git worktree without `.lotan/` carrying a worktree-local `.agents/agy-tiers.toml` override and `.agents/overlay/` persona, run `lotan tiers resolve --agy <persona> --json` inside that worktree, and assert it resolves core defaults from the primary checkout layered with the worktree overrides; repeat with `LOTAN_STEALTH=1` and assert checkout `.agents/*` are ignored.
    3. Run `lotan init --user --yes` and `lotan activate --user` against a pre-populated `$PI_CODING_AGENT_DIR/settings.json` (carrying custom `defaultProvider`, `packages`, and a user-owned `$PI_CODING_AGENT_DIR/agents/custom.md`), and assert `~/.gemini/config/plugins/lotan/agents/agy-mid-engineer.md` and `$PI_CODING_AGENT_DIR/agents/lotan/mid-engineer.md` exist with inlined bodies, user keys and `custom.md` are preserved, `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}` are merged without `modelScope`, and `lotan verify --user` exits `0`.
  - Update `IT-THR-02` `SpecRefs` to cite ONLY existing canonical headings (in addition to its existing two refs) so `internal/itaudit/specs.go:108-183` resolves every ref cleanly against live canonical `openspec/specs/` and `go:it:audit -diff-base` passes with zero `spec-drift` (never reference unarchived `ADDED` delta headings until OpenSpec archive promotes them):
    - `openspec/specs/lotan/harness/spec.md#Dynamic N-provider cross-family reviewer routing`
    - `openspec/specs/lotan/harness/spec.md#Fallback subagent delegation via antigravity_delegate`
    - `openspec/specs/lotan/payload/spec.md#Three-layer overlays with opt-in \`append\` and \`override\` modes`
    - `openspec/specs/lotan/tiers/spec.md#Bindings resolve per persona and provider`
    - `openspec/specs/lotan/cli/spec.md#Fallback management subcommand`
- **Update** `internal/itaudit/manifests.go`: register top-level command `"tiers"` (covered by `"it:IT-THR-02"`) and upgrade `"activate"` coverage to `"it:IT-THR-02"`.
- **Add:** none (extending `IT-THR-02` protects every modified cross-process seam without inflating the Tier-1 scenario count).
- **Retire:** none.
